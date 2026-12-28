package claims

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/notify"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Reclaimed is a held replica a claim retired, its work archived, and took
// to make afresh.
type Reclaimed struct {
	Workspace, Agent string
	// Idle is how long it had shown no work.
	Idle time.Duration
	// Archives hold its work; none when it held nothing that needed keeping.
	Archives []state.ArchiveEntry
	// Chosen marks a replica someone chose to reclaim, not one idle past the
	// workspace's reclaim_after, which is After.
	Chosen bool
	After  time.Duration
}

// Describe says which replica was reclaimed, how long it had been idle, and
// where its work is archived, each archive with the command that restores it.
// Paths under home are shortened.
func (r Reclaimed) Describe(home string) string {
	var saved []string
	for _, a := range r.Archives {
		restore := "'gitstead archives ls' lists it"
		if a.ID != "" {
			restore = fmt.Sprintf("restore with 'gitstead archives restore %s --to <dir>'", a.ID)
		}
		archive := fmt.Sprintf("%s (%s)", human.Tildify(a.Path, home), restore)
		saved = append(saved, archive)
	}
	where := "nothing it held needed archiving"
	if len(saved) > 0 {
		where = "its work is archived: " + strings.Join(saved, ", ")
	}
	why := fmt.Sprintf("reclaim_after %s", human.Interval(r.After))
	if r.Chosen {
		why = "as chosen"
	}
	said := fmt.Sprintf("reclaimed %s/%s, last active %s (%s); %s", r.Workspace, r.Agent, human.Ago(r.Idle), why, where)
	return said
}

// reclaimed is a held replica the claim holding its lease has retired.
type reclaimed struct {
	picked   *workspace.Picked
	idle     time.Duration
	archives []state.ArchiveEntry
	chosen   bool
}

// reclaimIdlest is what a claim of spec for holder does when none
// describes the replicas Pick and a refetch found none of free: it reclaims
// the held replica idle longest past reclaim_after and readies it, saying
// so, or refuses with none, each held replica described with the ways out.
// The held replicas are inspected once, for both.
func (s *Service) reclaimIdlest(ctx context.Context, spec *workspace.Spec, holder agents.Holder, none *workspace.NoneFreeError, report Reporter) (*workspace.Picked, error) {
	ws := s.st.Workspaces[spec.Name]
	if len(none.Unfinished) == 0 || ws == nil {
		return nil, none
	}
	now := s.now()
	held := spec.InspectHeld(ctx, ws, none.Unfinished)
	r, tried, err := s.reclaimIdle(ctx, spec, holder, held, now, report)
	if err != nil {
		return nil, err
	}
	if r == nil {
		// A retirement begun and kept, or a replica changed under its lease,
		// leaves what was told of them out of date.
		if tried {
			held, err = s.inspectAgain(ctx, spec.Name, none.Unfinished)
			if err != nil {
				return nil, err
			}
		}
		none.Held = held
		none.Now = now
		none.ReclaimAfter = spec.ReclaimAfter
		return nil, none
	}
	picked, err := s.readyReclaimed(ctx, spec, r, report)
	return picked, err
}

// readyReclaimed makes r's replica of spec afresh for the claim holding its
// lease and says so (announce), releasing the lease when it can't.
// The retirement already archived the replica's work, and readying it may
// archive more: what is said of it goes out either way.
func (s *Service) readyReclaimed(ctx context.Context, spec *workspace.Spec, r *reclaimed, report Reporter) (*workspace.Picked, error) {
	_, fresh, err := s.ready(ctx, spec.Name, r.picked, true, report)
	r.archives = append(r.archives, fresh...)
	s.announce(ctx, spec, r, report)
	if err != nil {
		r.picked.Release()
		err = fmt.Errorf("readying %s/%s: %w", spec.Name, r.picked.Agent, err)
		return nil, err
	}
	return r.picked, nil
}

// takenFirst reports whether err, from taking a replica's lease, says a run
// or a subagent's claim holds it.
func takenFirst(err error) bool {
	taken := errors.Is(err, agents.ErrRunning) || errors.Is(err, agents.ErrClaimed)
	return taken
}

// inspectAgain reads the state again and inspects the named replicas of
// workspace name as it now records them.
func (s *Service) inspectAgain(ctx context.Context, name string, names []string) ([]workspace.HeldReplica, error) {
	err := s.st.Reload()
	if err != nil {
		return nil, err
	}
	ws := s.st.Workspaces[name]
	if ws == nil {
		return nil, nil
	}
	spec := workspace.FromState(s.cfg, s.st, ws)
	held := spec.InspectHeld(ctx, ws, names)
	return held, nil
}

// reclaimIdle retires, of held, the replica of spec idle longest past
// reclaim_after at now, and takes it for holder to make afresh; nil when
// none qualifies (workspace.Reclaimable). It takes each candidate's lease
// before asking of it again, as Pick does, so no two claims reclaim the
// same replica, and a run that took it first keeps it. The lease is held
// through the retirement and until the replica is made again and claimed,
// so no run starts in it meanwhile. tried reports whether it took any
// candidate's lease, after which held may no longer say how things are.
func (s *Service) reclaimIdle(ctx context.Context, spec *workspace.Spec, holder agents.Holder, held []workspace.HeldReplica, now time.Time, report Reporter) (*reclaimed, bool, error) {
	if spec.ReclaimAfter == 0 {
		return nil, false, nil
	}
	tried := false
	candidates := workspace.Reclaimable(held, spec.ReclaimAfter, now)
	for _, h := range candidates {
		picked, err := workspace.TakeHeld(spec, s.st.Dir(), h.Agent, holder)
		if takenFirst(err) {
			continue
		}
		if err != nil {
			err = fmt.Errorf("taking %s/%s to reclaim it: %w", spec.Name, h.Agent, err)
			return nil, tried, err
		}
		tried = true
		idleStill := func(fresh workspace.HeldReplica) bool {
			still := len(workspace.Reclaimable([]workspace.HeldReplica{fresh}, spec.ReclaimAfter, now)) == 1
			return still
		}
		r, err := s.retireHeld(ctx, spec.Name, h.Agent, now, idleStill, report)
		if err != nil {
			picked.Release()
			return nil, tried, err
		}
		if r == nil {
			picked.Release()
			continue
		}
		r.picked = picked
		r.picked.New = true
		return r, tried, nil
	}
	return nil, tried, nil
}

// retireHeld retires agent's replica of workspace name, whose lease the
// claim holds, once it is inspected again and still qualifies as the claim
// requires: idle past reclaim_after, for one a claim reclaims on its own,
// or no busier than when someone chose it. Like ws retire, it marks the
// replica retiring first, so nothing makes its copies again meanwhile, and
// a retirement that keeps a copy leaves it marked, for ws retire to finish.
// A replica a process is working in is left as it is, unmarked, with the
// process named. It returns nil when the replica no longer qualifies, is
// left for that, or a copy was kept.
func (s *Service) retireHeld(ctx context.Context, name, agent string, now time.Time, qualifies func(workspace.HeldReplica) bool, report Reporter) (*reclaimed, error) {
	err := s.st.Reload()
	if err != nil {
		return nil, err
	}
	ws := s.st.Workspaces[name]
	if ws == nil {
		return nil, nil
	}
	spec := workspace.FromState(s.cfg, s.st, ws)
	inspected := spec.InspectHeld(ctx, ws, []string{agent})
	fresh := inspected[0]
	if !qualifies(fresh) {
		return nil, nil
	}
	err = workspace.Occupied(ctx, ws, agent)
	if err != nil {
		report.LeftOccupied(name, agent, err)
		return nil, nil
	}
	err = s.update(ctx, func(locked *state.State) error {
		recorded := locked.Workspaces[name]
		if recorded == nil {
			return nil
		}
		r := recorded.Replica(agent)
		if r != nil {
			r.Retiring = now
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	retired, err := s.retirement.RetireReplica(ctx, spec, ws, agent, true)
	report.Retired(spec, retired)
	if err != nil {
		err = fmt.Errorf("recording the retirement of %s/%s: %w", name, agent, err)
		return nil, err
	}
	for _, k := range retired.Kept {
		report.LeftHalfRetired(spec, k)
	}
	if len(retired.Kept) > 0 {
		return nil, nil
	}
	idle := now.Sub(fresh.LastActive)
	r := &reclaimed{idle: idle, archives: retired.Archives}
	return r, nil
}

// Reclaim reclaims held replica h of workspace name, which someone
// chose, for holder, as a claim reclaims one idle past reclaim_after:
// under its lease, inspected again, only while it can be reclaimed and
// shows no work newer than what they were shown, its work archived. It
// returns nil when a run or claim took it first or it changed since.
func (s *Service) Reclaim(ctx context.Context, name string, holder agents.Holder, h workspace.HeldReplica, report Reporter) (*workspace.Picked, error) {
	err := s.st.Reload()
	if err != nil {
		return nil, err
	}
	ws := s.st.Workspaces[name]
	if ws == nil {
		err = fmt.Errorf("workspace %q is not created; run 'gitstead ws create %s' first", name, name)
		return nil, err
	}
	spec := workspace.FromState(s.cfg, s.st, ws)
	picked, err := workspace.TakeHeld(spec, s.st.Dir(), h.Agent, holder)
	if takenFirst(err) {
		return nil, nil
	}
	if err != nil {
		err = fmt.Errorf("taking %s/%s to reclaim it: %w", name, h.Agent, err)
		return nil, err
	}
	unchanged := func(fresh workspace.HeldReplica) bool {
		same := fresh.CanReclaim() && !fresh.LastActive.After(h.LastActive)
		return same
	}
	r, err := s.retireHeld(ctx, name, h.Agent, s.now(), unchanged, report)
	if err != nil {
		picked.Release()
		return nil, err
	}
	if r == nil {
		picked.Release()
		return nil, nil
	}
	r.picked = picked
	r.picked.New = true
	r.chosen = true
	picked, err = s.readyReclaimed(ctx, spec, r, report)
	return picked, err
}

// announce tells of the replica of spec a claim reclaimed: to report, in the
// journal, and under notify.on_reclaim in a notification, since what a claim
// prints is often on an agent's screen and not yours.
func (s *Service) announce(ctx context.Context, spec *workspace.Spec, r *reclaimed, report Reporter) {
	told := Reclaimed{
		Workspace: spec.Name, Agent: r.picked.Agent,
		Idle: r.idle, Archives: r.archives, Chosen: r.chosen, After: spec.ReclaimAfter,
	}
	report.Reclaimed(told)
	var ids []string
	for _, a := range told.Archives {
		if a.ID != "" {
			ids = append(ids, a.ID)
		}
	}
	detail := fmt.Sprintf("%s idle=%s chosen=%t archives=%s", told.Agent, told.Idle.Round(time.Second), told.Chosen, strings.Join(ids, ","))
	s.journal.Record(ctx, "ws_reclaim", told.Workspace, detail)
	if s.cfg.Notify.Enabled && s.cfg.Notify.OnReclaim {
		said := told.Describe(s.home)
		notify.Send(ctx, s.cfg.Notify.Timeout, "gitstead: replica reclaimed", said)
	}
}
