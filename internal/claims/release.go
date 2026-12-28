package claims

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Released is what became of a replica whose claim ended.
type Released struct {
	// Removed reports that it went with the claim: made past the agents its
	// workspace always has, and holding nothing.
	Removed bool
	// NotRemoved is why one that was to go is still there.
	NotRemoved error
}

// Release ends the subagent's claim on agent's replica of workspace name,
// then removes the replica when no one resumes it by name, unless keep is
// set. From inside a run -- under, nil outside one -- it ends only that run's
// own claims: a late release never ends a claim another run took since.
func (s *Service) Release(ctx context.Context, name, agent string, under *agents.RunRef, keep bool, report RetireReporter) (Released, error) {
	path := agents.LeasePath(s.st.Dir(), name, agent)
	err := agents.Unclaim(path, under)
	switch {
	case errors.Is(err, agents.ErrRunning):
		err = fmt.Errorf("%s/%s is an agent's own run, not a subagent's claim; 'gitstead ws stop %s %s' ends runs", name, agent, name, agent)
		return Released{}, err
	case errors.Is(err, agents.ErrNotClaimed):
		err = fmt.Errorf("%s/%s: %w", name, agent, err)
		return Released{}, err
	case err != nil:
		return Released{}, err
	}
	if keep {
		return Released{}, nil
	}
	removed, err := s.reapOnDemand(ctx, name, agent, report)
	released := Released{Removed: removed, NotRemoved: err}
	return released, nil
}

// reapOnDemand removes agent's replica of workspace name when it was made
// past the agents the workspace always has and is vacant, freshly fetched: no
// one resumes such a replica by name. It reports whether it removed it.
// Retiring takes the lease, so a replica a new run or claim took meanwhile
// is kept.
func (s *Service) reapOnDemand(ctx context.Context, name, agent string, report RetireReporter) (bool, error) {
	ws := s.st.Workspaces[name]
	if ws == nil {
		return false, nil
	}
	spec := workspace.FromState(s.cfg, s.st, ws)
	r := spec.Replica(agent)
	if r == nil || !r.OnDemand {
		return false, nil
	}
	vacant, err := s.vacantOnceFetched(ctx, spec, agent)
	if err != nil {
		err = fmt.Errorf("kept: %w", err)
		return false, err
	}
	if !vacant {
		return false, nil
	}
	retired, err := s.retirement.RetireReplica(ctx, spec, ws, agent, false)
	report.Retired(spec, retired)
	if err != nil {
		err = fmt.Errorf("recording %s/%s's removal: %w", name, agent, err)
		return false, err
	}
	if len(retired.Kept) > 0 {
		err = fmt.Errorf("kept %s: %w", retired.Kept[0].Label(spec), retired.Kept[0].Err)
		return false, err
	}
	removed := len(retired.Removed) > 0
	return removed, nil
}

// vacantOnceFetched fetches agent's replica, then asks whether it is vacant.
// The fetch drops the remote branches deleted since the last one, and with
// them what showed their commits were pushed.
func (s *Service) vacantOnceFetched(ctx context.Context, spec *workspace.Spec, agent string) (bool, error) {
	err := s.fetch(ctx, spec, agent)
	if err != nil {
		return false, err
	}
	vacant, err := workspace.Vacant(ctx, spec, agent)
	return vacant, err
}

// Shrink retires the replicas workspaces made past the agents
// they always have, once no run or claim is in one, it has shown no work
// for the workspace's shrink_after (workspace.Spec.Shrinkable) and, freshly
// fetched, holds nothing an agent has still to finish: what ws release
// does of such a replica at once, for those that were not vacant then, or
// whose claim ended with its run. It returns the replicas it retired, as
// workspace/agent, and those due that it couldn't.
func (s *Service) Shrink(ctx context.Context, report RetireReporter) ([]string, []KeptReplica) {
	now := s.now()
	var retired []string
	var kept []KeptReplica
	for _, name := range slices.Sorted(maps.Keys(s.st.Workspaces)) {
		ws := s.st.Workspaces[name]
		spec := workspace.FromState(s.cfg, s.st, ws)
		var idle []string
		for i := range ws.Replicas {
			r := &ws.Replicas[i]
			agentState := workspace.AgentState(s.st.Dir(), name, r)
			if !workspace.InUse(agentState) {
				idle = append(idle, r.Agent)
			}
		}
		for _, agent := range spec.Shrinkable(ctx, ws, idle, now) {
			label := name + "/" + agent
			removed, err := s.reapOnDemand(ctx, name, agent, report)
			if err != nil {
				kept = append(kept, KeptReplica{Label: label, Err: err})
				continue
			}
			if removed {
				retired = append(retired, label)
			}
		}
	}
	return retired, kept
}

// KeptReplica is a replica due to be retired that wasn't, and why.
type KeptReplica struct {
	Label string // workspace/agent
	Err   error
}
