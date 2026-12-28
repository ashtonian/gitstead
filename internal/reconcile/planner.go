package reconcile

import (
	"time"

	"github.com/ashtonian/gitstead/internal/hook"
)

// Planner plans what config asks of tracked repos. The actions of its plans
// work with what it was built from.
type Planner struct {
	hooks    hook.Runner
	timeouts Timeouts
	keepDirs []string
}

// Timeouts bound the slow parts of a plan's actions.
type Timeouts struct {
	// Clone bounds making a clone or a copy, and archiving and removing one;
	// 0 means no bound.
	Clone time.Duration
	// LockWait is how long an action waits for a repo another gitstead
	// command is using (see gitops.LockRepo).
	LockWait time.Duration
	// Inspect bounds each look at a working copy; 0 means no bound.
	Inspect time.Duration
}

// NewPlanner returns a Planner whose clones run their hooks with hooks. A move
// that leaves one of keepDirs empty, the folders gitstead is configured to
// work in (config.Config.KeepDirs), doesn't remove it.
func NewPlanner(hooks hook.Runner, timeouts Timeouts, keepDirs []string) *Planner {
	planner := &Planner{hooks: hooks, timeouts: timeouts, keepDirs: keepDirs}
	return planner
}
