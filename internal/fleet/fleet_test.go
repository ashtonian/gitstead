package fleet

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/filelock"
	"github.com/ashtonian/gitstead/internal/launch"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/runs"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/testenv"
	"github.com/ashtonian/gitstead/internal/workspace"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.Main(m))
}

var openedAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// machine has workspace app of agent-1 and agent-2, lib of agent-1, and
// empty of none, and tools on PATH that write down how they are called.
type machine struct {
	*Service
	root     string
	out, err bytes.Buffer
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	m := &machine{root: t.TempDir()}
	st, err := state.Load(filepath.Join(m.root, "state", "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	err = st.Update(t.Context(), time.Second, func(st *state.State) error {
		for name, count := range map[string]int{"app": 2, "lib": 1, "empty": 0} {
			dir := filepath.Join(m.root, name)
			ws := &state.WorkspaceState{Name: name, Dir: dir, Isolation: config.IsolationClone, Declared: true}
			for _, agent := range []string{"agent-1", "agent-2"}[:count] {
				ws.Replicas = append(ws.Replicas, state.ReplicaState{Agent: agent, Path: filepath.Join(dir, agent)})
			}
			st.Workspaces[name] = ws
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Agents = []config.AgentProfile{{Name: "sh", Command: "true"}}
	cfg.WorkspaceDefaults.Agent = "sh"
	cfg.LockTimeout = 50 * time.Millisecond
	cfg.Fleets = []config.Fleet{
		{Name: "whole", Workspaces: []string{"app", "lib"}},
		{Name: "split", Groups: []config.FleetGroup{
			{Name: "main", Workspaces: []string{"app"}, Launcher: "tmux"},
			{Name: "side", Workspaces: []string{"lib"}, Launcher: "one"},
		}},
		{Name: "far", Workspaces: []string{"app"}, Host: "box", RemoteCommand: "gs --config c"},
	}
	getenv := func(name string) string {
		if name == "TMUX" {
			return "inside" // where attaching doesn't replace this process
		}
		return ""
	}
	terminal := Terminal{In: strings.NewReader(""), Out: &m.out, Err: &m.err, Getenv: getenv}
	now := func() time.Time { return openedAt }
	journal := oplog.NewJournal(filepath.Join(m.root, "events.jsonl"), true, slog.New(slog.DiscardHandler), now)
	changes := converge.NewPlanner(cfg, st, nil, nil, journal)
	m.Service = New(cfg, st, Files{Config: "config.yaml"}, changes, runs.New(cfg, st, now), journal, terminal, now)
	t.Setenv("PATH", filepath.Join(m.root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	return m
}

// tool puts a command on PATH that writes down its name and arguments, then
// does script.
func (m *machine) tool(t *testing.T, name, script string) {
	t.Helper()
	bin := filepath.Join(m.root, "bin")
	err := os.MkdirAll(bin, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	text := "#!/bin/sh\necho \"" + name + " $*\" >> " + m.log() + "\n" + script + "\n"
	err = os.WriteFile(filepath.Join(bin, name), []byte(text), 0o700)
	if err != nil {
		t.Fatal(err)
	}
}

func (m *machine) log() string {
	path := filepath.Join(m.root, "calls")
	return path
}

// calls are how the tools were called.
func (m *machine) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(m.log())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	return lines
}

// openings are the parts of the fleet called name, ready to open.
func (m *machine) openings(t *testing.T, name string, opts Options) []Opening {
	t.Helper()
	f := m.cfg.FindFleet(name)
	openings, err := m.Openings(t.Context(), f, f.Parts(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return openings
}

func TestParts(t *testing.T) {
	m := newMachine(t)
	whole, split := m.cfg.FindFleet("whole"), m.cfg.FindFleet("split")
	tests := []struct {
		name  string
		fleet *config.Fleet
		group string
		want  string
		parts int
	}{
		{name: "whole", fleet: whole, parts: 1},
		{name: "every group", fleet: split, parts: 2},
		{name: "one group", fleet: split, group: "side", parts: 1},
		{name: "no such group", fleet: split, group: "nope", want: `fleet "split" has no group "nope"; its groups are main, side`},
		{name: "no groups", fleet: whole, group: "main", want: `fleet "whole" has no groups`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parts, err := Parts(tt.fleet, tt.group)

			said := ""
			if err != nil {
				said = err.Error()
			}
			if said != tt.want || len(parts) != tt.parts {
				t.Errorf("Parts = %+v, %q; want %d, %q", parts, said, tt.parts, tt.want)
			}
		})
	}
}

// Tmux takes the terminal over, so its part opens last, and attaches only
// when all the others opened.
func TestOpenAll(t *testing.T) {
	m := newMachine(t)
	m.cfg.Launchers.Tmux.OnExists = "attach" // the session is there already
	m.tool(t, "tmux", "")
	m.tool(t, "gitstead-launch-one", "cat > "+filepath.Join(m.root, "plan"))

	opened, err := m.OpenAll(t.Context(), m.openings(t, "split", Options{}), false)

	want := []Opened{
		{Fleet: "split-side", Group: "side", Launcher: "one", Agents: 1},
		{Fleet: "split-main", Group: "main", Launcher: "tmux", Agents: 2},
	}
	if err != nil || !slices.Equal(opened, want) {
		t.Errorf("OpenAll = %+v, %v; want %+v", opened, err, want)
	}
	calls := m.calls(t)
	if !strings.HasPrefix(calls[0], "gitstead-launch-one") || !strings.HasPrefix(calls[len(calls)-1], "tmux switch-client") {
		t.Errorf("called %q; want the plugin first and tmux attaching last", calls)
	}
	fs := m.st.Fleets["split-main"]
	if fs == nil || fs.Launcher != "tmux" || !fs.Opened.Equal(openedAt) || m.st.Fleets["split-side"] == nil {
		t.Errorf("recorded %+v", m.st.Fleets)
	}
	data, err := os.ReadFile(filepath.Join(m.root, "plan"))
	if err != nil {
		t.Fatal(err)
	}
	var planned launch.Plan
	err = json.Unmarshal(data, &planned)
	if err != nil {
		t.Fatal(err)
	}
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	command := planned.Workspaces[0].Agents[0].Command
	if !strings.Contains(command, filepath.Join(here, "config.yaml")) {
		t.Errorf("an agent's terminal runs %q; want this config named from any folder", command)
	}

	m.tool(t, "gitstead-launch-one", "exit 3")
	err = os.Remove(m.log())
	if err != nil {
		t.Fatal(err)
	}
	opened, err = m.OpenAll(t.Context(), m.openings(t, "split", Options{}), false)
	if err == nil || !strings.Contains(err.Error(), "opening split-side with one") || len(opened) != 1 {
		t.Errorf("with the plugin failing: %+v, %v", opened, err)
	}
	calls = m.calls(t)
	if strings.HasPrefix(calls[len(calls)-1], "tmux switch-client") {
		t.Error("tmux took the terminal, hiding that the plugin failed")
	}
}

// Opening with another launcher keeps the Muxy projects an earlier open made
// on record; nothing is recorded of a workspace with no agents.
func TestOpen_Records(t *testing.T) {
	m := newMachine(t)
	m.tool(t, "gitstead-launch-one", "cat > /dev/null")
	projects := map[string]string{"app": "p1"}
	err := m.st.Update(t.Context(), time.Second, func(st *state.State) error {
		st.Fleets["whole"] = &state.FleetState{Name: "whole", Launcher: "muxy", MuxyProjects: projects}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = m.Open(t.Context(), m.openings(t, "whole", Options{Launcher: "one"})[0], false)

	recorded := m.st.Fleets["whole"]
	if err != nil || recorded.Launcher != "one" || !maps.Equal(recorded.MuxyProjects, projects) {
		t.Errorf("recorded %+v, %v", recorded, err)
	}
	alone := OfWorkspace("empty")
	openings, err := m.Openings(t.Context(), alone, alone.Parts(), Options{Launcher: "one"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Open(t.Context(), openings[0], false)
	if err == nil || m.st.Fleets["empty"] != nil {
		t.Errorf("opening a workspace with no agents: %v, recorded %+v", err, m.st.Fleets["empty"])
	}
}

func TestProjectsInUse(t *testing.T) {
	st := &state.State{Fleets: map[string]*state.FleetState{
		"a": {MuxyProjects: map[string]string{"app": "p1"}},
		"b": {MuxyProjects: map[string]string{"app": "p2", "lib": "p3"}},
	}}

	got := projectsInUse(st, "a")

	want := map[string]bool{"p2": true, "p3": true}
	if !maps.Equal(got, want) {
		t.Errorf("projectsInUse = %v, want %v", got, want)
	}
}

// A fleet on another host is planned there, with the flags that shape it.
func TestOpenings_OnItsHost(t *testing.T) {
	m := newMachine(t)
	m.tool(t, "ssh", `echo '{"fleet": "far", "workspaces": []}'`)

	openings := m.openings(t, "far", Options{Launcher: "tmux", Agent: "sh", Command: "a b", Fresh: true})

	if len(openings) != 1 || openings[0].Plan.Host != "box" {
		t.Errorf("openings = %+v", openings)
	}
	call := m.calls(t)[0]
	want := "box gs --config c fleet plan far --json --agent sh --cmd 'a b' --fresh"
	if !strings.HasSuffix(call, want) {
		t.Errorf("called %q; want it to end %q", call, want)
	}
}

// On a terminal the host's gitstead has it; for a document it has none, and
// what it printed comes back even when it failed.
func TestHost(t *testing.T) {
	m := newMachine(t)
	m.tool(t, "ssh", "echo '{}'; echo oops >&2; exit 3")
	host := NewHost(m.cfg.FindFleet("far"), m.terminal)

	err := host.Run(t.Context(), "fleet", "stop", "a b")
	if err == nil || m.out.String() != "{}\n" || m.err.String() != "oops\n" {
		t.Errorf("Run = %v, printed %q and %q", err, m.out.String(), m.err.String())
	}
	m.out.Reset()
	doc, err := host.Document(t.Context(), "fleet", "status")
	if err == nil || string(doc) != "{}\n" || m.out.Len() != 0 {
		t.Errorf("Document = %q, %v, printed %q", doc, err, m.out.String())
	}
	calls := m.calls(t)
	want := []string{"ssh -t box gs --config c 'fleet' 'stop' 'a b'", "ssh box gs --config c 'fleet' 'status' '--json'"}
	if !slices.Equal(calls, want) {
		t.Errorf("called %q, want %q", calls, want)
	}
}

func TestList(t *testing.T) {
	m := newMachine(t)
	path := agents.LeasePath(m.st.Dir(), "app", "agent-1")
	lease, err := agents.Acquire(path, agents.Holder{PID: os.Getpid(), Started: openedAt})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Release)
	err = m.st.Update(t.Context(), time.Second, func(st *state.State) error {
		st.Fleets["split-main"] = &state.FleetState{Name: "split-main", Launcher: "tmux", Opened: openedAt.Add(time.Hour)}
		st.Fleets["split-side"] = &state.FleetState{Name: "split-side", Launcher: "one", Opened: openedAt}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	listed := m.List()

	whole, split, far := listed[0], listed[1], listed[2]
	if whole.Running != 1 || whole.Agents != 3 || whole.Launcher != "auto" || !whole.Opened.IsZero() {
		t.Errorf("whole = %+v", whole)
	}
	if split.Launcher != "" || len(split.Groups) != 2 || !split.Groups[1].Opened.Equal(openedAt) || split.OpenedWith != "tmux" {
		t.Errorf("split = %+v; want each group's launcher, and its last open", split)
	}
	if far.Host != "box" || far.Agents != 0 {
		t.Errorf("far = %+v; want no agents counted for another host", far)
	}
}

// stops writes down what it hears of each workspace.
type stops struct{ heard []string }

func (s *stops) CopyRemarks(*workspace.Spec, workspace.CopyHealth) {}
func (s *stops) RunStopped(runs.StoppedRun)                        {}
func (s *stops) WorkspaceStopped(name string, stopped []runs.StoppedRun, err error) {
	outcome := "none running"
	if err != nil {
		outcome = err.Error()
	}
	if len(stopped) > 0 {
		outcome = "stopped"
	}
	s.heard = append(s.heard, name+": "+outcome)
}

// A workspace that can't be stopped doesn't keep the next from it.
func TestStop(t *testing.T) {
	m := newMachine(t)
	f := &config.Fleet{Name: "f", Workspaces: []string{"gone", "app"}}
	heard := &stops{}

	m.Stop(t.Context(), f, runs.StopOptions{Timeout: time.Second}, heard)

	want := []string{`gone: workspace "gone" is not created`, "app: none running"}
	if !slices.Equal(heard.heard, want) {
		t.Errorf("heard %q, want %q", heard.heard, want)
	}
}

// Muxy is asked only when a project is missing, or to verify, and each step
// that fails is named.
func TestProjects_Sync(t *testing.T) {
	m := newMachine(t)
	err := os.Mkdir(filepath.Join(m.root, "app"), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	m.tool(t, "muxy", "exit 1")
	m.cfg.Launchers.Muxy.Command = filepath.Join(m.root, "bin", "muxy")
	projects := NewProjects(m.cfg, m.st, Terminal{Out: io.Discard, Err: io.Discard, Getenv: os.Getenv})

	synced, err := projects.Sync(t.Context(), false)
	var failed *ProjectsError
	if !errors.As(err, &failed) || !errors.Is(err, launch.ErrNoMuxyServer) || synced.InStep {
		t.Errorf("with app's project missing and no server: %+v, %v", synced, err)
	}

	release, err := m.st.RunLock(t.Context(), projectsLock)
	if err != nil {
		t.Fatal(err)
	}
	_, err = projects.Sync(t.Context(), false)
	if !errors.As(err, &failed) || !errors.Is(err, filelock.ErrLocked) || failed.Step != "waiting for another gitstead syncing them" {
		t.Errorf("while another syncs: %v", err)
	}
	release()

	err = os.Remove(filepath.Join(m.root, "app"))
	if err != nil {
		t.Fatal(err)
	}
	asked := len(m.calls(t))
	synced, err = projects.Sync(t.Context(), false)
	if err != nil || !synced.InStep || len(m.calls(t)) != asked {
		t.Errorf("in step: %+v, %v, called %q", synced, err, m.calls(t)[asked:])
	}
	synced, err = projects.Sync(t.Context(), true)
	if !errors.Is(err, launch.ErrNoMuxyServer) || !synced.InStep || len(m.calls(t)) == asked {
		t.Errorf("verifying: %+v, %v; want Muxy asked", synced, err)
	}
}
