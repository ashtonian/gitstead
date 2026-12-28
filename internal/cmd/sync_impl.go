package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/discovery"
	"github.com/ashtonian/gitstead/internal/filelock"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/logfile"
	"github.com/ashtonian/gitstead/internal/notify"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

func (c *SyncCmd) Run(ctx context.Context, rt *Runtime) error {
	rt.verifyMuxyProjects = true
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	sel := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}
	pass, err := sel.Predicate(cfg)
	if err != nil {
		return err
	}

	// Syncs don't overlap; a scheduled one that finds another running is
	// routine. Other commands only wait on the state lock, which this run
	// takes just long enough to record each change.
	release, err := st.RunLock(ctx, "sync")
	if err != nil {
		if !errors.Is(err, filelock.ErrLocked) {
			return err
		}
		if !rt.Quiet {
			fmt.Fprintln(rt.Err, "Another sync is running, skipping.")
		}
		err = rt.finish(map[string]string{"skipped": "another sync is running"}, nil)
		return err
	}
	defer release()
	reloadErr := st.Reload()
	if reloadErr != nil {
		err = fmt.Errorf("reloading state: %w", reloadErr)
		return err
	}

	log := rt.Logger(ctx)
	rotateScheduleLogs(st, rt.Getenv(scheduler.LogEnv), log)
	pruneHookLogs(rt, cfg, st, log)
	var failures []syncError
	tried := 0
	var doc syncJSON

	// Discover, then bring repos in line with config as far as reconcile.auto
	// allows. Without discovery only hand-added repos can be judged.
	scope := reconcile.Scope{}
	var results []discovery.DiscoverResult
	if cfg.Sync.AutoDiscover && !c.NoDiscover {
		if !rt.Quiet {
			fmt.Fprintln(rt.Out, "Discovering repos (auto-discover enabled)...")
		}
		results, scope.Discovered, err = discovery.RunDiscovery(ctx, cfg, "", c.Tag)
		if err != nil {
			log.Warn("auto-discovery failed", "error", err)
		} else {
			scope.Rules = discovery.StaleScopeOf(results, "", c.Tag)
		}
		for _, r := range results {
			for _, why := range r.Incomplete {
				log.Warn("discovery incomplete; the rule's repos are not judged stale", "rule", r.Rule, "reason", why)
			}
		}
	}
	planned := rt.repoPlanner(cfg, st).Compute(ctx, cfg, st, scope)
	applied := applyAuto(ctx, rt, cfg, st, planned, plan.AutoFilter(cfg.Reconcile.Auto))
	changeErrs, changesTried := applied.Errors(), applied.Attempted()

	// Judge staleness only if every rule succeeded. On a partial failure the
	// discovered set is incomplete, and marking the missing repos stale (or
	// deleting them under remove_and_delete) would be destructive on a
	// transient provider outage.
	if scope.Discovered != nil {
		if discovery.AnyFailed(results) {
			log.Warn("skipping stale detection: one or more discovery rules failed")
		} else {
			cleanup := staleCleanup(ctx, rt, cfg, st)
			outcome, staleErr := cleanup.Run(ctx, st, discoveredKeys(scope.Discovered), scope.Rules)
			tried++
			if staleErr != nil {
				failures = append(failures, syncError{repo: "stale cleanup", err: staleErr})
			}
			doc.Stale = &staleJSON{NewlyStale: outcome.NewlyStale, Reapable: outcome.Reapable, Reaped: outcome.Reaped}
			for _, key := range slices.Sorted(maps.Keys(outcome.Kept)) {
				doc.Stale.Kept = append(doc.Stale.Kept, targetError{key, outcome.Kept[key].Error()})
			}
			if outcome.Reaped > 0 {
				log.Info("cleaned up stale repos", "count", outcome.Reaped, "policy", cfg.Cleanup.Policy)
			}
			for _, key := range slices.Sorted(maps.Keys(outcome.Kept)) {
				tried++
				failures = append(failures, syncError{repo: key, err: fmt.Errorf("stale cleanup kept its files: %w", outcome.Kept[key])})
			}
		}
	}

	synced, err := rt.copies(ctx, cfg, st).Sync(ctx, copies.SyncOptions{
		Selection: sel, Force: c.Force, NoBackup: c.NoBackup, NoFetch: c.NoFetch, NoMaintain: c.NoMaintain,
	})
	if err != nil {
		return err
	}
	outcomes, skippedRecent := synced.Outcomes, synced.SkippedRecent
	err = st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
		copies.Record(st, outcomes)
		forgetFleets(cfg, st)
		st.LastSync = rt.Now()
		return nil
	})
	if err != nil {
		err = fmt.Errorf("recording the sync: %w", err)
		return err
	}

	// Archive retention, once this run's backups and archives are recorded.
	if cfg.Backup.ArchiveRetention > 0 {
		pruned, err := pruneArchives(ctx, rt, cfg, st, rt.Now(), false)
		doc.Archives = &pruned
		tried += len(pruned.Deleted) + len(pruned.Failed)
		for _, f := range pruned.Failed {
			failures = append(failures, syncError{repo: f.Target, err: fmt.Errorf("pruning archive: %s", f.Error)})
		}
		if err != nil {
			tried++
			failures = append(failures, syncError{repo: "archives", err: err})
		}
		if len(pruned.Deleted) > 0 {
			log.Info("pruned archives", "count", len(pruned.Deleted), "bytes", pruned.Bytes, "retention", cfg.Backup.ArchiveRetention)
		}
	}

	// Workspaces shrink once this run has fetched: whether a replica holds
	// work is asked of its remote.
	if !c.NoFetch {
		retired, kept := shrinkWorkspaces(ctx, rt, cfg, st, rt.Now())
		doc.RetiredReplicas = retired
		tried += len(retired) + len(kept)
		for _, k := range kept {
			failures = append(failures, syncError{repo: k.label, err: fmt.Errorf("retiring the idle replica: %w", k.err)})
		}
		if len(retired) > 0 {
			log.Info("retired idle replicas", "replicas", retired)
		}
	}

	// Where the requests ws publish opened stand. One that can't be read
	// keeps what was last read of it, and is no reason for the sync to fail.
	if !c.NoFetch {
		requests, requestsErr := refreshRequests(ctx, rt, cfg, st, c.requestsDue(cfg, st, pass, rt.Now()))
		if requestsErr != nil {
			return requestsErr
		}
		for _, r := range requests {
			entry := requestJSON{Copy: r.label, PR: r.url}
			if r.err != nil {
				log.Warn("reading a request", "copy", r.label, "url", r.url, "error", r.err)
				entry.Error = r.err.Error()
			} else {
				status := r.status
				entry.Request = &status
			}
			doc.Requests = append(doc.Requests, entry)
		}
	}

	// Mirrors after fetches, which a slow mirror mustn't hold up.
	mirrored := 0
	if !c.NoFetch {
		jobs, _ := mirrorJobs(cfg, st, pass, c.Force, rt.Now)
		mirrors := runMirrors(ctx, jobs, cfg.Concurrency)
		doc.Mirrors = mirrorsJSON(mirrors)
		recordMirrorsErr := recordMirrors(ctx, cfg, st, mirrors)
		if recordMirrorsErr != nil {
			recordingMirrorsErr := fmt.Errorf("recording mirrors: %w", recordMirrorsErr)
			return recordingMirrorsErr
		}
		for _, o := range mirrors {
			tried++
			if o.err != nil {
				failures = append(failures, syncError{repo: o.job.key, err: fmt.Errorf("mirror: %w", o.err)})
			} else {
				mirrored++
			}
		}
	}

	fetched, skippedLocked, backedUp, updated, maintained := 0, 0, 0, 0, 0
	var tempPackBytes int64
	for _, o := range outcomes {
		tried += o.Attempted()
		if o.Upkeep.Maintained {
			maintained++
		}
		tempPackBytes += o.Upkeep.Bytes
		switch {
		case o.Fetched && o.FetchErr == nil:
			fetched++
		case errors.Is(o.FetchErr, gitops.ErrLocked):
			skippedLocked++
		}
		if o.Backup != nil && o.Backup.Outcome == gitops.BackupSaved {
			backedUp++
		}
		if o.Updated {
			updated++
		}
		if o.UpdateSkipped != "" {
			log.Info("not fast-forwarded", "repo", o.Name, "reason", o.UpdateSkipped)
		}
		for _, err := range o.Failures() {
			failures = append(failures, syncError{repo: o.Name, err: err, tracked: o.Repo})
		}
	}

	if cfg.Notify.Enabled {
		notifySync(ctx, cfg.Notify, st, failures, fetched, backedUp, doc.Stale)
	}
	pruned := 0
	if doc.Archives != nil {
		pruned = len(doc.Archives.Deleted)
	}
	rt.journal(ctx).Record(ctx, "sync", "", fmt.Sprintf("fetched=%d backed_up=%d mirrored=%d failed=%d skipped_recent=%d skipped_locked=%d maintained=%d temp_pack_bytes=%d archives_pruned=%d replicas_retired=%d",
		fetched, backedUp, mirrored, len(failures), skippedRecent, skippedLocked, maintained, tempPackBytes, pruned, len(doc.RetiredReplicas)))
	if !rt.Quiet {
		fmt.Fprintf(rt.Out, "Synced: %d fetched, %d skipped (recent), %d skipped (locked), %d failed, %d backed up",
			fetched, skippedRecent, skippedLocked, len(failures), backedUp)
		if updated > 0 {
			fmt.Fprintf(rt.Out, ", %d fast-forwarded", updated)
		}
		if mirrored > 0 {
			fmt.Fprintf(rt.Out, ", %d mirrored", mirrored)
		}
		if tempPackBytes > 0 {
			fmt.Fprintf(rt.Out, ", %s of temporary packs removed", human.Bytes(tempPackBytes))
		}
		if pruned > 0 {
			fmt.Fprintf(rt.Out, ", %d archives pruned (%s)", pruned, human.Bytes(doc.Archives.Bytes))
		}
		if len(doc.RetiredReplicas) > 0 {
			replicas := human.Plural(len(doc.RetiredReplicas), "idle replica", "idle replicas")
			fmt.Fprintf(rt.Out, ", %d %s retired (%s)", len(doc.RetiredReplicas), replicas, strings.Join(doc.RetiredReplicas, ", "))
		}
		fmt.Fprintln(rt.Out)
	}
	for _, e := range failures {
		fmt.Fprintf(rt.Err, "  %s: %v%s\n", e.repo, e.err, streakNote(st, e.tracked))
	}
	doc.Changes, doc.Copies = rt.changes, copiesJSON(outcomes)
	doc.Fetched, doc.SkippedRecent, doc.SkippedLocked, doc.BackedUp, doc.Mirrored = fetched, skippedRecent, skippedLocked, backedUp, mirrored
	doc.Updated, doc.Maintained, doc.TempPackBytes = updated, maintained, tempPackBytes
	for _, e := range failures {
		doc.Failures = append(doc.Failures, targetError{e.repo, e.err.Error()})
	}
	errs := changeErrs
	for _, e := range failures {
		errs = append(errs, e.err)
	}
	finishErr := rt.finish(doc, outcomeOf(errs, tried+changesTried, "sync operations failed"))
	return finishErr
}

// syncJSON is what sync --json prints.
type syncJSON struct {
	Changes       changesJSON  `json:"changes"`
	Stale         *staleJSON   `json:"stale,omitempty"`
	Copies        []copyJSON   `json:"copies"`
	Mirrors       []mirrorJSON `json:"mirrors,omitempty"`
	Fetched       int          `json:"fetched"`
	Updated       int          `json:"updated"`
	SkippedRecent int          `json:"skipped_recent"`
	SkippedLocked int          `json:"skipped_locked"`
	BackedUp      int          `json:"backed_up"`
	Mirrored      int          `json:"mirrored"`
	// Maintained counts the copies git's maintenance ran in;
	// TempPackBytes is what removing their old temporary packs freed.
	Maintained    int   `json:"maintained"`
	TempPackBytes int64 `json:"temp_pack_bytes"`
	// Archives is what archive retention deleted; nil when it is off.
	Archives *archivePrune `json:"archives,omitempty"`
	// RetiredReplicas are the replicas made past their workspaces' agents
	// that this run retired, vacant for shrink_after: workspace/agent.
	RetiredReplicas []string `json:"retired_replicas,omitempty"`
	// Requests are the requests of workspace copies whose state this run read.
	Requests []requestJSON `json:"requests,omitempty"`
	Failures []targetError `json:"failures,omitempty"`
}

// requestJSON is what reading one copy's request gave.
type requestJSON struct {
	Copy    string               `json:"copy"`
	PR      string               `json:"pr"`
	Request *state.RequestStatus `json:"request,omitempty"`
	Error   string               `json:"error,omitempty"`
}

type syncError struct {
	repo string
	err  error
	// tracked is the tracked repo's key when the failure is of its sync,
	// backup or offsite push, which state counts run after run.
	tracked string
}

// streakNote says, for a failure's line, that tracked repo key has failed
// more runs than this one; "" when it hasn't, or key is "".
func streakNote(st *state.State, key string) string {
	repo := st.Repos[key]
	if repo == nil || repo.FailedRuns < 2 {
		return ""
	}
	since := repo.FailingSince.Local().Format("2006-01-02 15:04")
	note := fmt.Sprintf(" (failed %d runs in a row, since %s)", repo.FailedRuns, since)
	return note
}

// rotateScheduleLogs moves a background sync's output aside once it has
// grown past its bound. launchd and cron append to that file and never trim
// it, so the sync they run bounds it: the one its schedule names in
// scheduler.LogEnv (this run's, if it is one), the default file, which a
// schedule another tool installed without naming its file usually writes,
// and each recorded schedule's, installed before schedules named theirs.
func rotateScheduleLogs(st *state.State, current string, log *slog.Logger) {
	var paths []string
	add := func(p string) {
		if p != "" && !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	add(current)
	add(config.DefaultScheduleLogPath())
	for _, name := range slices.Sorted(maps.Keys(st.Schedules)) {
		add(st.Schedules[name].LogPath)
	}
	for _, p := range paths {
		rotated, err := logfile.Rotate(p, logfile.MaxBytes)
		switch {
		case err != nil:
			log.Warn("rotating the background sync's log", "path", p, "error", err)
		case rotated:
			log.Info("rotated the background sync's log", "path", p, "older", logfile.Rotated(p))
		}
	}
}

// forgetFleets drops what opening left of a fleet that can't be opened
// again: one that is no longer in config, or the one ws open keeps for a
// workspace that is gone. Nothing else removes such a record, and while it
// stays the Muxy projects it names count as in use, so no other fleet's open
// prunes them.
func forgetFleets(cfg *config.Config, st *state.State) {
	openable := make(map[string]bool)
	for i := range cfg.Fleets {
		fleet := &cfg.Fleets[i]
		for _, part := range fleet.Parts() {
			name := fleet.PlanName(part)
			openable[name] = true
		}
	}
	for name := range st.Workspaces {
		openable[name] = true
	}
	for name := range st.Fleets {
		if !openable[name] {
			delete(st.Fleets, name)
		}
	}
}

// pruneHookLogs removes the hook logs of checkouts state doesn't record,
// once they are hook.OrphanRetention old: nothing else removes a log when
// its repo stops being tracked or its replica is removed, so the sync
// bounds them as it does the background sync's log.
func pruneHookLogs(rt *Runtime, cfg *config.Config, st *state.State, log *slog.Logger) {
	runner := rt.hookRunner(cfg, st, nil)
	names := hookLogNames(st)
	before := rt.Now().Add(-hook.OrphanRetention)
	removed, err := runner.Prune(names, before)
	if err != nil {
		log.Warn("pruning hook logs", "dir", runner.LogDir, "error", err)
	}
	if removed > 0 {
		log.Info("pruned hook logs", "dir", runner.LogDir, "count", removed)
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

// notifySync sends the notifications notify asks for of a sync: its
// failures, naming what failed and what has failed longest (see
// failureNote), the repos it found gone upstream, and its summary.
func notifySync(ctx context.Context, n config.NotifyConfig, st *state.State, failures []syncError, fetched, backedUp int, stale *staleJSON) {
	send := func(title, msg string) { notify.Send(ctx, n.Timeout, title, msg) }
	failed := len(failures)
	if n.OnError && failed > 0 {
		labels := make([]string, 0, failed)
		for _, f := range failures {
			labels = append(labels, f.repo)
		}
		note := failureNote(labels, failingCopies(st))
		send("gitstead sync errors", note)
	}
	if n.OnStale && stale != nil && stale.NewlyStale > 0 {
		send("gitstead: repos gone upstream", fmt.Sprintf("%d repos are no longer found upstream and are marked stale; gitstead status --stale lists them", stale.NewlyStale))
	}
	if n.OnCompletion {
		send("gitstead sync done", fmt.Sprintf("%d fetched, %d backed up, %d failed", fetched, backedUp, failed))
	}
}
