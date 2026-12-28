package workspace

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/activity"
	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/state"
)

// ErrNoneFree reports a workspace with no replica free for a claim and no
// room to make another.
var ErrNoneFree = errors.New("no replica is free")

// errHolding reports a replica that holds an agent's work.
var errHolding = errors.New("the replica holds work")

// NoneFreeError says why a claim found no replica: what each one is doing.
type NoneFreeError struct {
	Workspace string
	Max       int
	// Running, Claimed and Unfinished name the replicas runs hold, that
	// subagents' claims hold, and that hold unique work no one is running
	// in: someone's to resume, publish or retire. Unready names those the
	// claim couldn't ready, and why each is said when it passes one over.
	Running, Claimed, Unfinished, Unready []string
	// Freeable names those of Unfinished that commits alone hold, or that
	// couldn't be read: a fetch may show them vacant.
	Freeable []string
	// Holds says, by agent, what work each of Unfinished holds, as Pick
	// found it; none for a replica being retired.
	Holds map[string][]string
	// Held tells, as of Now, how long each of Unfinished has been idle and
	// what keeps a claim from reclaiming it (Spec.InspectHeld); a claim that
	// refuses fills it in. ReclaimAfter is the spec's: how long such a
	// replica stays its last agent's before a claim reclaims it.
	Held         []HeldReplica
	Now          time.Time
	ReclaimAfter time.Duration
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
	add("not ready to start afresh", e.Unready)
	uses := strings.Join(parts, "; ")
	msg := fmt.Sprintf("%s: all %d replicas max_agents allows are in use: %s", e.Workspace, e.Max, uses)
	if len(e.Held) == 0 {
		return msg
	}
	lines := []string{msg}
	for _, h := range e.Held {
		line := "  " + e.Describe(h)
		lines = append(lines, line)
	}
	lines = append(lines, e.waysOut())
	text := strings.Join(lines, "\n")
	return text
}

// Describe says how long held replica h has been idle and what holds it.
func (e *NoneFreeError) Describe(h HeldReplica) string {
	if !h.Retiring.IsZero() {
		since := activity.Ago(e.Now.Sub(h.Retiring))
		line := fmt.Sprintf("%s: retiring it began %s; 'gitstead ws retire %s %s' finishes it", h.Agent, since, e.Workspace, h.Agent)
		return line
	}
	idle := "idle for how long can't be told"
	if !h.LastActive.IsZero() {
		idle = "last active " + activity.Ago(e.Now.Sub(h.LastActive))
	}
	holds := slices.Clone(e.Holds[h.Agent])
	for _, w := range h.Worktrees {
		holds = append(holds, "linked worktree "+w)
	}
	if h.Err != nil {
		holds = append(holds, fmt.Sprintf("not reclaimable: %v", h.Err))
	}
	if len(holds) == 0 {
		holds = append(holds, "nothing found now")
	}
	line := fmt.Sprintf("%s, %s: %s", h.Agent, idle, strings.Join(holds, "; "))
	return line
}

// waysOut says how to free one of the held replicas.
func (e *NoneFreeError) waysOut() string {
	ways := fmt.Sprintf("Resume one with 'gitstead ws run %s <agent>', or archive its work and remove it with 'gitstead ws retire %s <agent>'.", e.Workspace, e.Workspace)
	reclaim := "Claims don't reclaim them here: reclaim_after is 0, or config doesn't declare the workspace."
	if e.ReclaimAfter > 0 {
		after := scheduler.FormatInterval(e.ReclaimAfter)
		reclaim = fmt.Sprintf("A claim reclaims one idle for reclaim_after (%s) that has no linked worktree.", after)
	}
	text := ways + " " + reclaim
	return text
}

func (e *NoneFreeError) Unwrap() error { return ErrNoneFree }

// addHeld notes agent's replica, whose lease is at path, under what holds
// it, and reports whether anything does.
func (e *NoneFreeError) addHeld(agent, path string) bool {
	held := agents.Holders(path)
	switch {
	case len(held) == 0:
		return false
	case held[0].Claim():
		e.Claimed = append(e.Claimed, agent)
	default:
		e.Running = append(e.Running, agent)
	}
	return true
}

// heldPastFetch reports whether e, a refusal, found agent's replica holding
// work no fetch frees: unfinished, and not Freeable. A nil e found nothing.
func (e *NoneFreeError) heldPastFetch(agent string) bool {
	if e == nil {
		return false
	}
	held := slices.Contains(e.Unfinished, agent) && !slices.Contains(e.Freeable, agent)
	return held
}

// carryUnfinished records agent's replica as holding what prior, a
// refusal before this one, found it holding.
func (e *NoneFreeError) carryUnfinished(prior *NoneFreeError, agent string) {
	e.Unfinished = append(e.Unfinished, agent)
	holds, found := prior.Holds[agent]
	if !found {
		return
	}
	if e.Holds == nil {
		e.Holds = map[string][]string{}
	}
	e.Holds[agent] = holds
}

// addUnfinished notes replica r of spec as holding work, with what its
// settled look l found it holds and whether a fetch may free it.
func (e *NoneFreeError) addUnfinished(spec *Spec, r Replica, l look) {
	e.Unfinished = append(e.Unfinished, r.Agent)
	if spec.mayFreeOnFetch(l) {
		e.Freeable = append(e.Freeable, r.Agent)
	}
	if e.Holds == nil {
		e.Holds = map[string][]string{}
	}
	e.Holds[r.Agent] = spec.holds(r, l)
}

// addTaken notes agent's replica, whose lease at path another run or claim
// took first, though it may have let go since.
func (e *NoneFreeError) addTaken(agent, path string) {
	if !e.addHeld(agent, path) {
		e.Running = append(e.Running, agent)
	}
}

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
// neither. ws is the workspace as recorded, stateDir where leases are, and
// unready names the replicas this claim took before and couldn't ready.
// prior, when not nil, is the refusal of this claim's pass before, since
// which those it named Freeable were fetched: the others it found holding
// work, which no fetch frees, are taken to hold it still, as it said,
// rather than looked at again.
//
// A replica with nothing of its own comes before one that is vacant because
// its work has landed: telling that takes merges, which a claim with a
// plainly free replica needn't wait for. Pick looks at every replica no one
// holds once, spec.Concurrency at a time, and adds the landed checks only
// for those holding commits; a refusal carries what that found of each
// replica holding work (Holds, Freeable), so no one asks git again.
//
// A replica holding work and no one in it is passed over, never handed on:
// it is its last agent's to resume by name, publish or retire. Each lease
// is taken before the replica is checked again, so two claims never take
// the same one and work begun without a lease still counts. A new name's
// copies may come with its last agent's branch (a worktree's stays in its
// repo); the claimer checks the replica it makes with Vacant too. What Pick
// takes it holds whole, whatever runs_per_replica says: it starts the
// replica afresh.
func Pick(ctx context.Context, spec *Spec, ws *state.WorkspaceState, stateDir string, holder agents.Holder, unready []string, prior *NoneFreeError) (*Picked, error) {
	none := &NoneFreeError{Workspace: spec.Name, Max: len(spec.Claimable)}
	var candidates []Replica
	for _, r := range spec.Replicas {
		path := agents.LeasePath(stateDir, spec.Name, r.Agent)
		if none.addHeld(r.Agent, path) {
			continue
		}
		if retiring(ws, r.Agent) {
			none.Unfinished = append(none.Unfinished, r.Agent)
			continue
		}
		if slices.Contains(unready, r.Agent) {
			none.Unready = append(none.Unready, r.Agent)
			continue
		}
		if prior.heldPastFetch(r.Agent) {
			none.carryUnfinished(prior, r.Agent)
			continue
		}
		candidates = append(candidates, r)
	}
	looks := spec.lookAll(ctx, candidates)
	var holding []int
	for i, r := range candidates {
		if !looks[i].untouched() {
			holding = append(holding, i)
			continue
		}
		path := agents.LeasePath(stateDir, spec.Name, r.Agent)
		picked, err := takeChecked(ctx, spec.untouched, r, path, holder)
		switch {
		case errors.Is(err, errHolding):
			holding = append(holding, i)
		case errors.Is(err, agents.ErrRunEnded):
			return nil, err
		case err != nil:
			none.addTaken(r.Agent, path)
		default:
			return picked, nil
		}
	}
	spec.settleAll(ctx, looks, holding)
	for _, i := range holding {
		r := candidates[i]
		path := agents.LeasePath(stateDir, spec.Name, r.Agent)
		// Telling takes time, in which another run or claim may have taken it.
		if none.addHeld(r.Agent, path) {
			continue
		}
		if !looks[i].vacant() {
			none.addUnfinished(spec, r, looks[i])
			continue
		}
		picked, err := takeChecked(ctx, spec.vacant, r, path, holder)
		switch {
		case errors.Is(err, errHolding):
			none.addUnfinished(spec, r, looks[i])
		case errors.Is(err, agents.ErrRunEnded):
			return nil, err
		case err != nil:
			none.addTaken(r.Agent, path)
		default:
			return picked, nil
		}
	}
	// Interrupted, the checks above fail and say nothing of the replicas.
	interrupted := ctx.Err()
	if interrupted != nil {
		return nil, interrupted
	}
	for _, name := range spec.Claimable {
		made := spec.Replica(name) != nil || ws.Replica(name) != nil
		if made {
			continue
		}
		picked, err := take(agents.LeasePath(stateDir, spec.Name, name), name, holder)
		if errors.Is(err, agents.ErrRunEnded) {
			return nil, err
		}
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

// takeChecked takes replica r, whose lease is at path and which a look
// found free, for holder, and asks free again under the lease, so work begun
// since the look still counts; errHolding when it holds work now, or that
// can't be told.
func takeChecked(ctx context.Context, free func(context.Context, Replica) (bool, error), r Replica, path string, holder agents.Holder) (*Picked, error) {
	picked, err := take(path, r.Agent, holder)
	if err != nil {
		return nil, err
	}
	isFree, err := free(ctx, r)
	if err != nil || !isFree {
		picked.Release()
		return nil, errHolding
	}
	return picked, nil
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
	underway := r != nil && !r.Retiring.IsZero()
	return underway
}

// untouched reports whether every copy of r is there and holds nothing of
// an agent's (see look.untouched).
func (s *Spec) untouched(ctx context.Context, r Replica) (bool, error) {
	l := s.lookAt(ctx, r)
	untouched := l.untouched()
	return untouched, l.err
}

// vacant is untouched, but for commits whose work each copy's base has.
func (s *Spec) vacant(ctx context.Context, r Replica) (bool, error) {
	l := s.lookAt(ctx, r)
	if l.err != nil {
		return false, l.err
	}
	s.settle(ctx, &l)
	for _, cl := range l.copies {
		if cl.settleErr != nil {
			return false, cl.settleErr
		}
	}
	vacant := l.vacant()
	return vacant, nil
}

// Vacant reports whether replica agent of spec holds nothing an agent still
// has to finish: no work of its own but commits whose work has landed in its
// base, merged there by squash or rebase. It goes by what the last fetch saw
// of the remotes: before starting the replica afresh or removing it, fetch.
func Vacant(ctx context.Context, spec *Spec, agent string) (bool, error) {
	r := spec.Replica(agent)
	if r == nil {
		return false, nil
	}
	vacant, err := spec.vacant(ctx, *r)
	if err != nil {
		err = fmt.Errorf("telling whether %s/%s holds work: %w", spec.Name, agent, err)
		return false, err
	}
	return vacant, nil
}

// StartAfresh puts each copy of agent's replica, which is vacant, back on
// the agent's own branch at its base with no upstream, as a new copy
// starts: what a replica handed to a new run or subagent gets. With used, the
// replica had an agent before, and a copy whose Ignored.Clean is set is
// cleaned of the ignored files that one left. Each is then given the ignored
// files it lacks (gitops.CarryIgnored). Commits that leaves on no branch,
// landed ones, and the ignored files to keep of those cleaned, are archived in
// archiveDir first; it returns their archives' catalog entries, for the caller
// to record even when it fails. Fetching, forgetting the pull request the last
// agent published, and running post_create hooks in what was cleaned are the
// caller's. ws is the workspace as recorded.
func (s *Spec) StartAfresh(ctx context.Context, ws *state.WorkspaceState, agent, archiveDir string, used bool) ([]state.ArchiveEntry, error) {
	r := s.Replica(agent)
	if r == nil {
		err := fmt.Errorf("%s has no replica %s", s.Name, agent)
		return nil, err
	}
	var entries []state.ArchiveEntry
	var errs []error
	for _, c := range r.Copies {
		l := Located{Workspace: s.Name, Agent: agent, Copy: c}
		base := s.Base(ctx, l)
		if base == "" {
			errs = append(errs, fmt.Errorf("%s: its repo names no default branch to start from", l.Label(s)))
			continue
		}
		rules := reconcile.IgnoredRules(c.Ignored)
		opts := gitops.FreshStart{
			Branch: c.Branch, Ref: base, ArchiveDir: archiveDir, ArchiveName: ArchiveName(l), Base: KeeperOf(ctx, c), Repo: c.Repo,
			Clean: used && c.Ignored.Clean, Ignored: rules,
		}
		archived, err := gitops.StartAfresh(ctx, c.Path, opts)
		if archived != "" {
			entry := archiveEntry(l, archived, recordedCopyID(ws, l), time.Now())
			entries = append(entries, entry)
		}
		if err == nil && c.Source != "" {
			_, err = gitops.CarryIgnored(ctx, c.Source, c.Path, rules)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", l.Label(s), err))
		}
	}
	err := errors.Join(errs...)
	return entries, err
}

// recordedCopyID is the ID state has for copy l, "" when it has none.
func recordedCopyID(ws *state.WorkspaceState, l Located) string {
	r := ws.Replica(l.Agent)
	if r == nil {
		return ""
	}
	c := r.CopyAt(l.Path)
	if c == nil {
		return ""
	}
	return c.CopyID
}
