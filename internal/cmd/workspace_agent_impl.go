package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/shellutil"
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
		ws, a := workspace.ReplicaAt(st, here)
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
	env, err := rt.runs(cfg, st).Env(ctx, name, agent)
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
	run := rt.caller().RunOf(ws, agent)
	if run != nil {
		pid = run.PID
	}
	service := rt.runs(cfg, st)
	if c.Clear {
		err = service.Working(ctx, ws, agent, pid)
		return err
	}
	payload := []byte(c.Payload)
	if c.Message == "" && len(payload) == 0 && !isTerminal(rt.In) {
		payload = readStdin(rt.In, 1<<20, 2*time.Second)
	}
	err = service.Waiting(ctx, ws, agent, pid, c.Message, payload)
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
