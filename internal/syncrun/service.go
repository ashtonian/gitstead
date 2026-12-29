package syncrun

import (
	"log/slog"
	"time"

	"github.com/ashtonian/gitstead/internal/archives"
	"github.com/ashtonian/gitstead/internal/claims"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/inventory"
	"github.com/ashtonian/gitstead/internal/mirror"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/requests"
	"github.com/ashtonian/gitstead/internal/state"
)

// Service syncs what cfg asks for and st records. Syncs don't overlap; other
// commands only wait while one records a change.
type Service struct {
	cfg       *config.Config
	st        *state.State
	inventory *inventory.Service
	copies    *copies.Service
	archives  *archives.Service
	claims    *claims.Service
	requests  *requests.Service
	mirrors   *mirror.Service
	hooks     hook.Runner
	journal   *oplog.Journal
	log       *slog.Logger
	now       func() time.Time
}

// New returns a Service for cfg and st. A sync's steps are, in their order,
// inventory's, copies', archives', claims', requests' and mirrors'; it bounds
// the logs hooks keeps. Each run goes in journal, what it does on the way in
// log. now is the time a sync is recorded at.
func New(
	cfg *config.Config, st *state.State,
	inventory *inventory.Service, copies *copies.Service, archives *archives.Service,
	claims *claims.Service, requests *requests.Service, mirrors *mirror.Service,
	hooks hook.Runner, journal *oplog.Journal, log *slog.Logger, now func() time.Time,
) *Service {
	service := &Service{
		cfg: cfg, st: st,
		inventory: inventory, copies: copies, archives: archives,
		claims: claims, requests: requests, mirrors: mirrors,
		hooks: hooks, journal: journal, log: log, now: now,
	}
	return service
}

// Options are what a sync covers, and which of its steps it leaves out.
type Options struct {
	// Selection narrows the repos whose copies, requests and mirrors are
	// synced. Of the discovery rules only its tag selects.
	Selection reconcile.Selection
	// Force syncs what was synced within the configured intervals too.
	Force bool
	// NoFetch asks nothing of a remote or a forge for the copies: it leaves
	// out mirrors, requests and retiring idle replicas as well.
	NoDiscovery, NoBackup, NoFetch, NoMaintain bool
	// ScheduleLog is the file the schedule that started this run appends its
	// output to; "" when none did.
	ScheduleLog string
}

// Reporter hears what a sync does while it works.
type Reporter interface {
	// Discovering comes before the discovery rules run, if any will.
	Discovering()
	// Applied is what bringing the repos in line with config changed, and
	// what it left for `gitstead apply`.
	Applied(applied converge.Applied)
	// Retired hears of each idle replica taken away.
	claims.RetireReporter
}
