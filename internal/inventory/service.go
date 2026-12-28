package inventory

import (
	"context"
	"time"

	"github.com/ashtonian/gitstead/internal/archives"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
)

// Service keeps the repos cfg asks for and st records. Slow work runs without
// the state lock, which is taken only to record what it did.
type Service struct {
	cfg      *config.Config
	file     config.File
	st       *state.State
	repos    *reconcile.Planner
	changes  *converge.Planner
	archives *archives.Service
	hooks    hook.Runner
	journal  *oplog.Journal
	now      func() time.Time
}

// New returns a Service for the repos of cfg, loaded from file, and st. repos
// plans what tracking them takes and changes applies it; a clone taken away
// goes through archives; hooks runs post_clone hooks again. Each repo removed
// goes in journal; now is the time staleness is judged at.
func New(
	cfg *config.Config, file config.File, st *state.State,
	repos *reconcile.Planner, changes *converge.Planner,
	archives *archives.Service, hooks hook.Runner,
	journal *oplog.Journal, now func() time.Time,
) *Service {
	service := &Service{
		cfg: cfg, file: file, st: st,
		repos: repos, changes: changes,
		archives: archives, hooks: hooks,
		journal: journal, now: now,
	}
	return service
}

// update applies change to the state under its lock and saves it.
func (s *Service) update(ctx context.Context, change func(*state.State) error) error {
	err := s.st.Update(ctx, s.cfg.LockTimeout, change)
	return err
}

// on is the service working by cfg, the config with a repo listed in it. The
// planners stay as they are: nothing they take from config is a repo's.
func (s *Service) on(cfg *config.Config) *Service {
	changed := *s
	changed.cfg = cfg
	return &changed
}
