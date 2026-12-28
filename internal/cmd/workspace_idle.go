package cmd

import (
	"context"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/activity"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// idleView says, of an agent no run or claim is in, whether its replica is
// free for a claim to take as it is or holds work, and then when a claim
// finding none free may reclaim it.
type idleView struct {
	Free bool `json:"free"`
	// Retiring reports a replica whose retirement began and didn't finish:
	// ws retire's to finish, and nothing else is told of it.
	Retiring bool `json:"retiring,omitempty"`
	// Holds says what work it holds, copy by copy.
	Holds      []string  `json:"holds,omitempty"`
	LastActive time.Time `json:"last_active,omitzero"`
	// ReclaimableAt is when a claim may reclaim it on its own; Kept is why
	// none does, when none does.
	ReclaimableAt time.Time `json:"reclaimable_at,omitzero"`
	Kept          string    `json:"kept,omitempty"`
}

// inspectIdle tells, for each agent of spec in runs that no run or claim is
// in, what its replica holds (workspace.Spec.InspectIdle), and keeps it in
// runs.
func inspectIdle(ctx context.Context, spec *workspace.Spec, st *state.State, runs map[string]agentRun) {
	ws := st.Workspaces[spec.Name]
	if ws == nil {
		return
	}
	var names []string
	for _, r := range ws.Replicas {
		if inUse(runs[r.Agent].state) {
			continue
		}
		names = append(names, r.Agent)
	}
	idle := spec.InspectIdle(ctx, ws, names)
	for i, name := range names {
		view := idleViewOf(idle[i], spec.ReclaimAfter)
		ar := runs[name]
		ar.idle = &view
		runs[name] = ar
	}
}

// inUse reports whether an agent in state has a run or a claim in its
// replica.
func inUse(agentState string) bool {
	switch agentState {
	case workspace.AgentRunning, workspace.AgentStopping, workspace.AgentClaimed:
		return true
	}
	return false
}

// idleViewOf describes idle replica i of a workspace whose claims reclaim
// after reclaimAfter.
func idleViewOf(i workspace.IdleReplica, reclaimAfter time.Duration) idleView {
	view := idleView{Free: i.Free, Holds: i.Holds, LastActive: i.LastActive}
	view.Retiring = !i.Retiring.IsZero()
	if i.Free || view.Retiring {
		return view
	}
	at, can := i.ReclaimableAt(reclaimAfter)
	if can {
		view.ReclaimableAt = at
		return view
	}
	view.Kept = keptWhy(i.HeldReplica, reclaimAfter)
	return view
}

// keptWhy says why no claim reclaims held replica h on its own, in a
// workspace whose claims reclaim after reclaimAfter.
func keptWhy(h workspace.HeldReplica, reclaimAfter time.Duration) string {
	switch {
	case h.Err != nil:
		why := firstLineOf(h.Err.Error())
		return why
	case len(h.Worktrees) > 0:
		why := "linked worktree " + strings.Join(h.Worktrees, ", ") + " depends on it"
		return why
	case h.LastActive.IsZero():
		return "how long it has been idle can't be told"
	case reclaimAfter <= 0:
		return "reclaim_after is 0"
	}
	return ""
}

// text is what ws status says of the replica at now.
func (v idleView) text(now time.Time) string {
	if v.Free {
		return "free"
	}
	if v.Retiring {
		return "being retired; 'gitstead ws retire' finishes it"
	}
	text := "holds work"
	if !v.LastActive.IsZero() {
		text += ", last active " + activity.Ago(now.Sub(v.LastActive))
	}
	switch {
	case v.Kept != "":
		text += "; no claim reclaims it: " + v.Kept
	case v.ReclaimableAt.After(now):
		text += "; a claim finding none free may reclaim it from " + v.ReclaimableAt.Local().Format("2006-01-02 15:04")
	default:
		text += "; a claim finding none free reclaims it"
	}
	return text
}
