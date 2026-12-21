package cmd

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/activity"
	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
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
}

// reclaimForClaim is what a claim of spec for holder does when none
// describes the replicas Pick and a refetch found none of free: it reclaims
// the held replica idle longest past reclaim_after and readies it, saying
// so, or refuses with none, each held replica described with the ways out.
// The held replicas are inspected once, for both.
func reclaimForClaim(ctx *Context, cfg *config.Config, st *state.State, spec *workspace.Spec, holder agents.Holder, none *workspace.NoneFreeError) (*workspace.Picked, error) {
	ws := st.Workspaces[spec.Name]
	if len(none.Unfinished) == 0 || ws == nil {
		return nil, none
	}
	now := ctx.now()
	held := spec.InspectHeld(ctx.GoCtx(), ws, none.Unfinished)
	r, tried, err := reclaimIdle(ctx, cfg, st, spec, holder, held, now)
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
	// The retirement already archived the replica's work, and readying it
	// may archive more: what is said of it goes out either way.
	_, fresh, err := readyReplica(ctx, cfg, st, spec.Name, r.picked, true)
	r.archives = append(r.archives, fresh...)
	reportReclaimed(ctx, spec, r)
	if err != nil {
		r.picked.Release()
		err = fmt.Errorf("readying %s/%s: %w", spec.Name, r.picked.Agent, err)
		return nil, err
	}
	return r.picked, nil
}

// inspectAgain reads the state again and inspects the named replicas of
// workspace name as it now records them.
func inspectAgain(ctx *Context, cfg *config.Config, st *state.State, name string, names []string) ([]workspace.HeldReplica, error) {
	err := st.Reload()
	if err != nil {
		return nil, err
	}
	ws := st.Workspaces[name]
	if ws == nil {
		return nil, nil
	}
	spec := workspace.FromState(cfg, st, ws)
	held := spec.InspectHeld(ctx.GoCtx(), ws, names)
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
func reclaimIdle(ctx *Context, cfg *config.Config, st *state.State, spec *workspace.Spec, holder agents.Holder, held []workspace.HeldReplica, now time.Time) (*reclaimed, bool, error) {
	if spec.ReclaimAfter == 0 {
		return nil, false, nil
	}
	tried := false
	candidates := workspace.Reclaimable(held, spec.ReclaimAfter, now)
	for _, h := range candidates {
		picked, err := workspace.TakeHeld(spec, st.Dir(), h.Agent, holder)
		if errors.Is(err, agents.ErrRunEnded) {
			return nil, tried, err
		}
		if err != nil {
			continue // a run or claim took it first
		}
		tried = true
		r, err := retireHeld(ctx, cfg, st, spec.Name, h.Agent, now)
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
// claim holds, once it is asked again as it is now: recorded, not being
// retired, idle past reclaim_after by its runs and its copies, and with no
// linked worktree retiring would cut off. Like ws retire, it marks the
// replica retiring first, so nothing makes its copies again meanwhile, and
// a retirement that keeps a copy leaves it marked, for ws retire to finish.
// It returns nil when the replica no longer qualifies, or a copy was kept.
func retireHeld(ctx *Context, cfg *config.Config, st *state.State, name, agent string, now time.Time) (*reclaimed, error) {
	err := st.Reload()
	if err != nil {
		return nil, err
	}
	ws := st.Workspaces[name]
	if ws == nil {
		return nil, nil
	}
	spec := workspace.FromState(cfg, st, ws)
	fresh := spec.InspectHeld(ctx.GoCtx(), ws, []string{agent})
	still := workspace.Reclaimable(fresh, spec.ReclaimAfter, now)
	if len(still) == 0 {
		return nil, nil
	}
	err = st.Update(cfg.LockTimeout, func(locked *state.State) error {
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
	opts := workspace.RetireOptions{StateDir: st.Dir(), ArchiveDir: cfg.Backup.ArchiveDir, Timeout: cfg.Sync.CloneTimeout, Leased: true}
	retired := workspace.Retire(ctx.GoCtx(), spec, ws, agent, nil, opts)
	byAgent := map[string]workspace.Retired{agent: retired}
	err = recordRetired(cfg, st, name, byAgent, false)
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
	idle := now.Sub(still[0].LastActive)
	r := &reclaimed{idle: idle, archives: retired.Archives}
	return r, nil
}

// reportReclaimed says on stderr, whatever --quiet says, which replica of
// spec a claim reclaimed, how long it had been idle, and where its work is
// archived, each archive with the command that restores it; and logs it.
func reportReclaimed(ctx *Context, spec *workspace.Spec, r *reclaimed) {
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
	after := scheduler.FormatInterval(spec.ReclaimAfter)
	fmt.Fprintf(os.Stderr, "gitstead: reclaimed %s/%s, last active %s (reclaim_after %s); %s\n", spec.Name, agent, idle, after, where)
	detail := fmt.Sprintf("%s idle=%s archives=%s", agent, r.idle.Round(time.Second), strings.Join(ids, ","))
	logEvent(ctx, "ws_reclaim", spec.Name, detail)
}
