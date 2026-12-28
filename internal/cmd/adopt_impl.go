package cmd

import (
	"context"

	"github.com/ashtonian/gitstead/internal/inventory"
)

func (c *AdoptCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	// Adopting locks the state per change, so this reads it unlocked.
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	service, report := rt.inventory(ctx, cfg, st), addReporter{rt}
	opts := inventory.AdoptOptions{Tags: splitTags(c.Tag), DryRun: c.DryRun}
	if !c.Scan {
		added, adoptErr := service.Adopt(ctx, c.Path, opts, report)
		err = rt.finishChanges(addedOutcome(added, adoptErr))
		return err
	}
	clones, err := service.AdoptAll(ctx, c.Path, opts, report)
	if err != nil {
		err = rt.finishChanges(err)
		return err
	}
	failed := 0
	for _, clone := range clones {
		cloneErr := addedOutcome(clone.Added, clone.Err)
		if cloneErr != nil {
			failed++
		}
	}
	err = rt.finishChanges(outcome(failed, len(clones), "repos could not be adopted"))
	return err
}
