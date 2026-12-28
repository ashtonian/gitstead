package cmd

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/runs"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// WSRunCmd runs an agent in its replica, in this terminal: what each pane a
// launcher opens runs. It holds the agent's lease while the agent runs --
// the replica's, or under runs_per_replica: one_per_profile its profile's
// beside other profiles' -- records the run, and then leaves a shell in the
// replica. Without an agent it claims one: a free replica, else a new one up
// to max_agents, else one idle past reclaim_after made afresh, held whole.
type WSRunCmd struct {
	Name    string `arg:"" optional:"" help:"Workspace name (default the workspace whose folder this is)." predictor:"workspace"`
	Agent   string `arg:"" optional:"" help:"The agent whose replica to run in (default the replica this is in; in the workspace's own folder, a free one, made if every one is busy and max_agents allows, else one idle past reclaim_after, its work archived and the replica made afresh)."`
	Profile string `help:"Agent profile to run (default: the workspace's agent, else the first)."`
	Command string `help:"Run this command instead of an agent profile."`
	Fresh   bool   `help:"Start afresh even when the profile can resume a session."`
	NoCheck bool   `name:"no-check" help:"Skip checking the agent's copies first, and the test signature for accounts that require signing."`
	NoShell bool   `name:"no-shell" help:"Exit when the agent does instead of leaving a shell."`
}

func (c *WSRunCmd) Run(ctx context.Context, rt *Runtime) error {
	if rt.JSON {
		err := errNoJSON("ws run, which gives the agent this terminal,")
		return err
	}
	env, err := c.run(ctx, rt)
	if c.NoShell {
		return err
	}
	if err != nil {
		fmt.Fprintf(rt.Err, "gitstead: %v\n", err)
	}
	st, _ := rt.LoadState() // without one, the shell starts here
	dir := runs.ReplicaDir(st, c.Name, c.Agent)
	err = runs.LeaveShell(dir, rt.Getenv("SHELL"), env)
	return err
}

// run runs the agent and returns its environment, which the shell left behind
// keeps: nil when the run failed before it was known.
func (c *WSRunCmd) run(ctx context.Context, rt *Runtime) ([]string, error) {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return nil, err
	}
	st, err := rt.LoadState()
	if err != nil {
		return nil, err
	}
	err = c.place(st)
	if err != nil {
		return nil, err
	}
	if st.Workspaces[c.Name] == nil {
		err = fmt.Errorf("workspace %q is not created; run 'gitstead ws create %s' first", c.Name, c.Name)
		return nil, err
	}
	service := rt.runs(cfg, st)
	profile, err := service.Profile(c.Name, c.Profile, c.Command)
	if err != nil {
		return nil, err
	}
	run := runs.Run{
		Workspace: c.Name, Agent: c.Agent, Profile: profile, Holder: service.Holder(profile, rt.Getenv),
		Fresh: c.Fresh, NoCheck: c.NoCheck,
		Shell: rt.Getenv("SHELL"), Stdin: rt.In, Stdout: rt.Out, Stderr: rt.Err,
	}
	// A claimed replica is someone else's last one, or new: its run starts
	// afresh, and its lease is held from the claim on.
	if c.Agent == "" {
		picked, claimCfg, claimErr := claimOrAsk(ctx, rt, cfg, st, c.Name, run.Holder)
		if claimErr != nil {
			return nil, claimErr
		}
		c.Agent = picked.Agent
		run.Agent, run.Lease, run.Fresh = picked.Agent, picked.Lease, true
		// Making room for it may have raised max_agents.
		service = rt.runs(claimCfg, st)
		if !rt.Quiet {
			fmt.Fprintf(rt.Out, "gitstead: running in %s/%s\n", c.Name, c.Agent)
		}
	}
	result, err := service.Start(ctx, run, runReporter{rt})
	if err == nil && result.ExitCode != 0 {
		exited := fmt.Errorf("%s exited with status %d", result.Command, result.ExitCode)
		err = &exitError{result.ExitCode, exited}
	}
	return result.Env, err
}

// runReporter prints what a run's service says while it works.
type runReporter struct{ rt *Runtime }

func (r runReporter) CopyRemarks(spec *workspace.Spec, health workspace.CopyHealth) {
	fmt.Fprintf(r.rt.Out, "gitstead: %s: %s\n", health.Label(spec), strings.Join(health.Remarks(), "; "))
}

func (r runReporter) RunStopped(run runs.StoppedRun) {
	label := run.Agent
	if run.Holder.ProfileLease != "" {
		label += " (" + cmp.Or(run.Holder.Profile, "-") + ")"
	}
	switch {
	case run.Err != nil:
		fmt.Fprintf(r.rt.Err, "  %s: %v\n", label, run.Err)
	case !run.Ended:
		fmt.Fprintf(r.rt.Err, "  %s: still running after %s; --kill ends it and everything it started\n", label, run.Waited)
	case !r.rt.Quiet:
		fmt.Fprintf(r.rt.Out, "  %s: stopped\n", label)
	}
}

// place fills in the workspace and agent from the folder this runs in when
// they aren't named: the workspace whose folder it is in, and the agent
// whose replica it is in, if any.
func (c *WSRunCmd) place(st *state.State) error {
	if c.Name != "" {
		return nil
	}
	wd, err := absDir("")
	if err != nil {
		return err
	}
	name, agent := workspace.PlaceOf(st, wd)
	if name == "" {
		err = fmt.Errorf("%s is in no workspace's folder; name the workspace", wd)
		return err
	}
	c.Name, c.Agent = name, agent
	return nil
}

// WSStopCmd ends agents' runs.
type WSStopCmd struct {
	Name    string        `arg:"" help:"Workspace name." predictor:"workspace"`
	Agent   string        `arg:"" optional:"" help:"The agent to stop; every running one if omitted."`
	Profile string        `help:"Stop only this profile's runs: in a replica profiles share, the others go on."`
	Timeout time.Duration `help:"How long to wait for each run to end." default:"30s"`
	Kill    bool          `help:"Kill a run, and everything it started, that hasn't ended by the timeout."`
}

func (c *WSStopCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	opts := runs.StopOptions{Agent: c.Agent, Profile: c.Profile, Timeout: c.Timeout, Kill: c.Kill}
	stopped, err := rt.runs(cfg, st).Stop(ctx, c.Name, opts, runReporter{rt})
	doc, err := c.conclude(rt, stopped, err)
	err = rt.finish(doc, err)
	return err
}

// conclude is what stopping the runs the command names came to: the document
// of those that were asked to end, and the command's outcome, err when they
// couldn't be. It says when there were none.
func (c *WSStopCmd) conclude(rt *Runtime, stopped []runs.StoppedRun, err error) ([]stopJSON, error) {
	if stopped == nil {
		return nil, err
	}
	doc := make([]stopJSON, 0, len(stopped))
	failed := 0
	for _, run := range stopped {
		one := stopJSON{Workspace: c.Name, Agent: run.Agent, Profile: run.Holder.Profile, Stopped: run.Err == nil && run.Ended, Error: human.ErrText(run.Err)}
		if run.Err == nil && !run.Ended {
			one.Error = "still running after " + run.Waited.String()
		}
		if !one.Stopped {
			failed++
		}
		doc = append(doc, one)
	}
	if err != nil {
		return doc, err
	}
	if len(stopped) == 0 && !rt.Quiet {
		c.printNoneRunning(rt.Out)
	}
	err = outcome(failed, len(stopped), "agents of %q are still running", c.Name)
	return doc, err
}

func (c *WSStopCmd) printNoneRunning(out io.Writer) {
	notRunning, none := "not running", fmt.Sprintf("No agent of %q is running.", c.Name)
	if c.Profile != "" {
		notRunning, none = "no "+c.Profile+" run", fmt.Sprintf("No %s run in %q.", c.Profile, c.Name)
	}
	if c.Agent != "" {
		fmt.Fprintf(out, "  %s: %s\n", c.Agent, notRunning)
	}
	fmt.Fprintln(out, none)
}

// stopJSON is what stopping one agent's run did.
type stopJSON struct {
	Workspace string `json:"workspace"`
	Agent     string `json:"agent"`
	Profile   string `json:"profile,omitempty"`
	Stopped   bool   `json:"stopped"`
	Error     string `json:"error,omitempty"`
}
