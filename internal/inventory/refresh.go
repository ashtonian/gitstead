package inventory

import (
	"context"
	"fmt"

	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/discovery"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/reconcile"
)

// RefreshOptions are how tracked repos are brought in line with config.
type RefreshOptions struct {
	// NoDiscovery runs no rule: only repos added by hand can then be planned,
	// and none is judged stale.
	NoDiscovery bool
	// Rule and Tag narrow the rules run to the one with that name, and to
	// those with that tag.
	Rule, Tag string
	// DiscoveryMayFail goes on with the repos added by hand when no rule could
	// be run, its error in the result; without it that ends the refresh.
	DiscoveryMayFail bool
	// Apply selects the changes to make. Nil makes none, and cleans nothing
	// up: the result is then what a refresh would do.
	Apply func(plan.Action) bool
	// CleanupMayFail leaves the error of recording stale repos in the result;
	// without it that ends the refresh.
	CleanupMayFail bool
}

// RefreshReporter hears what a refresh does while it goes on.
type RefreshReporter interface {
	// Discovered hears what the rules found, before anything is changed.
	Discovered(d Discovery)
	// Applied hears how bringing the repos in line went, before any is judged
	// stale.
	Applied(applied converge.Applied)
}

// Discovery is what running discovery rules found.
type Discovery struct {
	Rules []discovery.DiscoverResult
	// Found are the repos config asks for by them and by repos:, by key.
	Found map[string]discovery.Repo
	// New counts those that weren't tracked, Existing those that were.
	New, Existing int
	// Err is why they couldn't be run.
	Err error
}

// Refreshed is what a refresh did, or would do.
type Refreshed struct {
	// Preview is what it would change, when it was to make no change.
	Preview *plan.Plan
	// Applied is what it changed.
	Applied *converge.Applied
	Stale   Staleness
}

// Staleness is what judging repos against a discovery did.
type Staleness struct {
	// Judged is false when nothing was discovered to judge them by, or a rule
	// failed, as RuleFailed says: what it would have found is missing then,
	// and marking it stale, or deleting it, would be wrong.
	Judged, RuleFailed bool
	discovery.CleanupResult
	// Err is why the outcome wasn't recorded.
	Err error
}

// Refresh runs the discovery rules, brings tracked repos in line with config
// and cleans up those no rule finds anymore. Repos come in line before any is
// judged stale, so a renamed one is rekeyed rather than marked stale under its
// old name.
func (s *Service) Refresh(ctx context.Context, opts RefreshOptions, report RefreshReporter) (Refreshed, error) {
	var scope reconcile.Scope
	ruleFailed := false
	if !opts.NoDiscovery {
		found, err := s.discover(ctx, opts)
		if err != nil {
			return Refreshed{}, err
		}
		report.Discovered(found)
		ruleFailed = discovery.AnyFailed(found.Rules)
		scope.Discovered = found.Found
		if found.Err == nil {
			scope.Rules = discovery.StaleScopeOf(found.Rules, opts.Rule, opts.Tag)
		}
	}
	planned := s.repos.Compute(ctx, s.cfg, s.st, scope)
	var refreshed Refreshed
	if opts.Apply == nil {
		refreshed.Preview = planned
	} else {
		applied := s.changes.Apply(ctx, converge.RepoPlan(planned), opts.Apply)
		report.Applied(applied)
		refreshed.Applied = &applied
	}
	switch {
	case scope.Discovered == nil:
		return refreshed, nil
	case ruleFailed:
		refreshed.Stale.RuleFailed = true
		return refreshed, nil
	}
	refreshed.Stale = s.judgeStale(ctx, scope, opts.Apply != nil)
	if refreshed.Stale.Err != nil && !opts.CleanupMayFail {
		err := fmt.Errorf("recording stale repos: %w", refreshed.Stale.Err)
		return Refreshed{}, err
	}
	return refreshed, nil
}

// discover runs the rules opts asks for.
func (s *Service) discover(ctx context.Context, opts RefreshOptions) (Discovery, error) {
	results, repos, err := discovery.RunDiscovery(ctx, s.cfg, opts.Rule, opts.Tag)
	if err != nil && !opts.DiscoveryMayFail {
		return Discovery{}, err
	}
	found := Discovery{Rules: results, Found: repos, Err: err}
	for key := range repos {
		_, tracked := s.st.Repos[key]
		if tracked {
			found.Existing++
		} else {
			found.New++
		}
	}
	return found, nil
}

// judgeStale judges tracked repos against what scope discovered under the
// configured cleanup policy, deleting clones, their unique work archived
// first, or moving them whole into the archive. Unless clean, it only says
// what that would come to.
func (s *Service) judgeStale(ctx context.Context, scope reconcile.Scope, clean bool) Staleness {
	remove := s.archives.DeleteStale(ctx)
	if s.cfg.Cleanup.Policy == "archive" {
		remove = s.archives.ArchiveStale(ctx)
	}
	cleanup := discovery.Cleanup{Config: s.cfg.Cleanup, Remove: remove, Update: s.update, Now: s.now}
	found := make(map[string]bool, len(scope.Discovered))
	for key := range scope.Discovered {
		found[key] = true
	}
	if !clean {
		would := cleanup.Preview(s.st, found, scope.Rules)
		preview := Staleness{Judged: true, CleanupResult: would}
		return preview
	}
	did, err := cleanup.Run(ctx, s.st, found, scope.Rules)
	judged := Staleness{Judged: true, CleanupResult: did, Err: err}
	return judged
}
