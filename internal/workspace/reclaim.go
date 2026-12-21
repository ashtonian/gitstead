package workspace

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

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
	// Holds says what work it holds, copy by copy, as ws prune does; only
	// Spec.DescribeHeld tells it.
	Holds []string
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
func (s *Spec) InspectHeld(ctx context.Context, ws *state.WorkspaceState, names []string) []HeldReplica {
	held := make([]HeldReplica, 0, len(names))
	for _, name := range names {
		h := s.inspectHeld(ctx, ws, name)
		held = append(held, h)
	}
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

// DescribeHeld is InspectHeld with what each replica holds (Holds), for a
// claim's refusal: that is asked of git afresh, which takes longer.
func (s *Spec) DescribeHeld(ctx context.Context, ws *state.WorkspaceState, names []string) []HeldReplica {
	held := s.InspectHeld(ctx, ws, names)
	for i := range held {
		r := s.Replica(held[i].Agent)
		if r == nil || !held[i].Retiring.IsZero() {
			continue
		}
		held[i].Holds = s.holds(ctx, *r)
	}
	return held
}

// holds says what work replica r holds, copy by copy, as ws prune does: the
// unfinished work removing a copy would lose, then the commits only its
// agent branch has, which a clone's unpushed commits already count.
func (s *Spec) holds(ctx context.Context, r Replica) []string {
	var out []string
	for _, c := range r.Copies {
		l := Located{Workspace: s.Name, Agent: r.Agent, Copy: c}
		prefix := copyPrefix(s, r, l)
		if !gitops.HasGitDir(c.Path) {
			out = append(out, prefix+"missing")
			continue
		}
		work, lost, err := s.UnfinishedWork(ctx, l)
		if err != nil {
			out = append(out, fmt.Sprintf("%scan't tell what it holds: %v", prefix, err))
			continue
		}
		if lost {
			out = append(out, prefix+work.String())
		}
		if lost && work.UnpushedCommits > 0 {
			continue
		}
		only, err := s.UnfinishedOnBranch(ctx, l)
		if err != nil {
			out = append(out, fmt.Sprintf("%scan't tell whether %s's commits can go: %v", prefix, c.Branch, err))
			continue
		}
		if only > 0 {
			out = append(out, fmt.Sprintf("%s%d commits only %s has", prefix, only, c.Branch))
		}
	}
	return out
}

// copyPrefix names copy l of replica r within it ahead of what it holds,
// "api: ", when r has more than one.
func copyPrefix(s *Spec, r Replica, l Located) string {
	if len(r.Copies) < 2 {
		return ""
	}
	label := l.Label(s)
	name := strings.TrimPrefix(label, s.Name+"/"+r.Agent+"/")
	prefix := name + ": "
	return prefix
}

// Reclaimable returns those of held a claim may reclaim at now, longest
// idle first: not being retired, with nothing about them unknown, no linked
// worktree that retiring would cut off, and idle for after at least. With
// after 0, none.
func Reclaimable(held []HeldReplica, after time.Duration, now time.Time) []HeldReplica {
	if after <= 0 {
		return nil
	}
	var out []HeldReplica
	for _, h := range held {
		known := h.Err == nil && !h.LastActive.IsZero()
		idle := now.Sub(h.LastActive)
		eligible := known && h.Retiring.IsZero() && len(h.Worktrees) == 0 && idle >= after
		if eligible {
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
