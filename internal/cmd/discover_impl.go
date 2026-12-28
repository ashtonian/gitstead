package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/discovery"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/state"
)

func (c *DiscoverCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}

	// Applying locks the state per change, so this reads it unlocked.
	st, err := rt.LoadState()
	if err != nil {
		return err
	}

	results, discovered, err := discovery.RunDiscovery(ctx, cfg, c.Rule, c.Tag)
	if err != nil {
		return err
	}

	existing := 0
	for key := range discovered {
		_, ok := st.Repos[key]
		if ok {
			existing++
		}
	}
	doc := discoverJSON{Repos: slices.Sorted(maps.Keys(discovered)), New: len(discovered) - existing, Existing: existing}
	for _, r := range results {
		doc.Rules = append(doc.Rules, ruleJSON{Rule: r.Rule, Provider: r.Provider, Found: r.Total, Error: human.ErrText(r.Err), Warnings: r.Warnings, Incomplete: r.Incomplete})
		if r.Err != nil {
			fmt.Fprintf(rt.Out, "  [%s] %s: ERROR: %v\n", r.Provider, r.Rule, r.Err)
			continue
		}
		fmt.Fprintf(rt.Out, "  [%s] %s: found %d repos\n", r.Provider, r.Rule, r.Total)
		for _, w := range r.Warnings {
			fmt.Fprintf(rt.Out, "      warning: %s\n", w)
		}
		for _, why := range r.Incomplete {
			fmt.Fprintf(rt.Out, "      incomplete, so none of its repos are judged stale: %s\n", why)
		}
	}
	fmt.Fprintf(rt.Out, "\n%d new, %d existing\n\n", len(discovered)-existing, existing)

	// Bring repos in line before judging staleness, so a renamed repo is
	// rekeyed rather than marked stale under its old name.
	scope := discovery.StaleScopeOf(results, c.Rule, c.Tag)
	planned := rt.repoPlanner(cfg, st).Compute(ctx, cfg, st, reconcile.Scope{Discovered: discovered, Rules: scope})
	var applyErr error
	safe := 0
	if c.Apply {
		applyErr = changesOutcome(applyAuto(ctx, rt, cfg, st, planned, plan.Safe))
		doc.Changes = &rt.changes
	} else {
		safe = printPlan(rt.Out, rt.home(), planned, "safe")
		doc.Plan = planned
	}

	// Detect stale — but only on a fully successful run. If any rule failed,
	// the discovered set is incomplete and marking the missing repos stale
	// (or deleting them under remove_and_delete) would be destructive.
	if discovery.AnyFailed(results) {
		fmt.Fprintln(rt.Out, "\nSkipping stale detection: one or more discovery rules failed.")
		doc.Stale.Skipped = true
	} else {
		cleanup := staleCleanup(ctx, rt, cfg, st)
		var outcome discovery.CleanupResult
		if c.Apply {
			var cerr error
			outcome, cerr = cleanup.Run(ctx, st, discoveredKeys(discovered), scope)
			if cerr != nil {
				err = fmt.Errorf("recording stale repos: %w", cerr)
				return err
			}
		} else {
			outcome = cleanup.Preview(st, discoveredKeys(discovered), scope)
		}
		if outcome.NewlyStale > 0 {
			fmt.Fprintf(rt.Out, "\n%d newly stale repos\n", outcome.NewlyStale)
		}
		if !c.Apply && outcome.Reapable > 0 {
			fmt.Fprintf(rt.Out, "%d stale repos are past the grace period; run with --apply to apply cleanup policy %q\n",
				outcome.Reapable, cfg.Cleanup.Policy)
		}
		if c.Apply && outcome.Reaped > 0 {
			fmt.Fprintf(rt.Out, "cleaned up %d stale repos (policy %q)\n", outcome.Reaped, cfg.Cleanup.Policy)
		}
		if len(outcome.Kept) > 0 {
			fmt.Fprintf(rt.Out, "warning: %d stale repos kept their files and stay tracked:\n", len(outcome.Kept))
			for _, key := range slices.Sorted(maps.Keys(outcome.Kept)) {
				fmt.Fprintf(rt.Out, "  %s: %v\n", key, outcome.Kept[key])
				doc.Stale.Kept = append(doc.Stale.Kept, targetError{key, outcome.Kept[key].Error()})
			}
		}
		doc.Stale.NewlyStale, doc.Stale.Reapable, doc.Stale.Reaped = outcome.NewlyStale, outcome.Reapable, outcome.Reaped
	}

	if !c.Apply {
		var others []scheduler.Definition
		service, othersErr := rt.schedules(st)
		if othersErr == nil {
			others, othersErr = service.Unmanaged(ctx, "")
		}
		printPreviewNext(rt.Out, cfg, st, others, planned, safe)
		if othersErr != nil {
			fmt.Fprintf(rt.Out, "(Looking for a background sync another tool installed: %v)\n", othersErr)
		}
		err = rt.finish(doc, nil)
		return err
	}
	fmt.Fprintf(rt.Out, "State updated: %d repos tracked.\n", len(st.Repos))
	err = rt.finish(doc, applyErr)
	return err
}

// printPreviewNext says that a preview changed nothing, what would make its
// changes, and whether anything will without being asked: a background sync
// applies what reconcile.auto allows, gitstead's or one others installed.
func printPreviewNext(out io.Writer, cfg *config.Config, st *state.State, others []scheduler.Definition, p *plan.Plan, safe int) {
	if len(p.Actions) == 0 {
		return
	}
	clones := 0
	for _, a := range p.Actions {
		if a.Kind == reconcile.KindClone {
			clones++
		}
	}
	fmt.Fprintln(out, "\nThis was a preview: nothing was cloned or changed.")
	if clones > 0 {
		fmt.Fprintf(out, "%d %s would be cloned.\n", clones, human.Plural(clones, "repo", "repos"))
	}
	fmt.Fprintf(out, "  gitstead discover --apply   makes %d of the %d changes: all but moving or deleting directories\n", safe, len(p.Actions))
	fmt.Fprintln(out, "  gitstead apply              makes them all, asking before moves and deletions")
	fmt.Fprintln(out, "  gitstead setup              changes which repos are tracked")
	fmt.Fprintln(out, "  gitstead clone --org <org> --name <word> --save <rule>")
	fmt.Fprintln(out, "                            tracks more, showing what it finds first")
	if len(st.Schedules) == 0 && len(others) == 0 {
		fmt.Fprintln(out, "No background sync is installed, so nothing changes until you run one of these.")
		return
	}
	var every []string
	for _, name := range slices.Sorted(maps.Keys(st.Schedules)) {
		every = append(every, fmt.Sprintf("%s every %s", name, human.Interval(st.Schedules[name].Interval)))
	}
	for _, other := range others {
		every = append(every, other.Job()+", another tool's")
	}
	auto := plan.AutoFilter(cfg.Reconcile.Auto)
	bySync := 0
	for _, a := range p.Actions {
		if !a.Disruptive && !a.Serial && auto(a) {
			bySync++
		}
	}
	fmt.Fprintf(out, "Your background sync (%s) makes %d of them on its next run (reconcile.auto: %s).\n",
		strings.Join(every, ", "), bySync, cfg.Reconcile.Auto)
}

// discoverJSON is what discover --json prints: what each rule found, the
// plan, or with --apply what it changed, and what went stale.
type discoverJSON struct {
	Rules    []ruleJSON   `json:"rules"`
	Repos    []string     `json:"repos"`
	New      int          `json:"new"`
	Existing int          `json:"existing"`
	Plan     *plan.Plan   `json:"plan,omitempty"`
	Changes  *changesJSON `json:"changes,omitempty"`
	Stale    staleJSON    `json:"stale"`
}

type ruleJSON struct {
	Rule       string   `json:"rule"`
	Provider   string   `json:"provider"`
	Found      int      `json:"found"`
	Error      string   `json:"error,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
	Incomplete []string `json:"incomplete,omitempty"`
}

// staleJSON is what judging staleness did.
type staleJSON struct {
	// Skipped: a rule failed, so nothing was judged.
	Skipped    bool          `json:"skipped,omitempty"`
	NewlyStale int           `json:"newly_stale"`
	Reapable   int           `json:"past_grace_period"`
	Reaped     int           `json:"cleaned_up"`
	Kept       []targetError `json:"kept,omitempty"`
}
