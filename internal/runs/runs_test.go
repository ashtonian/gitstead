package runs

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/testenv"
	"github.com/ashtonian/gitstead/internal/workspace"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.Main(m))
}

// world is a Service for workspace app, whose agent-1 has an empty replica,
// and what it reported.
type world struct {
	*Service
	clock   time.Time
	replica string
	remarks []string
	stopped []StoppedRun
}

func newWorld(t *testing.T) *world {
	t.Helper()
	root := t.TempDir()
	w := &world{clock: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC), replica: filepath.Join(root, "app", "agent-1")}
	err := os.MkdirAll(w.replica, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Load(filepath.Join(root, "state", "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	err = st.Update(t.Context(), time.Second, func(st *state.State) error {
		st.Workspaces = map[string]*state.WorkspaceState{"app": {
			Name: "app", Isolation: "clone",
			Replicas: []state.ReplicaState{{Agent: "agent-1", Path: w.replica}},
		}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Notify.Enabled = false
	w.Service = New(cfg, st, func() time.Time { return w.clock })
	return w
}

func (w *world) CopyRemarks(spec *workspace.Spec, health workspace.CopyHealth) {
	w.remarks = append(w.remarks, health.Label(spec)+": "+strings.Join(health.Remarks(), "; "))
}

func (w *world) RunStopped(run StoppedRun) {
	w.stopped = append(w.stopped, run)
}

func noEnv(string) string { return "" }

// start runs command as agent-1, and returns what it wrote.
func (w *world) start(t *testing.T, command string) (Result, string, error) {
	t.Helper()
	profile, err := w.Profile("app", "", command)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	result, err := w.Start(t.Context(), Run{
		Workspace: "app", Agent: "agent-1", Profile: profile, Holder: w.Holder(profile, noEnv),
		Shell: "/bin/sh", Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out,
	}, w)
	written := out.String()
	return result, written, err
}

func TestStart(t *testing.T) {
	w := newWorld(t)

	result, out, err := w.start(t, `echo "$GITSTEAD_AGENT in $PWD"; exit 7`)

	if err != nil || result.ExitCode != 7 {
		t.Fatalf("Start = %+v, %v; want exit 7 and no error", result, err)
	}
	if !strings.Contains(out, "agent-1 in ") || !strings.Contains(out, "agent-1\n") {
		t.Errorf("the command wrote %q", out)
	}
	if !slices.Contains(result.Env, "GITSTEAD_AGENT=agent-1") {
		t.Errorf("the environment returned: %v", result.Env)
	}
	run := w.st.Workspaces["app"].Replica("agent-1").LastRun()
	if run == nil || !run.Started.Equal(w.clock) || !run.Ended.Equal(w.clock) || run.ExitCode != 7 || run.PID != os.Getpid() {
		t.Errorf("recorded %+v", run)
	}
	held := agents.Holders(agents.LeasePath(w.st.Dir(), "app", "agent-1"))
	if len(held) != 0 {
		t.Errorf("the replica is still held by %+v", held)
	}
}

// The shell left behind keeps the agent's environment even when the replica
// is taken.
func TestStart_ReplicaHeld(t *testing.T) {
	w := newWorld(t)
	path := agents.LeasePath(w.st.Dir(), "app", "agent-1")
	lease, err := agents.Acquire(path, agents.Holder{PID: os.Getpid(), Profile: "codex", Started: w.clock})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()

	result, out, err := w.start(t, "echo ran")

	if err == nil || !strings.HasPrefix(err.Error(), "app/agent-1: ") || out != "" {
		t.Errorf("Start = %v, having written %q; want it refused", err, out)
	}
	if !slices.Contains(result.Env, "GITSTEAD_AGENT=agent-1") {
		t.Errorf("the environment returned: %v", result.Env)
	}
	run := w.st.Workspaces["app"].Replica("agent-1").LastRun()
	if run != nil {
		t.Errorf("recorded %+v, a run that never started", run)
	}
}

// A lease taken by a claim is released with the run, also one that can't
// start.
func TestStart_ReleasesAClaimedLease(t *testing.T) {
	w := newWorld(t)
	path := agents.LeasePath(w.st.Dir(), "app", "agent-1")
	holder := agents.Holder{PID: os.Getpid(), Started: w.clock}
	lease, err := agents.Acquire(path, holder)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Remove(w.replica)
	if err != nil {
		t.Fatal(err)
	}

	result, err := w.Start(t.Context(), Run{Workspace: "app", Agent: "agent-1", Holder: holder, Lease: lease}, w)

	if err == nil || !strings.Contains(err.Error(), "gitstead ws ensure app") || result.Env != nil {
		t.Errorf("Start = %+v, %v; want the missing folder refused", result, err)
	}
	held := agents.Holders(path)
	if len(held) != 0 {
		t.Errorf("the replica is still held by %+v", held)
	}
}

// What is wrong with a copy is said before the agent starts, unless it is
// told not to look.
func TestStart_ReportsTheCopiesHealth(t *testing.T) {
	w := newWorld(t)
	replica := w.st.Workspaces["app"].Replica("agent-1")
	replica.Copies = []state.CopyState{{Repo: "github.com/acme/api", Path: filepath.Join(w.replica, "api")}}
	err := w.st.Save()
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = w.start(t, "true")

	if err != nil || len(w.remarks) != 1 || !strings.Contains(w.remarks[0], "missing") {
		t.Errorf("a missing copy: %v, reported %q", err, w.remarks)
	}
}

func TestStop(t *testing.T) {
	w := newWorld(t)
	path := agents.LeasePath(w.st.Dir(), "app", "agent-1")

	none, err := w.Stop(t.Context(), "app", StopOptions{}, w)
	if err != nil || none == nil || len(none) != 0 {
		t.Errorf("with nothing running: %+v, %v; want an empty list", none, err)
	}
	unknown, err := w.Stop(t.Context(), "app", StopOptions{Agent: "agent-9"}, w)
	if err == nil || unknown != nil {
		t.Errorf("an unknown agent: %+v, %v", unknown, err)
	}

	// Two profiles share the replica, and only codex's run is to stop. No
	// process has the pid the leases name, so asking it to can't work.
	const gone = 1 << 30
	started := w.clock
	for i, profile := range []string{"claude", "codex"} {
		pid := gone + i
		holder := agents.Holder{PID: pid, Profile: profile, Started: started}
		lease, acquireErr := agents.AcquireShared(path, holder)
		if acquireErr != nil {
			t.Fatal(acquireErr)
		}
		defer lease.Release()
		err = w.record(t.Context(), "app", "agent-1", func(r *state.ReplicaState) {
			r.RecordRun(state.RunState{Profile: profile, PID: pid, Started: started})
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	w.clock = w.clock.Add(time.Minute)

	stopped, err := w.Stop(t.Context(), "app", StopOptions{Profile: "codex", Timeout: time.Second}, w)

	if err != nil || len(stopped) != 1 || stopped[0].Holder.Profile != "codex" || !errors.Is(stopped[0].Err, agents.ErrRunGone) {
		t.Fatalf("Stop = %+v, %v; want codex's run, gone", stopped, err)
	}
	if len(w.stopped) != 1 {
		t.Errorf("reported %+v", w.stopped)
	}
	replica := w.st.Workspaces["app"].Replica("agent-1")
	codex, claude := replica.RunOf("codex").StopRequested, replica.RunOf("claude").StopRequested
	if !codex.Equal(w.clock) || !claude.IsZero() {
		t.Errorf("asked codex to stop at %s and claude at %s; want only codex, at %s", codex, claude, w.clock)
	}
}

func TestTerminal(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"tmux", map[string]string{"TMUX_PANE": "%3", "TMUX": "/tmp/tmux-501/default,42,0"}, "tmux %3 /tmp/tmux-501/default"},
		{"tmux inside iTerm", map[string]string{"TMUX_PANE": "%3", "ITERM_SESSION_ID": "w0"}, "tmux %3 "},
		{"muxy", map[string]string{"MUXY_SESSION_ID": "m1"}, "muxy m1 "},
		{"iTerm", map[string]string{"ITERM_SESSION_ID": "w0"}, "iterm w0 "},
		{"another terminal", map[string]string{"TERM_SESSION_ID": "t1"}, " t1 "},
		{"as the launcher said", map[string]string{"GITSTEAD_LAUNCHER": "kitty", "GITSTEAD_SESSION": "k1", "ITERM_SESSION_ID": "w0"}, "kitty k1 "},
		{"none", nil, "  "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			launcher, session, socket := terminal(func(name string) string { return tt.env[name] })
			got := strings.Join([]string{launcher, session, socket}, " ")
			if got != tt.want {
				t.Errorf("terminal = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReplicaDir(t *testing.T) {
	w := newWorld(t)
	for _, tt := range []struct {
		name, ws, agent string
		st              *state.State
		want            string
	}{
		{"its replica", "app", "agent-1", w.st, w.replica},
		{"no such agent", "app", "agent-9", w.st, ""},
		{"no such workspace", "web", "agent-1", w.st, ""},
		{"no state", "app", "agent-1", nil, ""},
	} {
		got := ReplicaDir(tt.st, tt.ws, tt.agent)
		if got != tt.want {
			t.Errorf("%s: ReplicaDir = %q, want %q", tt.name, got, tt.want)
		}
	}
	err := os.Remove(w.replica)
	if err != nil {
		t.Fatal(err)
	}
	gone := ReplicaDir(w.st, "app", "agent-1")
	if gone != "" {
		t.Errorf("a replica that is gone: %q", gone)
	}
}
