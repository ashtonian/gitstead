package converge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/testenv"
	"github.com/ashtonian/gitstead/internal/workspace"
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

// newPlanner returns a Planner for one machine under a temporary directory:
// its config tracks local/remotes/app, a repo with one commit, and declares
// the workspace app made from it.
func newPlanner(t *testing.T) *Planner {
	t.Helper()
	root := t.TempDir()
	remote := filepath.Join(root, "remotes", "app.git")
	seed := filepath.Join(root, "seed")
	mustGit(t, root, "init", "-q", "--bare", "-b", "main", remote)
	mustGit(t, root, "init", "-q", "-b", "main", seed)
	mustGit(t, seed, "commit", "-q", "--allow-empty", "-m", "init")
	mustGit(t, seed, "push", "-q", remote, "main")

	cfg := config.Defaults()
	cfg.BaseDir = filepath.Join(root, "repos")
	cfg.WorkspaceDefaults.Root = filepath.Join(root, "workspaces")
	cfg.Backup.ArchiveDir = filepath.Join(root, "archive")
	cfg.Repos = []config.ManualRepo{{URL: remote}}
	cfg.Workspaces = []config.Workspace{{Name: "app", Repos: []string{"local/remotes/app"}, Agents: 1}}
	st, err := state.Load(filepath.Join(root, "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	update := func(ctx context.Context, change func(*state.State) error) error {
		updateErr := st.Update(ctx, time.Second, change)
		return updateErr
	}
	keep := cfg.KeepDirs(st.Dir())
	repos := reconcile.NewPlanner(hook.Runner{}, reconcile.Timeouts{}, keep)
	workspaces := workspace.NewPlanner(repos, st, update, workspace.PlannerOptions{
		KeepDirs: keep, ArchiveDir: cfg.Backup.ArchiveDir, IgnoredFor: cfg.IgnoredFor, Now: time.Now,
	})
	journal := oplog.NewJournal(filepath.Join(root, "events.jsonl"), true, slog.New(slog.DiscardHandler), time.Now)
	planner := NewPlanner(cfg, st, update, workspaces, journal)
	return planner
}

func journaled(t *testing.T, p *Planner) []string {
	t.Helper()
	events, err := p.journal.Since(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, e := range events {
		actions = append(actions, e.Action+" "+e.Repo)
	}
	return actions
}

func TestEverything_PlansAroundAFailedRule(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "[]")
	}))
	defer srv.Close()
	p := newPlanner(t)
	p.cfg.Providers = []config.Provider{{Name: "gh", Type: "github", URL: srv.URL + "/api/v3/", Token: "t"}}
	p.cfg.Discovery = []config.DiscoveryRule{{Name: "theirs", Provider: "gh"}, {Name: "mine", Provider: "nowhere"}}

	planned, err := p.Everything(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(planned.FailedRules) != 1 || planned.FailedRules[0].Rule != "mine" {
		t.Errorf("failed rules = %+v, want mine alone", planned.FailedRules)
	}
	applied := p.Apply(t.Context(), planned, plan.All)
	errs := applied.Errors()
	if len(errs) > 0 {
		t.Fatal(errs)
	}

	want := []string{"clone local/remotes/app", "create-workspace app", "create-copy app/agent-1"}
	got := journaled(t, p)
	if !slices.Equal(got, want) {
		t.Errorf("journaled %q, want each change made: %q", got, want)
	}
	again, err := p.Everything(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !again.Plan.Empty() {
		t.Errorf("a second plan should be empty, got %+v", again.Plan)
	}
}

// A plan of repos, as sync makes one, leaves the workspaces config declares
// for a later run.
func TestApply_ARepoPlanMakesNoWorkspace(t *testing.T) {
	p := newPlanner(t)
	everything, err := p.Everything(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	repos, _ := everything.Plan.Split()

	applied := p.Apply(t.Context(), RepoPlan(repos), plan.All)

	if len(applied.Results) != 1 || applied.Results[0].Err != nil {
		t.Fatalf("results = %+v, want the repo cloned", applied.Results)
	}
	if p.st.Workspaces["app"] != nil {
		t.Error("the workspace was made")
	}
}

func TestMakeReplica_NeedsADeclaredWorkspace(t *testing.T) {
	p := newPlanner(t)
	applied, err := p.MakeReplica(t.Context(), "gone", "agent-1")
	if err == nil {
		t.Error("made a replica of a workspace config doesn't declare")
	}
	if applied.Plan == nil || !applied.Plan.Empty() {
		t.Errorf("plan = %+v, want an empty one", applied.Plan)
	}
}

func TestApplied_ErrorsGiveASkippedChangeItsCause(t *testing.T) {
	refused := errors.New("refused")
	applied := Applied{
		Plan: &plan.Plan{Blocked: []plan.Blocked{{Target: "c", Reason: "occupied"}}},
		Results: []plan.Result{
			{Action: plan.Action{Target: "a"}, Err: refused},
			{Action: plan.Action{Target: "b"}},
			{Action: plan.Action{Target: "a"}, Err: plan.ErrSkipped},
		},
	}
	errs := applied.Errors()
	if len(errs) != 3 || !errors.Is(errs[0], refused) || !errors.Is(errs[1], refused) || errs[2].Error() != "occupied" {
		t.Errorf("errors = %v, want refused twice, then occupied", errs)
	}
	attempted := applied.Attempted()
	if attempted != 4 {
		t.Errorf("attempted = %d, want 4", attempted)
	}
}
