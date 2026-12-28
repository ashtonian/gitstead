// Package converge brings tracked repos and workspaces in line with config:
// the plan across both, and applying one. It creates workspaces that way too,
// and runs the hooks of their copies again.
package converge

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/discovery"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Planner plans across repos and workspaces, and applies plans.
type Planner struct {
	cfg        *config.Config
	st         *state.State
	update     workspace.Update
	workspaces *workspace.Planner
	journal    *oplog.Journal
}

// NewPlanner returns a Planner of what cfg asks for. st is kept current by
// update, which saves each change; workspaces plans the workspaces, and the
// repos they are made from; journal gets each change applied.
func NewPlanner(cfg *config.Config, st *state.State, update workspace.Update, workspaces *workspace.Planner, journal *oplog.Journal) *Planner {
	planner := &Planner{cfg: cfg, st: st, update: update, workspaces: workspaces, journal: journal}
	return planner
}

// Plan is a plan and what it covers, which applying it goes by.
type Plan struct {
	Plan *plan.Plan
	// FailedRules are the discovery rules that failed: the repos they find
	// are left as they are.
	FailedRules []discovery.DiscoverResult
	// workspaces are those it covers; nil when it covers repos only.
	workspaces *workspace.Scope
}

// RepoPlan is planned, a plan that covers repos only, as Apply takes it.
func RepoPlan(planned *plan.Plan) Plan {
	repos := Plan{Plan: planned}
	return repos
}

// Everything discovers and plans every repo and workspace.
func (p *Planner) Everything(ctx context.Context) (Plan, error) {
	results, discovered, err := discovery.RunDiscovery(ctx, p.cfg, "", "")
	if err != nil {
		return Plan{}, err
	}
	var failed []discovery.DiscoverResult
	for _, r := range results {
		if r.Err != nil {
			failed = append(failed, r)
		}
	}
	rules := discovery.StaleScopeOf(results, "", "")
	desired, blocked := reconcile.Repos(p.cfg, p.st, discovered, rules)
	everyWorkspace := workspace.Scope{}
	computed := p.workspaces.Compute(ctx, p.cfg, desired, blocked, everyWorkspace)
	planned := Plan{Plan: computed, FailedRules: failed, workspaces: &everyWorkspace}
	return planned, nil
}

// Applied is a plan that was applied, and how each change attempted went.
type Applied struct {
	Plan    *plan.Plan
	Results []plan.Result
}

// Apply applies the actions of planned that include selects, and records in
// the journal each change made. Workspaces are made from repos, so those it
// covers are planned again once its repo actions are done (see
// workspace.Planner.Apply).
func (p *Planner) Apply(ctx context.Context, planned Plan, include func(plan.Action) bool) Applied {
	var results []plan.Result
	if planned.workspaces == nil {
		results = planned.Plan.Apply(ctx, p.update, p.cfg.Concurrency, include)
	} else {
		results = p.workspaces.Apply(ctx, p.cfg, planned.Plan, *planned.workspaces, include)
	}
	for _, r := range results {
		if r.Err == nil {
			detail := strings.TrimSpace(r.Action.From + " -> " + r.Action.To)
			p.journal.Record(ctx, string(r.Action.Kind), r.Action.Target, detail)
		}
	}
	applied := Applied{Plan: planned.Plan, Results: results}
	return applied
}

// Errors are why changes failed: each failed change's error, a change skipped
// for an earlier failure of its target taking that failure's, and each
// blocked change's reason.
func (a Applied) Errors() []error {
	var errs []error
	first := map[string]error{}
	for _, r := range a.Results {
		if r.Err == nil {
			continue
		}
		err := r.Err
		cause, ok := first[r.Action.Target]
		if ok && errors.Is(err, plan.ErrSkipped) {
			err = cause
		} else if !ok {
			first[r.Action.Target] = err
		}
		errs = append(errs, err)
	}
	for _, b := range a.Plan.Blocked {
		reason := errors.New(b.Reason)
		errs = append(errs, reason)
	}
	return errs
}

// Attempted is how many changes were tried, or couldn't be.
func (a Applied) Attempted() int {
	attempted := len(a.Results) + len(a.Plan.Blocked)
	return attempted
}

// Ensure makes what is missing of the workspaces scope covers: workspaces
// declared in config or given in scope.Extra, agents and repos added to them,
// copies gone from disk, and the repos they name that aren't tracked yet.
// Moves and removals wait for `gitstead apply`.
func (p *Planner) Ensure(ctx context.Context, scope workspace.Scope) Applied {
	computed := p.workspaces.Compute(ctx, p.cfg, nil, nil, scope)
	if computed.Empty() {
		nothing := Applied{Plan: computed}
		return nothing
	}
	applied := p.Apply(ctx, Plan{Plan: computed, workspaces: &scope}, plan.Safe)
	return applied
}

// MakeReplica makes the copies of agent's new replica of workspace name,
// which a claim holds, as Ensure makes missing copies, and nothing else of
// the workspace. What it applied comes back with the error too.
func (p *Planner) MakeReplica(ctx context.Context, name, agent string) (Applied, error) {
	decl := p.cfg.FindWorkspace(name)
	if decl == nil {
		err := fmt.Errorf("workspace %q isn't declared in config, so it has no max_agents to grow to", name)
		nothing := Applied{Plan: &plan.Plan{}}
		return nothing, err
	}
	scope := only(name)
	scope.Grow = map[string][]string{name: {agent}}
	replica := name + "/" + agent
	mine := func(target string) bool {
		of := target == replica || strings.HasPrefix(target, replica+"/")
		return of
	}
	include := func(a plan.Action) bool {
		included := mine(a.Target) && plan.Safe(a)
		return included
	}
	computed := p.workspaces.Compute(ctx, p.cfg, nil, nil, scope)
	applied := p.Apply(ctx, Plan{Plan: computed, workspaces: &scope}, include)
	var errs []error
	for _, r := range applied.Results {
		if r.Err != nil && include(r.Action) {
			errs = append(errs, fmt.Errorf("%s: %w", r.Action.Target, r.Err))
		}
	}
	for _, b := range applied.Plan.Blocked {
		if mine(b.Target) {
			errs = append(errs, fmt.Errorf("%s: %s", b.Target, b.Reason))
		}
	}
	err := errors.Join(errs...)
	if err != nil {
		return applied, err
	}
	made := p.st.Workspaces[name].Replica(agent)
	if made == nil {
		err = fmt.Errorf("no copy of %s was made", replica)
		return applied, err
	}
	return applied, nil
}
