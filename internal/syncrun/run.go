package syncrun

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/filelock"
	"github.com/ashtonian/gitstead/internal/fleet"
	"github.com/ashtonian/gitstead/internal/health"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/inventory"
	"github.com/ashtonian/gitstead/internal/notify"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/schedules"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Run syncs what opts cover. What fails for one repo, copy, archive or mirror
// is in the report and no reason to leave the others; an error means the run
// ended there, unannounced and not in the journal.
func (s *Service) Run(ctx context.Context, opts Options, report Reporter) (Report, error) {
	// A selection that can't be read stops the sync before it does anything.
	_, err := opts.Selection.Predicate(s.cfg)
	if err != nil {
		return Report{}, err
	}
	// A scheduled sync that finds another running is routine. Other commands
	// only wait on the state lock, which this run takes just long enough to
	// record each change.
	release, err := s.st.RunLock(ctx, "sync")
	if errors.Is(err, filelock.ErrLocked) {
		skipped := Report{AlreadyRunning: true}
		return skipped, nil
	}
	if err != nil {
		return Report{}, err
	}
	defer release()
	err = s.st.Reload()
	if err != nil {
		err = fmt.Errorf("reloading state: %w", err)
		return Report{}, err
	}
	schedules.RotateLogs(s.st, opts.ScheduleLog, s.log)
	s.pruneHookLogs()

	var done Report
	err = s.refresh(ctx, opts, report, &done)
	if err != nil {
		return Report{}, err
	}
	err = s.syncCopies(ctx, opts, &done)
	if err != nil {
		return Report{}, err
	}
	// Once this run's backups and archives are recorded.
	s.pruneArchives(ctx, &done)
	if !opts.NoFetch {
		// Whether a replica holds work is asked of its remote, so only once
		// this run has fetched.
		s.shrink(ctx, report, &done)
		err = s.readRequests(ctx, opts, &done)
		if err != nil {
			return Report{}, err
		}
		// After the fetches, which a slow mirror mustn't hold up.
		err = s.refreshMirrors(ctx, opts, &done)
		if err != nil {
			return Report{}, err
		}
	}

	done.countCopies()
	for _, o := range done.Copies {
		if o.UpdateSkipped != "" {
			s.log.Info("not fast-forwarded", "repo", o.Name, "reason", o.UpdateSkipped)
		}
	}
	s.announce(ctx, done)
	s.record(ctx, done)
	return done, nil
}

// pruneHookLogs removes the hook logs of checkouts state doesn't record,
// once they are hook.OrphanRetention old: nothing else removes a log when
// its repo stops being tracked or its replica is removed, so the sync
// bounds them as it does the background sync's log.
func (s *Service) pruneHookLogs() {
	names := hookLogNames(s.st)
	before := s.now().Add(-hook.OrphanRetention)
	removed, err := s.hooks.Prune(names, before)
	if err != nil {
		s.log.Warn("pruning hook logs", "dir", s.hooks.LogDir, "error", err)
	}
	if removed > 0 {
		s.log.Info("pruned hook logs", "dir", s.hooks.LogDir, "count", removed)
	}
}

// hookLogNames are the names hooks log under for every checkout st records:
// a repo's key for its clone (reconcile.PostCloneHook), workspace.HookName
// for a copy.
func hookLogNames(st *state.State) []string {
	names := slices.Collect(maps.Keys(st.Repos))
	for _, ws := range st.Workspaces {
		for _, r := range ws.Replicas {
			for _, c := range r.Copies {
				name := workspace.HookName(ws.Name, r.Agent, c.Repo)
				names = append(names, name)
			}
		}
	}
	return names
}

// refresh discovers repos, brings them in line with config as far as
// reconcile.auto allows, and judges what is stale. A provider that can't be
// reached is no reason not to sync the rest.
func (s *Service) refresh(ctx context.Context, opts Options, report Reporter, done *Report) error {
	refresh := inventory.RefreshOptions{
		NoDiscovery: !s.cfg.Sync.AutoDiscover || opts.NoDiscovery, Tag: opts.Selection.Tag, DiscoveryMayFail: true,
		Apply: plan.AutoFilter(s.cfg.Reconcile.Auto), CleanupMayFail: true,
	}
	if !refresh.NoDiscovery {
		report.Discovering()
	}
	refreshed, err := s.inventory.Refresh(ctx, refresh, refreshing{service: s, report: report})
	if err != nil {
		return err
	}
	done.Changes, done.Stale = *refreshed.Applied, refreshed.Stale

	stale := refreshed.Stale
	if stale.RuleFailed {
		s.log.Warn("skipping stale detection: one or more discovery rules failed")
	}
	if !stale.Judged {
		return nil
	}
	done.tried++
	if stale.Err != nil {
		done.fail("stale cleanup", stale.Err)
	}
	if stale.Reaped > 0 {
		s.log.Info("cleaned up stale repos", "count", stale.Reaped, "policy", s.cfg.Cleanup.Policy)
	}
	for _, key := range slices.Sorted(maps.Keys(stale.Kept)) {
		done.tried++
		done.fail(key, fmt.Errorf("stale cleanup kept its files: %w", stale.Kept[key]))
	}
	return nil
}

// refreshing hears what lining up the repos does: what the rules found is
// for the log, what changed for the sync's reporter.
type refreshing struct {
	service *Service
	report  Reporter
}

func (r refreshing) Discovered(d inventory.Discovery) {
	log := r.service.log
	if d.Err != nil {
		log.Warn("auto-discovery failed", "error", d.Err)
	}
	for _, rule := range d.Rules {
		for _, why := range rule.Incomplete {
			log.Warn("discovery incomplete; the rule's repos are not judged stale", "rule", rule.Rule, "reason", why)
		}
	}
}

func (r refreshing) Applied(applied converge.Applied) { r.report.Applied(applied) }

// syncCopies backs up, fetches and maintains the copies, and records the
// outcomes with the time of this sync.
func (s *Service) syncCopies(ctx context.Context, opts Options, done *Report) error {
	synced, err := s.copies.Sync(ctx, copies.SyncOptions{
		Selection: opts.Selection, Force: opts.Force,
		NoBackup: opts.NoBackup, NoFetch: opts.NoFetch, NoMaintain: opts.NoMaintain,
	})
	if err != nil {
		return err
	}
	done.Copies, done.Counts.SkippedRecent = synced.Outcomes, synced.SkippedRecent
	err = s.st.Update(ctx, s.cfg.LockTimeout, func(st *state.State) error {
		copies.Record(st, synced.Outcomes)
		fleet.Forget(s.cfg, st)
		st.LastSync = s.now()
		return nil
	})
	if err != nil {
		err = fmt.Errorf("recording the sync: %w", err)
		return err
	}
	return nil
}

// pruneArchives deletes the archives past their retention, if there is one.
func (s *Service) pruneArchives(ctx context.Context, done *Report) {
	if s.cfg.Backup.ArchiveRetention <= 0 {
		return
	}
	pruned, err := s.archives.Prune(ctx, false)
	done.Archives = &pruned
	done.tried += len(pruned.Deleted) + len(pruned.Failed)
	for _, f := range pruned.Failed {
		done.fail(f.ID, fmt.Errorf("pruning archive: %w", f.Err))
	}
	if err != nil {
		done.tried++
		done.fail("archives", err)
	}
	if len(pruned.Deleted) > 0 {
		s.log.Info("pruned archives", "count", len(pruned.Deleted), "bytes", pruned.Bytes, "retention", s.cfg.Backup.ArchiveRetention)
	}
}

// shrink retires the replicas nobody needs any longer.
func (s *Service) shrink(ctx context.Context, report Reporter, done *Report) {
	retired, kept := s.claims.Shrink(ctx, report)
	done.RetiredReplicas = retired
	done.tried += len(retired) + len(kept)
	for _, k := range kept {
		done.fail(k.Label, fmt.Errorf("retiring the idle replica: %w", k.Err))
	}
	if len(retired) > 0 {
		s.log.Info("retired idle replicas", "replicas", retired)
	}
}

// readRequests reads where the requests ws publish opened stand. One that
// can't be read keeps what was last read of it, and is no reason for the sync
// to fail.
func (s *Service) readRequests(ctx context.Context, opts Options, done *Report) error {
	read, err := s.requests.RefreshDue(ctx, opts.Selection, opts.Force)
	if err != nil {
		return err
	}
	done.Requests = read
	for _, r := range read {
		if r.Err != nil {
			s.log.Warn("reading a request", "copy", r.Label, "url", r.URL, "error", r.Err)
		}
	}
	return nil
}

func (s *Service) refreshMirrors(ctx context.Context, opts Options, done *Report) error {
	refreshed, err := s.mirrors.Refresh(ctx, opts.Selection, opts.Force)
	if err != nil {
		err = fmt.Errorf("recording mirrors: %w", err)
		return err
	}
	done.Mirrors = refreshed.Outcomes
	for _, o := range refreshed.Outcomes {
		done.tried++
		if o.Err != nil {
			done.fail(o.Repo, fmt.Errorf("mirror: %w", o.Err))
			continue
		}
		done.Counts.Mirrored++
	}
	return nil
}

// announce sends the notifications config asks for of a sync: its failures,
// naming what failed and what has failed longest (see health.FailureNote),
// the repos it found gone upstream, and its summary.
func (s *Service) announce(ctx context.Context, done Report) {
	wanted := s.cfg.Notify
	if !wanted.Enabled {
		return
	}
	send := func(title, msg string) { notify.Send(ctx, wanted.Timeout, title, msg) }
	failed := len(done.Failures)
	if wanted.OnError && failed > 0 {
		failing := health.FailingCopies(s.st)
		note := health.FailureNote(done.failedTargets(), failing)
		send("gitstead sync errors", note)
	}
	if wanted.OnStale && done.Stale.Judged && done.Stale.NewlyStale > 0 {
		send("gitstead: repos gone upstream", fmt.Sprintf("%d repos are no longer found upstream and are marked stale; gitstead status --stale lists them", done.Stale.NewlyStale))
	}
	if wanted.OnCompletion {
		send("gitstead sync done", fmt.Sprintf("%d fetched, %d backed up, %d failed", done.Counts.Fetched, done.Counts.BackedUp, failed))
	}
}

func (s *Service) record(ctx context.Context, done Report) {
	n := done.Counts
	pruned := 0
	if done.Archives != nil {
		pruned = len(done.Archives.Deleted)
	}
	detail := fmt.Sprintf("fetched=%d backed_up=%d mirrored=%d failed=%d skipped_recent=%d skipped_locked=%d maintained=%d temp_pack_bytes=%d archives_pruned=%d replicas_retired=%d",
		n.Fetched, n.BackedUp, n.Mirrored, len(done.Failures), n.SkippedRecent, n.SkippedLocked, n.Maintained, n.TempPackBytes, pruned, len(done.RetiredReplicas))
	s.journal.Record(ctx, "sync", "", detail)
}
