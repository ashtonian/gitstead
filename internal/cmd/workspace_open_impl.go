package cmd

import (
	"context"

	"github.com/ashtonian/gitstead/internal/fleet"
)

// WSOpenCmd opens a workspace's agents with a launcher, as a fleet of one:
// each agent's terminal runs `ws run`, which checks its copies, runs it under
// its lease and leaves a shell in its replica.
type WSOpenCmd struct {
	Name     string `arg:"" help:"Workspace name." predictor:"workspace"`
	NoEnsure bool   `name:"no-ensure" help:"Don't make the workspace's missing copies first."`
	launchFlags
}

func (c *WSOpenCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	service := rt.fleets(ctx, cfg, st)
	if !c.NoEnsure && !c.Print && cfg.FindWorkspace(c.Name) != nil {
		err = ensureFleet(ctx, rt, service, []string{c.Name})
		if err != nil {
			return err
		}
	}
	alone := fleet.OfWorkspace(c.Name)
	openings, err := service.Openings(ctx, alone, alone.Parts(), c.options())
	if err != nil {
		return err
	}
	if c.Print {
		err = printOpenings(ctx, rt, openings)
		return err
	}
	// Under --json stdout isn't a terminal to attach.
	opened, err := service.Open(ctx, openings[0], c.NoAttach || rt.JSON)
	err = rt.finish(newOpenedJSON(opened), err)
	return err
}
