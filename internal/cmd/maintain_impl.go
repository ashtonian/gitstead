package cmd

import (
	"context"
	"fmt"

	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/reconcile"
)

// MaintainCmd gives tracked clones and workspace copies the upkeep sync
// gives them under maintenance.enabled, now, whether or not it is on.
type MaintainCmd struct {
	Repos  string `help:"Filter to repos matching glob, and their workspace copies." default:"" predictor:"repo"`
	Tag    string `help:"Filter by tag." default:"" predictor:"tag"`
	Set    string `help:"Filter by named set (from config 'sets:')." default:"" predictor:"set"`
	DryRun bool   `help:"List the temporary packs that would be removed, and change nothing." name:"dry-run"`
}

func (c *MaintainCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	sel := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}
	outcomes, err := rt.copies(ctx, cfg, st).Maintain(ctx, sel, c.DryRun)
	if err != nil {
		return err
	}

	verb := "removed"
	if c.DryRun {
		verb = "would remove"
	}
	var bytes int64
	maintained, skipped, failed := 0, 0, 0
	for _, o := range outcomes {
		switch {
		case o.UpkeepErr != nil:
			failed++
			fmt.Fprintf(rt.Err, "  %s: %v\n", o.Name, o.UpkeepErr)
		case o.UpkeepSkipped != "":
			skipped++
			if !rt.Quiet {
				fmt.Fprintf(rt.Out, "  %s: skipped, %s\n", o.Name, o.UpkeepSkipped)
			}
		case o.Upkeep.Maintained:
			maintained++
		}
		if len(o.Upkeep.Removed) == 0 {
			continue
		}
		bytes += o.Upkeep.Bytes
		if !rt.Quiet {
			fmt.Fprintf(rt.Out, "  %s: %s %d temporary packs, %s\n", o.Name, verb, len(o.Upkeep.Removed), human.Bytes(o.Upkeep.Bytes))
		}
	}
	if !rt.Quiet {
		if c.DryRun {
			fmt.Fprintf(rt.Out, "Would remove %s of temporary packs from %d copies.\n", human.Bytes(bytes), len(outcomes))
		} else {
			fmt.Fprintf(rt.Out, "Upkeep: %d copies, %s of temporary packs removed, %d maintained, %d skipped (busy), %d failed.\n",
				len(outcomes), human.Bytes(bytes), maintained, skipped, failed)
		}
	}
	err = rt.finish(copiesJSON(outcomes), outcome(failed, len(outcomes), "copies failed upkeep"))
	return err
}
