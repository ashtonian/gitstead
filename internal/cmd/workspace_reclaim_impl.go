package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/activity"
	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/notify"
	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// reclaimed is a held replica a claim retired, its work archived, and took
// to make afresh.
type reclaimed struct {
	picked   *workspace.Picked
	idle     time.Duration
	archives []state.ArchiveEntry
	// chosen reports a replica someone chose to reclaim, not one idle past
	// reclaim_after.
	chosen bool
}

// reclaimForClaim is what a claim of spec for holder does when none
// describes the replicas Pick and a refetch found none of free: it reclaims
// the held replica idle longest past reclaim_after and readies it, saying
// so, or refuses with none, each held replica described with the ways out.
// The held replicas are inspected once, for both.
func reclaimForClaim(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, spec *workspace.Spec, holder agents.Holder, none *workspace.NoneFreeError) (*workspace.Picked, error) {
	ws := st.Workspaces[spec.Name]
	if len(none.Unfinished) == 0 || ws == nil {
		return nil, none
	}
	now := rt.now()
	held := spec.InspectHeld(ctx, ws, none.Unfinished)
	r, tried, err := reclaimIdle(ctx, rt, cfg, st, spec, holder, held, now)
	if err != nil {
		return nil, err
	}
	if r == nil {
		// A retirement begun and kept, or a replica changed under its lease,
		// leaves what was told of them out of date.
		if tried {
			held, err = inspectAgain(ctx, cfg, st, spec.Name, none.Unfinished)
			if err != nil {
				return nil, err
			}
		}
		none.Held = held
		none.Now = now
		none.ReclaimAfter = spec.ReclaimAfter
		return nil, none
	}
	picked, err := readyReclaimed(ctx, rt, cfg, st, spec, r)
	return picked, err
}

// readyReclaimed makes r's replica of spec afresh for the claim holding its
// lease and says so (reportReclaimed), releasing the lease when it can't.
// The retirement already archived the replica's work, and readying it may
// archive more: what is said of it goes out either way.
func readyReclaimed(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, spec *workspace.Spec, r *reclaimed) (*workspace.Picked, error) {
	_, fresh, err := readyReplica(ctx, rt, cfg, st, spec.Name, r.picked, true)
	r.archives = append(r.archives, fresh...)
	reportReclaimed(ctx, rt, cfg.Notify, spec, r)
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
func inspectAgain(ctx context.Context, cfg *config.Config, st *state.State, name string, names []string) ([]workspace.HeldReplica, error) {
	err := st.Reload()
	if err != nil {
		return nil, err
	}
	ws := st.Workspaces[name]
	if ws == nil {
		return nil, nil
	}
	spec := workspace.FromState(cfg, st, ws)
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
func reclaimIdle(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, spec *workspace.Spec, holder agents.Holder, held []workspace.HeldReplica, now time.Time) (*reclaimed, bool, error) {
	if spec.ReclaimAfter == 0 {
		return nil, false, nil
	}
	tried := false
	candidates := workspace.Reclaimable(held, spec.ReclaimAfter, now)
	for _, h := range candidates {
		picked, err := workspace.TakeHeld(spec, st.Dir(), h.Agent, holder)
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
		r, err := retireHeld(ctx, rt, cfg, st, spec.Name, h.Agent, now, idleStill)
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
func retireHeld(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, name, agent string, now time.Time, qualifies func(workspace.HeldReplica) bool) (*reclaimed, error) {
	err := st.Reload()
	if err != nil {
		return nil, err
	}
	ws := st.Workspaces[name]
	if ws == nil {
		return nil, nil
	}
	spec := workspace.FromState(cfg, st, ws)
	inspected := spec.InspectHeld(ctx, ws, []string{agent})
	fresh := inspected[0]
	if !qualifies(fresh) {
		return nil, nil
	}
	err = workspace.Occupied(ctx, ws, agent)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gitstead: leaving %s/%s as it is: %v\n", name, agent, err)
		return nil, nil
	}
	err = st.Update(ctx, cfg.LockTimeout, func(locked *state.State) error {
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
	guard := deletionGuard(cfg, st)
	opts := workspace.RetireOptions{StateDir: st.Dir(), ArchiveDir: cfg.Backup.ArchiveDir, Timeout: cfg.Sync.CloneTimeout, Leased: true, Guard: guard}
	retired := workspace.Retire(ctx, spec, ws, agent, nil, opts)
	reportIgnoredDeleted(rt, spec, retired)
	byAgent := map[string]workspace.Retired{agent: retired}
	err = recordRetired(ctx, cfg, st, name, byAgent, false)
	if err != nil {
		err = fmt.Errorf("recording the retirement of %s/%s: %w", name, agent, err)
		return nil, err
	}
	for _, k := range retired.Kept {
		fmt.Fprintf(os.Stderr, "gitstead: reclaiming %s/%s kept %s: %v; 'gitstead ws retire %s %s' finishes it\n", name, agent, k.Label(spec), k.Err, name, agent)
	}
	if len(retired.Kept) > 0 {
		return nil, nil
	}
	idle := now.Sub(fresh.LastActive)
	r := &reclaimed{idle: idle, archives: retired.Archives}
	return r, nil
}

// reportReclaimed says on stderr, whatever --quiet says, which replica of
// spec a claim reclaimed, how long it had been idle, and where its work is
// archived, each archive with the command that restores it; logs it; and
// under notify.on_reclaim notifies, since stderr here is often an agent's
// screen and not yours.
func reportReclaimed(ctx context.Context, rt *Runtime, n config.NotifyConfig, spec *workspace.Spec, r *reclaimed) {
	agent := r.picked.Agent
	var saved, ids []string
	for _, a := range r.archives {
		restore := "'gitstead archives ls' lists it"
		if a.ID != "" {
			restore = fmt.Sprintf("restore with 'gitstead archives restore %s --to <dir>'", a.ID)
			ids = append(ids, a.ID)
		}
		archive := fmt.Sprintf("%s (%s)", tildify(a.Path), restore)
		saved = append(saved, archive)
	}
	where := "nothing it held needed archiving"
	if len(saved) > 0 {
		where = "its work is archived: " + strings.Join(saved, ", ")
	}
	idle := activity.Ago(r.idle)
	why := fmt.Sprintf("reclaim_after %s", scheduler.FormatInterval(spec.ReclaimAfter))
	if r.chosen {
		why = "as chosen"
	}
	said := fmt.Sprintf("reclaimed %s/%s, last active %s (%s); %s", spec.Name, agent, idle, why, where)
	fmt.Fprintf(os.Stderr, "gitstead: %s\n", said)
	detail := fmt.Sprintf("%s idle=%s chosen=%t archives=%s", agent, r.idle.Round(time.Second), r.chosen, strings.Join(ids, ","))
	logEvent(ctx, rt, "ws_reclaim", spec.Name, detail)
	if n.Enabled && n.OnReclaim {
		notify.Send(ctx, n.Timeout, "gitstead: replica reclaimed", said)
	}
}
