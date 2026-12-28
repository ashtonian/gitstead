package cmd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/ctxutil"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
)

// MirrorCmd makes or updates the mirrors of the repos mirroring is on for.
type MirrorCmd struct {
	Repos string `help:"Only repos matching this glob." predictor:"repo"`
	Tag   string `help:"Only repos with this tag." predictor:"tag"`
	Set   string `help:"Only repos in this named set (from config 'sets:')." predictor:"set"`
	Force bool   `help:"Update every selected mirror, however recently it was."`
}

func (c *MirrorCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	pass, err := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}.Predicate(cfg)
	if err != nil {
		return err
	}
	jobs, recent := mirrorJobs(cfg, st, pass, c.Force, rt.Now)
	if len(jobs) == 0 && recent == 0 {
		fmt.Fprintln(rt.Out, "No repo to mirror: turn mirror.enabled on, or mirror some with accounts[].mirror or overrides[].mirror.")
		err = rt.finish(map[string]any{"mirrors": []mirrorJSON{}, "skipped_recent": 0}, nil)
		return err
	}
	outcomes := runMirrors(ctx, jobs, cfg.Concurrency)
	err = recordMirrors(ctx, cfg, st, outcomes)
	if err != nil {
		return err
	}
	failed := 0
	for _, o := range outcomes {
		switch {
		case o.err != nil:
			failed++
			fmt.Fprintf(rt.Err, "  x %s: %v\n", o.job.key, o.err)
		case !rt.Quiet && o.created:
			fmt.Fprintf(rt.Out, "  + %s: mirrored at %s\n", o.job.key, rt.tildify(o.job.path))
		case !rt.Quiet:
			fmt.Fprintf(rt.Out, "  ~ %s: updated\n", o.job.key)
		}
	}
	if !rt.Quiet {
		fmt.Fprintf(rt.Out, "Mirrors: %d updated, %d skipped (within mirror.interval; --force updates them), %d failed\n", len(outcomes)-failed, recent, failed)
	}
	rt.journal(ctx).Record(ctx, "mirror", "", fmt.Sprintf("updated=%d failed=%d skipped_recent=%d", len(outcomes)-failed, failed, recent))
	err = rt.finish(map[string]any{"mirrors": mirrorsJSON(outcomes), "skipped_recent": recent},
		outcome(failed, len(outcomes), "mirrors failed"))
	return err
}

// mirrorJob is one repo's mirror to make or update.
type mirrorJob struct {
	key, url string
	// path is where config puts the mirror; from is where it was, when the
	// repo has been renamed since.
	path, from string
	opts       gitops.MirrorOptions
	timeout    time.Duration
}

type mirrorOutcome struct {
	job     mirrorJob
	created bool
	err     error
}

// mirrorJobs lists the mirrors due: of each selected repo mirroring is on
// for, last updated more than mirror.interval ago or failing (any, with
// force). A stale repo's upstream is gone, so its mirror is left as it was.
func mirrorJobs(cfg *config.Config, st *state.State, pass func(string, *state.RepoState) bool, force bool, now func() time.Time) (jobs []mirrorJob, recent int) {
	for _, key := range slices.Sorted(maps.Keys(st.Repos)) {
		repo := st.Repos[key]
		m := cfg.MirrorFor(key, repo.DiscoveredBy)
		if !m.Enabled || !pass(key, repo) || repo.CloneURL == "" || repo.Status == "stale" {
			continue
		}
		if !force && repo.LastMirrorError == "" && !repo.LastMirror.IsZero() && now().Sub(repo.LastMirror) < cfg.Mirror.Interval {
			recent++
			continue
		}
		job := mirrorJob{
			key: key, url: repo.CloneURL, path: cfg.MirrorPath(key), from: repo.MirrorPath,
			opts: gitops.MirrorOptions{LFS: m.LFS, KeepRewritten: cfg.Mirror.KeepRewritten, Now: now}, timeout: cfg.Sync.CloneTimeout,
		}
		if !repourl.IsHTTP(repo.CloneURL) {
			job.opts.SSHKey = cfg.ResolveSSHKey(key, repo.DiscoveredBy)
		}
		jobs = append(jobs, job)
	}
	return jobs, recent
}

// runMirrors runs the jobs, limit at once.
func runMirrors(ctx context.Context, jobs []mirrorJob, limit int) []mirrorOutcome {
	outcomes := make([]mirrorOutcome, len(jobs))
	var g errgroup.Group
	g.SetLimit(max(limit, 1))
	for i, job := range jobs {
		g.Go(func() error {
			outcomes[i] = runMirror(ctx, job)
			return nil
		})
	}
	_ = g.Wait()
	return outcomes
}

func runMirror(ctx context.Context, job mirrorJob) mirrorOutcome {
	o := mirrorOutcome{job: job}
	// A repo renamed since keeps its mirror, moved to its new name. A move
	// that went through but not cleanly is reported once the mirror is run.
	var moveErr error
	if job.from != "" && job.from != job.path && exists(job.from) && !exists(job.path) {
		err := pathutil.Move(job.from, job.path)
		if err != nil {
			moveErr = fmt.Errorf("moving its mirror from %s: %w", job.from, err)
			moved := (*pathutil.MovedError)(nil)
			if !errors.As(err, &moved) {
				o.err = moveErr
				return o
			}
		}
	}
	mctx, cancel := ctxutil.WithTimeout(ctx, job.timeout)
	defer cancel()
	o.created, o.err = gitops.Mirror(mctx, job.url, job.path, job.opts)
	o.err = errors.Join(moveErr, ctxutil.TimedOut(mctx, o.err, "mirror", job.timeout, "sync.clone_timeout"))
	return o
}

// recordMirrors saves what the mirror runs did.
func recordMirrors(ctx context.Context, cfg *config.Config, st *state.State, outcomes []mirrorOutcome) error {
	if len(outcomes) == 0 {
		return nil
	}
	err := st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
		for _, o := range outcomes {
			repo := st.Repos[o.job.key]
			if repo == nil {
				continue
			}
			if exists(o.job.path) {
				repo.MirrorPath = o.job.path
			}
			if o.err != nil {
				repo.LastMirrorError = o.err.Error()
				continue
			}
			repo.LastMirror, repo.LastMirrorError = time.Now(), ""
		}
		return nil
	})
	return err
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	found := !errors.Is(err, fs.ErrNotExist)
	return found
}
