package copies

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// machine is a machine tracking local/remotes/app, a repo with one commit of
// notes.txt, cloned at clone.
type machine struct {
	*Service
	root, remote, clone string
}

const appKey = "local/remotes/app"

func newMachine(t *testing.T) *machine {
	t.Helper()
	root := t.TempDir()
	remote := filepath.Join(root, "remotes", "app.git")
	clone := filepath.Join(root, "app")
	mustGit(t, root, "init", "-q", "--bare", "-b", "main", remote)
	mustGit(t, root, "clone", "-q", remote, clone)
	mustGit(t, clone, "config", "user.name", "Test")
	mustGit(t, clone, "config", "user.email", "test@test.com")
	write(t, filepath.Join(clone, "notes.txt"), "first\n")
	mustGit(t, clone, "add", "-A")
	mustGit(t, clone, "commit", "-q", "-m", "one")
	mustGit(t, clone, "push", "-q", "origin", "HEAD:main")
	mustGit(t, clone, "fetch", "-q", "origin")

	st, err := state.Load(filepath.Join(root, "state.yaml"))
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
	cfg.Backup.PatchDir = filepath.Join(root, "patches")
	logger := slog.New(slog.DiscardHandler)
	journal := oplog.NewJournal(filepath.Join(root, "events.jsonl"), true, logger, time.Now)
	m := &machine{Service: New(cfg, st, journal, logger, time.Now), root: root, remote: remote, clone: clone}
	return m
}

func write(t *testing.T, path, text string) {
	t.Helper()
	err := os.WriteFile(path, []byte(text), 0o644)
	if err != nil {
		t.Fatal(err)
	}
}

func contents(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	return text
}

// heard is a Reporter that keeps what it hears.
type heard struct {
	backups  []string // the paths of the copies backed up
	offsite  []RepoOffsite
	restored []Restored
}

func (h *heard) SafetyBackup(target workspace.Located, _ *gitops.BackupResult) {
	h.backups = append(h.backups, target.Path)
}

func (h *heard) OffsiteListed(repo RepoOffsite) {
	h.offsite = append(h.offsite, repo)
}

func (h *heard) CopyRestored(restored Restored) {
	h.restored = append(h.restored, restored)
}

// Work made since the backup is never written over unasked.
func TestRestore(t *testing.T) {
	m := newMachine(t)
	notes := filepath.Join(m.clone, "notes.txt")
	write(t, notes, "backed up\n")
	outcomes, err := m.Backup(t.Context(), reconcile.Selection{})
	if err != nil || len(outcomes) != 1 || outcomes[0].Backup.Outcome != gitops.BackupSaved {
		t.Fatalf("Backup = %+v, %v; want one new backup", outcomes, err)
	}
	write(t, notes, "newer\n")

	refused, err := m.Restore(t.Context(), appKey, "latest", RestoreOptions{Apply: true})

	if err != nil || refused.Err == nil || refused.Applied || !strings.Contains(refused.Err.Error(), "uncommitted changes") {
		t.Fatalf("onto a dirty copy: %+v, %v; want it refused", refused, err)
	}
	kept := contents(t, notes)
	if kept != "newer\n" {
		t.Fatalf("the refused restore left %q", kept)
	}

	scratch := filepath.Join(m.root, "scratch")
	elsewhere, err := m.Restore(t.Context(), "local/remotes/*", "latest", RestoreOptions{Into: scratch})

	if err != nil || elsewhere.Err != nil || elsewhere.Into != scratch {
		t.Fatalf("into a folder: %+v, %v", elsewhere, err)
	}
	restored := contents(t, filepath.Join(scratch, "notes.txt"))
	if restored != "backed up\n" {
		t.Errorf("restored into a folder: %q", restored)
	}

	mustGit(t, m.clone, "checkout", "-q", "--", ".")
	applied, err := m.Restore(t.Context(), appKey, "latest", RestoreOptions{Apply: true})

	if err != nil || applied.Err != nil || !applied.Applied {
		t.Fatalf("onto a clean copy: %+v, %v", applied, err)
	}
	restored = contents(t, notes)
	if restored != "backed up\n" {
		t.Errorf("applied: %q", restored)
	}
}

// firstRestored is a Reporter that reads a file when it hears of the first
// copy restored.
type firstRestored struct {
	heard
	path string
	text string
}

func (f *firstRestored) CopyRestored(restored Restored) {
	if len(f.restored) == 0 {
		text, _ := os.ReadFile(f.path)
		f.text = string(text)
	}
	f.heard.CopyRestored(restored)
}

// Each copy restored is told of before the next is changed: what stops the
// rest leaves nothing changed that wasn't named.
func TestRestoreCopies(t *testing.T) {
	m := newMachine(t)
	ws := &state.WorkspaceState{Name: "ws", Isolation: "clone"}
	for _, agent := range []string{"agent-1", "agent-2", "agent-3"} {
		path := filepath.Join(m.root, "ws", agent)
		ws.Replicas = append(ws.Replicas, state.ReplicaState{Agent: agent, Path: path, Copies: []state.CopyState{{Repo: appKey, Path: path}}})
		if agent == "agent-3" {
			continue
		}
		mustGit(t, m.root, "clone", "-q", m.remote, path)
		write(t, filepath.Join(path, "notes.txt"), "work of "+agent+"\n")
	}
	m.st.Workspaces = map[string]*state.WorkspaceState{"ws": ws}
	err := m.st.Save()
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.BackupWorkspace(t.Context(), ws, "", false)
	if err != nil {
		t.Fatal(err)
	}
	second := filepath.Join(m.root, "ws", "agent-2")
	mustGit(t, filepath.Join(m.root, "ws", "agent-1"), "checkout", "-q", "--", ".")
	mustGit(t, second, "checkout", "-q", "--", ".")
	spec := workspace.FromState(m.cfg, m.st, ws)
	report := &firstRestored{path: filepath.Join(second, "notes.txt")}

	results := m.RestoreCopies(t.Context(), spec, spec.Targets(), RestoreOptions{Apply: true}, report)

	if len(results) != 3 || !results[0].Applied || !results[1].Applied || !errors.Is(results[2].Err, ErrMissing) {
		t.Fatalf("RestoreCopies = %+v; want two applied and one missing", results)
	}
	if len(report.restored) != 3 || report.text != "first\n" {
		t.Errorf("heard of %d copies; at the first, the second held %q", len(report.restored), report.text)
	}
	applied := contents(t, filepath.Join(second, "notes.txt"))
	if applied != "work of agent-2\n" {
		t.Errorf("agent-2's copy holds %q", applied)
	}
}

func TestRestore_NamesOneRepo(t *testing.T) {
	m := newMachine(t)
	m.st.Repos["local/remotes/api"] = &state.RepoState{LocalPath: filepath.Join(m.root, "api"), Cloned: true}

	_, err := m.Restore(t.Context(), "local/remotes/a*", "latest", RestoreOptions{})

	if err == nil || !strings.Contains(err.Error(), "local/remotes/api, local/remotes/app") {
		t.Errorf("a glob matching two repos: %v, want both named", err)
	}
}

// A copy whose uncommitted work can't be saved first is left as it is, and
// the others are still pulled.
func TestPull_LeavesACopyItCannotBackUp(t *testing.T) {
	m := newMachine(t)
	spec := &workspace.Spec{Name: "app", Isolation: config.IsolationClone}
	for _, agent := range []string{"a1", "a2", "a3"} {
		path := filepath.Join(m.root, "ws", agent)
		mustGit(t, m.root, "clone", "-q", m.remote, path)
		mustGit(t, path, "config", "user.name", "Test")
		mustGit(t, path, "config", "user.email", "test@test.com")
		one := workspace.Copy{URL: m.remote, Path: path, Branch: "main"}
		spec.Replicas = append(spec.Replicas, workspace.Replica{Agent: agent, Path: path, Copies: []workspace.Copy{one}})
	}
	unsaved, saved := spec.Replicas[0].Path, spec.Replicas[1].Path
	write(t, filepath.Join(unsaved, "draft.txt"), "unsaved\n")
	write(t, filepath.Join(saved, "draft.txt"), "saved\n")
	// No object can be written there, so nothing can be snapshotted.
	objects := filepath.Join(unsaved, ".git", "objects")
	err := filepath.WalkDir(objects, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
		err = os.Chmod(path, 0o555)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(m.clone, "notes.txt"), "second\n")
	mustGit(t, m.clone, "commit", "-q", "-am", "two")
	mustGit(t, m.clone, "push", "-q", "origin", "HEAD:main")
	report := &heard{}

	results := m.Pull(t.Context(), spec, PullOptions{BackupFirst: true}, report)

	if results[0].Err == nil || !strings.Contains(results[0].Err.Error(), "safety backup failed") {
		t.Errorf("the copy that can't be backed up: %v, want it not pulled", results[0].Err)
	}
	for i, want := range []string{"first\n", "second\n", "second\n"} {
		got := contents(t, filepath.Join(spec.Replicas[i].Path, "notes.txt"))
		if got != want {
			t.Errorf("%s has %q, want %q (%v)", spec.Replicas[i].Agent, got, want, results[i].Err)
		}
	}
	if len(report.backups) != 1 || report.backups[0] != saved {
		t.Errorf("safety backups reported: %v, want only %s", report.backups, saved)
	}
}

// One repo whose remote doesn't answer doesn't hide what the others have.
func TestListOffsite_GoesOnPastAFailure(t *testing.T) {
	m := newMachine(t)
	gone := filepath.Join(m.root, "gone")
	mustGit(t, m.root, "clone", "-q", m.remote, gone)
	mustGit(t, gone, "remote", "set-url", "origin", filepath.Join(m.root, "nowhere.git"))
	m.st.Repos["local/remotes/aaa"] = &state.RepoState{LocalPath: gone, Cloned: true}
	mustGit(t, m.clone, "push", "-q", "origin", "HEAD:refs/gitstead/laptop/wip/1")
	report := &heard{}

	listed, err := m.ListOffsite(t.Context(), reconcile.Selection{}, report)

	if err != nil || len(listed) != 2 {
		t.Fatalf("ListOffsite = %+v, %v; want both repos", listed, err)
	}
	if listed[0].Err == nil {
		t.Errorf("%s: no error for a remote that isn't there", listed[0].Repo)
	}
	if listed[1].Err != nil || len(listed[1].Refs.Refs) != 1 {
		t.Errorf("%s = %+v; want its one ref", listed[1].Repo, listed[1])
	}
	if len(report.offsite) != 2 {
		t.Errorf("reported %d repos as they answered, want 2", len(report.offsite))
	}
}

// Repos fetched within min_fetch_interval are left for a later sync.
func TestSync_SkipsRecentFetches(t *testing.T) {
	m := newMachine(t)
	fetched := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	m.st.Repos[appKey].LastFetch = fetched
	m.cfg.Sync.MinFetchInterval = time.Hour
	now := fetched.Add(30 * time.Minute)
	m.now = func() time.Time { return now }

	soon, err := m.Sync(t.Context(), SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	now = fetched.Add(2 * time.Hour)
	later, err := m.Sync(t.Context(), SyncOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if soon.SkippedRecent != 1 || soon.Outcomes[0].Fetched {
		t.Errorf("half an hour later: %+v, want its fetch skipped", soon)
	}
	if later.SkippedRecent != 0 || !later.Outcomes[0].Fetched || later.Outcomes[0].FetchErr != nil {
		t.Errorf("two hours later: %+v, want it fetched", later)
	}
}

// What a copy about to be removed couldn't take offsite is the caller's
// reason to keep it.
func TestTakeOffsite_SaysWhatWasNotSaved(t *testing.T) {
	m := newMachine(t)
	path := filepath.Join(m.root, "ws", "a1")
	mustGit(t, m.root, "clone", "-q", m.remote, path)
	mustGit(t, path, "remote", "set-url", "origin", filepath.Join(m.root, "nowhere.git"))
	write(t, filepath.Join(path, "draft.txt"), "unsaved\n")
	one := state.CopyState{Path: path, URL: m.remote}
	ws := &state.WorkspaceState{Name: "app", Isolation: "clone", Replicas: []state.ReplicaState{
		{Agent: "a1", Path: path, Copies: []state.CopyState{one}},
	}}

	err := m.TakeOffsite(t.Context(), "laptop-1a2b3c", ws, "a1", one)

	var gitErr *gitops.CommandError
	if !errors.As(err, &gitErr) {
		t.Errorf("TakeOffsite = %v, want git's refusal", err)
	}
}
