package requests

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
	"github.com/ashtonian/gitstead/internal/forge"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/testenv"
	"github.com/ashtonian/gitstead/internal/workspace"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.Main(m))
}

// appKey is a repo on a host no provider covers, so gitstead can't work with
// its requests.
const appKey = "git.example.com/acme/app"

// desk is workspace ws, whose agents each have a copy of appKey on a branch
// of their own with one commit, and what was reported of them.
type desk struct {
	*Service
	root, remote string
	clock        time.Time
	heard        []string
}

func newDesk(t *testing.T, agents ...string) *desk {
	t.Helper()
	root := t.TempDir()
	d := &desk{root: root, remote: filepath.Join(root, "app.git"), clock: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)}
	seed := filepath.Join(root, "seed")
	mustGit(t, root, "init", "-q", "--bare", "-b", "main", d.remote)
	mustGit(t, root, "clone", "-q", d.remote, seed)
	commit(t, seed, "first")
	mustGit(t, seed, "push", "-q", "origin", "HEAD:main")

	st, err := state.Load(filepath.Join(root, "state", "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ws := &state.WorkspaceState{Name: "ws", Isolation: "clone"}
	for _, agent := range agents {
		path := filepath.Join(root, "ws", agent)
		mustGit(t, root, "clone", "-q", d.remote, path)
		mustGit(t, path, "checkout", "-q", "-b", agent)
		commit(t, path, "work of "+agent)
		ws.Replicas = append(ws.Replicas, state.ReplicaState{Agent: agent, Path: path, Copies: []state.CopyState{{Repo: appKey, Path: path}}})
	}
	err = st.Update(t.Context(), time.Minute, func(st *state.State) error {
		st.Repos[appKey] = &state.RepoState{
			CloneURL: "https://git.example.com/acme/app.git", Host: "git.example.com", Owner: "acme", Name: "app", FullName: "acme/app",
		}
		st.Workspaces = map[string]*state.WorkspaceState{"ws": ws}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	now := func() time.Time { return d.clock }
	journal := oplog.NewJournal(filepath.Join(root, "events.jsonl"), true, logger, now)
	d.Service = New(config.Defaults(), st, journal, now)
	return d
}

func (d *desk) spec() *workspace.Spec {
	spec := workspace.FromState(d.cfg, d.st, d.st.Workspaces["ws"])
	return spec
}

// copy is agent's copy as recorded.
func (d *desk) copy(agent string) *state.CopyState {
	recorded := d.st.CopyAt("ws", agent, filepath.Join(d.root, "ws", agent))
	return recorded
}

func (d *desk) Uncommitted(target workspace.Located) {
	d.heard = append(d.heard, target.Agent+" uncommitted")
}

func (d *desk) Published(p Published) {
	d.heard = append(d.heard, p.Copy.Agent+" published")
}

func (d *desk) Landed(l Landed) {
	d.heard = append(d.heard, l.Copy.Agent+" landed")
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

func commit(t *testing.T, dir, message string) {
	t.Helper()
	mustGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@test.com", "commit", "-q", "--allow-empty", "-m", message)
}

// One copy that can't be pushed doesn't stop the rest, and only what was
// pushed is recorded as published.
func TestPublish(t *testing.T) {
	d := newDesk(t, "agent-1", "agent-2", "agent-3")
	mustGit(t, filepath.Join(d.root, "ws", "agent-2"), "checkout", "-q", "--detach")
	mustGit(t, filepath.Join(d.root, "ws", "agent-3"), "remote", "set-url", "origin", filepath.Join(d.root, "nowhere.git"))
	err := os.WriteFile(filepath.Join(d.root, "ws", "agent-1", "notes.txt"), []byte("draft"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	d.copy("agent-1").Request = &state.RequestStatus{State: state.RequestOpen}
	err = d.st.Save()
	if err != nil {
		t.Fatal(err)
	}

	results, err := d.Publish(t.Context(), d.spec(), nil, PublishOptions{Request: true}, d)

	if err != nil || len(results) != 3 {
		t.Fatalf("Publish = %+v, %v", results, err)
	}
	pushed, detached, unreachable := results[0], results[1], results[2]
	if pushed.Err != nil || !pushed.Pushed || pushed.Branch != "agent-1" || pushed.URL != "https://git.example.com/acme/app/compare/main...agent-1" {
		t.Errorf("agent-1: %+v", pushed)
	}
	if !errors.Is(detached.Err, ErrNoBranch) || detached.Pushed || detached.Branch != "" {
		t.Errorf("agent-2, on no branch: %+v", detached)
	}
	if unreachable.Err == nil || unreachable.Pushed || unreachable.Branch != "agent-3" {
		t.Errorf("agent-3, whose origin is gone: %+v", unreachable)
	}
	if !slices.Equal(d.heard, []string{"agent-1 uncommitted", "agent-1 published", "agent-2 published", "agent-3 published"}) {
		t.Errorf("reported %q", d.heard)
	}
	mustGit(t, d.remote, "rev-parse", "--verify", "refs/heads/agent-1")
	recorded := d.copy("agent-1")
	if !recorded.Published.Equal(d.clock) || recorded.PR != pushed.URL || recorded.Request != nil {
		t.Errorf("recorded of agent-1: %+v", recorded)
	}
	for _, agent := range []string{"agent-2", "agent-3"} {
		if !d.copy(agent).Published.IsZero() {
			t.Errorf("%s is recorded as published", agent)
		}
	}
}

func TestPublish_NothingToRequest(t *testing.T) {
	d := newDesk(t, "agent-1")
	path := filepath.Join(d.root, "ws", "agent-1")
	mustGit(t, path, "reset", "-q", "--hard", "origin/main")
	d.cfg.Providers = []config.Provider{{Name: "forge", Type: "gitlab", URL: "https://git.example.com", Token: "token"}}

	results, err := d.Publish(t.Context(), d.spec(), nil, PublishOptions{Request: true}, d)

	if err != nil || len(results) != 1 || !results[0].Pushed || results[0].Err == nil || !strings.Contains(results[0].Err.Error(), "no commits main lacks") {
		t.Errorf("Publish = %+v, %v; want it pushed, with no request", results, err)
	}
	if d.copy("agent-1").Published.IsZero() {
		t.Error("a branch pushed without a request isn't recorded as published")
	}
}

// What a forge's client printed before failing is no request to record.
func TestPublish_RequestFails(t *testing.T) {
	d := newDesk(t, "agent-1")
	d.cfg.Providers = []config.Provider{{Name: "forge", Type: "github", URL: "https://git.example.com", Token: "token"}}
	bin := t.TempDir()
	script := "#!/bin/sh\nif [ \"$2\" = create ]; then echo 'a pull request already exists' >&2; else echo half an answer; fi\nexit 1\n"
	err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	results, err := d.Publish(t.Context(), d.spec(), nil, PublishOptions{Request: true}, d)

	if err != nil || len(results) != 1 || !results[0].Pushed || results[0].Err == nil || results[0].URL != "" {
		t.Errorf("Publish = %+v, %v; want it pushed, with no request", results, err)
	}
	if d.copy("agent-1").PR != "" {
		t.Errorf("recorded the request %q", d.copy("agent-1").PR)
	}
}

func TestBranchCopies(t *testing.T) {
	d := newDesk(t, "agent-1", "agent-2")
	_, err := d.Publish(t.Context(), d.spec(), []string{"agent-9"}, PublishOptions{}, d)
	if err == nil || !strings.Contains(err.Error(), `no agent "agent-9"`) {
		t.Errorf("an unknown agent: %v", err)
	}
	shared := d.spec()
	shared.Isolation = config.IsolationShared
	_, err = d.Land(t.Context(), shared, nil, forge.MethodDefault, d)
	if err == nil || !strings.Contains(err.Error(), "no branches of their own") {
		t.Errorf("a shared workspace: %v", err)
	}
	if len(d.heard) != 0 {
		t.Errorf("reported %q", d.heard)
	}
}

// A copy is landed only when everything on its branch is in what its forge
// merges.
func TestLand_WithoutAForge(t *testing.T) {
	d := newDesk(t, "agent-1", "agent-2", "agent-3", "agent-4")
	mustGit(t, filepath.Join(d.root, "ws", "agent-1"), "reset", "-q", "--hard", "origin/main")
	err := os.RemoveAll(filepath.Join(d.root, "ws", "agent-3"))
	if err != nil {
		t.Fatal(err)
	}
	d.copy("agent-4").PR = "https://git.example.com/acme/app/compare/main...agent-4"
	err = d.st.Save()
	if err != nil {
		t.Fatal(err)
	}

	results, err := d.Land(t.Context(), d.spec(), nil, forge.MethodDefault, d)

	if err != nil || len(results) != 4 {
		t.Fatalf("Land = %+v, %v", results, err)
	}
	if results[0].Outcome != Nothing || results[0].Err != nil {
		t.Errorf("a branch without commits: %+v", results[0])
	}
	refusals := []string{"has 1 commit and no request", "its copy is missing", "gitstead can't merge on its host; do it at https://git.example.com/"}
	for i, want := range refusals {
		result := results[i+1]
		if result.Err == nil || !strings.Contains(result.Err.Error(), want) || result.Outcome != "" || result.Request != nil {
			t.Errorf("%s: %+v, want it refused: %s", result.Copy.Agent, result, want)
		}
	}
}

// A sync reads the requests that may have changed and weren't read lately.
func TestDue(t *testing.T) {
	d := newDesk(t, "agent-1", "agent-2", "agent-3", "agent-4")
	d.cfg.Sync.MinFetchInterval = time.Hour
	record := func(agent string, request *state.RequestStatus) {
		recorded := d.copy(agent)
		recorded.PR = "https://git.example.com/" + agent
		recorded.Request = request
	}
	record("agent-1", nil)
	record("agent-2", &state.RequestStatus{State: state.RequestOpen, Read: d.clock.Add(-59 * time.Minute)})
	record("agent-3", &state.RequestStatus{State: state.RequestMerged, Read: d.clock.Add(-48 * time.Hour)})
	// agent-4 has no request.

	due := func(sel reconcile.Selection, force bool) []string {
		t.Helper()
		found, err := d.due(sel, force)
		if err != nil {
			t.Fatal(err)
		}
		var agents []string
		for _, r := range found {
			agents = append(agents, r.Copy.Agent)
		}
		return agents
	}
	tests := []struct {
		name  string
		sel   reconcile.Selection
		force bool
		later time.Duration
		want  []string
	}{
		{name: "one read lately waits", want: []string{"agent-1"}},
		{name: "forced", force: true, want: []string{"agent-1", "agent-2"}},
		{name: "after the interval", later: time.Minute, want: []string{"agent-1", "agent-2"}},
		{name: "of the repo selected", sel: reconcile.Selection{Repos: "git.example.com/acme/*"}, want: []string{"agent-1"}},
		{name: "of another repo", sel: reconcile.Selection{Repos: "git.example.com/other/*"}, force: true},
	}
	start := d.clock
	for _, tt := range tests {
		d.clock = start.Add(tt.later)
		got := due(tt.sel, tt.force)
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

// A request that can't be read keeps what was last read of it, and one on a
// host gitstead can't work with is passed over.
func TestRefresh(t *testing.T) {
	d := newDesk(t, "agent-1")
	last := state.RequestStatus{State: state.RequestOpen, Read: d.clock.Add(-48 * time.Hour)}
	recorded := d.copy("agent-1")
	recorded.PR, recorded.Request = "https://git.example.com/acme/app/pulls/1", &last
	err := d.st.Save()
	if err != nil {
		t.Fatal(err)
	}

	read, err := d.Refresh(t.Context(), "ws")
	if err != nil || len(read) != 0 {
		t.Errorf("on a host no provider covers: %+v, %v; want nothing read", read, err)
	}

	d.cfg.Providers = []config.Provider{{Name: "forge", Type: "gitea", URL: "https://git.example.com", TokenEnv: "FORGE_TOKEN_UNSET"}}
	read, err = d.Refresh(t.Context(), "ws")
	if err != nil || len(read) != 1 || read[0].Err == nil || !strings.Contains(read[0].Err.Error(), "FORGE_TOKEN_UNSET") {
		t.Fatalf("with a token that doesn't resolve: %+v, %v", read, err)
	}
	kept := d.copy("agent-1").Request
	if kept == nil || !kept.Read.Equal(last.Read) {
		t.Errorf("the request is recorded as %+v, want what was last read", kept)
	}

	_, err = d.Refresh(t.Context(), "other")
	if err == nil {
		t.Error("a workspace that isn't created was refreshed")
	}
}
