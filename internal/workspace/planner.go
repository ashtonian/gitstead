package workspace

import (
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
)

// Planner plans what config asks of workspaces, and of the repos they are
// made from. The actions of its plans work with what it was built from.
type Planner struct {
	repos  *reconcile.Planner
	st     *state.State
	update Update
	opts   PlannerOptions
}

// PlannerOptions are what a Planner's actions work with. All are required.
type PlannerOptions struct {
	// Hooks runs the hooks of the copies a plan makes.
	Hooks    hook.Runner
	Timeouts reconcile.Timeouts
	// KeepDirs are the folders gitstead is configured to work in
	// (config.Config.KeepDirs): never deleted, nor removed when a move leaves
	// them empty.
	KeepDirs []string
	// ArchiveDir receives the unique work of anything removed.
	ArchiveDir string
	// IgnoredFor is what becomes of a repo's ignored files, by its key
	// (config.Config.IgnoredFor).
	IgnoredFor func(repoKey string) config.IgnoredConfig
	// Now dates what a plan creates and retires, and names its archives.
	Now func() time.Time
}

// NewPlanner returns a Planner of the workspaces st records. repos plans the
// repos they are made from. update saves each change and keeps st current,
// which workspace actions read as they run.
func NewPlanner(repos *reconcile.Planner, st *state.State, update Update, opts PlannerOptions) *Planner {
	planner := &Planner{repos: repos, st: st, update: update, opts: opts}
	return planner
}

// guard refuses the deletion of a folder that is, or holds, one of the
// KeepDirs or one the state records as it is now.
func (pl *Planner) guard() pathutil.Guard {
	recorded := pl.st.Paths()
	guard := pathutil.NewGuard(pl.opts.KeepDirs, recorded)
	return guard
}
