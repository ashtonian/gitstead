package cmd

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/ashtonian/gitstead/internal/workspace"
)

// WSPruneCmd removes copies that hold no unique work, so finished or idle
// agents' copies clean themselves up.
type WSPruneCmd struct {
	Name   string `arg:"" optional:"" help:"Workspace to prune (omit with --all)." predictor:"workspace"`
	All    bool   `help:"Prune every workspace."`
	DryRun bool   `help:"Show what would be removed without removing it." name:"dry-run"`
	Yes    bool   `help:"Skip confirmation."`
}

func (c *WSPruneCmd) Run(ctx context.Context, rt *Runtime) error {
	if c.Name == "" && !c.All {
		err := errors.New("give a workspace name or --all")
		return err
	}
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	// Unlocked through inspection, prompts and removals; each workspace's
	// removals are recorded with one locked write.
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	names := []string{c.Name}
	if c.All {
		names = slices.Sorted(maps.Keys(st.Workspaces))
	}

	if !c.Yes && !c.DryRun && rt.JSON {
		err = errNeedsYes("ws prune")
		return err
	}
	reaped, failedRemovals := 0, 0
	var doc retiredJSON
	var would []copyRefJSON
	for _, name := range names {
		ws, ok := st.Workspaces[name]
		if !ok {
			fmt.Fprintf(rt.Out, "%s: not a created workspace, skipping\n", name)
			continue
		}
		spec := workspace.FromState(cfg, st, ws)
		service := rt.retirement(ctx, cfg, st)
		report := retireReporter{rt, spec}
		reap := service.Prunable(ctx, spec, report)
		if len(reap) == 0 {
			continue
		}
		if c.DryRun {
			refs := wouldRemove(ctx, rt.Out, spec, reap, false)
			would = append(would, refs...)
			reaped += len(reap)
			continue
		}
		question := fmt.Sprintf("Remove %d copies of %q (no unfinished work; merged commits are archived)?", len(reap), name)
		if !c.Yes {
			printIgnored(ctx, rt.Out, spec, reap, false, false)
			if !rt.confirm(question) {
				fmt.Fprintln(rt.Out, "Skipped.")
				continue
			}
		}

		result, pruneErr := service.Prune(ctx, spec, reap, report)
		if pruneErr != nil {
			return pruneErr
		}
		reaped += result.Removed()
		failedRemovals += result.Kept()
		for _, r := range result {
			doc.add(spec, r)
		}
	}

	if c.DryRun {
		fmt.Fprintf(rt.Out, "%d copies can be removed.\n", reaped)
		if would == nil {
			would = []copyRefJSON{}
		}
		listed := map[string][]copyRefJSON{"would_remove": would}
		err = rt.finish(listed, nil)
		return err
	}
	fmt.Fprintf(rt.Out, "Removed %d copies.\n", reaped)
	if doc.Removed == nil {
		doc.Removed = []copyRefJSON{}
	}
	failed := outcome(failedRemovals, reaped+failedRemovals, "copies could not be removed")
	err = rt.finish(doc, failed)
	return err
}
