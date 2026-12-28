package claims

import (
	"context"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/retirement"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Service claims replicas of the workspaces st records. A replica's lease,
// not the state lock, is what keeps it for its claimer: it is taken before
// the replica is looked at closely and held while it is readied.
type Service struct {
	cfg        *config.Config
	file       config.File
	st         *state.State
	copies     *copies.Service
	changes    *converge.Planner
	workspaces *converge.Workspaces
	retirement *retirement.Service
	journal    *oplog.Journal
	home       string
	now        func() time.Time
}

// New returns a Service for the workspaces of cfg, loaded from file, and st.
// copies fetches a replica before it is asked whether it holds work, changes
// makes a new one's copies, workspaces runs the hooks of a cleaned one again,
// and retirement takes one away. Each replica reclaimed goes in journal, and
// in a notification that shortens paths under home. now is the time idleness
// is judged at.
func New(
	cfg *config.Config, file config.File, st *state.State,
	copies *copies.Service, changes *converge.Planner, workspaces *converge.Workspaces, retirement *retirement.Service,
	journal *oplog.Journal, home string, now func() time.Time,
) *Service {
	service := &Service{
		cfg: cfg, file: file, st: st,
		copies: copies, changes: changes, workspaces: workspaces, retirement: retirement,
		journal: journal, home: home, now: now,
	}
	return service
}

// RetireReporter hears of each replica retired that no one was asked about.
type RetireReporter interface {
	Retired(spec *workspace.Spec, r workspace.Retired)
}

// Reporter hears what a claim does while it works.
type Reporter interface {
	RetireReporter
	// ReplicaMade is what making a new replica's copies changed.
	ReplicaMade(applied converge.Applied)
	// FetchTimedOut says the replicas holding work weren't all fetched within
	// limit, and FetchFailed that one of their copies wasn't: the claim goes
	// by their last fetch.
	FetchTimedOut(name string, limit time.Duration)
	FetchFailed(path string, err error)
	// StartedAfresh says where what an agent's last run left was archived, if
	// it left anything.
	StartedAfresh(name, agent string, archives []state.ArchiveEntry)
	// PassedOver is a replica that couldn't be readied, and HoldsWork one that
	// turned out to hold work, new when it was made for this claim.
	PassedOver(name, agent string, why error)
	HoldsWork(name, agent string, isNew bool)
	// LeftOccupied is a held replica not reclaimed because of the processes in
	// it, and LeftHalfRetired one of its copies that couldn't be removed.
	LeftOccupied(name, agent string, why error)
	LeftHalfRetired(spec *workspace.Spec, kept workspace.KeptCopy)
	Reclaimed(r Reclaimed)
	// MaxAgentsRaised comes once the config file says so.
	MaxAgentsRaised(setting config.MaxAgentsSetting)
}

// update applies change to the state under its lock and saves it.
func (s *Service) update(ctx context.Context, change func(*state.State) error) error {
	err := s.st.Update(ctx, s.cfg.LockTimeout, change)
	return err
}
