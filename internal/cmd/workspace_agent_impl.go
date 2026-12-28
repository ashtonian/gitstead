package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/activity"
	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/notify"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/shellutil"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// WSEnvCmd prints an agent's environment -- its GITSTEAD_* variables, ports
// included, and its workspace's env -- for a shell or editor of your own in
// its replica: eval "$(gitstead ws env)".
type WSEnvCmd struct {
	Name  string `arg:"" optional:"" help:"Workspace name; default the one this directory is in." predictor:"workspace"`
	Agent string `arg:"" optional:"" help:"The agent; default the one whose folder this directory is in."`
}

func (c *WSEnvCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	name, agent := c.Name, c.Agent
	if agent == "" {
		here, wdErr := os.Getwd()
		if wdErr != nil {
			return wdErr
		}
		ws, a := replicaAt(st, here)
		switch {
		case a == "":
			err = errors.New("this directory isn't in an agent's folder; name the workspace and agent")
			return err
		case name != "" && ws != name:
			err = fmt.Errorf("this directory is in workspace %q, not %q; name the agent", ws, name)
			return err
		}
		name, agent = ws, a
	}
	env, err := agentEnv(ctx, cfg, st, name, agent)
	if err != nil {
		return err
	}
	vars := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		vars[k] = v
	}
	if rt.JSON {
		err = rt.Emit(vars)
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		fmt.Fprintf(rt.Out, "export %s=%s\n", k, shellutil.Quote(vars[k]))
	}
	return nil
}

// replicaAt finds the agent whose folder holds dir: its workspace and name,
// or "" for none. The deepest folder wins, so a shared folder inside
// another's doesn't hide it. dir may spell the folder otherwise than it is
// recorded, as a shell that got there by another spelling does on a
// filesystem that ignores case (pathutil.Within).
func replicaAt(st *state.State, dir string) (ws, agent string) {
	dir = resolvedPath(dir)
	best := -1
	for _, w := range st.Workspaces {
		for _, r := range w.Replicas {
			p := resolvedPath(r.Path)
			if len(p) > best && pathutil.Within(p, dir) {
				ws, agent, best = w.Name, r.Agent, len(p)
			}
		}
	}
	return ws, agent
}

func resolvedPath(p string) string {
	r, err := filepath.EvalSymlinks(p)
	if err == nil {
		return r
	}
	clean := filepath.Clean(p)
	return clean
}

// WSWaitingCmd tells gitstead an agent is waiting for you: what an agent's own
// notification hook runs. It records it, for `gitstead top`, and notifies
// under notify.on_waiting. It never fails the agent's hook: problems are
// only printed.
type WSWaitingCmd struct {
	Workspace string `help:"The agent's workspace; default $GITSTEAD_WORKSPACE, which 'ws run' sets." predictor:"workspace"`
	Agent     string `help:"The agent; default $GITSTEAD_AGENT."`
	Message   string `help:"What it is waiting for."`
	Clear     bool   `help:"It is working again: for a hook run when you answer it."`
	Payload   string `arg:"" optional:"" help:"The agent's notification as JSON, as Codex passes it; Claude Code's comes on stdin."`
}

func (c *WSWaitingCmd) Run(ctx context.Context, rt *Runtime) error {
	ws := cmp.Or(c.Workspace, rt.Getenv("GITSTEAD_WORKSPACE"))
	agent := cmp.Or(c.Agent, rt.Getenv("GITSTEAD_AGENT"))
	doc := map[string]any{"workspace": ws, "agent": agent, "recorded": false}
	if ws != "" && agent != "" { // else not an agent gitstead runs
		noteErr := c.note(ctx, rt, ws, agent)
		if noteErr != nil {
			fmt.Fprintf(rt.Err, "gitstead: %s/%s waiting: %v\n", ws, agent, noteErr)
		}
		doc["recorded"] = noteErr == nil
	}
	err := rt.finish(doc, nil)
	return err
}

func (c *WSWaitingCmd) note(ctx context.Context, rt *Runtime, ws, agent string) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	// The run this hook's agent is: ws run gives its command GITSTEAD_RUN.
	pid := 0
	run := callerRunOf(ws, agent)
	if run != nil {
		pid = run.PID
	}
	if c.Clear {
		err = clearWaiting(ctx, cfg, st, ws, agent, pid)
		return err
	}
	what := c.Message
	if what == "" {
		payload := []byte(c.Payload)
		if len(payload) == 0 && !isTerminal(rt.In) {
			payload = readStdin(rt.In, 1<<20, 2*time.Second)
		}
		what = waitingMessage(payload)
	}
	what = cmp.Or(what, "waiting for you")
	err = noteWaiting(ctx, cfg, st, ws, agent, pid, what, false)
	return err
}

// readStdin reads up to limit bytes of r, giving up after wait: a hook's
// input is small and closed at once, but nothing must hang an agent.
func readStdin(r io.Reader, limit int64, wait time.Duration) []byte {
	got := make(chan []byte, 1)
	go func() {
		limited := io.LimitReader(r, limit)
		data, _ := io.ReadAll(limited)
		got <- data
	}()
	select {
	case data := <-got:
		return data
	case <-time.After(wait):
		return nil
	}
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

// waitingBurst is how soon an agent's second report of a wait is taken as
// the same wait: Claude Code can report one through two hooks.
const waitingBurst = 10 * time.Second

// noteWaiting records that agent's running run in workspace ws -- the one
// process pid runs, or with 0 its latest -- is waiting for you, for what,
// and notifies under notify.on_waiting. A watched pane's report is dropped
// while an earlier one stands; an agent's own replaces it, unless it
// repeats one within waitingBurst.
func noteWaiting(ctx context.Context, cfg *config.Config, st *state.State, ws, agent string, pid int, what string, watched bool) error {
	notifyNow := false
	record := func(locked *state.State) error {
		run := runningRun(locked, ws, agent, pid)
		if run == nil {
			return nil
		}
		if !run.Waiting.IsZero() && run.Waiting.After(run.Started) && (watched || time.Since(run.Waiting) < waitingBurst) {
			return nil
		}
		run.Waiting, run.WaitingFor = time.Now(), what
		notifyNow = true
		return nil
	}
	timeout := hookLockTimeout(cfg)
	err := st.Update(ctx, timeout, record)
	if err == nil && notifyNow && cfg.Notify.Enabled && cfg.Notify.OnWaiting {
		message := fmt.Sprintf("%s/%s is waiting: %s", ws, agent, what)
		notify.Send(context.Background(), cfg.Notify.Timeout, "gitstead", message)
	}
	return err
}

// clearWaiting records that agent's run, as noteWaiting finds it, is
// working again.
func clearWaiting(ctx context.Context, cfg *config.Config, st *state.State, ws, agent string, pid int) error {
	markWorking := func(locked *state.State) error {
		run := runningRun(locked, ws, agent, pid)
		if run != nil {
			run.Waiting, run.WaitingFor = time.Time{}, ""
		}
		return nil
	}
	timeout := hookLockTimeout(cfg)
	err := st.Update(ctx, timeout, markWorking)
	return err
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

// hookLockTimeout bounds how long recording a wait waits for the state lock:
// an agent's hook must not stall it.
func hookLockTimeout(cfg *config.Config) time.Duration {
	timeout := min(cfg.LockTimeout, 5*time.Second)
	return timeout
}

// watchPane watches the tmux pane an agent runs in, until ctx ends, and
// records when it goes quiet after working -- it is likely waiting for you
// -- and when it works again. It keeps a state handle of its own, so its
// writes never race the run's.
func watchPane(ctx context.Context, cfg *config.Config, statePath, ws, agent string, h agents.Holder) {
	if h.Launcher != "tmux" || h.Session == "" || cfg.Notify.WaitingAfter <= 0 {
		return
	}
	st, err := state.Load(statePath)
	if err != nil {
		return
	}
	waiting := func(quiet time.Duration) {
		ago := human.Ago(quiet)
		what := "its pane has been quiet for " + strings.TrimSuffix(ago, " ago")
		_ = noteWaiting(ctx, cfg, st, ws, agent, h.PID, what, true)
	}
	working := func() { _ = clearWaiting(ctx, cfg, st, ws, agent, h.PID) }
	tracker := activity.NewTracker()
	w := &activity.Watch{
		Tracker: tracker, Holder: h,
		Every: 2 * time.Second, Quiet: cfg.Notify.WaitingAfter, Busy: 5 * time.Second,
		Waiting: waiting,
		Working: working,
	}
	w.Run(ctx)
}
