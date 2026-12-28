package discovery

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
)

// CleanupResult summarizes a stale pass.
type CleanupResult struct {
	NewlyStale int // repos that transitioned to stale on this pass
	Reapable   int // stale repos past the grace period eligible for cleanup
	Reaped     int // repos removed from tracking (Run only)
	// Kept are the repos whose files couldn't be deleted, and why (Run only).
	// They stay tracked, so cleanup tries them again next run.
	Kept map[string]error
}

// RemoveFunc takes a stale repo's clone away -- deletes it, or moves it into
// the archive. When it cannot do so without losing work it must leave the
// clone in place and return an error. It returns the catalog entry of the
// archive it made, nil when there was none.
type RemoveFunc func(key string, repo *state.RepoState) (*state.ArchiveEntry, error)

// StaleScope is the set of tracked repos a discovery pass is entitled to judge. A
// repo absent from a pass's results only means something if the pass ran the
// rule that would have found it.
type StaleScope struct {
	all   bool
	rules map[string]bool
}

// StaleScopeOf returns the scope of a pass that produced results under the given
// rule and tag filters. An unfiltered pass in which every rule succeeded
// completely covers every tracked repo, including repos whose rule has since
// been removed from config. Otherwise it covers only repos first found by a
// rule that ran and returned everything it matches, so `sync --tag personal`
// cannot judge work repos, and a rule that failed or came back incomplete
// judges nothing.
func StaleScopeOf(results []DiscoverResult, ruleFilter, tagFilter string) StaleScope {
	complete := func(r DiscoverResult) bool {
		whole := r.Err == nil && len(r.Incomplete) == 0
		return whole
	}
	partial := slices.ContainsFunc(results, func(r DiscoverResult) bool {
		missing := !complete(r)
		return missing
	})
	if ruleFilter == "" && tagFilter == "" && !partial {
		everything := StaleScope{all: true}
		return everything
	}
	rules := make(map[string]bool, len(results))
	for _, r := range results {
		if complete(r) {
			rules[r.Rule] = true
		}
	}
	scope := StaleScope{rules: rules}
	return scope
}

// Covers reports whether the pass may mark repo stale.
func (s StaleScope) Covers(repo *state.RepoState) bool {
	covered := s.all || s.rules[repo.DiscoveredBy]
	return covered
}

// Cleanup judges tracked repos against what a discovery pass found: repos in
// scope it no longer found go stale, and under a policy that untracks, the
// ones stale past the grace period are cleaned up -- "remove" untracks them;
// "remove_and_delete" and "archive" take their clones away through Remove
// first and untrack only those it took.
type Cleanup struct {
	Config config.CleanupConfig
	// Remove deletes or archives a repo's clone, as the policy says.
	Remove RemoveFunc
	// Update runs a change to the state under the state lock and saves it.
	Update func(ctx context.Context, change func(*state.State) error) error
	// Now is the clock StaleSince is set by and the grace period runs on.
	Now func() time.Time
}

// Preview marks stale in st, in memory, and counts what Run would clean up.
// It never touches disk or tracking, which is what makes a preview such as
// `discover` without --apply safe.
func (c Cleanup) Preview(st *state.State, discovered map[string]bool, scope StaleScope) CleanupResult {
	var res CleanupResult
	var due []staleRepo
	res.NewlyStale, due = c.mark(st, discovered, scope)
	res.Reapable = len(due)
	return res
}

// Run marks stale and cleans up. Files are deleted outside the state lock,
// so a slow archive holds up no other command; a repo that changed meanwhile
// (moved, found again) is left tracked.
func (c Cleanup) Run(ctx context.Context, st *state.State, discovered map[string]bool, scope StaleScope) (CleanupResult, error) {
	var res CleanupResult
	var due []staleRepo
	err := c.Update(ctx, func(st *state.State) error {
		res.NewlyStale, due = c.mark(st, discovered, scope)
		res.Reapable = len(due)
		// A repo workspace copies are made from stays until they are gone.
		due = slices.DeleteFunc(due, func(d staleRepo) bool {
			err := st.CheckRemovable(d.key)
			if err != nil {
				res.keep(d.key, err)
				return true
			}
			return false
		})
		if c.Config.Policy == "remove" {
			for _, d := range due {
				delete(st.Repos, d.key)
			}
			res.Reaped = len(due)
		}
		return nil
	})
	if err != nil || !c.Config.TakesClones() || len(due) == 0 {
		return res, err
	}

	removed := map[string]bool{}
	var archives []state.ArchiveEntry
	for _, d := range due {
		archive, err := c.Remove(d.key, &d.repo)
		if err != nil {
			res.keep(d.key, err)
			continue
		}
		if archive != nil {
			archives = append(archives, *archive)
		}
		removed[d.key] = true
	}
	if len(removed) == 0 {
		return res, nil
	}
	err = c.Update(ctx, func(st *state.State) error {
		st.Archives = append(st.Archives, archives...)
		for _, d := range due {
			repo := st.Repos[d.key]
			if !removed[d.key] || repo == nil || repo.LocalPath != d.repo.LocalPath || repo.Status != "stale" || st.CheckRemovable(d.key) != nil {
				continue
			}
			delete(st.Repos, d.key)
			res.Reaped++
		}
		return nil
	})
	return res, err
}

func (r *CleanupResult) keep(key string, err error) {
	if r.Kept == nil {
		r.Kept = map[string]error{}
	}
	r.Kept[key] = err
}

type staleRepo struct {
	key  string
	repo state.RepoState
}

// mark updates the stale state of every repo in scope and returns the ones
// due for cleanup: stale past the grace period, under a policy that
// untracks. The
// grace period runs from the persisted StaleSince, so a repo that only just
// went missing is never due.
func (c Cleanup) mark(st *state.State, discovered map[string]bool, scope StaleScope) (newlyStale int, due []staleRepo) {
	now := c.Now()

	for _, key := range slices.Sorted(maps.Keys(st.Repos)) {
		repo := st.Repos[key]
		// A repo added by hand -- cloned, adopted or listed under repos: --
		// stays until it is removed by hand.
		if c.Config.ProtectManual && (repo.ManuallyAdded || repo.DiscoveredBy == ManualRule) {
			continue
		}
		if discovered[key] {
			if repo.Status == "stale" {
				repo.Status = "clean"
			}
			repo.StaleSince = time.Time{}
			continue
		}
		// "ignore" leaves a repo that dropped out of discovery as it is.
		if !scope.Covers(repo) || c.Config.Policy == "ignore" {
			continue
		}
		// Not found by any rule that could have found it.
		if repo.StaleSince.IsZero() {
			repo.StaleSince = now
			newlyStale++
		}
		repo.Status = "stale"
		if c.Config.Untracks() && now.Sub(repo.StaleSince) > c.Config.GracePeriod {
			due = append(due, staleRepo{key, *repo})
		}
	}
	return newlyStale, due
}
