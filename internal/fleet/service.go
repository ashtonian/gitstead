package fleet

import (
	"context"
	"io"
	"slices"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/launch"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/runs"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Terminal is what launchers, and gitstead on another host, take from the
// terminal this one runs in.
type Terminal struct {
	In       io.Reader
	Out, Err io.Writer
	Getenv   func(string) string
	// Confirm asks what a launcher has to in the middle of opening; nil when
	// there is no one to ask.
	Confirm func(question string) bool
}

func (t Terminal) env() launch.Env {
	env := launch.ProcessEnv(t.Getenv, t.In, t.Out, t.Err, t.Confirm)
	return env
}

// Files are the config and state files this gitstead was told to use, which
// the terminals it opens use too; "" for the default one.
type Files struct {
	Config, State string
}

// Service opens the fleets and workspaces of cfg and st.
type Service struct {
	cfg      *config.Config
	st       *state.State
	files    Files
	changes  *converge.Planner
	runs     *runs.Service
	journal  *oplog.Journal
	terminal Terminal
	now      func() time.Time
}

// New returns a Service for the fleets of cfg and st, loaded from files.
// changes makes the copies a fleet lacks, runs checks its agents can sign and
// ends their runs, and each open goes in journal. Launchers open in terminal.
func New(
	cfg *config.Config, st *state.State, files Files,
	changes *converge.Planner, runs *runs.Service, journal *oplog.Journal,
	terminal Terminal, now func() time.Time,
) *Service {
	service := &Service{
		cfg: cfg, st: st, files: files,
		changes: changes, runs: runs, journal: journal,
		terminal: terminal, now: now,
	}
	return service
}

// Ensure makes what is missing of the named workspaces, those config
// declares, as `ws ensure` does; moves and removals wait for `gitstead apply`.
func (s *Service) Ensure(ctx context.Context, names []string) converge.Applied {
	scope := workspace.Scope{Only: func(n string) bool {
		named := slices.Contains(names, n)
		return named
	}}
	applied := s.changes.Ensure(ctx, scope)
	return applied
}

// StopReporter hears of runs as they end.
type StopReporter interface {
	runs.Reporter
	// WorkspaceStopped comes after the runs of one workspace, with what
	// runs.Service.Stop returned for it.
	WorkspaceStopped(name string, stopped []runs.StoppedRun, err error)
}

// Stop ends the runs opts picks in each workspace of f, one workspace after
// another, whatever became of the one before.
func (s *Service) Stop(ctx context.Context, f *config.Fleet, opts runs.StopOptions, report StopReporter) {
	for _, name := range f.AllWorkspaces() {
		stopped, err := s.runs.Stop(ctx, name, opts, report)
		report.WorkspaceStopped(name, stopped, err)
	}
}
