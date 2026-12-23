package workspace

import (
	"context"
	"time"

	"github.com/ashtonian/gitstead/internal/state"
)

// Shrinkable returns, of the named replicas of s, which no run or claim is
// in, those due to be retired at now so the workspace goes back to the
// agents it always has: made past them (Replica.OnDemand), able to go as a
// claim's reclaim requires (HeldReplica.CanReclaim: the last sign of work
// known, not being retired, no linked worktree it would cut off), and
// without a sign of work (InspectHeld) for ShrinkAfter. With ShrinkAfter 0,
// or a shared folder, none. ws is the workspace as recorded.
//
// Being due says nothing of what a replica holds: the caller retires only
// one that is vacant once fetched (Vacant), which needs its remote.
func (s *Spec) Shrinkable(ctx context.Context, ws *state.WorkspaceState, names []string, now time.Time) []string {
	if s.ShrinkAfter <= 0 || s.Shared() {
		return nil
	}
	var onDemand []string
	for _, name := range names {
		r := s.Replica(name)
		if r != nil && r.OnDemand {
			onDemand = append(onDemand, name)
		}
	}
	var due []string
	for _, h := range s.InspectHeld(ctx, ws, onDemand) {
		if !h.CanReclaim() {
			continue
		}
		at := h.LastActive.Add(s.ShrinkAfter)
		if at.After(now) {
			continue
		}
		due = append(due, h.Agent)
	}
	return due
}
