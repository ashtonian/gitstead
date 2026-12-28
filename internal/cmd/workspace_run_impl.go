package cmd

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/human"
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

	// env is the agent's environment, which the shell left behind keeps.
	env []string
}

func (c *WSRunCmd) Run(ctx context.Context, rt *Runtime) error {
	if rt.JSON {
		err := errNoJSON("ws run, which gives the agent this terminal,")
		return err
	}
	err := c.run(ctx, rt)
	if c.NoShell {
		return err
	}
	if err != nil {
		fmt.Fprintf(rt.Err, "gitstead: %v\n", err)
	}
	shell := agents.Shell(rt.Getenv("SHELL"))
	err = execShell(c.dir(rt), shell, c.env)
	return err
}

func (c *WSRunCmd) run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	err = c.place(st)
	if err != nil {
		return err
	}
	if st.Workspaces[c.Name] == nil {
		err = fmt.Errorf("workspace %q is not created; run 'gitstead ws create %s' first", c.Name, c.Name)
		return err
	}
	profile, err := c.profile(cfg)
	if err != nil {
		return err
	}
	now := rt.Now()
	launcher, session, socket := terminal()
	holder := agents.Holder{
		PID: os.Getpid(), Profile: profile.Name, Launcher: launcher, Session: session, Socket: socket, Started: now,
	}

	// A claimed replica is someone else's last one, or new: its run starts
	// afresh, and its lease is held from the claim on.
	var lease *agents.Lease
	if c.Agent == "" {
		c.Fresh = true
		holder.Command = agents.CommandFor(profile, false, true)
		picked, claimCfg, err := claimOrAsk(ctx, rt, cfg, st, c.Name, holder)
		if err != nil {
			return err
		}
		cfg = claimCfg
		c.Agent = picked.Agent
		lease = picked.Lease
		defer lease.Release()
		if !rt.Quiet {
			fmt.Fprintf(rt.Out, "gitstead: running in %s/%s\n", c.Name, c.Agent)
		}
	}
	ws := st.Workspaces[c.Name]
	r := ws.Replica(c.Agent)
	if r == nil {
		err = fmt.Errorf("no agent %q in workspace %q", c.Agent, c.Name)
		return err
	}
	if !c.NoCheck && ws.Isolation != config.IsolationShared {
		spec := workspace.FromState(cfg, st, ws)
		for _, h := range workspace.Health(ctx, spec, workspace.OfAgent(spec.Targets(), c.Agent)) {
			remarks := h.Remarks()
			if len(remarks) > 0 {
				fmt.Fprintf(rt.Out, "gitstead: %s: %s\n", h.Label(spec), strings.Join(remarks, "; "))
			}
		}
	}
	_, err = os.Stat(r.Path)
	if err != nil {
		err = fmt.Errorf("%s/%s's folder %s is missing; 'gitstead ws ensure %s' makes it again", c.Name, c.Agent, r.Path, c.Name)
		return err
	}
	if !c.NoCheck {
		err = checkSigning(ctx, cfg, st, r.Copies)
		if err != nil {
			err = fmt.Errorf("%s/%s not started: %w", c.Name, c.Agent, err)
			return err
		}
	}

	// Resumed only from this profile's own last session here.
	command := agents.CommandFor(profile, r.RunOf(profile.Name) != nil, c.Fresh)
	vars, err := agentEnv(ctx, cfg, st, c.Name, c.Agent)
	if err != nil {
		return err
	}
	c.env = vars
	// The profile's env comes first: the workspace's says what this agent's
	// is, such as its port.
	env := append(envList(profile.Env), vars...)
	env = append(env, config.RunVar+"="+strconv.Itoa(holder.PID))
	run := state.RunState{
		Profile: profile.Name, Command: command, PID: holder.PID, Started: now,
		Launcher: launcher, Session: session, Socket: socket,
	}
	if lease == nil {
		holder.Command = command
		lease, err = workspace.TakeRun(st.Dir(), workspace.FromState(cfg, st, ws), c.Agent, holder)
		if err != nil {
			err = fmt.Errorf("%s/%s: %w", c.Name, c.Agent, err)
			return err
		}
		defer lease.Release()
	}
	err = c.record(ctx, cfg, st, func(rs *state.ReplicaState) { rs.RecordRun(run) })
	if err != nil {
		return err
	}

	// Not ctx: a Ctrl-C is the agent's, and mustn't end the watch.
	watchCtx, stopWatch := context.WithCancel(context.Background())
	go watchPane(watchCtx, cfg, rt.StatePath(), c.Name, c.Agent, agents.Holder{PID: holder.PID, Launcher: launcher, Session: session, Socket: socket})
	code, runErr := agents.Run(agents.RunOptions{
		Dir: r.Path, Command: command, Env: env, Shell: rt.Getenv("SHELL"),
		Stdin: rt.In, Stdout: rt.Out, Stderr: rt.Err,
		Lease: lease,
	})
	stopWatch()
	// Nor here: a Ctrl-C given to the agent isn't one for recording its end.
	endCtx, stopEnd := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopEnd()
	err = c.record(endCtx, cfg, st, func(rs *state.ReplicaState) {
		ended := rs.RunAt(run.PID, run.Started)
		if ended != nil {
			ended.Ended, ended.ExitCode = rt.Now(), code
		}
	})
	// Its subagents' claims end with it. The replica stays, even one made
	// past the workspace's agents: a session resumed in place needs its
	// folder, and the next claim reuses it.
	lease.Release()
	switch {
	case runErr != nil:
		return runErr
	case err != nil:
		return err
	case code != 0:
		exited := fmt.Errorf("%s exited with status %d", command, code)
		err = &exitError{code, exited}
		return err
	}
	return nil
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

// profile is the profile the run types the command of.
func (c *WSRunCmd) profile(cfg *config.Config) (config.AgentProfile, error) {
	if c.Command != "" {
		profile := config.AgentProfile{Command: c.Command}
		return profile, nil
	}
	name := c.Profile
	if name == "" {
		w := cfg.FindWorkspace(c.Name)
		if w != nil {
			name = cfg.WithDefaults(*w).Agent
		} else {
			name = cfg.WorkspaceDefaults.Agent
		}
	}
	p, err := agents.Profile(cfg, name)
	return p, err
}

// record changes the agent's replica record under the state lock.
func (c *WSRunCmd) record(ctx context.Context, cfg *config.Config, st *state.State, change func(*state.ReplicaState)) error {
	err := st.Update(ctx, cfg.LockTimeout, func(locked *state.State) error {
		ws := locked.Workspaces[c.Name]
		if ws == nil {
			return nil
		}
		r := ws.Replica(c.Agent)
		if r != nil {
			change(r)
		}
		return nil
	})
	return err
}

// dir is where the shell left behind starts: the replica, if it exists.
func (c *WSRunCmd) dir(rt *Runtime) string {
	st, err := rt.LoadState()
	if err != nil {
		return ""
	}
	ws := st.Workspaces[c.Name]
	if ws == nil {
		return ""
	}
	r := ws.Replica(c.Agent)
	if r == nil {
		return ""
	}
	_, err = os.Stat(r.Path)
	if err != nil {
		return ""
	}
	return r.Path
}

// execShell replaces this process with an interactive shell in dir (when
// it isn't ""), with env added.
func execShell(dir, shell string, env []string) error {
	if dir != "" {
		err := os.Chdir(dir)
		if err != nil {
			return err
		}
	}
	err := syscall.Exec(shell, []string{shell}, append(config.Environ(), env...))
	return err
}

// terminal is what this process runs in, for the run's record: the launcher
// that opened it (as it said, else as the terminal shows), the terminal
// session, and for tmux the server's socket, which `gitstead top` reads the
// pane's activity from.
func terminal() (launcher, session, socket string) {
	launcher, session = os.Getenv("GITSTEAD_LAUNCHER"), os.Getenv("GITSTEAD_SESSION")
	switch {
	case os.Getenv("TMUX_PANE") != "":
		launcher = cmp.Or(launcher, "tmux")
		session = cmp.Or(session, os.Getenv("TMUX_PANE"))
		// $TMUX is the socket, the server's pid and the session, comma-separated.
		socket, _, _ = strings.Cut(os.Getenv("TMUX"), ",")
	case os.Getenv("MUXY_SESSION_ID") != "":
		launcher = cmp.Or(launcher, "muxy")
		session = cmp.Or(session, os.Getenv("MUXY_SESSION_ID"))
	case os.Getenv("ITERM_SESSION_ID") != "":
		launcher = cmp.Or(launcher, "iterm")
		session = cmp.Or(session, os.Getenv("ITERM_SESSION_ID"))
	default:
		session = cmp.Or(session, os.Getenv("TERM_SESSION_ID"))
	}
	return launcher, session, socket
}

func envList(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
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
	doc, err := stopAgents(ctx, rt, cfg, st, c.Name, c.Agent, c.Profile, c.Timeout, c.Kill)
	err = rt.finish(doc, err)
	return err
}

// stopAgents ends workspace name's running agents -- only agent's, when it
// isn't "", and only profile's runs, when it isn't "" -- waiting up to
// timeout for each, and with kill killing what is left. Each run of a
// replica profiles share is stopped on its own.
func stopAgents(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, name, agent, profile string, timeout time.Duration, kill bool) ([]stopJSON, error) {
	ws := st.Workspaces[name]
	if ws == nil {
		err := fmt.Errorf("workspace %q is not created", name)
		return nil, err
	}
	var names []string
	for _, r := range ws.Replicas {
		if agent == "" || r.Agent == agent {
			names = append(names, r.Agent)
		}
	}
	if len(names) == 0 {
		err := fmt.Errorf("no agent %q in workspace %q", agent, name)
		return nil, err
	}

	notRunning := "not running"
	if profile != "" {
		notRunning = "no " + profile + " run"
	}
	failed, tried := 0, 0
	doc := []stopJSON{}
	for _, a := range names {
		path := agents.LeasePath(st.Dir(), name, a)
		held := slices.DeleteFunc(agents.Holders(path), func(h agents.Holder) bool {
			if h.Claim() {
				// A subagent's claim ends with its parent's run.
				endsWithParent := agent == ""
				return endsWithParent
			}
			otherProfile := profile != "" && h.Profile != profile
			return otherProfile
		})
		if len(held) == 0 {
			if agent != "" && !rt.Quiet {
				fmt.Fprintf(rt.Out, "  %s: %s\n", a, notRunning)
			}
			continue
		}
		for _, h := range held {
			label := a
			if h.ProfileLease != "" {
				label = a + " (" + cmp.Or(h.Profile, "-") + ")"
			}
			tried++
			err := st.Update(ctx, cfg.LockTimeout, func(locked *state.State) error {
				r := locked.Workspaces[name].Replica(a)
				if r != nil {
					run := r.RunAt(h.PID, h.Started)
					if run != nil {
						run.StopRequested = rt.Now()
					}
				}
				return nil
			})
			if err != nil {
				return doc, err
			}
			ended, err := agents.Stop(ctx, agents.LeaseOf(path, h), timeout, kill)
			res := stopJSON{Workspace: name, Agent: a, Profile: h.Profile, Stopped: err == nil && ended, Error: human.ErrText(err)}
			switch {
			case err != nil:
				failed++
				fmt.Fprintf(rt.Err, "  %s: %v\n", label, err)
			case !ended:
				failed++
				res.Error = "still running after " + timeout.String()
				fmt.Fprintf(rt.Err, "  %s: still running after %s; --kill ends it and everything it started\n", label, timeout)
			default:
				if !rt.Quiet {
					fmt.Fprintf(rt.Out, "  %s: stopped\n", label)
				}
			}
			doc = append(doc, res)
		}
	}
	if tried == 0 && !rt.Quiet && profile == "" {
		fmt.Fprintf(rt.Out, "No agent of %q is running.\n", name)
	}
	if tried == 0 && !rt.Quiet && profile != "" {
		fmt.Fprintf(rt.Out, "No %s run in %q.\n", profile, name)
	}
	err := outcome(failed, tried, "agents of %q are still running", name)
	return doc, err
}

// stopJSON is what stopping one agent's run did.
type stopJSON struct {
	Workspace string `json:"workspace"`
	Agent     string `json:"agent"`
	Profile   string `json:"profile,omitempty"`
	Stopped   bool   `json:"stopped"`
	Error     string `json:"error,omitempty"`
}
