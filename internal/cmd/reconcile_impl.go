package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// PlanCmd shows what applying config would change, without changing anything.
type PlanCmd struct {
}

// ApplyCmd makes repos and workspaces match config, including moves and
// removals that sync leaves for an explicit run.
type ApplyCmd struct {
	Yes bool `help:"Don't ask before moving or removing directories."`
}

func (c *PlanCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	planned, err := rt.converger(ctx, cfg, st).Everything(ctx)
	if err != nil {
		return err
	}
	warnFailedRules(rt.Err, planned)
	if rt.JSON {
		err = rt.Emit(planned.Plan)
		return err
	}
	automatic := printPlan(rt.Out, rt.home(), planned.Plan, cfg.Reconcile.Auto)
	if len(planned.Plan.Actions) > 0 {
		fmt.Fprintf(rt.Out, "\nsync applies %d of %d on its own (reconcile.auto: %s); `gitstead apply` makes them all.\n", automatic, len(planned.Plan.Actions), cfg.Reconcile.Auto)
	}
	return nil
}

func (c *ApplyCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	// Each change takes the state lock for itself, so nothing is held while
	// you read the plan.
	st, err := rt.LoadState()
	if err != nil {
		return err
	}

	planner := rt.converger(ctx, cfg, st)
	planned, err := planner.Everything(ctx)
	if err != nil {
		return err
	}
	warnFailedRules(rt.Err, planned)
	printPlan(rt.Out, rt.home(), planned.Plan, "all")
	if len(planned.Plan.Actions) == 0 {
		rt.noteChanges(converge.Applied{Plan: planned.Plan})
		err = rt.finishChanges(blockedErr(planned.Plan))
		return err
	}
	n := planned.Plan.Disruptive()
	if n > 0 && !c.Yes {
		if rt.JSON {
			err = fmt.Errorf("%d changes move or remove directories; --json needs --yes to make them", n)
			return err
		}
		question := fmt.Sprintf("Move or remove the %d %s marked > and - above?", n, human.Plural(n, "directory", "directories"))
		if !rt.confirm(question) {
			fmt.Fprintln(rt.Out, "Cancelled; nothing changed.")
			return nil
		}
	}
	applied := planner.Apply(ctx, planned, plan.All)
	rt.noteChanges(applied)
	printResults(rt.Out, rt.Err, rt.home(), applied.Results, resultsSummary)
	err = rt.finishChanges(changesOutcome(applied))
	return err
}

// warnFailedRules says which discovery rules failed as planned was made.
func warnFailedRules(errOut io.Writer, planned converge.Plan) {
	for _, r := range planned.FailedRules {
		fmt.Fprintf(errOut, "warning: rule %s failed, its repos are left as they are: %v\n", r.Rule, r.Err)
	}
}

// applyAuto applies what include allows of planned, a plan of repos, and
// prints what happened and what is left.
func applyAuto(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, planned *plan.Plan, include func(plan.Action) bool) converge.Applied {
	applied := rt.converger(ctx, cfg, st).Apply(ctx, converge.RepoPlan(planned), include)
	reportApplied(rt, applied, include)
	return applied
}

// reportApplied prints how applying what include selects of a plan went, and
// what is left of it, and keeps it for --json.
func reportApplied(rt *Runtime, applied converge.Applied, include func(plan.Action) bool) {
	rt.noteChanges(applied)
	if rt.Quiet {
		printResults(rt.Out, rt.Err, rt.home(), applied.Results, resultsQuiet)
		return
	}
	printResults(rt.Out, rt.Err, rt.home(), applied.Results, resultsEach)
	printPending(rt.Out, rt.home(), applied.Plan, include)
}

// changesOutcome is the outcome of applying a plan: each failed or blocked
// change counts against the changes attempted.
func changesOutcome(applied converge.Applied) error {
	err := outcomeOf(applied.Errors(), applied.Attempted(), "changes failed or could not be made")
	return err
}

// confirm asks question on the terminal; false when there is none to ask on.
func (rt *Runtime) confirm(question string) bool {
	if !isTerminal(rt.In) {
		fmt.Fprintln(rt.Out, "Input is not a terminal; re-run with --yes to apply.")
		return false
	}
	fmt.Fprintf(rt.Out, "%s (y/n): ", question)
	yes := readYes(rt.In)
	return yes
}

// printPlan lists the plan, marking what sync won't apply on its own under
// reconcile.auto (pass "all" when the caller applies everything), and
// returns how many of its actions sync applies on its own.
func printPlan(out io.Writer, home string, p *plan.Plan, auto string) (automatic int) {
	if p.Empty() {
		fmt.Fprintln(out, "Nothing to change: disk and state match config.")
		return 0
	}
	bySync := plan.AutoFilter(auto)
	if len(p.Actions) > 0 {
		fmt.Fprintln(out, "Changes:")
		for _, a := range p.Actions {
			line := describeAction(a, home)
			switch {
			case auto == "all":
			case a.Disruptive:
				line += "   [needs gitstead apply]"
			case a.Serial:
				line += "   [gitstead apply or ws ensure]"
			case bySync(a):
				automatic++
			default:
				line += "   [needs gitstead apply]"
			}
			fmt.Fprintln(out, line)
		}
	}
	printDriftAndBlocked(out, home, p)
	return automatic
}

// printPending lists what a run left for `gitstead apply`, and any drift or
// blocked changes.
func printPending(out io.Writer, home string, p *plan.Plan, applied func(plan.Action) bool) {
	var pending []plan.Action
	for _, a := range p.Actions {
		if !applied(a) {
			pending = append(pending, a)
		}
	}
	if len(pending) > 0 {
		fmt.Fprintln(out, "Waiting for `gitstead apply`:")
		for _, a := range pending {
			fmt.Fprintln(out, describeAction(a, home))
		}
	}
	printDriftAndBlocked(out, home, p)
}

func printDriftAndBlocked(out io.Writer, home string, p *plan.Plan) {
	if len(p.Drift) > 0 {
		fmt.Fprintln(out, "Changed by hand, left alone (reconcile.drift: overwrite restores them):")
		for _, d := range p.Drift {
			fmt.Fprintf(out, "  ! %s %s: gitstead set %s, now %s; config wants %s\n", d.Target, d.What, human.Tildify(d.Recorded, home), human.Tildify(d.Found, home), human.Tildify(d.Wanted, home))
		}
	}
	if len(p.Blocked) > 0 {
		fmt.Fprintln(out, "Not changed:")
		for _, b := range p.Blocked {
			fmt.Fprintf(out, "  x %s: %s\n", b.Target, human.Tildify(b.Reason, home))
		}
	}
}

// resultStyle is how much printResults shows.
type resultStyle int

const (
	resultsQuiet   resultStyle = iota // failures only
	resultsEach                       // every action, for runs that didn't print the plan
	resultsSummary                    // failures, notes and a count, after the plan was printed
)

// printResults prints how applied actions went.
func printResults(out, errOut io.Writer, home string, results []plan.Result, style resultStyle) {
	done := 0
	for _, r := range results {
		line := describeAction(r.Action, home)
		switch {
		case errors.Is(r.Err, plan.ErrSkipped):
			if style != resultsQuiet {
				fmt.Fprintln(out, line+"   skipped")
			}
		case r.Err != nil:
			fmt.Fprintln(errOut, line+"   FAILED: "+human.Tildify(r.Err.Error(), home))
		case r.Info != "":
			done++
			if style != resultsQuiet {
				fmt.Fprintln(out, line+"   "+human.Tildify(r.Info, home))
			}
		default:
			done++
			if style == resultsEach {
				fmt.Fprintln(out, line)
			}
		}
	}
	if style == resultsSummary && len(results) > 0 {
		fmt.Fprintf(out, "Applied %d of %d %s.\n", done, len(results), human.Plural(len(results), "change", "changes"))
	}
}

func blockedErr(p *plan.Plan) error {
	err := outcome(len(p.Blocked), len(p.Blocked), "changes could not be made")
	return err
}

func describeAction(a plan.Action, home string) string {
	symbol := "~"
	switch a.Kind {
	case reconcile.KindClone, reconcile.KindAdopt, workspace.KindCreateWorkspace, workspace.KindCreateCopy:
		symbol = "+"
	case workspace.KindRemoveCopy, workspace.KindRemoveWorkspace, workspace.KindForgetCopy:
		symbol = "-"
	case reconcile.KindMove, workspace.KindMoveCopy:
		symbol = ">"
	}
	line := fmt.Sprintf("  %s %-16s %s", symbol, a.Kind, a.Target)
	if a.Field != "" {
		line += " " + a.Field
	}
	switch {
	case a.From != "" && a.To != "":
		line += ": " + human.Tildify(a.From, home) + " -> " + human.Tildify(a.To, home)
	case a.To != "":
		line += ": " + human.Tildify(a.To, home)
	case a.From != "":
		line += ": " + human.Tildify(a.From, home)
	}
	if a.Note != "" {
		line += " (" + a.Note + ")"
	}
	return line
}
