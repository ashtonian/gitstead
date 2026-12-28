package retirement

import (
	"context"
	"log/slog"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Service retires the copies of the workspaces st records. Copies are
// inspected, archived and removed without the state lock, which is taken only
// to record what became of them.
type Service struct {
	cfg     *config.Config
	st      *state.State
	copies  *copies.Service
	journal *oplog.Journal
	logger  *slog.Logger
	now     func() time.Time
}

// New returns a Service for the workspaces of cfg and st. copies fetches a
// copy before it is asked what its remote has, and takes it offsite before it
// is removed. What is retired goes in journal, dated by now.
func New(cfg *config.Config, st *state.State, copies *copies.Service, journal *oplog.Journal, logger *slog.Logger, now func() time.Time) *Service {
	service := &Service{cfg: cfg, st: st, copies: copies, journal: journal, logger: logger, now: now}
	return service
}

// Reporter hears of an agent's copies once they are retired, or kept.
type Reporter interface {
	Retired(r workspace.Retired)
}

// Options are how copies are retired.
type Options struct {
	// Stop ends a running agent's run first, waiting up to StopTimeout for it
	// and as long again for what it started; without it, the agent's copies
	// are kept.
	Stop        bool
	StopTimeout time.Duration
	// Discard deletes unique work, and every ignored file, instead of
	// archiving it.
	Discard bool
}

// Result is what became of the copies asked for, in the order they were taken.
type Result []workspace.Retired

// Kept counts the copies that were left where they are.
func (r Result) Kept() int {
	kept := 0
	for _, one := range r {
		kept += len(one.Kept)
	}
	return kept
}

// Removed counts the copies that are gone.
func (r Result) Removed() int {
	removed := 0
	for _, one := range r {
		removed += len(one.Removed)
	}
	return removed
}

// RetireReplica retires agent's replica of spec, recorded as ws, for a claim
// or release that no longer needs it. With leased, the caller holds the
// replica's lease and keeps it. What was retired comes back even when
// recording it fails.
func (s *Service) RetireReplica(ctx context.Context, spec *workspace.Spec, ws *state.WorkspaceState, agent string, leased bool) (workspace.Retired, error) {
	opts := s.options(Options{})
	opts.Leased = leased
	retired := workspace.Retire(ctx, spec, ws, agent, nil, opts)
	byAgent := map[string]workspace.Retired{agent: retired}
	err := s.record(ctx, workspace.Retirement{Workspace: spec.Name, Copies: byAgent})
	return retired, err
}

// options are opts as workspace.Retire takes them. The guard is of the
// folders recorded now.
func (s *Service) options(opts Options) workspace.RetireOptions {
	guard := s.guard()
	full := workspace.RetireOptions{
		StateDir: s.st.Dir(), ArchiveDir: s.cfg.Backup.ArchiveDir,
		Stop: opts.Stop, StopTimeout: opts.StopTimeout, Discard: opts.Discard,
		Timeout: s.cfg.Sync.CloneTimeout, Guard: guard, Now: s.now,
	}
	return full
}

// guard refuses the deletion of a folder that is, or holds, a configured one
// or one the state records as it is now.
func (s *Service) guard() pathutil.Guard {
	keep := s.cfg.KeepDirs(s.st.Dir())
	recorded := s.st.Paths()
	guard := pathutil.NewGuard(keep, recorded)
	return guard
}

// record records r, then tidies up after it.
func (s *Service) record(ctx context.Context, r workspace.Retirement) error {
	keep := s.cfg.KeepDirs(s.st.Dir())
	change, tidy := workspace.RecordRetired(s.st, keep, r)
	err := s.st.Update(ctx, s.cfg.LockTimeout, change)
	if err != nil {
		return err
	}
	tidy()
	return nil
}
