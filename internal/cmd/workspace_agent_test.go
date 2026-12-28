package cmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
)

func TestWaitingMessage(t *testing.T) {
	long := ""
	for range 30 {
		long += "word "
	}
	for payload, want := range map[string]string{
		`{"hook_event_name":"Notification","message":"Claude needs your permission to use Bash"}`: "Claude needs your permission to use Bash",
		`{"hook_event_name":"Stop","stop_hook_active":false}`:                                     "finished",
		`{"hook_event_name":"Stop","last_assistant_message":"Refactor done.\nDetails."}`:          "finished: Refactor done.",
		`{"type":"agent-turn-complete","last-assistant-message":"Done: tests pass.\nMore."}`:      "finished: Done: tests pass.",
		`{"type":"agent-turn-complete","last-assistant-message":"` + long + `"}`:                  "finished: " + long[:99] + "…",
		`not json`: "",
		``:         "",
	} {
		got := waitingMessage([]byte(payload))
		if got != want {
			t.Errorf("waitingMessage(%s) = %q, want %q", payload, got, want)
		}
	}
}

func TestReplicaAt(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "proj")
	inner := filepath.Join(root, "ws", "app", "agent-1")
	for _, d := range []string{filepath.Join(inner, "src"), shared} {
		err := os.MkdirAll(d, 0o755)
		if err != nil {
			t.Fatal(err)
		}
	}
	st := &state.State{Workspaces: map[string]*state.WorkspaceState{
		"app":  {Name: "app", Replicas: []state.ReplicaState{{Agent: "agent-1", Path: inner}}},
		"wide": {Name: "wide", Replicas: []state.ReplicaState{{Agent: "a", Path: root}}},
	}}
	ws, agent := replicaAt(st, filepath.Join(inner, "src"))
	if ws != "app" || agent != "agent-1" {
		t.Errorf("the deepest folder wins: %s/%s", ws, agent)
	}
	ws, _ = replicaAt(st, shared)
	if ws != "wide" {
		t.Errorf("got %s", ws)
	}
	ws, _ = replicaAt(st, t.TempDir())
	if ws != "" {
		t.Errorf("outside every folder: %s", ws)
	}
}

// A watched pane's report doesn't replace the agent's own; the agent's own
// replaces a pane's, and clearing ends the wait.
func TestNoteWaiting(t *testing.T) {
	st, err := state.Load(filepath.Join(t.TempDir(), "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	st.Workspaces = map[string]*state.WorkspaceState{"app": {Name: "app", Replicas: []state.ReplicaState{
		{Agent: "agent-1", Runs: []state.RunState{{Command: "claude", Started: time.Now().Add(-time.Hour)}}},
	}}}
	err = st.Save()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{LockTimeout: time.Second}
	run := func() *state.RunState {
		lastRun := st.Workspaces["app"].Replica("agent-1").LastRun()
		return lastRun
	}

	err = noteWaiting(t.Context(), cfg, st, "app", "agent-1", 0, "its pane has been quiet for 30s", true)
	if err != nil {
		t.Fatal(err)
	}
	first := run().Waiting
	if first.IsZero() {
		t.Fatal("a watched pane's wait wasn't recorded")
	}
	_ = noteWaiting(t.Context(), cfg, st, "app", "agent-1", 0, "quiet again", true)
	if run().WaitingFor != "its pane has been quiet for 30s" {
		t.Errorf("a second watched report replaced the first: %q", run().WaitingFor)
	}
	run().Waiting = time.Now().Add(-time.Minute)
	err = st.Save()
	if err != nil {
		t.Fatal(err)
	}
	_ = noteWaiting(t.Context(), cfg, st, "app", "agent-1", 0, "Claude needs your permission to use Bash", false)
	if run().WaitingFor != "Claude needs your permission to use Bash" {
		t.Errorf("the agent's own report should replace the pane's: %q", run().WaitingFor)
	}
	err = clearWaiting(t.Context(), cfg, st, "app", "agent-1", 0)
	if err != nil || !run().Waiting.IsZero() {
		t.Errorf("clear: %v, waiting %v", err, run().Waiting)
	}
	run().Ended = time.Now()
	_ = st.Save()
	_ = noteWaiting(t.Context(), cfg, st, "app", "agent-1", 0, "late", false)
	if !run().Waiting.IsZero() {
		t.Error("a run that ended can't be waiting")
	}
}

// A hook naming its run by pid records on the run holding the replica with
// that pid, not on another profile's ended run whose pid was the same.
func TestNoteWaitingByPID(t *testing.T) {
	st, err := state.Load(filepath.Join(t.TempDir(), "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	earlier := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	started := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	st.Workspaces = map[string]*state.WorkspaceState{"app": {Name: "app", Replicas: []state.ReplicaState{
		{Agent: "agent-1", Runs: []state.RunState{
			{Profile: "codex", PID: 77, Started: earlier, Ended: earlier.Add(time.Minute)},
			{Profile: "claude", PID: 77, Started: started},
		}},
	}}}
	err = st.Save()
	if err != nil {
		t.Fatal(err)
	}
	lease, err := agents.AcquireShared(agents.LeasePath(st.Dir(), "app", "agent-1"), agents.Holder{PID: 77, Profile: "claude", Started: started})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Release)
	cfg := &config.Config{LockTimeout: time.Second}

	err = noteWaiting(t.Context(), cfg, st, "app", "agent-1", 77, "Claude needs your permission to use Bash", false)
	if err != nil {
		t.Fatal(err)
	}
	r := st.Workspaces["app"].Replica("agent-1")
	claude := r.RunOf("claude")
	if claude.WaitingFor != "Claude needs your permission to use Bash" {
		t.Errorf("the running claude run's wait: %q", claude.WaitingFor)
	}
	codex := r.RunOf("codex")
	if !codex.Waiting.IsZero() {
		t.Error("the ended codex run was marked waiting")
	}
	err = noteWaiting(t.Context(), cfg, st, "app", "agent-1", 78, "no such run", false)
	if err != nil {
		t.Fatal(err)
	}
	r = st.Workspaces["app"].Replica("agent-1")
	if r.RunOf("claude").WaitingFor != "Claude needs your permission to use Bash" {
		t.Error("a pid holding no lease changed a run")
	}
}
