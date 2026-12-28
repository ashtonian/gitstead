package claims

import (
	"context"
	"errors"
	"fmt"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/filelock"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Claim takes a replica of workspace name for holder, a run or a
// subagent's claim (see workspace.Pick), and readies it: a new one's copies
// are made, then it starts afresh at its base, freshly fetched. On failure
// nothing stays taken.
//
// A replica can turn out to hold work. A new one comes with its name's last
// agent's: a worktree's branch outlives the worktree. A reused one's commits
// may have been on a remote branch deleted since its last fetch. Such a
// replica is kept, holding the work for its agent to find, and the claim
// goes on to the next. Pick passes over what a pass left holding work, so
// the replicas there are and max_agents bound the passes.
//
// Only replicas holding work as of their last fetch leave it none, and they may
// have landed since: those are fetched and asked once more before it refuses.
//
// So is a replica passed over that can't be readied for a reason of its own,
// such as a lock a crashed git command left in it: it would fail every claim
// for as long as that lasts. What would fail every replica ends the claim,
// as failing to ready a replica just made does.
//
// With still none free, the claim reclaims the replica holding work that
// has been idle longest past reclaim_after (reclaimIdlest), else refuses,
// saying of each held replica how to free it.
func (s *Service) Claim(ctx context.Context, name string, holder agents.Holder, report Reporter) (*workspace.Picked, error) {
	var unready []string
	// fetched is the refusal before the refetch, which the passes after it
	// take for what no fetch changes.
	var fetched *workspace.NoneFreeError
	for {
		err := s.st.Reload() // other commands change it during a pass
		if err != nil {
			return nil, err
		}
		ws := s.st.Workspaces[name]
		if ws == nil {
			err = fmt.Errorf("workspace %q is not created; run 'gitstead ws create %s' first", name, name)
			return nil, err
		}
		spec := workspace.FromState(s.cfg, s.st, ws)
		if spec.Shared() {
			err = fmt.Errorf("every agent of %q works in its one folder, so it has no replica to claim", name)
			return nil, err
		}
		picked, err := workspace.Pick(ctx, spec, ws, s.st.Dir(), holder, unready, fetched)
		var none *workspace.NoneFreeError
		refused := errors.As(err, &none)
		// Only a replica commits alone hold can turn vacant by fetching: with
		// none, another pass would find what this one did.
		if refused && len(none.Freeable) > 0 && fetched == nil {
			fetched = none
			s.refetch(ctx, spec, none.Freeable, report)
			continue
		}
		if refused {
			picked, err = s.reclaimIdlest(ctx, spec, holder, none, report)
			return picked, err
		}
		if err != nil {
			return nil, err
		}
		// Pick inspects the replicas before it, which takes time, too.
		err = s.st.Reload()
		if err != nil {
			picked.Release()
			return nil, err
		}
		if !stillFree(s.st.Workspaces[name], picked) {
			picked.Release()
			continue
		}
		vacant, landed, err := s.ready(ctx, name, picked, false, report)
		report.StartedAfresh(name, picked.Agent, landed)
		if err != nil {
			picked.Release()
			endsClaim := picked.New || failsEveryReplica(ctx, err)
			if endsClaim {
				err = fmt.Errorf("readying %s/%s: %w", name, picked.Agent, err)
				return nil, err
			}
			unready = append(unready, picked.Agent)
			report.PassedOver(name, picked.Agent, err)
			continue
		}
		if vacant {
			return picked, nil
		}
		picked.Release()
		report.HoldsWork(name, picked.Agent, picked.New)
	}
}

// stillFree reports whether ws, read once picked's lease is held, still has its
// replica as Pick found it: there and not being retired, or yet to be made.
func stillFree(ws *state.WorkspaceState, picked *workspace.Picked) bool {
	if ws == nil {
		return false
	}
	r := ws.Replica(picked.Agent)
	if r == nil {
		return picked.New
	}
	free := !picked.New && r.Retiring.IsZero()
	return free
}

// failsEveryReplica reports whether err, from readying a replica under ctx,
// is likely to come back with every other. Submodules that can't be checked
// out are one such, and leave the replica with changes, which hold it: going on
// would do that to the next one too. The ignored files each is given come from
// the same clone, and each cleaned one runs the same hooks.
func failsEveryReplica(ctx context.Context, err error) bool {
	var submodules *gitops.SubmoduleError
	var carry *gitops.CarryError
	var hooks *hook.Error
	everyones := ctx.Err() != nil ||
		errors.Is(err, copies.ErrRepoUnfetched) ||
		errors.Is(err, filelock.ErrLocked) ||
		errors.As(err, &submodules) ||
		errors.As(err, &carry) ||
		errors.As(err, &hooks)
	return everyones
}

// ready makes picked's copies when it is new, fetches its repos and
// starts it afresh, unless it then holds an agent's work (false). A replica
// a claim reclaimed starts afresh whatever its branch brings back: the work
// its last agent left there, which starting afresh archives. It returns the
// archives starting afresh made, recorded already, failing or not.
func (s *Service) ready(ctx context.Context, name string, picked *workspace.Picked, reclaimed bool, report Reporter) (bool, []state.ArchiveEntry, error) {
	if picked.New {
		made, err := s.changes.MakeReplica(ctx, name, picked.Agent)
		report.ReplicaMade(made)
		if err != nil {
			return false, nil, err
		}
	}
	spec := workspace.FromState(s.cfg, s.st, s.st.Workspaces[name])
	err := s.fetch(ctx, spec, picked.Agent)
	if err != nil {
		return false, nil, err
	}
	vacant := reclaimed
	if !reclaimed {
		vacant, err = workspace.Vacant(ctx, spec, picked.Agent)
	}
	if err != nil || !vacant {
		return false, nil, err
	}
	used := !picked.New
	archives, err := s.startAfresh(ctx, spec, picked.Agent, used)
	if err != nil {
		return false, archives, err
	}
	return true, archives, nil
}

// refetchLimit bounds how long a claim about to refuse waits for its fetches
// altogether.
const refetchLimit = 30 * time.Second

// refetch brings up to date what the named agents' replicas know of
// origin -- those Pick found commits alone hold, which that can free, or
// couldn't read (NoneFreeError.Freeable) -- saying which it couldn't: those
// go by what they knew. Fetching one it can't read prunes refs to commits
// the replica doesn't have.
func (s *Service) refetch(ctx context.Context, spec *workspace.Spec, names []string, report Reporter) {
	var targets []workspace.Located
	for _, agent := range names {
		targets = append(targets, workspace.OfAgent(spec.Targets(), agent)...)
	}
	fctx, cancel := context.WithTimeout(ctx, refetchLimit)
	defer cancel()
	results := s.copies.FetchPushed(fctx, spec, targets)
	timedOut := errors.Is(fctx.Err(), context.DeadlineExceeded)
	if timedOut {
		report.FetchTimedOut(spec.Name, refetchLimit)
		return
	}
	for _, r := range results {
		if r.Err != nil {
			report.FetchFailed(r.Path, r.Err)
		}
	}
}

// fetch fetches the copies of agent's replica as a claim does before
// asking whether it holds work, or starting it afresh.
func (s *Service) fetch(ctx context.Context, spec *workspace.Spec, agent string) error {
	targets := workspace.OfAgent(spec.Targets(), agent)
	var errs []error
	for _, r := range s.copies.FetchPushed(ctx, spec, targets) {
		if r.Err != nil {
			errs = append(errs, fmt.Errorf("fetching %s: %w", r.Path, r.Err))
		}
	}
	err := errors.Join(errs...)
	return err
}

// startAfresh puts each copy of agent's replica, fetched, back on the
// agent's branch at its base, records the archives of the commits that
// leaves on no branch -- a vacant replica's are its last agent's landed
// ones -- and forgets the pull request that agent published from it. With
// used, the replica was another agent's: copies whose ignored files are to be
// cleaned are, and get their post_create hooks again. It returns the
// archives failing or not.
func (s *Service) startAfresh(ctx context.Context, spec *workspace.Spec, agent string, used bool) ([]state.ArchiveEntry, error) {
	archives, startErr := spec.StartAfresh(ctx, s.st.Workspaces[spec.Name], agent, s.cfg.Backup.ArchiveDir, used, s.now)
	err := s.update(ctx, func(locked *state.State) error {
		locked.Bury(nil, archives)
		ws := locked.Workspaces[spec.Name]
		if ws == nil || startErr != nil {
			return nil
		}
		r := ws.Replica(agent)
		if r == nil {
			return nil
		}
		for i := range r.Copies {
			r.Copies[i].PR, r.Copies[i].Request, r.Copies[i].Published = "", nil, time.Time{}
		}
		return nil
	})
	err = errors.Join(startErr, err)
	if err != nil || !used {
		return archives, err
	}
	err = s.workspaces.RerunPostCreate(ctx, spec, agent)
	return archives, err
}
