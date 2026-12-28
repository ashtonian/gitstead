package cmd

import (
	"context"
	"fmt"

	"github.com/ashtonian/gitstead/internal/reconcile"
)

// MirrorCmd makes or updates the mirrors of the repos mirroring is on for.
type MirrorCmd struct {
	Repos string `help:"Only repos matching this glob." predictor:"repo"`
	Tag   string `help:"Only repos with this tag." predictor:"tag"`
	Set   string `help:"Only repos in this named set (from config 'sets:')." predictor:"set"`
	Force bool   `help:"Update every selected mirror, however recently it was."`
}

func (c *MirrorCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	sel := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}
	result, err := rt.mirrors(ctx, cfg, st).Mirror(ctx, sel, c.Force)
	if err != nil {
		return err
	}
	outcomes, recent, failed := result.Outcomes, result.SkippedRecent, result.Failed()
	if len(outcomes) == 0 && recent == 0 {
		fmt.Fprintln(rt.Out, "No repo to mirror: turn mirror.enabled on, or mirror some with accounts[].mirror or overrides[].mirror.")
		err = rt.finish(map[string]any{"mirrors": []mirrorJSON{}, "skipped_recent": 0}, nil)
		return err
	}
	for _, o := range outcomes {
		switch {
		case o.Err != nil:
			fmt.Fprintf(rt.Err, "  x %s: %v\n", o.Repo, o.Err)
		case !rt.Quiet && o.Created:
			fmt.Fprintf(rt.Out, "  + %s: mirrored at %s\n", o.Repo, rt.tildify(o.Path))
		case !rt.Quiet:
			fmt.Fprintf(rt.Out, "  ~ %s: updated\n", o.Repo)
		}
	}
	if !rt.Quiet {
		fmt.Fprintf(rt.Out, "Mirrors: %d updated, %d skipped (within mirror.interval; --force updates them), %d failed\n", len(outcomes)-failed, recent, failed)
	}
	err = rt.finish(map[string]any{"mirrors": mirrorsJSON(outcomes), "skipped_recent": recent},
		outcome(failed, len(outcomes), "mirrors failed"))
	return err
}
