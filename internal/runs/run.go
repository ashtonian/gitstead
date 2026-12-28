package runs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Run is an agent to run.
type Run struct {
	Workspace, Agent string
	Profile          config.AgentProfile
	// Holder is what holds the replica: this process, as Service.Holder
	// describes it.
	Holder agents.Holder
	// Lease is the replica's, when a claim already took it for Holder; nil
	// has Start take it. Start releases it either way.
	Lease *agents.Lease
	// Fresh starts afresh even when the profile can resume a session.
	Fresh bool
	// NoCheck skips the health of the replica's copies, and the test
	// signature for accounts that require signing.
	NoCheck bool
	// Shell is the shell the agent's command is typed into, as $SHELL names
	// it.
	Shell string
	// Stdin, Stdout and Stderr are the terminal the agent takes over.
	Stdin          io.Reader
	Stdout, Stderr io.Writer
}

// Result is what came of a run.
type Result struct {
	// Env is the agent's environment, there from the moment it is known,
	// whether or not the run then succeeds.
	Env     []string
	Command string
	// ExitCode is what Command exited with.
	ExitCode int
}

// Holder is this process as the holder of a replica it is to run profile in,
// started now. getenv says which terminal it is in. Its command is that of a
// run that starts afresh, as one in a claimed replica does.
func (s *Service) Holder(profile config.AgentProfile, getenv func(string) string) agents.Holder {
	launcher, session, socket := terminal(getenv)
	command := agents.CommandFor(profile, false, true)
	holder := agents.Holder{
		PID: os.Getpid(), Profile: profile.Name, Command: command,
		Launcher: launcher, Session: session, Socket: socket, Started: s.now(),
	}
	return holder
}

// Start runs an agent in its replica, on the terminal it is given, until it
// exits: it holds the replica's lease meanwhile, and records the run's start
// and end.
func (s *Service) Start(ctx context.Context, run Run, report Reporter) (Result, error) {
	lease := run.Lease
	defer func() {
		if lease != nil {
			lease.Release()
		}
	}()
	ws := s.st.Workspaces[run.Workspace]
	if ws == nil {
		err := fmt.Errorf("workspace %q is not created", run.Workspace)
		return Result{}, err
	}
	replica := ws.Replica(run.Agent)
	if replica == nil {
		err := fmt.Errorf("no agent %q in workspace %q", run.Agent, run.Workspace)
		return Result{}, err
	}
	err := s.check(ctx, run, ws, replica, report)
	if err != nil {
		return Result{}, err
	}

	// Resumed only from this profile's own last session here.
	command := agents.CommandFor(run.Profile, replica.RunOf(run.Profile.Name) != nil, run.Fresh)
	vars, err := s.Env(ctx, run.Workspace, run.Agent)
	if err != nil {
		return Result{}, err
	}
	result := Result{Env: vars, Command: command}
	holder := run.Holder
	if lease == nil {
		holder.Command = command
		lease, err = workspace.TakeRun(s.st.Dir(), workspace.FromState(s.cfg, s.st, ws), run.Agent, holder)
		if err != nil {
			err = fmt.Errorf("%s/%s: %w", run.Workspace, run.Agent, err)
			return result, err
		}
	}
	started := state.RunState{
		Profile: holder.Profile, Command: command, PID: holder.PID, Started: holder.Started,
		Launcher: holder.Launcher, Session: holder.Session, Socket: holder.Socket,
	}
	err = s.record(ctx, run.Workspace, run.Agent, func(r *state.ReplicaState) { r.RecordRun(started) })
	if err != nil {
		return result, err
	}

	// The profile's env comes first: the workspace's says what this agent's
	// is, such as its port.
	env := append(envList(run.Profile.Env), vars...)
	env = append(env, config.RunVar+"="+strconv.Itoa(holder.PID))
	// A Ctrl-C is the agent's, and mustn't end the watch. Nothing waits for
	// the watch to return: a notification it is sending may hang, and must
	// not keep the user from their terminal.
	watchCtx, stopWatch := context.WithCancel(context.WithoutCancel(ctx))
	go s.watchPane(watchCtx, s.st.Path(), run.Workspace, run.Agent, holder)
	code, runErr := agents.Run(agents.RunOptions{
		Dir: replica.Path, Command: command, Env: env, Shell: run.Shell,
		Stdin: run.Stdin, Stdout: run.Stdout, Stderr: run.Stderr,
		Lease: lease,
	})
	stopWatch()
	result.ExitCode = code

	// Nor is a Ctrl-C given to the agent one for recording its end.
	endCtx, stopEnd := signal.NotifyContext(context.WithoutCancel(ctx), os.Interrupt, syscall.SIGTERM)
	defer stopEnd()
	err = s.record(endCtx, run.Workspace, run.Agent, func(r *state.ReplicaState) {
		ended := r.RunAt(started.PID, started.Started)
		if ended != nil {
			ended.Ended, ended.ExitCode = s.now(), code
		}
	})
	// Its subagents' claims end with it. The replica stays, even one made
	// past the workspace's agents: a session resumed in place needs its
	// folder, and the next claim reuses it.
	lease.Release()
	if runErr != nil {
		return result, runErr
	}
	return result, err
}

// check reports what the health of the replica's copies has to say, and
// refuses a replica an agent can't work in.
func (s *Service) check(ctx context.Context, run Run, ws *state.WorkspaceState, replica *state.ReplicaState, report Reporter) error {
	if !run.NoCheck && ws.Isolation != config.IsolationShared {
		spec := workspace.FromState(s.cfg, s.st, ws)
		for _, health := range workspace.Health(ctx, spec, workspace.OfAgent(spec.Targets(), run.Agent)) {
			if len(health.Remarks()) > 0 {
				report.CopyRemarks(spec, health)
			}
		}
	}
	_, err := os.Stat(replica.Path)
	if err != nil {
		err = fmt.Errorf("%s/%s's folder %s is missing; 'gitstead ws ensure %s' makes it again", run.Workspace, run.Agent, replica.Path, run.Workspace)
		return err
	}
	if run.NoCheck {
		return nil
	}
	err = s.CheckSigning(ctx, replica.Copies)
	if err != nil {
		err = fmt.Errorf("%s/%s not started: %w", run.Workspace, run.Agent, err)
		return err
	}
	return nil
}

// CheckSigning makes a test signature for each account with signing.mode
// required that covers a repo copies are of: an agent that can't sign without
// a terminal would stall on its first commit. Every agent launch -- fleet
// open, ws open, ws run -- passes through it.
func (s *Service) CheckSigning(ctx context.Context, copies []state.CopyState) error {
	tested := map[string]bool{}
	var errs []error
	for _, c := range copies {
		repo := s.st.Repos[c.Repo]
		if repo == nil {
			continue
		}
		account := s.cfg.AccountFor(c.Repo, repo.DiscoveredBy)
		if account == nil || account.Signing.Mode != "required" || tested[account.Name] {
			continue
		}
		tested[account.Name] = true
		err := gitops.TestSign(ctx, reconcile.AccountConfig(account))
		if err != nil {
			errs = append(errs, fmt.Errorf("account %q requires signing, but a test signature failed, so agents would stall on their first commit: %w", account.Name, err))
		}
	}
	err := errors.Join(errs...)
	return err
}

// terminal is what this process runs in, for the run's record: the launcher
// that opened it (as it said, else as the terminal shows), the terminal
// session, and for tmux the server's socket, which `gitstead top` reads the
// pane's activity from.
func terminal(getenv func(string) string) (launcher, session, socket string) {
	launcher, session = getenv("GITSTEAD_LAUNCHER"), getenv("GITSTEAD_SESSION")
	switch {
	case getenv("TMUX_PANE") != "":
		launcher = cmp.Or(launcher, "tmux")
		session = cmp.Or(session, getenv("TMUX_PANE"))
		// $TMUX is the socket, the server's pid and the session, comma-separated.
		socket, _, _ = strings.Cut(getenv("TMUX"), ",")
	case getenv("MUXY_SESSION_ID") != "":
		launcher = cmp.Or(launcher, "muxy")
		session = cmp.Or(session, getenv("MUXY_SESSION_ID"))
	case getenv("ITERM_SESSION_ID") != "":
		launcher = cmp.Or(launcher, "iterm")
		session = cmp.Or(session, getenv("ITERM_SESSION_ID"))
	default:
		session = cmp.Or(session, getenv("TERM_SESSION_ID"))
	}
	return launcher, session, socket
}

// LeaveShell replaces this process with the user's shell, named as $SHELL
// names it, in dir (when it isn't ""), with env added.
func LeaveShell(dir, named string, env []string) error {
	if dir != "" {
		err := os.Chdir(dir)
		if err != nil {
			return err
		}
	}
	shell := agents.Shell(named)
	err := syscall.Exec(shell, []string{shell}, append(config.Environ(), env...))
	return err
}

// ReplicaDir is the folder of agent's replica in workspace ws, "" when st
// (which may be nil) records none or it is gone.
func ReplicaDir(st *state.State, ws, agent string) string {
	if st == nil || st.Workspaces[ws] == nil {
		return ""
	}
	replica := st.Workspaces[ws].Replica(agent)
	if replica == nil {
		return ""
	}
	_, err := os.Stat(replica.Path)
	if err != nil {
		return ""
	}
	return replica.Path
}
