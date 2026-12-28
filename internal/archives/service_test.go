package archives

import (
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/testenv"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.Main(m))
}

const appKey = "local/remotes/app"

// machine is a machine tracking appKey, a repo cloned at clone with an
// unpushed commit and an ignored file.
type machine struct {
	*Service
	root, clone string
	removed     []string
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	root := t.TempDir()
	remote, clone := filepath.Join(root, "remotes", "app.git"), filepath.Join(root, "repos", "app")
	mustGit(t, root, "init", "-q", "--bare", "-b", "main", remote)
	mustGit(t, root, "clone", "-q", remote, clone)
	mustGit(t, clone, "config", "user.name", "Test")
	mustGit(t, clone, "config", "user.email", "test@test.com")
	write(t, filepath.Join(clone, ".gitignore"), "*.log\n")
	mustGit(t, clone, "add", "-A")
	mustGit(t, clone, "commit", "-q", "-m", "one")
	mustGit(t, clone, "push", "-q", "origin", "HEAD:main")
	mustGit(t, clone, "commit", "-q", "--allow-empty", "-m", "unpushed")
	write(t, filepath.Join(clone, "build.log"), "noise\n")

	st, err := state.Load(filepath.Join(root, "state", "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	err = st.Update(t.Context(), time.Minute, func(st *state.State) error {
		st.Repos[appKey] = &state.RepoState{CloneURL: remote, LocalPath: clone, Cloned: true}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Backup.ArchiveDir = filepath.Join(root, "archive")
	logger := slog.New(slog.DiscardHandler)
	journal := oplog.NewJournal(filepath.Join(root, "events.jsonl"), true, logger, time.Now)
	m := &machine{Service: New(cfg, st, journal, logger, time.Now), root: root, clone: clone}
	return m
}

func (m *machine) ArchiveRemoved(id string, err error) {
	outcome := "deleted"
	if err != nil {
		outcome = "failed"
	}
	m.removed = append(m.removed, outcome+" "+id)
}

// elsewhere applies change to the state as another run would: what the
// service has loaded doesn't show it.
func (m *machine) elsewhere(t *testing.T, change func(*state.State)) {
	t.Helper()
	other, err := state.Load(m.st.Path())
	if err != nil {
		t.Fatal(err)
	}
	err = other.Update(t.Context(), time.Minute, func(st *state.State) error {
		change(st)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	written := strings.TrimSpace(string(out))
	return written
}

func write(t *testing.T, path, body string) {
	t.Helper()
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(path, []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	found := err == nil
	return found
}

// A clone's unpushed commit is in an archive that restores before the clone
// is deleted.
func TestDeleteClone(t *testing.T) {
	m := newMachine(t)
	head := mustGit(t, m.clone, "rev-parse", "HEAD")

	deleted, err := m.DeleteClone(t.Context(), appKey, m.clone)

	if err != nil || deleted.Archive == nil {
		t.Fatalf("DeleteClone = %+v, %v", deleted, err)
	}
	if exists(m.clone) {
		t.Error("the clone is still there")
	}
	if !strings.Contains(deleted.Ignored, "1 ignored file") {
		t.Errorf("deleted with it: %q", deleted.Ignored)
	}
	if deleted.Archive.Repo != appKey || deleted.Archive.Source != m.clone || deleted.Archive.Clone {
		t.Errorf("the archive's entry: %+v", deleted.Archive)
	}
	elsewhere := filepath.Join(m.root, "restored")
	restored, err := m.Restore(t.Context(), deleted.Archive.ID, RestoreOptions{To: elsewhere})
	if err != nil || restored.Path != elsewhere || restored.Repo != appKey || restored.Tracked == nil {
		t.Fatalf("Restore = %+v, %v", restored, err)
	}
	mustGit(t, elsewhere, "cat-file", "-e", head)
	if !exists(deleted.Archive.Path) {
		t.Error("restoring a bundle took it out of the archive")
	}
}

// Whatever happened to the repo before its lock was taken keeps its clone.
func TestTakingAClone_Refused(t *testing.T) {
	tests := []struct {
		name    string
		arrange func(t *testing.T, m *machine)
		want    string
	}{
		{"moved meanwhile", func(t *testing.T, m *machine) {
			m.elsewhere(t, func(st *state.State) { st.Repos[appKey].LocalPath = filepath.Join(m.root, "moved") })
		}, "moved or untracked meanwhile"},
		{"untracked meanwhile", func(t *testing.T, m *machine) {
			m.elsewhere(t, func(st *state.State) { delete(st.Repos, appKey) })
		}, "moved or untracked meanwhile"},
		{"a workspace copy made from it meanwhile", func(t *testing.T, m *machine) {
			m.elsewhere(t, func(st *state.State) {
				st.Workspaces = map[string]*state.WorkspaceState{"web": {Name: "web", Replicas: []state.ReplicaState{{
					Agent: "agent-1", Copies: []state.CopyState{{Repo: appKey, Path: filepath.Join(m.root, "web", "app")}},
				}}}}
			})
		}, "web"},
		{"its lock is held", func(t *testing.T, m *machine) {
			m.cfg.LockTimeout = 10 * time.Millisecond
			release, err := gitops.LockRepo(t.Context(), m.clone, true, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(release)
		}, "lock"},
		{"it takes longer than allowed", func(_ *testing.T, m *machine) {
			m.cfg.Sync.CloneTimeout = time.Nanosecond
		}, "timed out after 1ns (sync.clone_timeout)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newMachine(t)
			tt.arrange(t, m)

			deleted, deleteErr := m.DeleteClone(t.Context(), appKey, m.clone)
			moved, moveErr := m.ArchiveClone(t.Context(), appKey, m.clone)
			repo := m.st.Repos[appKey]
			stale, staleErr := m.DeleteStale(t.Context())(appKey, repo)

			for _, err := range []error{deleteErr, moveErr, staleErr} {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("err = %v, want it to say %q", err, tt.want)
				}
			}
			if deleted.Archive != nil || moved != nil || stale != nil {
				t.Errorf("archived %+v, %+v, %+v", deleted.Archive, moved, stale)
			}
			if !exists(filepath.Join(m.clone, "build.log")) {
				t.Error("the clone didn't stay whole")
			}
		})
	}
}

// An archived clone is moved back whole and leaves the catalog, unless its
// repo is tracked again.
func TestArchiveClone_Restore(t *testing.T) {
	m := newMachine(t)
	entry, err := m.ArchiveClone(t.Context(), appKey, m.clone)
	if err != nil || entry == nil || !entry.Clone || exists(m.clone) {
		t.Fatalf("ArchiveClone = %+v, %v", entry, err)
	}
	err = m.update(t.Context(), func(st *state.State) error {
		st.Archives = append(st.Archives, *entry)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = m.Restore(t.Context(), entry.ID, RestoreOptions{})
	var tracked *TrackedError
	if !errors.As(err, &tracked) || tracked.Repo != appKey || tracked.Path != m.clone {
		t.Fatalf("restoring a repo still tracked: %v", err)
	}
	err = m.update(t.Context(), func(st *state.State) error {
		delete(st.Repos, appKey)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	restored, err := m.Restore(t.Context(), entry.ID, RestoreOptions{})

	if err != nil || restored.Path != m.clone || restored.Repo != appKey || restored.Tracked != nil {
		t.Fatalf("Restore = %+v, %v", restored, err)
	}
	if !exists(filepath.Join(m.clone, "build.log")) {
		t.Error("the clone didn't come back whole")
	}
	left := m.Catalog()
	if len(left) != 0 || exists(entry.Path) || exists(entry.Path+".json") {
		t.Errorf("still archived: %+v", left)
	}
}

// A clone already gone leaves nothing to archive, and is no error.
func TestArchiveClone_Gone(t *testing.T) {
	m := newMachine(t)
	err := os.RemoveAll(m.clone)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := m.ArchiveClone(t.Context(), appKey, m.clone)
	if err != nil || entry != nil {
		t.Errorf("ArchiveClone = %+v, %v; want neither", entry, err)
	}
}

// An archive that can't be deleted stays in the catalog.
func TestRemove(t *testing.T) {
	m := newMachine(t)
	stuckDir := filepath.Join(m.root, "stuck")
	good, stuck := filepath.Join(m.cfg.Backup.ArchiveDir, "good-1.bundle"), filepath.Join(stuckDir, "stuck-1.bundle")
	for _, path := range []string{good, stuck} {
		write(t, path, "bundle")
		write(t, strings.TrimSuffix(path, ".bundle")+".json", `{"bundle": "`+path+`"}`)
	}
	entries := []state.ArchiveEntry{{ID: "good-1", Path: good}, {ID: "stuck-1", Path: stuck}}
	err := m.update(t.Context(), func(st *state.State) error {
		st.Archives = slices.Clone(entries)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = os.Chmod(stuckDir, 0o500)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuckDir, 0o700) })

	removed, err := m.Remove(t.Context(), entries, m)

	if err != nil || !slices.Equal(removed.Deleted, []string{"good-1"}) || !slices.Equal(removed.Failed, []string{"stuck-1"}) {
		t.Errorf("Remove = %+v, %v", removed, err)
	}
	if !slices.Equal(m.removed, []string{"deleted good-1", "failed stuck-1"}) {
		t.Errorf("reported %q", m.removed)
	}
	if len(m.st.Archives) != 1 || m.st.Archives[0].ID != "stuck-1" {
		t.Errorf("the catalog has %+v, want stuck-1", m.st.Archives)
	}
}

// Without a retention every archive is kept, however old.
func TestPrune_KeptForever(t *testing.T) {
	m := newMachine(t)
	m.cfg.Backup.ArchiveRetention = 0
	path := filepath.Join(m.cfg.Backup.ArchiveDir, "old-1.bundle")
	write(t, path, "bundle")
	write(t, filepath.Join(m.cfg.Backup.ArchiveDir, "old-1.json"), `{"bundle": "`+path+`", "created": "2001-01-01T00:00:00Z"}`)

	pruned, err := m.Prune(t.Context(), false)

	if err != nil || len(pruned.Deleted) != 0 || !exists(path) {
		t.Errorf("Prune = %+v, %v", pruned, err)
	}
}
