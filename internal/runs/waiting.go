package runs

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/activity"
	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/notify"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// waitingBurst is how soon an agent's second report of a wait is taken as
// the same wait: Claude Code can report one through two hooks.
const waitingBurst = 10 * time.Second

// Waiting records that agent's running run in workspace ws -- the one process
// pid runs, or with 0 its latest -- is waiting for its user, as the agent
// itself says, and notifies them under notify.on_waiting. It waits for
// message, else for what payload, the agent's notification, says.
func (s *Service) Waiting(ctx context.Context, ws, agent string, pid int, message string, payload []byte) error {
	what := cmp.Or(message, waitingMessage(payload), "waiting for you")
	err := s.noteWaiting(ctx, ws, agent, pid, what, false)
	return err
}

// Working records that agent's run, as Waiting finds it, is working again.
func (s *Service) Working(ctx context.Context, ws, agent string, pid int) error {
	err := s.st.Update(ctx, s.hookLockTimeout(), func(locked *state.State) error {
		run := runningRun(locked, ws, agent, pid)
		if run != nil {
			run.Waiting, run.WaitingFor = time.Time{}, ""
		}
		return nil
	})
	return err
}

// noteWaiting records that agent's running run waits for what, and notifies
// under notify.on_waiting. A watched pane's report is dropped while an
// earlier one stands; an agent's own replaces it, unless it repeats one
// within waitingBurst.
func (s *Service) noteWaiting(ctx context.Context, ws, agent string, pid int, what string, watched bool) error {
	notifyNow := false
	err := s.st.Update(ctx, s.hookLockTimeout(), func(locked *state.State) error {
		run := runningRun(locked, ws, agent, pid)
		if run == nil {
			return nil
		}
		now := s.now()
		if !run.Waiting.IsZero() && run.Waiting.After(run.Started) && (watched || now.Sub(run.Waiting) < waitingBurst) {
			return nil
		}
		run.Waiting, run.WaitingFor = now, what
		notifyNow = true
		return nil
	})
	if err == nil && notifyNow && s.cfg.Notify.Enabled && s.cfg.Notify.OnWaiting {
		message := fmt.Sprintf("%s/%s is waiting: %s", ws, agent, what)
		// The agent working again, or exiting, doesn't take it back.
		notify.Send(context.WithoutCancel(ctx), s.cfg.Notify.Timeout, "gitstead", message)
	}
	return err
}

// hookLockTimeout bounds how long recording a wait waits for the state lock:
// an agent's hook must not stall it.
func (s *Service) hookLockTimeout() time.Duration {
	timeout := min(s.cfg.LockTimeout, 5*time.Second)
	return timeout
}

// runningRun is the record of agent's run in workspace ws that process pid
// runs, or with pid 0 its latest run, if it hasn't ended.
func runningRun(st *state.State, ws, agent string, pid int) *state.RunState {
	w := st.Workspaces[ws]
	if w == nil {
		return nil
	}
	r := w.Replica(agent)
	if r == nil {
		return nil
	}
	if pid != 0 {
		// The run holding the replica with that pid; its start time tells
		// its record from an ended one whose pid was reused.
		for _, running := range workspace.RunningRuns(st.Dir(), ws, r) {
			if running.Holder.PID == pid {
				return running.Run
			}
		}
		return nil
	}
	run := r.LastRun()
	if run == nil || !run.Ended.IsZero() {
		return nil
	}
	return run
}

// waitingMessage is what an agent's notification says it waits for: Claude
// Code's hook input ({"message": ...} from a Notification hook;
// {"hook_event_name": "Stop", "last_assistant_message": ...} when it has
// finished) or Codex's notify payload ({"type": "agent-turn-complete",
// "last-assistant-message": ...}).
func waitingMessage(payload []byte) string {
	var n struct {
		Message    string `json:"message"`
		Event      string `json:"hook_event_name"`
		Type       string `json:"type"`
		ClaudeLast string `json:"last_assistant_message"`
		CodexLast  string `json:"last-assistant-message"`
	}
	if len(payload) == 0 {
		return ""
	}
	err := json.Unmarshal(payload, &n)
	if err != nil {
		return ""
	}
	switch {
	case n.Message != "":
		return n.Message
	case n.Event == "Stop" || n.Type == "agent-turn-complete":
		last := strings.TrimSpace(n.ClaudeLast + n.CodexLast)
		line, _, _ := strings.Cut(last, "\n")
		r := []rune(line)
		if len(r) > 100 {
			line = string(r[:99]) + "…"
		}
		if line == "" {
			return "finished"
		}
		finished := "finished: " + line
		return finished
	}
	return ""
}

// watchPane watches the tmux pane the run holding agent's replica as h is in,
// until ctx ends, and records when it goes quiet after working -- it is
// likely waiting for its user -- and when it works again. It loads the state
// at statePath for itself and leaves s.st alone: the run changes that
// meanwhile.
func (s *Service) watchPane(ctx context.Context, statePath, ws, agent string, h agents.Holder) {
	if h.Launcher != "tmux" || h.Session == "" || s.cfg.Notify.WaitingAfter <= 0 {
		return
	}
	st, err := state.Load(statePath)
	if err != nil {
		return
	}
	own := New(s.cfg, st, s.now)
	waiting := func(quiet time.Duration) {
		what := "its pane has been quiet for " + strings.TrimSuffix(human.Ago(quiet), " ago")
		_ = own.noteWaiting(ctx, ws, agent, h.PID, what, true)
	}
	working := func() { _ = own.Working(ctx, ws, agent, h.PID) }
	watch := &activity.Watch{
		Tracker: activity.NewTracker(), Holder: h,
		Every: 2 * time.Second, Quiet: s.cfg.Notify.WaitingAfter, Busy: 5 * time.Second,
		Waiting: waiting,
		Working: working,
	}
	watch.Run(ctx)
}
