package workspace

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/state"
)

// HeldReplica is a replica holding work that no run or claim is in: one a
// claim finding no replica free may reclaim (Reclaimable), and one its
// refusal names with the ways out.
type HeldReplica struct {
	Agent string
	// LastActive is the latest sign of work in it (see Spec.InspectHeld);
	// zero when that can't be told.
	LastActive time.Time
	// Worktrees are the linked worktrees on disk that retiring it would
	// remove or cut off from their repository.
	Worktrees []string
	// Err says what of the above couldn't be told, which keeps a claim from
	// reclaiming it.
	Err error
	// Retiring is when ws retire began retiring it; zero when it isn't.
	Retiring time.Time
}

// InspectHeld tells, for each of the named replicas of s, when it last
// showed work, which linked worktrees retiring it would cut off, and
// whether it is being retired; ws is the workspace as recorded.
//
// The signs of work are a run of it starting, ending, waiting for someone
// or being asked to stop; a copy published; and in each copy, for the refs
// its own work moves -- HEAD and its agent branch, and in a clone of its
// own every branch and the stash -- the newest entry of their reflogs and
// the newest committer date of what they point at, and the newest change
// to a file git status reports. The commit dates outlast reflog entries
// that git gc expires. A worktree's other branches and its stash are its
// repository's, which every worktree of it shares, so they say nothing of
// this one; stashing resets HEAD, though, which its reflog records.
// gitstead's own upkeep moves none of these refs: sync and claims fetch
// into refs/remotes, and backups write refs/gitstead. With a copy missing
// or unreadable, or no sign at all, how long the replica has been idle
// can't be told.
//
// Replicas are inspected Concurrency at a time; held[i] is names[i]'s.
func (s *Spec) InspectHeld(ctx context.Context, ws *state.WorkspaceState, names []string) []HeldReplica {
	held := make([]HeldReplica, len(names))
	var g errgroup.Group
	g.SetLimit(max(s.Concurrency, 1))
	for i, name := range names {
		g.Go(func() error {
			held[i] = s.inspectHeld(ctx, ws, name)
			return nil
		})
	}
	_ = g.Wait()
	return held
}

func (s *Spec) inspectHeld(ctx context.Context, ws *state.WorkspaceState, agent string) HeldReplica {
	h := HeldReplica{Agent: agent}
	rs := ws.Replica(agent)
	r := s.Replica(agent)
	if rs == nil || r == nil {
		h.Err = fmt.Errorf("%s/%s isn't recorded", s.Name, agent)
		return h
	}
	h.Retiring = rs.Retiring
	if !h.Retiring.IsZero() {
		return h // ws retire's to finish, not a claim's to reclaim
	}
	lastActive, activeErr := s.lastActive(ctx, *r, rs)
	worktrees, worktreesErr := s.cutOffWorktrees(ctx, *r)
	h.LastActive = lastActive
	h.Worktrees = worktrees
	h.Err = errors.Join(activeErr, worktreesErr)
	return h
}

// lastActive is the latest sign of work in replica r, recorded as rs (see
// InspectHeld).
func (s *Spec) lastActive(ctx context.Context, r Replica, rs *state.ReplicaState) (time.Time, error) {
	var latest time.Time
	note := func(t time.Time) {
		if t.After(latest) {
			latest = t
		}
	}
	for _, run := range rs.Runs {
		note(run.Started)
		note(run.Ended)
		note(run.Waiting)
		note(run.StopRequested)
	}
	for _, c := range rs.Copies {
		note(c.Published)
	}
	for _, c := range r.Copies {
		if !gitops.HasGitDir(c.Path) {
			err := fmt.Errorf("%s is missing", c.Path)
			return time.Time{}, err
		}
		refs := s.ownRefs(c)
		logged, err := gitops.NewestReflogEntry(ctx, c.Path, refs...)
		if err != nil {
			return time.Time{}, err
		}
		note(logged)
		committed, err := gitops.NewestCommit(ctx, c.Path, refs...)
		if err != nil {
			return time.Time{}, err
		}
		note(committed)
		changed, err := gitops.NewestChange(ctx, c.Path)
		if err != nil {
			return time.Time{}, err
		}
		note(changed)
	}
	if latest.IsZero() {
		err := errors.New("it shows no sign of work: no run, no commit, no reflog entry, no changed file")
		return time.Time{}, err
	}
	return latest, nil
}

// ownRefs are the refs of copy c that work in it moves, and no other copy's
// does: those whose reflogs and commits date its work.
func (s *Spec) ownRefs(c Copy) []string {
	if s.Isolation != config.IsolationWorktree {
		all := []string{"HEAD", "--branches", "refs/stash"}
		return all
	}
	refs := []string{"HEAD"}
	if c.Branch != "" {
		refs = append(refs, "refs/heads/"+c.Branch)
	}
	return refs
}

// cutOffWorktrees lists the linked worktrees on disk that retiring replica
// r would remove or cut off from their repository. A clone of its own takes
// every one of its own with it. Under worktree isolation each copy is a
// linked worktree of the repo's clone, which outlives it, so only those
// inside the replica's folder go: made there, and none of its copies. A
// copy that is missing has none to tell of.
func (s *Spec) cutOffWorktrees(ctx context.Context, r Replica) ([]string, error) {
	folder := realPath(r.Path)
	copies := map[string]bool{}
	for _, c := range r.Copies {
		copies[realPath(c.Path)] = true
	}
	var out []string
	for _, c := range r.Copies {
		if !gitops.HasGitDir(c.Path) {
			continue
		}
		linked, err := gitops.LinkedWorktrees(ctx, c.Path)
		if err != nil {
			err = fmt.Errorf("listing the worktrees of %s: %w", c.Path, err)
			return nil, err
		}
		for _, path := range linked {
			resolved := realPath(path)
			cutOff := within(resolved, folder) && !copies[resolved]
			if s.Isolation != config.IsolationWorktree {
				cutOff = true
			}
			if cutOff && !slices.Contains(out, path) {
				out = append(out, path)
			}
		}
	}
	return out, nil
}

// CanReclaim reports whether a claim may reclaim h however long it has
// been idle, as someone choosing to may: not being retired, with nothing
// about it unknown, and no linked worktree that retiring would cut off.
func (h HeldReplica) CanReclaim() bool {
	known := h.Err == nil && !h.LastActive.IsZero()
	can := known && h.Retiring.IsZero() && len(h.Worktrees) == 0
	return can
}

// ReclaimableAt is when a claim finding no replica free may reclaim h on
// its own: once it has been idle for after. can is false when no claim
// does: after is 0, or h can't be reclaimed (CanReclaim).
func (h HeldReplica) ReclaimableAt(after time.Duration) (at time.Time, can bool) {
	if after <= 0 || !h.CanReclaim() {
		return time.Time{}, false
	}
	at = h.LastActive.Add(after)
	return at, true
}

// IdleReplica is a replica no run or claim is in: free for a claim to take
// as it is, or holding work an agent has still to finish.
type IdleReplica struct {
	// HeldReplica says, of one holding work or being retired, when it last
	// showed work and what keeps a claim from reclaiming it; of a free one,
	// only its agent.
	HeldReplica
	// Free reports that it holds nothing an agent still has to finish
	// (Vacant), going by what the last fetch saw of the remotes.
	Free bool
	// Holds says what work it holds, copy by copy; nothing when it is free
	// or being retired.
	Holds []string
}

// InspectIdle tells, for each of the named replicas of s, which no run or
// claim is in, whether it is free and, if not, what it holds, how long it
// has been idle and what keeps a claim from reclaiming it (InspectHeld);
// ws is the workspace as recorded. All their copies are looked at at once,
// Concurrency at a time; idle[i] is names[i]'s.
func (s *Spec) InspectIdle(ctx context.Context, ws *state.WorkspaceState, names []string) []IdleReplica {
	idle := make([]IdleReplica, len(names))
	var replicas []Replica
	var looked []int // looked[k] is the index in names of replicas[k]
	var held []int   // the indexes in names of those InspectHeld is asked of
	for i, name := range names {
		idle[i].Agent = name
		rs := ws.Replica(name)
		r := s.Replica(name)
		retiring := rs != nil && !rs.Retiring.IsZero()
		if rs == nil || r == nil || retiring {
			held = append(held, i)
			continue
		}
		replicas = append(replicas, *r)
		looked = append(looked, i)
	}
	looks := s.lookAll(ctx, replicas)
	all := make([]int, len(looks))
	for k := range looks {
		all[k] = k
	}
	s.settleAll(ctx, looks, all)
	for k, l := range looks {
		i := looked[k]
		if l.vacant() {
			idle[i].Free = true
			continue
		}
		idle[i].Holds = s.holds(replicas[k], l)
		held = append(held, i)
	}
	heldNames := make([]string, len(held))
	for k, i := range held {
		heldNames[k] = names[i]
	}
	inspected := s.InspectHeld(ctx, ws, heldNames)
	for k, i := range held {
		idle[i].HeldReplica = inspected[k]
	}
	return idle
}

// Reclaimable returns those of held a claim may reclaim on its own at now,
// longest idle first: those it can (CanReclaim) idle for after at least.
// With after 0, none.
func Reclaimable(held []HeldReplica, after time.Duration, now time.Time) []HeldReplica {
	if after <= 0 {
		return nil
	}
	var out []HeldReplica
	for _, h := range held {
		at, can := h.ReclaimableAt(after)
		if can && !at.After(now) {
			out = append(out, h)
		}
	}
	slices.SortStableFunc(out, func(a, b HeldReplica) int {
		order := a.LastActive.Compare(b.LastActive)
		return order
	})
	return out
}

// TakeHeld takes the lease of replica agent of spec, which holds work, for
// holder, as Pick takes a free one: for a claim reclaiming it, to retire it
// (RetireOptions.Leased) and make it afresh. A run or claim that took it
// first keeps it. Having taken it, the claimer asks again whether it is
// still reclaimable: a run may have come and gone since it last asked.
func TakeHeld(spec *Spec, stateDir, agent string, holder agents.Holder) (*Picked, error) {
	path := agents.LeasePath(stateDir, spec.Name, agent)
	picked, err := take(path, agent, holder)
	return picked, err
}
