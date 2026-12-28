package retirement

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/testenv"
	"github.com/ashtonian/gitstead/internal/workspace"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.Main(m))
}

var retiredAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// machine has workspace app, of clones of one repo. Config declares it with
// two agents, so agent-3 on are replicas made on demand.
type machine struct {
	*Service
	root, remote string
}

func newMachine(t *testing.T, agentNames ...string) *machine {
	t.Helper()
	root := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	remote, seed := filepath.Join(root, "app.git"), filepath.Join(root, "seed")
	mustGit(t, root, "init", "-q", "--bare", "-b", "main", remote)
	mustGit(t, root, "clone", "-q", remote, seed)
	commit(t, seed, "one")
	mustGit(t, seed, "push", "-q", "origin", "HEAD:main")

	st, err := state.Load(filepath.Join(root, "state", "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.WorkspaceDefaults.Root = filepath.Join(root, "ws")
	cfg.Backup.ArchiveDir = filepath.Join(root, "archive")
	cfg.Workspaces = []config.Workspace{{Name: "app", Repos: []string{"local/x/app"}, Agents: 2}}
	logger := slog.New(slog.DiscardHandler)
	journal := oplog.NewJournal(filepath.Join(root, "events.jsonl"), true, logger, time.Now)
	now := func() time.Time { return retiredAt }
	service := New(cfg, st, copies.New(cfg, st, journal, logger, now), journal, logger, now)
	m := &machine{Service: service, root: root, remote: remote}
	ws := &state.WorkspaceState{Name: "app", Dir: filepath.Join(root, "ws", "app"), Isolation: config.IsolationClone, Declared: true}
	for _, agent := range agentNames {
		path := m.copyOf(agent)
		mustGit(t, root, "clone", "-q", remote, path)
		one := state.CopyState{Path: path, URL: remote, Branch: "main", CopyID: "id-" + agent}
		ws.Replicas = append(ws.Replicas, state.ReplicaState{Agent: agent, Path: path, Copies: []state.CopyState{one}})
	}
	m.recordWorkspace(t, ws)
	return m
}

func (m *machine) recordWorkspace(t *testing.T, ws *state.WorkspaceState) {
	t.Helper()
	err := m.st.Update(t.Context(), time.Minute, func(st *state.State) error {
		st.Workspaces[ws.Name] = ws
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (m *machine) copyOf(agent string) string {
	path := filepath.Join(m.root, "ws", "app", agent)
	return path
}

func (m *machine) spec() *workspace.Spec {
	spec := workspace.FromState(m.cfg, m.st, m.st.Workspaces["app"])
	return spec
}

// agents are those app still records, nil once it is forgotten.
func (m *machine) agents() []string {
	ws := m.st.Workspaces["app"]
	if ws == nil {
		return nil
	}
	names := []string{}
	for _, r := range ws.Replicas {
		names = append(names, r.Agent)
	}
	return names
}

// journaled are the operations logged, each with its target and detail.
func (m *machine) journaled(t *testing.T) []string {
	t.Helper()
	events, err := oplog.Read(filepath.Join(m.root, "events.jsonl"), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for _, e := range events {
		said = append(said, strings.TrimSpace(e.Action+" "+e.Repo+" "+e.Detail))
	}
	return said
}

// hold takes agent's lease, as its run does.
func (m *machine) hold(t *testing.T, agent string) {
	t.Helper()
	lease, err := agents.Acquire(agents.LeasePath(m.st.Dir(), "app", agent), agents.Holder{PID: os.Getpid(), Started: retiredAt})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Release)
}

// heard is a Reporter that writes down what it hears.
type heard struct {
	removed, kept, keeping, notOffsite []string
}

func (h *heard) Retired(r workspace.Retired) {
	for _, l := range r.Removed {
		h.removed = append(h.removed, l.Agent)
	}
	for _, k := range r.Kept {
		h.kept = append(h.kept, k.Agent)
	}
}

func (h *heard) Keeping(target workspace.Located, why error) {
	h.keeping = append(h.keeping, target.Agent+": "+why.Error())
}

func (h *heard) NotOffsite(target workspace.Located, _ error) {
	h.notOffsite = append(h.notOffsite, target.Agent)
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	identity := []string{"-c", "user.name=Test", "-c", "user.email=test@test.com"}
	out, err := gitops.Git(t.Context(), dir, append(identity, args...)...)
	if err != nil {
		t.Fatalf("git %v in %s: %v", args, dir, err)
	}
	return out
}

func write(t *testing.T, path string) {
	t.Helper()
	err := os.WriteFile(path, []byte("work\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func commit(t *testing.T, dir, name string) {
	t.Helper()
	write(t, filepath.Join(dir, name))
	mustGit(t, dir, "add", "-A")
	mustGit(t, dir, "commit", "-q", "-m", name)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	there := err == nil
	return there
}

// Retiring archives an agent's work and leaves the others alone; an agent
// whose run goes on keeps its copy and stays marked as retiring.
func TestRetire(t *testing.T) {
	m := newMachine(t, "agent-1", "agent-2", "agent-3")
	write(t, filepath.Join(m.copyOf("agent-1"), "draft"))
	m.hold(t, "agent-2")
	report := &heard{}

	result, err := m.Retire(t.Context(), m.spec(), []string{"agent-1", "agent-2"}, Options{}, report)

	if err != nil || result.Removed() != 1 || result.Kept() != 1 {
		t.Fatalf("Retire = %+v, %v; want one removed and one kept", result, err)
	}
	if !slices.Equal(report.removed, []string{"agent-1"}) || !slices.Equal(report.kept, []string{"agent-2"}) {
		t.Errorf("heard %+v", report)
	}
	if exists(m.copyOf("agent-1")) || !exists(m.copyOf("agent-2")) {
		t.Error("want agent-1's copy gone and agent-2's there")
	}
	if !slices.Equal(m.agents(), []string{"agent-2", "agent-3"}) {
		t.Errorf("still recorded: %v", m.agents())
	}
	if len(m.st.Archives) != 1 || !exists(m.st.Archives[0].Path) {
		t.Errorf("archives = %+v, want agent-1's draft", m.st.Archives)
	}
	ws := m.st.Workspaces["app"]
	if !ws.Replica("agent-2").Retiring.Equal(retiredAt) || !ws.Replica("agent-3").Retiring.IsZero() {
		t.Errorf("replicas = %+v, want agent-2 alone retiring", ws.Replicas)
	}
	if !slices.Equal(m.journaled(t), []string{"ws_retire app agent-1,agent-2"}) {
		t.Errorf("journaled %q", m.journaled(t))
	}
}

// Agents of a shared folder leave it as it is, once they aren't running; the
// workspace outlasts the last of them.
func TestRetire_SharedFolder(t *testing.T) {
	m := newMachine(t)
	folder := filepath.Join(m.root, "notes")
	err := os.MkdirAll(folder, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	ws := &state.WorkspaceState{Name: "app", Dir: folder, Isolation: config.IsolationShared, Declared: true}
	for _, agent := range []string{"agent-1", "agent-2"} {
		ws.Replicas = append(ws.Replicas, state.ReplicaState{Agent: agent, Path: folder})
	}
	m.recordWorkspace(t, ws)
	lease, err := agents.Acquire(agents.LeasePath(m.st.Dir(), "app", "agent-2"), agents.Holder{PID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	both := []string{"agent-1", "agent-2"}

	_, err = m.Retire(t.Context(), m.spec(), both, Options{}, &heard{})
	if err == nil || len(m.agents()) != 2 || !m.st.Workspaces["app"].Replica("agent-1").Retiring.IsZero() {
		t.Errorf("while agent-2 runs: %v, recorded %+v; want nothing changed", err, m.st.Workspaces["app"].Replicas)
	}
	lease.Release()

	result, err := m.Retire(t.Context(), m.spec(), both, Options{}, &heard{})
	if err != nil || len(result) != 0 {
		t.Fatalf("Retire = %+v, %v", result, err)
	}
	if m.agents() == nil || len(m.agents()) != 0 || !exists(folder) {
		t.Errorf("agents %v, folder there %v; want none of the one, and the other", m.agents(), exists(folder))
	}
	if exists(agents.LeasePath(m.st.Dir(), "app", "agent-2")) {
		t.Error("agent-2's lease is still there")
	}
}

// Only what is finished with can be pruned: what is said of the rest names
// the reason, and what plainly holds work isn't mentioned.
func TestPrune(t *testing.T) {
	m := newMachine(t, "agent-1", "agent-2", "agent-3", "agent-4", "agent-5", "agent-6")
	write(t, filepath.Join(m.copyOf("agent-1"), "draft"))
	mustGit(t, m.copyOf("agent-2"), "remote", "set-url", "origin", filepath.Join(m.root, "gone.git"))
	commit(t, m.copyOf("agent-3"), "unpushed")
	mustGit(t, m.copyOf("agent-4"), "checkout", "-q", "-b", "aside")
	commit(t, m.copyOf("agent-4"), "aside")
	mustGit(t, m.copyOf("agent-4"), "checkout", "-q", "main")
	// Made on demand, agent-6 needs no upstream.
	mustGit(t, m.copyOf("agent-6"), "branch", "-q", "--unset-upstream")
	report := &heard{}
	spec := m.spec()

	prunable := m.Prunable(t.Context(), spec, report)

	var names []string
	for _, l := range prunable {
		names = append(names, l.Agent)
	}
	if !slices.Equal(names, []string{"agent-5", "agent-6"}) {
		t.Errorf("prunable = %v; kept %q", names, report.keeping)
	}
	if len(report.keeping) != 3 ||
		!strings.HasPrefix(report.keeping[0], "agent-2: can't tell what its remote still has: ") ||
		!strings.HasPrefix(report.keeping[1], "agent-3: 1 unpushed commit") ||
		!strings.HasPrefix(report.keeping[2], "agent-4: 1 unpushed commit") {
		t.Errorf("keeping %q", report.keeping)
	}

	result, err := m.Prune(t.Context(), spec, prunable, report)

	if err != nil || result.Removed() != 2 || !slices.Equal(report.removed, names) {
		t.Fatalf("Prune = %+v, %v; heard of %v", result, err, report.removed)
	}
	if !slices.Equal(m.agents(), []string{"agent-1", "agent-2", "agent-3", "agent-4"}) {
		t.Errorf("still recorded: %v", m.agents())
	}
}

// A worktree made on demand leaves its branch behind, for the next replica of
// its name: it is kept while the branch alone has commits.
func TestPrunable_WorktreeBranch(t *testing.T) {
	m := newMachine(t)
	source, path := filepath.Join(m.root, "seed"), m.copyOf("agent-3")
	mustGit(t, source, "worktree", "add", "-q", "-b", "agents/app/agent-3", path)
	commit(t, path, "unpushed")
	one := state.CopyState{Path: path, URL: m.remote, Branch: "agents/app/agent-3"}
	replica := state.ReplicaState{Agent: "agent-3", Path: path, Copies: []state.CopyState{one}}
	ws := &state.WorkspaceState{Name: "app", Isolation: config.IsolationWorktree, Declared: true, Replicas: []state.ReplicaState{replica}}
	m.recordWorkspace(t, ws)
	report := &heard{}

	prunable := m.Prunable(t.Context(), m.spec(), report)

	if len(prunable) != 0 || !slices.Equal(report.keeping, []string{"agent-3: 1 commits only agents/app/agent-3 has"}) {
		t.Errorf("prunable %+v, keeping %q", prunable, report.keeping)
	}
}

// The workspace goes with the last copy pruned.
func TestPrune_ForgetsAnEmptiedWorkspace(t *testing.T) {
	m := newMachine(t, "agent-1")
	spec := m.spec()
	prunable := m.Prunable(t.Context(), spec, &heard{})

	_, err := m.Prune(t.Context(), spec, prunable, &heard{})

	if err != nil || m.agents() != nil {
		t.Errorf("Prune: %v; app still has %v", err, m.agents())
	}
}

func TestForget(t *testing.T) {
	m := newMachine(t, "agent-1")
	lease := agents.LeasePath(m.st.Dir(), "app", "agent-1")
	taken, err := agents.Acquire(lease, agents.Holder{PID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	taken.Release()

	err = m.Forget(t.Context(), "app")

	if err != nil || m.agents() != nil || exists(lease) {
		t.Errorf("Forget: %v; app still has %v, lease there %v", err, m.agents(), exists(lease))
	}
	if !exists(m.copyOf("agent-1")) {
		t.Error("the copy is gone")
	}
	if !slices.Equal(m.journaled(t), []string{"ws_remove app forgot; files kept"}) {
		t.Errorf("journaled %q", m.journaled(t))
	}
}

// Removing takes the shared cache with the last copy. While one is kept, as
// a running agent's is, the workspace and its cache stay.
func TestRemove(t *testing.T) {
	tests := []struct {
		name    string
		running bool
		want    []string // agents still recorded
	}{
		{name: "every copy goes"},
		{name: "one is kept", running: true, want: []string{"agent-2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newMachine(t, "agent-1", "agent-2")
			cache := m.cfg.WorkspaceCacheDir("app")
			err := os.MkdirAll(cache, 0o755)
			if err != nil {
				t.Fatal(err)
			}
			if tt.running {
				m.hold(t, "agent-2")
			}
			report := &heard{}

			result, err := m.Remove(t.Context(), m.spec(), false, Options{}, report)

			if err != nil || result.Kept() != len(tt.want) || !slices.Equal(report.kept, tt.want) {
				t.Fatalf("Remove = %+v, %v; heard %+v", result, err, report)
			}
			forgotten := m.agents() == nil
			if forgotten == tt.running || !slices.Equal(m.agents(), tt.want) {
				t.Errorf("still recorded: %v (workspace forgotten: %v), want %v", m.agents(), forgotten, tt.want)
			}
			if exists(cache) != tt.running {
				t.Errorf("cache there = %v", exists(cache))
			}
			if (len(m.journaled(t)) == 0) != tt.running {
				t.Errorf("journaled %q", m.journaled(t))
			}
		})
	}
}

// A copy whose work can't be pushed offsite is kept; the others go once
// theirs is there.
func TestRemove_Offsite(t *testing.T) {
	m := newMachine(t, "agent-1", "agent-2")
	for _, agent := range []string{"agent-1", "agent-2"} {
		commit(t, m.copyOf(agent), "unpushed")
	}
	mustGit(t, m.copyOf("agent-1"), "remote", "set-url", "origin", filepath.Join(m.root, "gone.git"))
	report := &heard{}

	result, err := m.Remove(t.Context(), m.spec(), true, Options{}, report)

	if err != nil || result.Kept() != 1 || result.Removed() != 1 || !slices.Equal(report.notOffsite, []string{"agent-1"}) {
		t.Fatalf("Remove = %+v, %v; heard %+v", result, err, report)
	}
	kept := result[0].Kept[0]
	if kept.Agent != "agent-1" || !strings.HasPrefix(kept.Err.Error(), "couldn't be taken offsite: ") {
		t.Errorf("kept %+v", kept)
	}
	if !slices.Equal(m.agents(), []string{"agent-1"}) || !exists(m.copyOf("agent-1")) {
		t.Errorf("still recorded: %v; want agent-1 with its copy", m.agents())
	}
	pushed := mustGit(t, m.remote, "for-each-ref", "refs/gitstead")
	if pushed == "" {
		t.Error("nothing of agent-2's is offsite")
	}
}

// Another command can forget the workspace while its copies are taken
// offsite: they are still removed, each with its work archived.
func TestRemove_ForgottenMeanwhile(t *testing.T) {
	m := newMachine(t, "agent-1")
	spec := m.spec()
	other, err := state.Load(filepath.Join(m.root, "state", "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	err = other.Update(t.Context(), time.Minute, func(st *state.State) error {
		delete(st.Workspaces, "app")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	result, err := m.Remove(t.Context(), spec, true, Options{}, &heard{})

	if err != nil || result.Removed() != 1 || exists(m.copyOf("agent-1")) {
		t.Errorf("Remove = %+v, %v; copy there %v", result, err, exists(m.copyOf("agent-1")))
	}
}

// A claim that holds the replica's lease retires it under that lease; anyone
// else is refused while it is held.
func TestRetireReplica(t *testing.T) {
	m := newMachine(t, "agent-1", "agent-3")
	ws := m.st.Workspaces["app"]
	m.hold(t, "agent-3")

	retired, err := m.RetireReplica(t.Context(), m.spec(), ws, "agent-3", false)
	if err != nil || len(retired.Kept) != 1 || !strings.Contains(retired.Kept[0].Err.Error(), "is running") {
		t.Fatalf("without the lease: %+v, %v", retired, err)
	}
	retired, err = m.RetireReplica(t.Context(), m.spec(), ws, "agent-3", true)
	if err != nil || len(retired.Removed) != 1 {
		t.Fatalf("with it: %+v, %v", retired, err)
	}
	if !slices.Equal(m.agents(), []string{"agent-1"}) {
		t.Errorf("still recorded: %v", m.agents())
	}
}
