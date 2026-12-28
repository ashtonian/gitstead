package cmd

import (
	"errors"
	"fmt"

	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/inventory"
	"github.com/ashtonian/gitstead/internal/plan"
)

// addReporter prints what adding repos by hand does.
type addReporter struct{ rt *Runtime }

func (r addReporter) AlreadyTracked(key string) {
	fmt.Fprintf(r.rt.Out, "Already tracked: %s\n", key)
}

func (r addReporter) Previewed(planned *plan.Plan) {
	printPlan(r.rt.Out, r.rt.home(), planned, "all")
}

func (r addReporter) Planned(planned *plan.Plan) {
	printDriftAndBlocked(r.rt.Out, r.rt.home(), planned)
}

func (r addReporter) Applied(applied converge.Applied) {
	r.rt.noteChanges(applied)
	printResults(r.rt.Out, r.rt.Err, r.rt.home(), applied.Results, resultsEach)
}

func (r addReporter) BindingKept(key string) {
	fmt.Fprintf(r.rt.Out, "  Added %s to %s's repos:, for its account or key\n", key, r.rt.ConfigPath())
}

func (r addReporter) ClonesFound(n int) {
	if n == 0 {
		fmt.Fprintln(r.rt.Out, "No git repos found.")
		return
	}
	fmt.Fprintf(r.rt.Out, "Found %d git repos\n", n)
}

func (r addReporter) CloneAdopted(adopted inventory.AdoptedClone) {
	err := addedOutcome(adopted.Added, adopted.Err)
	if err == nil {
		return
	}
	fmt.Fprintf(r.rt.Err, "  %s: %v\n", adopted.Path, err)
	r.rt.noteError(adopted.Path, err)
}

// addedOutcome is the outcome of adding repos by hand: err, why nothing was
// tried, else what failed of what was, or on a dry run would be blocked.
func addedOutcome(added inventory.Added, err error) error {
	switch {
	case err != nil:
		return err
	case added.Preview != nil:
		err = blockedErr(added.Preview)
		return err
	case added.Applied == nil:
		return nil
	}
	err = errors.Join(changesOutcome(*added.Applied), added.ManifestErr)
	return err
}

// removeReporter prints what removing repos does.
type removeReporter struct{ rt *Runtime }

func (r removeReporter) CloneTaken(taken inventory.TakenClone) {
	if taken.Fate == inventory.ArchiveClone {
		fmt.Fprintf(r.rt.Out, "  Moved %s to %s (gitstead archives restore %s)\n", taken.Path, taken.Archive.Path, taken.Archive.ID)
		return
	}
	if taken.Archive != nil {
		fmt.Fprintf(r.rt.Out, "  Archived unique work of %s to %s\n", taken.Repo, taken.Archive.Path)
	}
	went := ""
	if taken.Ignored != "" {
		went = ", with " + taken.Ignored
	}
	fmt.Fprintf(r.rt.Out, "  Deleted %s%s\n", taken.Path, went)
}

func (r removeReporter) RepoKept(kept inventory.KeptRepo) {
	fmt.Fprintf(r.rt.Err, "  %s: kept and still tracked: %v\n", kept.Repo, kept.Err)
}

func (r removeReporter) RepoRemoved(key string) {
	fmt.Fprintf(r.rt.Out, "  Removed %s\n", key)
}
