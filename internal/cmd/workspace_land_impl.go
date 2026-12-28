package cmd

import (
	"context"
	"fmt"

	"github.com/ashtonian/gitstead/internal/forge"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/requests"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// WSLandCmd merges the requests ws publish opened, where they are.
type WSLandCmd struct {
	Name   string   `arg:"" help:"Workspace name." predictor:"workspace"`
	Agents []string `arg:"" optional:"" help:"Agents whose requests to merge; every agent if omitted."`
	Merge  bool     `help:"Merge with a merge commit (default: what the repo prefers of the ways it allows)." xor:"method"`
	Squash bool     `help:"Squash the commits into one." xor:"method"`
	Rebase bool     `help:"Rebase the commits onto the base branch." xor:"method"`
}

func (c *WSLandCmd) method() forge.Method {
	switch {
	case c.Merge:
		return forge.MethodMerge
	case c.Squash:
		return forge.MethodSquash
	case c.Rebase:
		return forge.MethodRebase
	}
	return forge.MethodDefault
}

// landJSON is what landing did to one copy, as --json prints it.
type landJSON struct {
	Copy    string               `json:"copy"`
	Path    string               `json:"path"`
	PR      string               `json:"pr,omitempty"`
	Result  requests.Outcome     `json:"result,omitempty"`
	Request *state.RequestStatus `json:"request,omitempty"`
	Error   string               `json:"error,omitempty"`
}

func (c *WSLandCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	spec, st, err := operationalSpec(ctx, rt, c.Name)
	if err != nil {
		return err
	}
	landed, err := rt.requests(ctx, cfg, st).Land(ctx, spec, c.Agents, c.method(), landReporter{rt, spec})
	if err != nil {
		return err
	}
	doc := make([]landJSON, 0, len(landed))
	failed := 0
	for _, l := range landed {
		if l.Err != nil {
			failed++
		}
		doc = append(doc, landJSON{
			Copy: l.Copy.Label(spec), Path: l.Copy.Path, PR: l.URL,
			Result: l.Outcome, Request: l.Request, Error: human.ErrText(l.Err),
		})
	}
	err = outcome(failed, len(landed), "copies could not be landed")
	err = rt.finish(doc, err)
	return err
}

// landReporter prints what became of each copy of spec as it is landed.
type landReporter struct {
	rt   *Runtime
	spec *workspace.Spec
}

func (r landReporter) Uncommitted(target workspace.Located) {
	fmt.Fprintf(r.rt.Err, "  %s: has uncommitted changes, which its request lacks\n", target.Label(r.spec))
}

func (r landReporter) Landed(l requests.Landed) {
	label := l.Copy.Label(r.spec)
	switch {
	case l.Err != nil:
		fmt.Fprintf(r.rt.Err, "  %s: %v\n", label, l.Err)
	case l.Outcome == requests.Nothing:
		fmt.Fprintf(r.rt.Out, "  %s: %s\n", label, l.Outcome)
	case l.Outcome == requests.Queued:
		fmt.Fprintf(r.rt.Out, "  %s: %s, its forge merges it when it can: %s (%s)\n", label, l.Outcome, l.URL, l.Request.Text())
	default:
		fmt.Fprintf(r.rt.Out, "  %s: %s: %s\n", label, l.Outcome, l.URL)
	}
}
