package copies

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Service works on the copies cfg and st describe. Slow work runs without the
// state lock, which is taken only to record what it did.
type Service struct {
	cfg     *config.Config
	st      *state.State
	journal *oplog.Journal
	logger  *slog.Logger
	now     func() time.Time
}

// New returns a Service for the copies of cfg and st. Each backup and removed
// temporary pack goes in journal; now is the time things are recorded at.
func New(cfg *config.Config, st *state.State, journal *oplog.Journal, logger *slog.Logger, now func() time.Time) *Service {
	service := &Service{cfg: cfg, st: st, journal: journal, logger: logger, now: now}
	return service
}

// Reporter hears what an operation did while it goes on with the rest.
type Reporter interface {
	// SafetyBackup hears of the uncommitted work of a copy, saved before the
	// copy is changed.
	SafetyBackup(target workspace.Located, backup *gitops.BackupResult)
	// OffsiteListed hears what one repo has offsite.
	OffsiteListed(repo RepoOffsite)
	// CopyRestored hears what restoring one copy did.
	CopyRestored(restored Restored)
}

// update applies change to the state under its lock and saves it.
func (s *Service) update(ctx context.Context, change func(*state.State) error) error {
	err := s.st.Update(ctx, s.cfg.LockTimeout, change)
	return err
}

// clones are the keys of the tracked repos sel covers that are cloned,
// sorted.
func (s *Service) clones(sel reconcile.Selection) ([]string, error) {
	keys, err := sel.Keys(s.cfg, s.st)
	if err != nil {
		return nil, err
	}
	cloned := slices.DeleteFunc(keys, func(key string) bool {
		missing := !s.st.Repos[key].Cloned
		return missing
	})
	return cloned, nil
}
