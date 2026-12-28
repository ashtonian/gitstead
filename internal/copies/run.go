package copies

import (
	"context"
	"errors"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/ctxutil"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/state"
)

// Copy is one working copy: a tracked repo's clone, or a workspace copy.
type Copy struct {
	Name      string // the repo's key, or workspace/agent[/folder]
	Repo      string // the tracked repo's key, "" for a workspace copy
	Workspace string // "" for a tracked repo
	Agent     string
	Path      string
}

// job is what a run is to do to one copy.
type job struct {
	Copy

	backup        *gitops.BackupConfig // nil skips the backup
	backupTimeout time.Duration        // bounds the backup and the status read
	fetch         bool
	// update fast-forwards the clone after a successful fetch (sync.update).
	update bool
	// refresh is the path of the repo's clone a workspace clone is brought
	// up to date from, without the network, in place of a fetch.
	refresh string
	sshKey  string
	sync    config.SyncConfig // fetch retries; timeout_per_repo bounds the fetch and the offsite push
	offsite *offsiteSpec      // nil keeps everything local
	// maintain clears the copy's old temporary packs and runs git's
	// maintenance after everything else; nil skips it.
	maintain *config.MaintenanceConfig
}

// Outcome is what a run did to one copy.
type Outcome struct {
	Copy
	// Backup is nil when the copy wasn't backed up.
	Backup    *gitops.BackupResult
	BackupErr error
	Fetched   bool // a fetch was attempted
	FetchErr  error
	// Updated reports a fast-forward; UpdateSkipped why there was none when
	// the clone was behind.
	Updated       bool
	UpdateSkipped string
	UpdateErr     error
	// Offsite is what the offsite push left, nil when it didn't run;
	// OffsitePlan is what it did, or would do on a dry run.
	Offsite     *gitops.OffsiteRecord
	OffsitePlan gitops.OffsitePlan
	OffsiteErr  error
	// OffsiteSubs is what taking each checked-out submodule offsite did, by
	// path; nil when they weren't listed.
	OffsiteSubs map[string]OffsitePush
	// Upkeep is what maintenance did; UpkeepSkipped why it left the copy
	// alone.
	Upkeep        gitops.MaintainResult
	UpkeepSkipped string
	UpkeepErr     error

	job    job
	status *gitops.RepoStatus
	at     time.Time
}

// run does each job, at most concurrency at a time. It holds no lock: the
// outcomes are recorded afterwards with Record.
func (s *Service) run(ctx context.Context, jobs []job) []Outcome {
	outcomes := make([]Outcome, len(jobs))
	var g errgroup.Group
	g.SetLimit(max(s.cfg.Concurrency, 1))
	for i, j := range jobs {
		g.Go(func() error {
			outcomes[i] = s.runOne(ctx, j)
			return nil
		})
	}
	_ = g.Wait()
	return outcomes
}

func (s *Service) runOne(ctx context.Context, j job) Outcome {
	o := Outcome{Copy: j.Copy, job: j}
	// Back up first, on its own deadline, so a slow fetch can't starve it.
	if j.backup != nil {
		bctx, cancel := ctxutil.WithTimeout(ctx, j.backupTimeout)
		o.Backup, o.BackupErr = gitops.Backup(bctx, j.Path, *j.backup)
		o.BackupErr = ctxutil.TimedOut(bctx, o.BackupErr, "backup", j.backupTimeout, "sync.backup_timeout")
		cancel()
		if o.Backup != nil && o.Backup.Dirty() {
			s.logger.Debug("backup", "copy", j.Name, "outcome", o.Backup.Outcome.String(), "id", o.Backup.ID)
		}
		if o.Backup != nil && len(o.Backup.Skipped) > 0 {
			s.logger.Warn("untracked paths left out of backup", "copy", j.Name, "count", len(o.Backup.Skipped), "paths", SkippedSummary(o.Backup.Skipped))
		}
	}
	switch {
	case j.fetch:
		fctx, cancel := ctxutil.WithTimeout(ctx, j.sync.TimeoutPerRepo)
		o.Fetched, o.FetchErr = true, fetchWithRetry(fctx, gitops.Fetch, j.Path, j.sshKey, j.sync)
		o.FetchErr = ctxutil.TimedOut(fctx, o.FetchErr, "fetch", j.sync.TimeoutPerRepo, "sync.timeout_per_repo")
		o.FetchErr = s.abandonedLock(fctx, j, o.FetchErr)
		cancel()
		if j.update && o.FetchErr == nil {
			uctx, done := ctxutil.WithTimeout(ctx, j.sync.TimeoutPerRepo)
			o.Updated, o.UpdateSkipped, o.UpdateErr = gitops.FastForward(uctx, j.Path)
			o.UpdateErr = ctxutil.TimedOut(uctx, o.UpdateErr, "fast-forward", j.sync.TimeoutPerRepo, "sync.timeout_per_repo")
			done()
		}
	case j.refresh != "":
		fctx, cancel := ctxutil.WithTimeout(ctx, j.sync.TimeoutPerRepo)
		o.Fetched, o.FetchErr = true, gitops.RefreshFromSource(fctx, j.Path, j.refresh)
		o.FetchErr = ctxutil.TimedOut(fctx, o.FetchErr, "refresh from the repo's clone", j.sync.TimeoutPerRepo, "sync.timeout_per_repo")
		cancel()
	}
	// Offsite after the fetch, which tells which commits a remote already has.
	if j.offsite != nil {
		octx, cancel := ctxutil.WithTimeout(ctx, j.sync.TimeoutPerRepo)
		o.pushOffsite(octx, j)
		o.OffsiteErr = ctxutil.TimedOut(octx, o.OffsiteErr, "offsite push", j.sync.TimeoutPerRepo, "sync.timeout_per_repo")
		cancel()
	}
	if j.maintain != nil {
		o.Upkeep, o.UpkeepSkipped, o.UpkeepErr = upkeep(ctx, j.Path, *j.maintain, false)
		if o.Upkeep.Bytes > 0 {
			s.logger.Info("removed temporary packs", "copy", j.Name, "count", len(o.Upkeep.Removed), "bytes", o.Upkeep.Bytes)
		}
	}
	if j.Repo != "" {
		sctx, cancel := ctxutil.WithTimeout(ctx, j.backupTimeout)
		rs, err := gitops.GetStatus(sctx, j.Path)
		if err == nil {
			o.status = rs
		}
		cancel()
	}
	o.at = s.now()
	return o
}

// abandonedLock turns a fetch passed over for git's lock (gitops.ErrLocked)
// into a failure once the lock is one no git command holds any more (see
// gitops.AbandonedLock): the next run would pass the copy over again, and
// every run after it. Any other err is returned as it is.
func (s *Service) abandonedLock(ctx context.Context, j job, err error) error {
	if !errors.Is(err, gitops.ErrLocked) {
		return err
	}
	abandoned := gitops.AbandonedLock(ctx, j.Path, j.sync.AbandonedLockAfter, s.now())
	if abandoned != nil {
		return abandoned
	}
	return err
}

// Failures are the copy's failures; a fetch that found git's lock taken is
// not one, it is retried next run.
func (o Outcome) Failures() []error {
	var errs []error
	if o.BackupErr != nil {
		errs = append(errs, o.BackupErr)
	}
	if o.FetchErr != nil && !errors.Is(o.FetchErr, gitops.ErrLocked) {
		errs = append(errs, o.FetchErr)
	}
	if o.OffsiteErr != nil {
		errs = append(errs, o.OffsiteErr)
	}
	if o.UpdateErr != nil {
		errs = append(errs, o.UpdateErr)
	}
	if o.UpkeepErr != nil {
		errs = append(errs, o.UpkeepErr)
	}
	return errs
}

// upkeep is the upkeep of the repo at path, under maintenance.timeout. A
// repo git or another gitstead command is busy in is skipped, with why,
// rather than failed: the next run gets to it.
func upkeep(ctx context.Context, path string, mc config.MaintenanceConfig, dryRun bool) (res gitops.MaintainResult, skipped string, err error) {
	mctx, cancel := ctxutil.WithTimeout(ctx, mc.Timeout)
	defer cancel()
	res, err = gitops.Maintain(mctx, path, gitops.MaintainOptions{TempPackAge: mc.TempPackAge, DryRun: dryRun})
	if errors.Is(err, gitops.ErrBusy) || errors.Is(err, gitops.ErrRepoInUse) {
		skipped = err.Error()
		return res, skipped, nil
	}
	err = ctxutil.TimedOut(mctx, err, "upkeep", mc.Timeout, "maintenance.timeout")
	return res, "", err
}

// Attempted counts the backup, upkeep and fetch the run tried on the copy.
func (o Outcome) Attempted() int {
	attempted := 0
	if o.job.backup != nil {
		attempted++
	}
	if o.job.maintain != nil {
		attempted++
	}
	if o.Fetched {
		attempted++
	}
	return attempted
}

// Record stores outcomes in st. Run it under the state lock. A copy moved or
// untracked since the run read the state is left alone.
func Record(st *state.State, outcomes []Outcome) {
	for _, o := range outcomes {
		if o.Repo == "" {
			c := st.CopyAt(o.Workspace, o.Agent, o.Path)
			if c != nil {
				if o.job.backup != nil {
					c.RecordBackup(o.saved(), o.BackupErr, o.at)
				}
				o.recordOffsite(&c.OffsiteStatus)
				standing := c.LastBackupError != "" || c.LastOffsiteError != ""
				c.RecordRun(failureSummary(o.Failures()), standing, o.at)
			}
			continue
		}
		repo := st.Repos[o.Repo]
		if repo != nil && repo.LocalPath == o.Path {
			o.recordRepo(repo)
		}
	}
}

func (o Outcome) recordRepo(repo *state.RepoState) {
	if o.job.backup != nil {
		repo.RecordBackup(o.saved(), o.BackupErr, o.at)
	}
	o.recordOffsite(&repo.OffsiteStatus)
	if o.Fetched {
		switch {
		case o.FetchErr == nil:
			repo.LastFetch, repo.LastFetchError = o.at, ""
		case errors.Is(o.FetchErr, gitops.ErrLocked):
		default:
			repo.LastFetchError = o.FetchErr.Error()
		}
	}
	if o.status != nil {
		repo.CurrentBranch = o.status.CurrentBranch
	}
	// A failing fetch shows until a fetch succeeds; stale is discovery's call.
	switch {
	case repo.Status == "stale":
	case repo.LastFetchError != "":
		repo.Status = "error"
	case o.status != nil:
		repo.Status = o.status.StatusString()
	}
	standing := repo.LastFetchError != "" || repo.LastBackupError != "" || repo.LastOffsiteError != ""
	repo.RecordRun(failureSummary(o.Failures()), standing, o.at)
}

// saved reports that a backup holds the copy's current state.
func (o Outcome) saved() bool {
	saved := o.Backup != nil && o.Backup.ID != ""
	return saved
}

// repoJob is the job for a tracked repo, backing up when backup is set.
func (s *Service) repoJob(key string, repo *state.RepoState, backup *gitops.BackupConfig) job {
	repoCfg := s.cfg.ResolveForRepo(key)
	made := job{
		Copy:   Copy{Name: key, Repo: key, Path: repo.LocalPath},
		backup: backup, backupTimeout: repoCfg.Sync.BackupTimeout,
		sshKey: s.cfg.ResolveSSHKey(key, repo.DiscoveredBy), sync: repoCfg.Sync,
	}
	return made
}

type fetchFunc func(ctx context.Context, repoPath, sshKey string) error

// fetchWithRetry runs fetch on the repo at repoPath, and again as cfg allows
// when it fails.
func fetchWithRetry(ctx context.Context, fetch fetchFunc, repoPath, sshKey string, cfg config.SyncConfig) error {
	var lastErr error
	for attempt := 0; attempt <= max(cfg.Retries, 0); attempt++ {
		if attempt > 0 {
			backoff := cfg.RetryBackoff * time.Duration(1<<uint(attempt-1))
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				interrupted := ctx.Err()
				return interrupted
			}
		}
		lastErr = fetch(ctx, repoPath, sshKey)
		if lastErr == nil {
			return nil
		}
		// A lock is transient; don't burn retries waiting on another process.
		if errors.Is(lastErr, gitops.ErrLocked) {
			return lastErr
		}
	}
	return lastErr
}
