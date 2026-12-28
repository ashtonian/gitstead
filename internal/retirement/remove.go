package retirement

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// RemoveReporter hears of each agent's copies as Remove retires them, and of
// those it keeps because they couldn't be taken offsite.
type RemoveReporter interface {
	Reporter
	NotOffsite(target workspace.Located, err error)
}

// Forget forgets workspace name, whose copies stay where they are.
func (s *Service) Forget(ctx context.Context, name string) error {
	ws := s.st.Workspaces[name]
	err := s.st.Update(ctx, s.cfg.LockTimeout, func(locked *state.State) error {
		delete(locked.Workspaces, name)
		return nil
	})
	if err != nil {
		return err
	}
	for _, r := range ws.Replicas {
		workspace.ForgetRuns(s.st.Dir(), name, r.Agent)
	}
	s.journal.Record(ctx, "ws_remove", name, "forgot; files kept")
	return nil
}

// Remove retires every copy of spec, then forgets the workspace and deletes
// the cache its agents shared. With offsite, each copy's work is pushed
// offsite first, and a copy whose work can't be is kept. While a copy is
// kept, so are the workspace and its cache.
func (s *Service) Remove(ctx context.Context, spec *workspace.Spec, offsite bool, opts Options, report RemoveReporter) (Result, error) {
	// Choosing the machine's name writes the state, and with it reads what
	// others have changed: this is the workspace as it was asked about.
	ws := s.st.Workspaces[spec.Name]
	machine := ""
	if offsite {
		name, err := s.copies.Machine(ctx)
		if err != nil {
			return nil, err
		}
		machine = name
	}
	retireOpts := s.options(opts)
	var result Result
	retired := map[string]workspace.Retired{}
	for _, r := range ws.Replicas {
		targets := workspace.OfAgent(spec.Copies(), r.Agent)
		if offsite {
			saved, kept := s.takeOffsite(ctx, machine, ws, targets, report)
			if len(kept) > 0 {
				result = append(result, workspace.Retired{Kept: kept})
			}
			targets = saved
		}
		if len(targets) == 0 {
			continue
		}
		var paths []string
		for _, l := range targets {
			paths = append(paths, l.Path)
		}
		one := workspace.Retire(ctx, spec, ws, r.Agent, paths, retireOpts)
		retired[r.Agent] = one
		result = append(result, one)
		report.Retired(one)
	}
	allGone := result.Kept() == 0
	err := s.record(ctx, workspace.Retirement{Workspace: spec.Name, Copies: retired, Forget: allGone})
	if err != nil || !allGone {
		return result, err
	}
	// Made anew: the copies just removed are no longer recorded.
	guard := s.guard()
	err = workspace.RemoveCache(guard, spec.Settings.CacheDir)
	if err != nil {
		s.logger.Warn("workspace removed, but not its agents' cache", slog.String("workspace", spec.Name), slog.Any("error", err))
	}
	s.journal.Record(ctx, "ws_remove", spec.Name, "")
	return result, nil
}

// takeOffsite pushes the work of each of targets, copies of ws, offsite as
// machine's. It returns those whose work is there, or that have none to push,
// and those that are kept because it couldn't be.
func (s *Service) takeOffsite(ctx context.Context, machine string, ws *state.WorkspaceState, targets []workspace.Located, report RemoveReporter) (saved []workspace.Located, kept []workspace.KeptCopy) {
	for _, l := range targets {
		recorded := s.st.CopyAt(ws.Name, l.Agent, l.Path)
		if recorded != nil && gitops.HasGitDir(l.Path) {
			err := s.copies.TakeOffsite(ctx, machine, ws, l.Agent, *recorded)
			if err != nil {
				report.NotOffsite(l, err)
				err = fmt.Errorf("couldn't be taken offsite: %w", err)
				kept = append(kept, workspace.KeptCopy{Located: l, Err: err})
				continue
			}
		}
		saved = append(saved, l)
	}
	return saved, kept
}
