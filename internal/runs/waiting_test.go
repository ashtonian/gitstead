package runs

import (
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

// A watched pane's report doesn't replace the agent's own; the agent's own
// replaces a pane's, and working again ends the wait.
func TestWaiting(t *testing.T) {
	w := newWorld(t)
	err := w.st.Update(t.Context(), time.Second, func(st *state.State) error {
		st.Workspaces["app"].Replica("agent-1").RecordRun(state.RunState{Command: "claude", Started: w.clock.Add(-time.Hour)})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	run := func() *state.RunState {
		lastRun := w.st.Workspaces["app"].Replica("agent-1").LastRun()
		return lastRun
	}

	err = w.noteWaiting(t.Context(), "app", "agent-1", 0, "its pane has been quiet for 30s", true)
	if err != nil {
		t.Fatal(err)
	}
	if !run().Waiting.Equal(w.clock) {
		t.Fatalf("a watched pane's wait was recorded at %s, want %s", run().Waiting, w.clock)
	}
	w.clock = w.clock.Add(waitingBurst - time.Second)
	_ = w.noteWaiting(t.Context(), "app", "agent-1", 0, "quiet again", true)
	if run().WaitingFor != "its pane has been quiet for 30s" {
		t.Errorf("a second watched report replaced the first: %q", run().WaitingFor)
	}
	_ = w.Waiting(t.Context(), "app", "agent-1", 0, "too soon", nil)
	if run().WaitingFor != "its pane has been quiet for 30s" {
		t.Errorf("a report within the burst replaced the first: %q", run().WaitingFor)
	}
	w.clock = w.clock.Add(time.Second)
	_ = w.Waiting(t.Context(), "app", "agent-1", 0, "", []byte(`{"message": "Claude needs your permission to use Bash"}`))
	if run().WaitingFor != "Claude needs your permission to use Bash" {
		t.Errorf("the agent's own report should replace the pane's: %q", run().WaitingFor)
	}
	err = w.Working(t.Context(), "app", "agent-1", 0)
	if err != nil || !run().Waiting.IsZero() {
		t.Errorf("Working: %v, waiting %v", err, run().Waiting)
	}
	_ = w.Waiting(t.Context(), "app", "agent-1", 0, "", nil)
	if run().WaitingFor != "waiting for you" {
		t.Errorf("a report that says nothing: %q", run().WaitingFor)
	}
	_ = w.Working(t.Context(), "app", "agent-1", 0)
	run().Ended = w.clock
	_ = w.st.Save()
	_ = w.Waiting(t.Context(), "app", "agent-1", 0, "late", nil)
	if !run().Waiting.IsZero() {
		t.Error("a run that ended can't be waiting")
	}
}

// A hook naming its run by pid records on the run holding the replica with
// that pid, not on another profile's ended run whose pid was the same.
func TestWaiting_ByPID(t *testing.T) {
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
	service := New(&config.Config{LockTimeout: time.Second}, st, time.Now)

	err = service.Waiting(t.Context(), "app", "agent-1", 77, "Claude needs your permission to use Bash", nil)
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
	err = service.Waiting(t.Context(), "app", "agent-1", 78, "no such run", nil)
	if err != nil {
		t.Fatal(err)
	}
	r = st.Workspaces["app"].Replica("agent-1")
	if r.RunOf("claude").WaitingFor != "Claude needs your permission to use Bash" {
		t.Error("a pid holding no lease changed a run")
	}
}
