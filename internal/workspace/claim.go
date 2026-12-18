package workspace

import (
	"context"
	"errors"
	"fmt"
	"strings"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/state"
)

// ErrNoneFree reports a workspace with no replica free for a claim and no
// room to make another.
var ErrNoneFree = errors.New("no replica is free")

// NoneFreeError says why a claim found no replica: what each one is doing.
type NoneFreeError struct {
	Workspace string
	Max       int
	// Running, Claimed and Unfinished name the replicas runs hold, that
	// subagents' claims hold, and that hold unique work no one is running
	// in: someone's to resume, publish or retire.
	Running, Claimed, Unfinished []string
}

func (e *NoneFreeError) Error() string {
	var parts []string
	add := func(what string, names []string) {
		if len(names) > 0 {
			parts = append(parts, fmt.Sprintf("%d %s (%s)", len(names), what, strings.Join(names, ", ")))
		}
	}
	add("running", e.Running)
	add("claimed for subagents", e.Claimed)
	add("holding unfinished work", e.Unfinished)
	uses := strings.Join(parts, "; ")
	msg := fmt.Sprintf("%s: all %d replicas max_agents allows are in use: %s", e.Workspace, e.Max, uses)
	return msg
}

func (e *NoneFreeError) Unwrap() error { return ErrNoneFree }

// Picked is the replica a claim took.
type Picked struct {
	Agent string
	// New marks a replica not made yet, whose copies the claimer makes.
	New bool
	// Lease is a run's lease on it; nil for a subagent's claim, which the
	// lease file holds on the run's behalf.
	Lease  *agents.Lease
	path   string
	parent *agents.RunRef
}

// Release gives up what Pick took: a run's lease, or a subagent's claim --
// this one's, not a claim another took after it ended.
func (p *Picked) Release() {
	if p.Lease != nil {
		p.Lease.Release()
		return
	}
	_ = agents.Unclaim(p.path, p.parent)
}

// Pick takes a replica of spec for holder, a run or a subagent's claim:
// the first, in name order, that no run or claim holds -- whole, or any
// profile's run sharing it -- that isn't being retired and that is vacant
// (see Vacant), else the first name spec can
// claim that has no replica yet. It returns a *NoneFreeError when there is
// neither. ws is the workspace as recorded, stateDir where leases are.
//
// A replica holding work and no one in it is passed over, never handed on:
// it is its last agent's to resume by name, publish or retire. Each lease
// is taken before the replica is checked again, so two claims never take
// the same one and work begun without a lease still counts. A new name's
// copies may come with its last agent's branch (a worktree's stays in its
// repo); the claimer checks the replica it makes with Vacant too. What Pick
// takes it holds whole, whatever runs_per_replica says: it starts the
// replica afresh.
func Pick(ctx context.Context, spec *Spec, ws *state.WorkspaceState, stateDir string, holder agents.Holder) (*Picked, error) {
	none := &NoneFreeError{Workspace: spec.Name, Max: len(spec.Claimable)}
	for _, r := range spec.Replicas {
		path := agents.LeasePath(stateDir, spec.Name, r.Agent)
		held := agents.Holders(path)
		switch {
		case len(held) > 0 && held[0].Claim():
			none.Claimed = append(none.Claimed, r.Agent)
			continue
		case len(held) > 0:
			none.Running = append(none.Running, r.Agent)
			continue
		case retiring(ws, r.Agent):
			none.Unfinished = append(none.Unfinished, r.Agent)
			continue
		}
		if !vacant(ctx, spec.Isolation, r) {
			none.Unfinished = append(none.Unfinished, r.Agent)
			continue
		}
		picked, err := take(path, r.Agent, holder)
		if err != nil {
			none.Running = append(none.Running, r.Agent)
			continue
		}
		if !vacant(ctx, spec.Isolation, r) {
			picked.Release()
			none.Unfinished = append(none.Unfinished, r.Agent)
			continue
		}
		return picked, nil
	}
	for _, name := range spec.Claimable {
		if spec.Replica(name) != nil || ws.Replica(name) != nil {
			continue
		}
		picked, err := take(agents.LeasePath(stateDir, spec.Name, name), name, holder)
		if err != nil {
			// Another claim is making it.
			none.Running = append(none.Running, name)
			continue
		}
		picked.New = true
		return picked, nil
	}
	return nil, none
}

// take takes the lease at path for holder: a run's, which it keeps, or a
// subagent's claim, which the file keeps.
func take(path, agent string, holder agents.Holder) (*Picked, error) {
	picked := &Picked{Agent: agent, path: path, parent: holder.Parent}
	if holder.Claim() {
		err := agents.Claim(path, holder)
		if err != nil {
			return nil, err
		}
		return picked, nil
	}
	lease, err := agents.Acquire(path, holder)
	if err != nil {
		return nil, err
	}
	picked.Lease = lease
	return picked, nil
}

func retiring(ws *state.WorkspaceState, agent string) bool {
	r := ws.Replica(agent)
	return r != nil && !r.Retiring.IsZero()
}

// vacant reports whether every copy of r is there and holds nothing of an
// agent's: nothing removing it would lose, and no commit only its agent
// branch reaches, which starting it afresh would orphan -- under worktree
// isolation the branch lives on in the repo, so removal alone doesn't count
// it. Anything that can't be told counts as held.
func vacant(ctx context.Context, isolation string, r Replica) bool {
	for _, c := range r.Copies {
		if !gitops.HasGitDir(c.Path) {
			return false
		}
		_, lost, err := UniqueWorkOf(ctx, isolation, c)
		if err != nil || lost {
			return false
		}
		only, err := gitops.CommitsOnlyOn(ctx, c.Path, c.Branch)
		if err != nil || only > 0 {
			return false
		}
	}
	return true
}

// Vacant reports whether replica agent of spec holds nothing of an agent's,
// so starting it afresh or removing it loses and hides nothing.
func Vacant(ctx context.Context, spec *Spec, agent string) bool {
	r := spec.Replica(agent)
	return r != nil && vacant(ctx, spec.Isolation, *r)
}

// StartAfresh puts each copy of agent's replica, which is vacant, back on
// the agent's own branch at its base with no upstream, as a new copy
// starts: what a replica handed to a new run or subagent gets. Fetching,
// and forgetting the pull request the last agent published, are the
// caller's.
func (s *Spec) StartAfresh(ctx context.Context, agent string) error {
	r := s.Replica(agent)
	if r == nil {
		err := fmt.Errorf("%s has no replica %s", s.Name, agent)
		return err
	}
	var errs []error
	for _, c := range r.Copies {
		t := Located{Workspace: s.Name, Agent: agent, Copy: c}
		base := s.Base(ctx, t)
		if base == "" {
			errs = append(errs, fmt.Errorf("%s: its repo names no default branch to start from", t.Label(s)))
			continue
		}
		err := gitops.StartAfresh(ctx, c.Path, c.Branch, base)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t.Label(s), err))
		}
	}
	err := errors.Join(errs...)
	return err
}
