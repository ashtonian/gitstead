package runs

import (
	"context"
	"fmt"
	"slices"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/state"
)

// StopOptions are which runs to stop, and how.
type StopOptions struct {
	// Agent stops only that agent's runs, and Profile only that profile's;
	// "" stops any.
	Agent, Profile string
	// Timeout is how long to wait for each run to end.
	Timeout time.Duration
	// Kill kills a run, and everything it started, that hasn't ended by then.
	Kill bool
}

// StoppedRun is a run that was asked to end.
type StoppedRun struct {
	Agent  string
	Holder agents.Holder
	// Ended is false for one still running after it was Waited for.
	Ended  bool
	Waited time.Duration
	Err    error
}

// Stop ends the runs opts picks of workspace name's agents, each run of a
// replica that profiles share on its own. It returns those it asked to end,
// also when it then fails: nil when there was no such agent to look at.
func (s *Service) Stop(ctx context.Context, name string, opts StopOptions, report Reporter) ([]StoppedRun, error) {
	ws := s.st.Workspaces[name]
	if ws == nil {
		err := fmt.Errorf("workspace %q is not created", name)
		return nil, err
	}
	var names []string
	for _, r := range ws.Replicas {
		if opts.Agent == "" || r.Agent == opts.Agent {
			names = append(names, r.Agent)
		}
	}
	if len(names) == 0 {
		err := fmt.Errorf("no agent %q in workspace %q", opts.Agent, name)
		return nil, err
	}

	stopped := []StoppedRun{}
	for _, agent := range names {
		path := agents.LeasePath(s.st.Dir(), name, agent)
		held := slices.DeleteFunc(agents.Holders(path), func(h agents.Holder) bool {
			if h.Claim() {
				// A subagent's claim ends with its parent's run.
				endsWithParent := opts.Agent == ""
				return endsWithParent
			}
			otherProfile := opts.Profile != "" && h.Profile != opts.Profile
			return otherProfile
		})
		for _, h := range held {
			err := s.record(ctx, name, agent, func(r *state.ReplicaState) {
				run := r.RunAt(h.PID, h.Started)
				if run != nil {
					run.StopRequested = s.now()
				}
			})
			if err != nil {
				return stopped, err
			}
			ended, err := agents.Stop(ctx, agents.LeaseOf(path, h), opts.Timeout, opts.Kill)
			run := StoppedRun{Agent: agent, Holder: h, Ended: ended, Waited: opts.Timeout, Err: err}
			report.RunStopped(run)
			stopped = append(stopped, run)
		}
	}
	return stopped, nil
}
