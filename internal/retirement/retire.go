package retirement

import (
	"context"
	"fmt"
	"strings"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// CopiesOf returns the copies of the named agents of spec, in the order named.
func CopiesOf(spec *workspace.Spec, agentNames []string) []workspace.Located {
	all := spec.Copies()
	var found []workspace.Located
	for _, a := range agentNames {
		own := workspace.OfAgent(all, a)
		found = append(found, own...)
	}
	return found
}

// Retire retires the named agents of spec. They are marked as retiring first,
// so nothing makes their copies again, and stay marked while a copy is kept.
// The agents of a shared folder have no copies of their own: their replicas
// are dropped once they are idle, or stopped with opts.Stop, and the folder
// stays.
func (s *Service) Retire(ctx context.Context, spec *workspace.Spec, agentNames []string, opts Options, report Reporter) (Result, error) {
	var result Result
	var err error
	if spec.Shared() {
		err = s.leaveShared(ctx, spec.Name, agentNames, opts)
	} else {
		result, err = s.retireCopies(ctx, spec, agentNames, opts, report)
	}
	if err != nil {
		return result, err
	}
	names := strings.Join(agentNames, ",")
	s.journal.Record(ctx, "ws_retire", spec.Name, names)
	return result, nil
}

// leaveShared retires the named agents of the shared folder of workspace
// name.
func (s *Service) leaveShared(ctx context.Context, name string, agentNames []string, opts Options) error {
	if !opts.Stop {
		for _, a := range agentNames {
			err := workspace.CheckIdle(s.st.Dir(), name, a)
			if err != nil {
				return err
			}
		}
	}
	err := s.markRetiring(ctx, name, agentNames)
	if err != nil {
		return err
	}
	if opts.Stop {
		for _, a := range agentNames {
			err = stopAgent(ctx, s.st.Dir(), name, a, opts.StopTimeout)
			if err != nil {
				return err
			}
		}
	}
	err = s.record(ctx, workspace.Retirement{Workspace: name, Left: agentNames})
	return err
}

// retireCopies retires every copy of the named agents of spec.
func (s *Service) retireCopies(ctx context.Context, spec *workspace.Spec, agentNames []string, opts Options, report Reporter) (Result, error) {
	ws := s.st.Workspaces[spec.Name]
	err := s.markRetiring(ctx, spec.Name, agentNames)
	if err != nil {
		return nil, err
	}
	retireOpts := s.options(opts)
	var result Result
	retired := map[string]workspace.Retired{}
	for _, a := range agentNames {
		one := workspace.Retire(ctx, spec, ws, a, nil, retireOpts)
		retired[a] = one
		result = append(result, one)
		report.Retired(one)
	}
	err = s.record(ctx, workspace.Retirement{Workspace: spec.Name, Copies: retired})
	return result, err
}

// markRetiring records that the named agents of workspace name are being
// retired.
func (s *Service) markRetiring(ctx context.Context, name string, agentNames []string) error {
	mark := func(locked *state.State) error {
		ws := locked.Workspaces[name]
		if ws == nil {
			return nil
		}
		for _, a := range agentNames {
			r := ws.Replica(a)
			if r != nil {
				r.Retiring = s.now()
			}
		}
		return nil
	}
	err := s.st.Update(ctx, s.cfg.LockTimeout, mark)
	return err
}

// stopAgent ends the agent's runs, if it is running.
func stopAgent(ctx context.Context, stateDir, name, agent string, timeout time.Duration) error {
	lease := agents.LeasePath(stateDir, name, agent)
	ended, err := agents.StopAll(ctx, lease, timeout, false)
	if err != nil {
		return err
	}
	if !ended {
		err = fmt.Errorf("%s/%s is still running after %s; gitstead ws stop --kill ends it", name, agent, timeout)
		return err
	}
	return nil
}
