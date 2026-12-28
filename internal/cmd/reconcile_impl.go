package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/discovery"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/repourl"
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
	plan, _, err := fullPlan(ctx, rt.Err, cfg, st)
	if err != nil {
		return err
	}
	if rt.JSON {
		err = rt.Emit(plan)
		return err
	}
	automatic := printPlan(rt.Out, plan, cfg.Reconcile.Auto)
	if len(plan.Actions) > 0 {
		fmt.Fprintf(rt.Out, "\nsync applies %d of %d on its own (reconcile.auto: %s); `gitstead apply` makes them all.\n", automatic, len(plan.Actions), cfg.Reconcile.Auto)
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

	plan, scope, err := fullPlan(ctx, rt.Err, cfg, st)
	if err != nil {
		return err
	}
	printPlan(rt.Out, plan, "all")
	if len(plan.Actions) == 0 {
		rt.noteChanges(ctx, plan, nil)
		err = rt.finishChanges(blockedErr(plan))
		return err
	}
	n := plan.Disruptive()
	if n > 0 && !c.Yes {
		if rt.JSON {
			err = fmt.Errorf("%d changes move or remove directories; --json needs --yes to make them", n)
			return err
		}
		question := fmt.Sprintf("Move or remove the %d %s marked > and - above?", n, plural(n, "directory", "directories"))
		if !rt.confirm(question) {
			fmt.Fprintln(rt.Out, "Cancelled; nothing changed.")
			return nil
		}
	}
	results := workspace.Apply(ctx, cfg, reconcileEnv(cfg, st), plan, scope, reconcile.All)
	rt.noteChanges(ctx, plan, results)
	printResults(rt.Out, rt.Err, results, resultsSummary)
	err = rt.finishChanges(changesOutcome(results, plan))
	return err
}

// fullPlan discovers and plans every repo and workspace.
func fullPlan(ctx context.Context, errOut io.Writer, cfg *config.Config, st *state.State) (*reconcile.Plan, workspace.Scope, error) {
	results, discovered, err := discovery.RunDiscovery(ctx, cfg, "", "")
	if err != nil {
		return nil, workspace.Scope{}, err
	}
	for _, r := range results {
		if r.Err != nil {
			fmt.Fprintf(errOut, "warning: rule %s failed, its repos are left as they are: %v\n", r.Rule, r.Err)
		}
	}
	scope := workspace.Scope{
		Repos:     true,
		Discovery: reconcile.Scope{Discovered: discovered, Rules: discovery.StaleScopeOf(results, "", "")},
	}
	plan := workspace.Compute(ctx, cfg, st, scope)
	return plan, scope, nil
}

// reconcileEnv is what plans apply to: st, changed one action at a time under
// the state lock, so other gitstead runs keep working while a plan applies.
// The caller must not hold the state lock itself.
func reconcileEnv(cfg *config.Config, st *state.State) *reconcile.Env {
	keep := configuredRoots(cfg, st)
	env := &reconcile.Env{
		State:          st,
		Update:         stateUpdater(cfg, st),
		Concurrency:    cfg.Concurrency,
		ArchiveDir:     cfg.Backup.ArchiveDir,
		IgnoredFor:     cfg.IgnoredFor,
		StateDir:       st.Dir(),
		KeepDirs:       keep,
		CloneTimeout:   cfg.Sync.CloneTimeout,
		LockWait:       cfg.LockTimeout,
		InspectTimeout: cfg.Sync.InspectTimeout,
		Hooks:          hookRunner(cfg, st, nil),
	}
	return env
}

// applyAuto applies what reconcile.auto allows, prints what happened and
// what is left, and returns the failures.
func applyAuto(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, plan *reconcile.Plan, include func(reconcile.Action) bool) []reconcile.Result {
	results := plan.Apply(ctx, reconcileEnv(cfg, st), include)
	reportApplied(ctx, rt, plan, results, include)
	return results
}

// reportApplied logs and prints the results of applying what include
// selects of plan, and what is left.
func reportApplied(ctx context.Context, rt *Runtime, plan *reconcile.Plan, results []reconcile.Result, include func(reconcile.Action) bool) {
	rt.noteChanges(ctx, plan, results)
	if rt.Quiet {
		printResults(rt.Out, rt.Err, results, resultsQuiet)
		return
	}
	printResults(rt.Out, rt.Err, results, resultsEach)
	printPending(rt.Out, plan, include)
}

// changesOutcome is the outcome of applying a plan: each failed or blocked
// change counts against the changes attempted.
func changesOutcome(results []reconcile.Result, plan *reconcile.Plan) error {
	err := outcomeOf(changeErrors(results, plan), len(results)+len(plan.Blocked), "changes failed or could not be made")
	return err
}

// changeErrors are why changes failed: each failed change's error, a change
// skipped for an earlier failure of its target taking that failure's, and
// each blocked change's reason.
func changeErrors(results []reconcile.Result, plan *reconcile.Plan) []error {
	var errs []error
	first := map[string]error{}
	for _, r := range results {
		if r.Err == nil {
			continue
		}
		err := r.Err
		cause, ok := first[r.Action.Target]
		if ok && errors.Is(err, reconcile.ErrSkipped) {
			err = cause
		} else if !ok {
			first[r.Action.Target] = err
		}
		errs = append(errs, err)
	}
	for _, b := range plan.Blocked {
		errs = append(errs, errors.New(b.Reason))
	}
	return errs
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
func printPlan(out io.Writer, p *reconcile.Plan, auto string) (automatic int) {
	if p.Empty() {
		fmt.Fprintln(out, "Nothing to change: disk and state match config.")
		return 0
	}
	bySync := reconcile.AutoFilter(auto)
	if len(p.Actions) > 0 {
		fmt.Fprintln(out, "Changes:")
		for _, a := range p.Actions {
			line := describeAction(a)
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
	printDriftAndBlocked(out, p)
	return automatic
}

// printPending lists what a run left for `gitstead apply`, and any drift or
// blocked changes.
func printPending(out io.Writer, p *reconcile.Plan, applied func(reconcile.Action) bool) {
	var pending []reconcile.Action
	for _, a := range p.Actions {
		if !applied(a) {
			pending = append(pending, a)
		}
	}
	if len(pending) > 0 {
		fmt.Fprintln(out, "Waiting for `gitstead apply`:")
		for _, a := range pending {
			fmt.Fprintln(out, describeAction(a))
		}
	}
	printDriftAndBlocked(out, p)
}

func printDriftAndBlocked(out io.Writer, p *reconcile.Plan) {
	if len(p.Drift) > 0 {
		fmt.Fprintln(out, "Changed by hand, left alone (reconcile.drift: overwrite restores them):")
		for _, d := range p.Drift {
			fmt.Fprintf(out, "  ! %s %s: gitstead set %s, now %s; config wants %s\n", d.Target, d.What, tildify(d.Recorded), tildify(d.Found), tildify(d.Wanted))
		}
	}
	if len(p.Blocked) > 0 {
		fmt.Fprintln(out, "Not changed:")
		for _, b := range p.Blocked {
			fmt.Fprintf(out, "  x %s: %s\n", b.Target, tildify(b.Reason))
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
func printResults(out, errOut io.Writer, results []reconcile.Result, style resultStyle) {
	done := 0
	for _, r := range results {
		line := describeAction(r.Action)
		switch {
		case errors.Is(r.Err, reconcile.ErrSkipped):
			if style != resultsQuiet {
				fmt.Fprintln(out, line+"   skipped")
			}
		case r.Err != nil:
			fmt.Fprintln(errOut, line+"   FAILED: "+tildify(r.Err.Error()))
		case r.Info != "":
			done++
			if style != resultsQuiet {
				fmt.Fprintln(out, line+"   "+tildify(r.Info))
			}
		default:
			done++
			if style == resultsEach {
				fmt.Fprintln(out, line)
			}
		}
	}
	if style == resultsSummary && len(results) > 0 {
		fmt.Fprintf(out, "Applied %d of %d %s.\n", done, len(results), plural(len(results), "change", "changes"))
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func blockedErr(p *reconcile.Plan) error {
	err := outcome(len(p.Blocked), len(p.Blocked), "changes could not be made")
	return err
}

func logResults(ctx context.Context, rt *Runtime, results []reconcile.Result) {
	for _, r := range results {
		if r.Err == nil {
			rt.journal(ctx).Record(ctx, string(r.Action.Kind), r.Action.Target, strings.TrimSpace(r.Action.From+" -> "+r.Action.To))
		}
	}
}

func describeAction(a reconcile.Action) string {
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
		line += ": " + tildify(a.From) + " -> " + tildify(a.To)
	case a.To != "":
		line += ": " + tildify(a.To)
	case a.From != "":
		line += ": " + tildify(a.From)
	}
	if a.Note != "" {
		line += " (" + a.Note + ")"
	}
	return line
}

// tildify prepares text for display: credentials in URLs hidden, paths under
// the home directory shortened.
func tildify(s string) string {
	s = repourl.Redact(s)
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return s
	}
	short := strings.ReplaceAll(s, filepath.Clean(home)+string(filepath.Separator), "~"+string(filepath.Separator))
	return short
}
