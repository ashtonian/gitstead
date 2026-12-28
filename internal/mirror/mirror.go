package mirror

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
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
)

// Service keeps the mirrors of the repos st tracks as cfg asks.
type Service struct {
	cfg     *config.Config
	st      *state.State
	journal *oplog.Journal
	now     func() time.Time
}

// New returns a Service for the repos of cfg and st. journal gets each run
// made on demand; now says when a mirror was updated and which are due.
func New(cfg *config.Config, st *state.State, journal *oplog.Journal, now func() time.Time) *Service {
	service := &Service{cfg: cfg, st: st, journal: journal, now: now}
	return service
}

// Outcome is what a run did to one repo's mirror.
type Outcome struct {
	Repo string // the repo's key
	Path string
	// Created reports a mirror that was made, not updated.
	Created bool
	Err     error
}

// Result is what a run did. SkippedRecent counts the selected mirrors left
// alone, updated within mirror.interval.
type Result struct {
	Outcomes      []Outcome
	SkippedRecent int
}

// Failed counts the mirrors that could not be made or updated.
func (r Result) Failed() int {
	failed := 0
	for _, o := range r.Outcomes {
		if o.Err != nil {
			failed++
		}
	}
	return failed
}

// Mirror is Refresh on demand: what it did goes in the operation log, unless
// no repo sel covers is to be mirrored.
func (s *Service) Mirror(ctx context.Context, sel reconcile.Selection, force bool) (Result, error) {
	result, err := s.Refresh(ctx, sel, force)
	if err != nil {
		return Result{}, err
	}
	if len(result.Outcomes) == 0 && result.SkippedRecent == 0 {
		return result, nil
	}
	failed := result.Failed()
	detail := fmt.Sprintf("updated=%d failed=%d skipped_recent=%d", len(result.Outcomes)-failed, failed, result.SkippedRecent)
	s.journal.Record(ctx, "mirror", "", detail)
	return result, nil
}

// Refresh makes or updates the mirrors due of the repos sel covers, all of
// them with force, and records how that went.
func (s *Service) Refresh(ctx context.Context, sel reconcile.Selection, force bool) (Result, error) {
	pass, err := sel.Predicate(s.cfg)
	if err != nil {
		return Result{}, err
	}
	jobs, recent := s.jobs(pass, force)
	outcomes := s.run(ctx, jobs)
	err = s.record(ctx, outcomes)
	if err != nil {
		return Result{}, err
	}
	result := Result{Outcomes: outcomes, SkippedRecent: recent}
	return result, nil
}

// job is one repo's mirror to make or update.
type job struct {
	key, url string
	// path is where config puts the mirror; from is where it was, when the
	// repo has been renamed since.
	path, from string
	opts       gitops.MirrorOptions
	timeout    time.Duration
}

// jobs lists the mirrors due: of each selected repo mirroring is on for, last
// updated more than mirror.interval ago or failing (any, with force). A stale
// repo's upstream is gone, so its mirror is left as it was.
func (s *Service) jobs(pass func(string, *state.RepoState) bool, force bool) (due []job, recent int) {
	for _, key := range slices.Sorted(maps.Keys(s.st.Repos)) {
		repo := s.st.Repos[key]
		m := s.cfg.MirrorFor(key, repo.DiscoveredBy)
		if !m.Enabled || !pass(key, repo) || repo.CloneURL == "" || repo.Status == "stale" {
			continue
		}
		if !force && repo.LastMirrorError == "" && !repo.LastMirror.IsZero() && s.now().Sub(repo.LastMirror) < s.cfg.Mirror.Interval {
			recent++
			continue
		}
		j := job{
			key: key, url: repo.CloneURL, path: s.cfg.MirrorPath(key), from: repo.MirrorPath,
			opts: gitops.MirrorOptions{LFS: m.LFS, KeepRewritten: s.cfg.Mirror.KeepRewritten, Now: s.now}, timeout: s.cfg.Sync.CloneTimeout,
		}
		if !repourl.IsHTTP(repo.CloneURL) {
			j.opts.SSHKey = s.cfg.ResolveSSHKey(key, repo.DiscoveredBy)
		}
		due = append(due, j)
	}
	return due, recent
}

// run runs the jobs, at most concurrency at once.
func (s *Service) run(ctx context.Context, jobs []job) []Outcome {
	outcomes := make([]Outcome, len(jobs))
	var g errgroup.Group
	g.SetLimit(max(s.cfg.Concurrency, 1))
	for i, j := range jobs {
		g.Go(func() error {
			outcomes[i] = runOne(ctx, j)
			return nil
		})
	}
	_ = g.Wait()
	return outcomes
}

func runOne(ctx context.Context, j job) Outcome {
	o := Outcome{Repo: j.key, Path: j.path}
	// A repo renamed since keeps its mirror, moved to its new name. A move
	// that went through but not cleanly is reported once the mirror is run.
	var moveErr error
	if j.from != "" && j.from != j.path && exists(j.from) && !exists(j.path) {
		err := pathutil.Move(j.from, j.path)
		if err != nil {
			moveErr = fmt.Errorf("moving its mirror from %s: %w", j.from, err)
			moved := (*pathutil.MovedError)(nil)
			if !errors.As(err, &moved) {
				o.Err = moveErr
				return o
			}
		}
	}
	mctx, cancel := ctxutil.WithTimeout(ctx, j.timeout)
	defer cancel()
	created, err := gitops.Mirror(mctx, j.url, j.path, j.opts)
	o.Created = created
	o.Err = errors.Join(moveErr, ctxutil.TimedOut(mctx, err, "mirror", j.timeout, "sync.clone_timeout"))
	return o
}

// record saves what the mirror runs did.
func (s *Service) record(ctx context.Context, outcomes []Outcome) error {
	if len(outcomes) == 0 {
		return nil
	}
	err := s.st.Update(ctx, s.cfg.LockTimeout, func(st *state.State) error {
		for _, o := range outcomes {
			repo := st.Repos[o.Repo]
			if repo == nil {
				continue
			}
			if exists(o.Path) {
				repo.MirrorPath = o.Path
			}
			if o.Err != nil {
				repo.LastMirrorError = o.Err.Error()
				continue
			}
			repo.LastMirror, repo.LastMirrorError = s.now(), ""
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
