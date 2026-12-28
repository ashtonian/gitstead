package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/inventory"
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

	opts := inventory.RefreshOptions{Rule: c.Rule, Tag: c.Tag}
	if c.Apply {
		opts.Apply = plan.Safe
	}
	report := &discoverReporter{rt: rt}
	refreshed, err := rt.inventory(ctx, cfg, st).Refresh(ctx, opts, report)
	if err != nil {
		return err
	}
	doc := report.doc
	var applyErr error
	safe := 0
	if c.Apply {
		applyErr = changesOutcome(*refreshed.Applied)
		doc.Changes = &rt.changes
	} else {
		safe = printPlan(rt.Out, rt.home(), refreshed.Preview, "safe")
		doc.Plan = refreshed.Preview
	}
	printStale(rt.Out, refreshed.Stale, cfg.Cleanup.Policy, c.Apply)
	doc.Stale = newStaleJSON(refreshed.Stale)

	if !c.Apply {
		var others []scheduler.Definition
		service, othersErr := rt.schedules(st)
		if othersErr == nil {
			others, othersErr = service.Unmanaged(ctx, "")
		}
		printPreviewNext(rt.Out, cfg, st, others, refreshed.Preview, safe)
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

// discoverReporter prints what a refresh does, as discover shows it.
type discoverReporter struct {
	rt  *Runtime
	doc discoverJSON
}

func (r *discoverReporter) Discovered(d inventory.Discovery) {
	r.doc = discoverJSON{Repos: slices.Sorted(maps.Keys(d.Found)), New: d.New, Existing: d.Existing}
	for _, rule := range d.Rules {
		r.doc.Rules = append(r.doc.Rules, ruleJSON{Rule: rule.Rule, Provider: rule.Provider, Found: rule.Total, Error: human.ErrText(rule.Err), Warnings: rule.Warnings, Incomplete: rule.Incomplete})
		if rule.Err != nil {
			fmt.Fprintf(r.rt.Out, "  [%s] %s: ERROR: %v\n", rule.Provider, rule.Rule, rule.Err)
			continue
		}
		fmt.Fprintf(r.rt.Out, "  [%s] %s: found %d repos\n", rule.Provider, rule.Rule, rule.Total)
		for _, w := range rule.Warnings {
			fmt.Fprintf(r.rt.Out, "      warning: %s\n", w)
		}
		for _, why := range rule.Incomplete {
			fmt.Fprintf(r.rt.Out, "      incomplete, so none of its repos are judged stale: %s\n", why)
		}
	}
	fmt.Fprintf(r.rt.Out, "\n%d new, %d existing\n\n", d.New, d.Existing)
}

func (r *discoverReporter) Applied(applied converge.Applied) {
	reportApplied(r.rt, applied, plan.Safe)
}

// printStale says what judging repos stale did, or without applied, would do
// under policy.
func printStale(out io.Writer, stale inventory.Staleness, policy string, applied bool) {
	if stale.RuleFailed {
		fmt.Fprintln(out, "\nSkipping stale detection: one or more discovery rules failed.")
		return
	}
	if stale.NewlyStale > 0 {
		fmt.Fprintf(out, "\n%d newly stale repos\n", stale.NewlyStale)
	}
	if !applied && stale.Reapable > 0 {
		fmt.Fprintf(out, "%d stale repos are past the grace period; run with --apply to apply cleanup policy %q\n",
			stale.Reapable, policy)
	}
	if applied && stale.Reaped > 0 {
		fmt.Fprintf(out, "cleaned up %d stale repos (policy %q)\n", stale.Reaped, policy)
	}
	if len(stale.Kept) > 0 {
		fmt.Fprintf(out, "warning: %d stale repos kept their files and stay tracked:\n", len(stale.Kept))
		for _, key := range slices.Sorted(maps.Keys(stale.Kept)) {
			fmt.Fprintf(out, "  %s: %v\n", key, stale.Kept[key])
		}
	}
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

func newStaleJSON(stale inventory.Staleness) staleJSON {
	doc := staleJSON{Skipped: stale.RuleFailed, NewlyStale: stale.NewlyStale, Reapable: stale.Reapable, Reaped: stale.Reaped}
	for _, key := range slices.Sorted(maps.Keys(stale.Kept)) {
		doc.Kept = append(doc.Kept, targetError{key, stale.Kept[key].Error()})
	}
	return doc
}
