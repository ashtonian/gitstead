package retirement

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/ashtonian/gitstead/internal/workspace"
)

// PruneReporter hears of the copies that look finished with but are kept, and
// why.
type PruneReporter interface {
	Keeping(target workspace.Located, why error)
}

// Prunable returns the copies of spec that hold no unfinished work, each
// fetched and inspected in full: none of a shared folder's.
func (s *Service) Prunable(ctx context.Context, spec *workspace.Spec, report PruneReporter) []workspace.Located {
	if spec.Shared() {
		return nil
	}
	var candidates []workspace.CopyHealth
	var targets []workspace.Located
	for _, h := range workspace.Health(ctx, spec, spec.Copies()) {
		if reapable(h, onDemand(spec, h.Agent)) {
			candidates = append(candidates, h)
			targets = append(targets, h.Located)
		}
	}
	// A remote branch deleted since the last fetch no longer keeps the
	// commits it had, so each is fetched before it is asked about.
	fetched := s.copies.FetchPushed(ctx, spec, targets)
	var prunable []workspace.Located
	for i, h := range candidates {
		if fetched[i].Err != nil {
			err := fmt.Errorf("can't tell what its remote still has: %w", fetched[i].Err)
			report.Keeping(h.Located, err)
			continue
		}
		err := checkFinished(ctx, spec, h)
		if err != nil {
			report.Keeping(h.Located, err)
			continue
		}
		prunable = append(prunable, h.Located)
	}
	return prunable
}

// Prune retires the given copies of spec, which Prunable returned, and
// forgets the workspace once none is left.
func (s *Service) Prune(ctx context.Context, spec *workspace.Spec, targets []workspace.Located, report Reporter) (Result, error) {
	byAgent := map[string][]string{}
	for _, l := range targets {
		byAgent[l.Agent] = append(byAgent[l.Agent], l.Path)
	}
	ws := s.st.Workspaces[spec.Name]
	opts := s.options(Options{})
	var result Result
	retired := map[string]workspace.Retired{}
	for _, agent := range slices.Sorted(maps.Keys(byAgent)) {
		one := workspace.Retire(ctx, spec, ws, agent, byAgent[agent], opts)
		retired[agent] = one
		result = append(result, one)
		report.Retired(one)
	}
	err := s.record(ctx, workspace.Retirement{Workspace: spec.Name, Copies: retired, Forget: true})
	if err != nil {
		err = fmt.Errorf("recording %s's removed copies: %w", spec.Name, err)
		return result, err
	}
	return result, nil
}

// onDemand reports whether agent's replica was made past the agents spec
// always has.
func onDemand(spec *workspace.Spec, agent string) bool {
	r := spec.Replica(agent)
	extra := r != nil && r.OnDemand
	return extra
}

// reapable reports whether a copy can be removed without losing anything:
// present, clean, nothing under way, and nothing beyond an upstream it has.
// A copy of a replica made past the workspace's agents needn't have an
// upstream: no one resumes it by name, so it goes once the full inspection
// and its agent branch (UnfinishedOnBranch) show no work left in it.
func reapable(h workspace.CopyHealth, onDemand bool) bool {
	if !h.Present || h.Dirty || h.Untracked || h.Stuck != "" {
		return false
	}
	landed := onDemand || h.Upstream != "" && h.Ahead == 0
	return landed
}

// checkFinished fails when h's copy still holds work, or may. Health is a
// summary; deletion needs the full inspection, and anything it can't vouch
// for is kept.
func checkFinished(ctx context.Context, spec *workspace.Spec, h workspace.CopyHealth) error {
	work, lost, err := spec.UnfinishedWork(ctx, h.Located)
	if err != nil {
		err = fmt.Errorf("%s, and can't tell whether it can go: %w", work, err)
		return err
	}
	if lost {
		held := work.String()
		err = errors.New(held)
		return err
	}
	if !onDemand(spec, h.Agent) {
		return nil
	}
	// A worktree's branch outlives it, where the next replica of this name
	// would pick it up; keep the replica that shows it.
	only, err := spec.UnfinishedOnBranch(ctx, h.Located)
	if err != nil {
		err = fmt.Errorf("can't tell whether %s's commits can go: %w", h.Branch, err)
		return err
	}
	if only > 0 {
		err = fmt.Errorf("%d commits only %s has", only, h.Branch)
		return err
	}
	return nil
}
