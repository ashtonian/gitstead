package claims

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/retirement"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/testenv"
	"github.com/ashtonian/gitstead/internal/workspace"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.Main(m))
}

// machine has workspace app, of clones of one repo, made as config declares
// it: agent-1 and agent-2 always, up to max_agents 3. It hears what the
// service reports.
type machine struct {
	*Service
	root, remote string
	clock        time.Time
	heard        []string
}

// newMachine returns a machine whose app has the further settings.
func newMachine(t *testing.T, settings ...string) *machine {
	t.Helper()
	// Resolved, as the command line hands folders on.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{root: root, remote: filepath.Join(root, "remotes", "app.git"), clock: time.Now().Truncate(time.Second)}
	seed := filepath.Join(root, "seed")
	mustGit(t, root, "init", "-q", "--bare", "-b", "main", m.remote)
	mustGit(t, root, "clone", "-q", m.remote, seed)
	m.commit(t, seed, "src/main.txt", 0)
	mustGit(t, seed, "push", "-q", "origin", "HEAD:main")

	lines := []string{
		"base_dir: " + filepath.Join(root, "repos"),
		"sync: {retries: 0}",
		"backup: {archive_dir: " + filepath.Join(root, "archive") + "}",
		"workspace_defaults: {root: " + filepath.Join(root, "ws") + ", isolation: clone}",
		"repos: [{url: " + m.remote + "}]",
		"workspaces:",
		"  - name: app",
		"    repos: [local/remotes/app]",
		"    agents: 2",
		"    max_agents: 3",
	}
	for _, setting := range settings {
		lines = append(lines, "    "+setting)
	}
	path := filepath.Join(root, "config.yaml")
	write(t, path, strings.Join(lines, "\n")+"\n")
	file := config.NewFile(path)
	cfg, err := file.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Load(filepath.Join(root, "state", "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m.serve(cfg, file, st)
	planned, err := m.changes.Everything(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	applied := m.changes.Apply(t.Context(), planned, func(plan.Action) bool { return true })
	errs := applied.Errors()
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	return m
}

// serve builds the service as the command line does.
func (m *machine) serve(cfg *config.Config, file config.File, st *state.State) {
	now := func() time.Time { return m.clock }
	logger := slog.New(slog.DiscardHandler)
	journal := oplog.NewJournal(filepath.Join(m.root, "events.jsonl"), true, logger, now)
	m.Service = &Service{cfg: cfg, st: st}
	keep := cfg.KeepDirs(st.Dir())
	hooks := hook.Runner{LogDir: filepath.Join(m.root, "hooks"), Now: now}
	repos := reconcile.NewPlanner(hooks, reconcile.Timeouts{}, keep)
	planner := workspace.NewPlanner(repos, st, m.update, workspace.PlannerOptions{
		KeepDirs: keep, ArchiveDir: cfg.Backup.ArchiveDir, IgnoredFor: cfg.IgnoredFor, Now: now,
	})
	changes := converge.NewPlanner(cfg, st, m.update, planner, journal)
	workspaces := converge.NewWorkspaces(cfg, file, st, changes, hooks, journal, now)
	taken := copies.New(cfg, st, journal, logger, now)
	retire := retirement.New(cfg, st, taken, journal, logger, now)
	m.Service = New(cfg, file, st, taken, changes, workspaces, retire, journal, m.root, now)
}

func (m *machine) replica(agent string) string {
	path := filepath.Join(m.root, "ws", "app", agent)
	return path
}

// run holds agent's replica as its run does, until the test ends.
func (m *machine) run(t *testing.T, agent string) agents.RunRef {
	t.Helper()
	holder := agents.Holder{PID: os.Getpid(), Started: m.clock}
	lease, err := agents.Acquire(agents.LeasePath(m.st.Dir(), "app", agent), holder)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Release)
	ref := holder.Ref(agent)
	return ref
}

// claim claims a replica for a subagent of agent-1's run.
func (m *machine) claim(t *testing.T) Claimed {
	t.Helper()
	claimed, err := m.ClaimForSubagent(t.Context(), Request{For: "app/agent-1", At: m.root}, m)
	if err != nil {
		t.Fatal(err)
	}
	return claimed
}

// leaveWork leaves agent's replica as an agent that stopped so long ago
// would: a commit of that time, and nothing newer in its reflogs.
func (m *machine) leaveWork(t *testing.T, agent string, ago time.Duration) {
	t.Helper()
	m.commit(t, m.replica(agent), "work-"+agent+".txt", ago)
	mustGit(t, m.replica(agent), "reflog", "expire", "--expire=all", "--all")
}

// commit commits file in dir, at a time so long ago.
func (m *machine) commit(t *testing.T, dir, file string, ago time.Duration) {
	t.Helper()
	write(t, filepath.Join(dir, file), "work\n")
	at := m.clock.Add(-ago).Format(time.RFC3339)
	t.Setenv("GIT_AUTHOR_DATE", at)
	t.Setenv("GIT_COMMITTER_DATE", at)
	mustGit(t, dir, "add", "-A")
	mustGit(t, dir, "commit", "-q", "-m", file)
}

func (m *machine) hear(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	m.heard = append(m.heard, line)
}

// said returns what was heard of what, and forgets everything heard.
func (m *machine) said(what string) []string {
	var said []string
	for _, line := range m.heard {
		if strings.HasPrefix(line, what) {
			said = append(said, line)
		}
	}
	m.heard = nil
	return said
}

func (m *machine) Retired(_ *workspace.Spec, r workspace.Retired) {
	for _, removed := range r.Removed {
		m.hear("retired %s", removed.Agent)
	}
}
func (m *machine) ReplicaMade(a converge.Applied)             { m.hear("made %d", len(a.Results)) }
func (m *machine) FetchTimedOut(name string, _ time.Duration) { m.hear("fetch timed out: %s", name) }
func (m *machine) FetchFailed(path string, _ error)           { m.hear("fetch failed: %s", filepath.Base(path)) }
func (m *machine) PassedOver(_, agent string, _ error)        { m.hear("passed over %s", agent) }
func (m *machine) HoldsWork(_, agent string, isNew bool) {
	m.hear("holds work: %s, new %t", agent, isNew)
}
func (m *machine) LeftOccupied(_, agent string, _ error) { m.hear("occupied: %s", agent) }
func (m *machine) MaxAgentsRaised(raised config.MaxAgentsSetting) {
	m.hear("raised to %d", raised.Value)
}
func (m *machine) Reclaimed(r Reclaimed) { m.hear("reclaimed %s", r.Describe(m.root)) }
func (m *machine) StartedAfresh(_, agent string, archives []state.ArchiveEntry) {
	if len(archives) > 0 {
		m.hear("afresh %s: %d archived", agent, len(archives))
	}
}
func (m *machine) LeftHalfRetired(_ *workspace.Spec, kept workspace.KeptCopy) {
	m.hear("half retired: %s", kept.Agent)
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

func write(t *testing.T, path, text string) {
	t.Helper()
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(path, []byte(text), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	there := err == nil
	return there
}

// A subagent gets a free replica, in the folder that corresponds to its
// parent's, then one made for it, which goes again with its claim.
func TestClaimForSubagent(t *testing.T) {
	m := newMachine(t)
	run := m.run(t, "agent-1")

	first, err := m.ClaimForSubagent(t.Context(), Request{At: filepath.Join(m.replica("agent-1"), "src"), Label: "tests"}, m)

	want := Claimed{Workspace: "app", Agent: "agent-2", Parent: "agent-1", Path: filepath.Join(m.replica("agent-2"), "src"), Replica: m.replica("agent-2")}
	if err != nil || first != want {
		t.Errorf("claim = %+v, %v; want %+v", first, err, want)
	}
	second := m.claim(t)
	if second.Agent != "agent-3" || !second.New {
		t.Errorf("second claim = %+v; want a new agent-3", second)
	}
	m.heard = nil

	released, err := m.Release(t.Context(), "app", "agent-2", &run, false, m)
	if err != nil || released.Removed || !exists(m.replica("agent-2")) {
		t.Errorf("releasing agent-2 = %+v, %v; want it kept, as app always has it", released, err)
	}
	released, err = m.Release(t.Context(), "app", "agent-3", &run, false, m)
	if err != nil || released.NotRemoved != nil || !released.Removed || exists(m.replica("agent-3")) {
		t.Errorf("releasing agent-3 = %+v, %v; want it removed", released, err)
	}
	retired := m.said("retired")
	if !slices.Equal(retired, []string{"retired agent-3"}) {
		t.Errorf("heard %q", retired)
	}
}

// A replica made for a claim stays with keep, or when it holds work.
func TestRelease_KeepsTheReplica(t *testing.T) {
	m := newMachine(t)
	m.run(t, "agent-1")
	m.run(t, "agent-2")
	m.claim(t)

	released, err := m.Release(t.Context(), "app", "agent-3", nil, true, m)
	if err != nil || released.Removed || !exists(m.replica("agent-3")) {
		t.Errorf("with keep: %+v, %v", released, err)
	}
	m.claim(t)
	m.commit(t, m.replica("agent-3"), "work.txt", 0)
	released, err = m.Release(t.Context(), "app", "agent-3", nil, false, m)
	if err != nil || released.Removed || released.NotRemoved != nil || !exists(m.replica("agent-3")) {
		t.Errorf("holding work: %+v, %v", released, err)
	}
	mustGit(t, m.replica("agent-3"), "reset", "-q", "--hard", "HEAD~1")
	m.claim(t)
	err = os.Rename(m.remote, m.remote+".away")
	if err != nil {
		t.Fatal(err)
	}
	released, err = m.Release(t.Context(), "app", "agent-3", nil, false, m)
	if err != nil || released.Removed || released.NotRemoved == nil {
		t.Errorf("with no remote to ask: %+v, %v; want why it stays", released, err)
	}
}

func TestRelease_Refusals(t *testing.T) {
	m := newMachine(t)
	run := m.run(t, "agent-1")
	m.claim(t)
	other := run
	other.PID++

	_, err := m.Release(t.Context(), "app", "agent-1", nil, false, m)
	if err == nil || !strings.Contains(err.Error(), "'gitstead ws stop app agent-1' ends runs") {
		t.Errorf("releasing a run's replica: %v", err)
	}
	_, err = m.Release(t.Context(), "app", "agent-2", &other, false, m)
	if !errors.Is(err, agents.ErrNotClaimed) {
		t.Errorf("releasing another run's claim: %v; want ErrNotClaimed", err)
	}
	holders := agents.Holders(agents.LeasePath(m.st.Dir(), "app", "agent-2"))
	if len(holders) != 1 {
		t.Errorf("the other run's claim is gone")
	}
}

// Whose run a claim is for.
func TestParent(t *testing.T) {
	m := newMachine(t)
	run := m.run(t, "agent-1")
	m.claim(t)
	inside := agents.Caller{Workspace: "app", Agent: "agent-1", RunPID: fmt.Sprint(run.PID)}
	ended := agents.Caller{Workspace: "app", Agent: "agent-1", RunPID: fmt.Sprint(run.PID + 1)}
	tests := []struct {
		name string
		req  Request
		want string
	}{
		{name: "from inside the run", req: Request{Caller: inside}},
		{name: "named", req: Request{For: "app/agent-1"}},
		{name: "in its replica", req: Request{At: m.replica("agent-1")}},
		{name: "in its subagent's replica", req: Request{At: m.replica("agent-2")}},
		{name: "half named", req: Request{For: "app"}, want: `--for "app": give workspace/agent`},
		{name: "nowhere", req: Request{At: m.root}, want: "is in no agent's replica"},
		{name: "not running", req: Request{For: "app/agent-3"}, want: "app/agent-3 isn't running"},
		{name: "ended", req: Request{Caller: ended}, want: "has ended"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, parent, err := m.parent(tt.req)

			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("err = %v; want %q", err, tt.want)
				}
				return
			}
			if err != nil || name != "app" || !parent.Is(run) {
				t.Errorf("parent = %s, %+v, %v; want agent-1's run", name, parent, err)
			}
		})
	}
}

// Of the runs that share a replica, a claim is for the one it is made from.
func TestParent_SharedReplica(t *testing.T) {
	m := newMachine(t)
	path := agents.LeasePath(m.st.Dir(), "app", "agent-1")
	for i, profile := range []string{"one", "two"} {
		holder := agents.Holder{PID: os.Getpid() + i, Profile: profile, ProfileLease: agents.ProfileKey(profile), Started: m.clock}
		lease, err := agents.AcquireShared(path, holder)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lease.Release)
	}

	_, _, err := m.parent(Request{For: "app/agent-1"})
	if err == nil || !strings.Contains(err.Error(), "2 runs share app/agent-1") {
		t.Errorf("from outside: %v", err)
	}
	second := agents.Caller{Workspace: "app", Agent: "agent-1", RunPID: fmt.Sprint(os.Getpid() + 1)}
	_, parent, err := m.parent(Request{Caller: second})
	if err != nil || parent.PID != os.Getpid()+1 {
		t.Errorf("from inside the second: %+v, %v", parent, err)
	}
}

// A replica that can't be readied for a reason of its own, or that turns out
// to hold work, is left for the next.
func TestClaim_PassesOver(t *testing.T) {
	m := newMachine(t)
	m.run(t, "agent-1")
	work := m.replica("agent-2")
	mustGit(t, work, "switch", "-q", "-c", "topic")
	m.commit(t, work, "topic.txt", 0)
	mustGit(t, work, "push", "-q", "origin", "topic")
	mustGit(t, m.remote, "branch", "-D", "topic")

	claimed := m.claim(t)

	said := m.said("holds work")
	if claimed.Agent != "agent-3" || !slices.Equal(said, []string{"holds work: agent-2, new false"}) {
		t.Errorf("claimed %+v, heard %q; want agent-3, and that agent-2 holds work", claimed, said)
	}
	_, err := m.Release(t.Context(), "app", "agent-3", nil, true, m)
	if err != nil {
		t.Fatal(err)
	}
	mustGit(t, work, "switch", "-q", "-")
	mustGit(t, work, "branch", "-q", "-D", "topic")
	write(t, filepath.Join(work, ".git", "index.lock"), "")
	claimed = m.claim(t)
	said = m.said("passed over")
	if claimed.Agent != "agent-3" || !slices.Equal(said, []string{"passed over agent-2"}) {
		t.Errorf("claimed %+v, heard %q; want agent-3, agent-2 being locked", claimed, said)
	}
}

func TestClaim_Refusals(t *testing.T) {
	m := newMachine(t)
	_, err := m.Claim(t.Context(), "nope", agents.Holder{}, m)
	if err == nil || !strings.Contains(err.Error(), "'gitstead ws create nope'") {
		t.Errorf("claiming in an unknown workspace: %v", err)
	}
	m.record(t, func(ws *state.WorkspaceState) { ws.Isolation = config.IsolationShared })
	_, err = m.Claim(t.Context(), "app", agents.Holder{}, m)
	if err == nil || !strings.Contains(err.Error(), "works in its one folder") {
		t.Errorf("claiming in a shared folder: %v", err)
	}
}

// record changes what the state says of app.
func (m *machine) record(t *testing.T, change func(*state.WorkspaceState)) {
	t.Helper()
	err := m.update(t.Context(), func(st *state.State) error {
		change(st.Workspaces["app"])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// notifications has the desktop's notifier write down what it is given, and
// returns a function that reads it.
func (m *machine) notifications(t *testing.T) func() string {
	t.Helper()
	bin, log := filepath.Join(m.root, "bin"), filepath.Join(m.root, "notified")
	for _, name := range []string{"osascript", "notify-send"} {
		path := filepath.Join(bin, name)
		write(t, path, "#!/bin/sh\necho \"$@\" >> "+log+"\n")
		err := os.Chmod(path, 0o700)
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	read := func() string {
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		return text
	}
	return read
}

// With every replica holding work, a claim takes the one idle longest past
// reclaim_after, archives what it held, and tells of it everywhere.
func TestClaim_Reclaims(t *testing.T) {
	m := newMachine(t, "reclaim_after: 48h")
	m.cfg.Notify.Enabled, m.cfg.Notify.OnReclaim = true, true
	notified := m.notifications(t)
	m.run(t, "agent-1")
	m.claim(t)
	m.claim(t)
	for _, agent := range []string{"agent-2", "agent-3"} {
		_, err := m.Release(t.Context(), "app", agent, nil, true, m)
		if err != nil {
			t.Fatal(err)
		}
	}
	m.leaveWork(t, "agent-2", 3*24*time.Hour)
	m.leaveWork(t, "agent-3", 5*24*time.Hour)
	m.heard = nil

	claimed := m.claim(t)

	if claimed.Agent != "agent-3" || exists(filepath.Join(m.replica("agent-3"), "work-agent-3.txt")) {
		t.Errorf("claimed %+v; want agent-3, started afresh", claimed)
	}
	if !exists(filepath.Join(m.replica("agent-2"), "work-agent-2.txt")) {
		t.Error("agent-2 lost its work")
	}
	said := m.said("reclaimed")
	if len(said) != 1 {
		t.Fatalf("heard %q; want one reclaim", said)
	}
	for _, want := range []string{"reclaimed app/agent-3, last active 5d ago (reclaim_after 48h); its work is archived: ~/archive/", "gitstead archives restore "} {
		if !strings.Contains(said[0], want) {
			t.Errorf("said %q; want %q", said[0], want)
		}
		if !strings.Contains(notified(), want) {
			t.Errorf("notified %q; want %q", notified(), want)
		}
	}
	events, err := oplog.Read(filepath.Join(m.root, "events.jsonl"), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	reclaims := 0
	for _, e := range events {
		if e.Action == "ws_reclaim" && e.Repo == "app" && strings.HasPrefix(e.Detail, "agent-3 idle=120h0m0s chosen=false archives=") {
			reclaims++
		}
	}
	if reclaims != 1 {
		t.Errorf("journal has %d reclaims of agent-3 in %+v", reclaims, events)
	}
}

// With nothing idle long enough the claim refuses, saying what each replica
// holds, and RoomFor says what would make room.
func TestRoomFor(t *testing.T) {
	m := newMachine(t, "reclaim_after: 240h")
	m.run(t, "agent-1")
	m.claim(t)
	m.claim(t)
	for _, agent := range []string{"agent-2", "agent-3"} {
		_, err := m.Release(t.Context(), "app", agent, nil, true, m)
		if err != nil {
			t.Fatal(err)
		}
	}
	m.leaveWork(t, "agent-2", 3*24*time.Hour)
	m.leaveWork(t, "agent-3", 5*24*time.Hour)
	_, err := m.Claim(t.Context(), "app", agents.Holder{}, m)
	var none *workspace.NoneFreeError
	if !errors.As(err, &none) {
		t.Fatalf("claim = %v; want the refusal", err)
	}

	room := m.RoomFor(none)

	var offered []string
	for _, h := range room.Reclaimable {
		offered = append(offered, h.Agent)
	}
	if !slices.Equal(offered, []string{"agent-3", "agent-2"}) || len(room.Kept) != 0 {
		t.Errorf("reclaimable %q, kept %v; want the longest idle first", offered, room.Kept)
	}
	if room.NotRaisable != nil || room.MaxAgents.Value != 3 {
		t.Errorf("max_agents = %+v, %v", room.MaxAgents, room.NotRaisable)
	}

	none.Held[0].Err = errors.New("unreadable")
	m.record(t, func(ws *state.WorkspaceState) { ws.Declared = false })
	room = m.RoomFor(none)
	if len(room.Kept) != 1 || room.Kept[0].Agent != none.Held[0].Agent || room.NotRaisable == nil {
		t.Errorf("room = %+v; want one that can't be reclaimed, and max_agents not raisable", room)
	}
}

// A replica that showed work since it was offered is left alone.
func TestReclaim_ChangedSince(t *testing.T) {
	m := newMachine(t)
	m.leaveWork(t, "agent-2", 72*time.Hour)
	offered := workspace.HeldReplica{Agent: "agent-2", LastActive: m.clock.Add(-96 * time.Hour)}

	picked, err := m.Reclaim(t.Context(), "app", agents.Holder{PID: os.Getpid()}, offered, m)

	if err != nil || picked != nil || !exists(filepath.Join(m.replica("agent-2"), "work-agent-2.txt")) {
		t.Errorf("Reclaim = %+v, %v; want agent-2 left with its work", picked, err)
	}
	if len(agents.Holders(agents.LeasePath(m.st.Dir(), "app", "agent-2"))) != 0 {
		t.Error("agent-2's lease is still held")
	}

	offered.LastActive = m.clock.Add(-72 * time.Hour)
	run := m.run(t, "agent-2")
	picked, err = m.Reclaim(t.Context(), "app", agents.Holder{PID: run.PID}, offered, m)
	if err != nil || picked != nil {
		t.Errorf("Reclaim of a replica a run took = %+v, %v", picked, err)
	}
}

func TestRaiseMaxAgents(t *testing.T) {
	m := newMachine(t)

	cfg, err := m.RaiseMaxAgents(t.Context(), "app", m)

	if err != nil || cfg.Workspaces[0].MaxAgents != 4 {
		t.Errorf("RaiseMaxAgents = %+v, %v; want max_agents 4", cfg, err)
	}
	said := m.said("raised")
	if !slices.Equal(said, []string{"raised to 4"}) {
		t.Errorf("heard %q", said)
	}
}

// Sync retires the replicas made on demand once they are idle and hold
// nothing, and says of those it can't why.
func TestShrink(t *testing.T) {
	m := newMachine(t, "shrink_after: 24h")
	m.run(t, "agent-1")
	held := m.run(t, "agent-2")
	m.claim(t)
	mustGit(t, m.replica("agent-3"), "reflog", "expire", "--expire=all", "--all")

	m.clock = m.clock.Add(48 * time.Hour)
	retired, kept := m.Shrink(t.Context(), m)
	if len(retired) != 0 || len(kept) != 0 {
		t.Errorf("with agent-3 claimed: retired %q, kept %+v", retired, kept)
	}
	_, err := m.Release(t.Context(), "app", "agent-3", &held, true, m)
	if !errors.Is(err, agents.ErrNotClaimed) {
		t.Fatalf("release by a run that didn't claim it = %v", err)
	}
	_, err = m.Release(t.Context(), "app", "agent-3", nil, true, m)
	if err != nil {
		t.Fatal(err)
	}
	away := m.remote + ".away"
	err = os.Rename(m.remote, away)
	if err != nil {
		t.Fatal(err)
	}
	retired, kept = m.Shrink(t.Context(), m)
	if len(retired) != 0 || len(kept) != 1 || kept[0].Label != "app/agent-3" || kept[0].Err == nil {
		t.Errorf("with no remote to ask: retired %q, kept %+v", retired, kept)
	}
	err = os.Rename(away, m.remote)
	if err != nil {
		t.Fatal(err)
	}
	retired, kept = m.Shrink(t.Context(), m)
	if !slices.Equal(retired, []string{"app/agent-3"}) || len(kept) != 0 || exists(m.replica("agent-3")) {
		t.Errorf("retired %q, kept %+v; want agent-3 gone", retired, kept)
	}
}
