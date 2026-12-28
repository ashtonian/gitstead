package mirror

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/testenv"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.Main(m))
}

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	_, err := gitops.Git(t.Context(), dir, args...)
	if err != nil {
		t.Fatalf("git %v in %s: %v", args, dir, err)
	}
}

const repoKey = "github.com/acme/new"

// newService returns a Service that mirrors one repo, whose upstream has one
// commit, under root.
func newService(t *testing.T, root string, now func() time.Time) *Service {
	t.Helper()
	remote, work := filepath.Join(root, "remote.git"), filepath.Join(root, "work")
	mustGit(t, root, "init", "-q", "--bare", "-b", "main", remote)
	mustGit(t, root, "init", "-q", "-b", "main", work)
	mustGit(t, work, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "x")
	mustGit(t, work, "push", "-q", remote, "main")

	st, err := state.Load(filepath.Join(root, "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	err = st.Update(t.Context(), time.Minute, func(st *state.State) error {
		st.Repos[repoKey] = &state.RepoState{CloneURL: remote}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Mirror.Enabled = true
	cfg.Mirror.Dir = filepath.Join(root, "mirrors")
	cfg.Mirror.Interval = time.Hour
	journal := oplog.NewJournal(filepath.Join(root, "events.jsonl"), true, slog.New(slog.DiscardHandler), now)
	service := New(cfg, st, journal, now)
	return service
}

// A repo renamed since its mirror was made keeps the mirror, moved to the
// new name, and updated there.
func TestRefresh_FollowsARename(t *testing.T) {
	root := t.TempDir()
	service := newService(t, root, time.Now)
	repo := service.st.Repos[repoKey]
	old := filepath.Join(root, "mirrors", "github.com", "acme", "old.git")
	_, err := gitops.Mirror(t.Context(), repo.CloneURL, old, gitops.MirrorOptions{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	repo.MirrorPath = old

	result, err := service.Refresh(t.Context(), reconcile.Selection{}, true)

	if err != nil || len(result.Outcomes) != 1 {
		t.Fatalf("Refresh = %+v, %v; want one mirror", result, err)
	}
	o := result.Outcomes[0]
	if o.Err != nil || o.Created {
		t.Fatalf("created %v, %v; want an update of the moved mirror", o.Created, o.Err)
	}
	_, err = os.Stat(old)
	if !os.IsNotExist(err) {
		t.Errorf("the old mirror should have moved: %v", err)
	}
	mustGit(t, o.Path, "rev-parse", "--verify", "-q", "refs/heads/main")
	recorded := service.st.Repos[repoKey].MirrorPath
	if recorded != o.Path {
		t.Errorf("recorded at %s, want %s", recorded, o.Path)
	}
}

// A mirror updated within mirror.interval is left alone, unless forced; one
// that failed is tried again at once.
func TestRefresh_Interval(t *testing.T) {
	made := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	now := made
	service := newService(t, t.TempDir(), func() time.Time { return now })
	refresh := func(force bool) Result {
		t.Helper()
		result, err := service.Refresh(t.Context(), reconcile.Selection{}, force)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := refresh(false)
	if len(first.Outcomes) != 1 || !first.Outcomes[0].Created || first.Outcomes[0].Err != nil {
		t.Fatalf("the first run: %+v, want the mirror made", first)
	}
	recorded := service.st.Repos[repoKey].LastMirror
	if !recorded.Equal(made) {
		t.Errorf("recorded at %s, want %s", recorded, made)
	}

	now = made.Add(30 * time.Minute)
	soon := refresh(false)
	if len(soon.Outcomes) != 0 || soon.SkippedRecent != 1 {
		t.Errorf("half an hour later: %+v, want it skipped", soon)
	}
	forced := refresh(true)
	if len(forced.Outcomes) != 1 || forced.Outcomes[0].Err != nil {
		t.Errorf("forced: %+v, want it updated", forced)
	}

	service.st.Repos[repoKey].LastMirrorError = "no route"
	failing := refresh(false)
	if len(failing.Outcomes) != 1 || failing.SkippedRecent != 0 {
		t.Errorf("after a failure: %+v, want it tried again", failing)
	}
}
