package syncrun

import (
	"errors"

	"github.com/ashtonian/gitstead/internal/archives"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/inventory"
	"github.com/ashtonian/gitstead/internal/mirror"
	"github.com/ashtonian/gitstead/internal/requests"
)

// Report is what a sync did.
type Report struct {
	// AlreadyRunning says that another sync was at it, so this one did
	// nothing.
	AlreadyRunning bool

	// Changes brought the tracked repos in line with config.
	Changes converge.Applied
	Stale   inventory.Staleness
	Copies  []copies.Outcome
	// Archives is what archive retention deleted; nil when it is off.
	Archives *archives.Pruned
	// RetiredReplicas are the replicas made past their workspaces' agents
	// that were idle long enough to go: workspace/agent.
	RetiredReplicas []string
	Requests        []requests.Reading
	Mirrors         []mirror.Outcome

	Counts Counts
	// Failures are what went wrong besides Changes', in the order the steps
	// ran but for the copies', which come last.
	Failures []Failure

	// tried counts what could have failed, besides Changes.
	tried int
}

// Counts sum up what a sync did to the copies and mirrors.
type Counts struct {
	Fetched, Updated, BackedUp, Mirrored int
	// SkippedRecent weren't fetched because they lately were, SkippedLocked
	// because another git command held them.
	SkippedRecent, SkippedLocked int
	// Maintained had git's maintenance run in them; TempPackBytes is what
	// removing old temporary packs freed.
	Maintained    int
	TempPackBytes int64
}

// Failure is one thing a sync couldn't do.
type Failure struct {
	// Target names what it failed for: a repo, a copy, an archive or a step.
	Target string
	Err    error
	// Tracked is the repo's key when the failure is of its sync, backup or
	// offsite push, which the state counts run after run.
	Tracked string
}

// Errors are what failed, the changes' first.
func (r Report) Errors() []error {
	errs := r.Changes.Errors()
	for _, f := range r.Failures {
		errs = append(errs, f.Err)
	}
	return errs
}

// Attempted counts what Errors is out of.
func (r Report) Attempted() int {
	attempted := r.tried + r.Changes.Attempted()
	return attempted
}

func (r *Report) fail(target string, err error) {
	r.Failures = append(r.Failures, Failure{Target: target, Err: err})
}

// countCopies sums up the copies' outcomes and collects their failures.
func (r *Report) countCopies() {
	for _, o := range r.Copies {
		r.tried += o.Attempted()
		if o.Upkeep.Maintained {
			r.Counts.Maintained++
		}
		r.Counts.TempPackBytes += o.Upkeep.Bytes
		switch {
		case o.Fetched && o.FetchErr == nil:
			r.Counts.Fetched++
		case errors.Is(o.FetchErr, gitops.ErrLocked):
			r.Counts.SkippedLocked++
		}
		if o.Backup != nil && o.Backup.Outcome == gitops.BackupSaved {
			r.Counts.BackedUp++
		}
		if o.Updated {
			r.Counts.Updated++
		}
		for _, err := range o.Failures() {
			r.Failures = append(r.Failures, Failure{Target: o.Name, Err: err, Tracked: o.Repo})
		}
	}
}

// failedTargets names what failed, in Failures' order.
func (r Report) failedTargets() []string {
	targets := make([]string, 0, len(r.Failures))
	for _, f := range r.Failures {
		targets = append(targets, f.Target)
	}
	return targets
}
