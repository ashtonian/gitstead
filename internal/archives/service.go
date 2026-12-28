package archives

import (
	"context"
	"log/slog"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/state"
)

// Service keeps the archives of cfg's archive directory, cataloged in st.
// Slow work runs without the state lock, which is taken only to record what
// it did.
type Service struct {
	cfg     *config.Config
	st      *state.State
	journal *oplog.Journal
	logger  *slog.Logger
	now     func() time.Time
}

// New returns a Service for the archives of cfg and st. Each archive restored
// or pruned goes in journal; now is the time archives are made at, and
// retention counts from.
func New(cfg *config.Config, st *state.State, journal *oplog.Journal, logger *slog.Logger, now func() time.Time) *Service {
	service := &Service{cfg: cfg, st: st, journal: journal, logger: logger, now: now}
	return service
}

// Reporter hears what an operation did while it goes on with the rest.
type Reporter interface {
	// ArchiveRemoved hears that archive id was deleted, or why it wasn't.
	ArchiveRemoved(id string, err error)
}

// update applies change to the state under its lock and saves it.
func (s *Service) update(ctx context.Context, change func(*state.State) error) error {
	err := s.st.Update(ctx, s.cfg.LockTimeout, change)
	return err
}
