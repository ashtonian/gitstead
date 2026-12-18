package cmd

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/ashtonian/gitstead/internal/gitops"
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

// reapable reports whether a copy can be removed without losing anything:
// present, clean, nothing under way, and nothing beyond an upstream it has.
// A copy of a replica made past the workspace's agents needn't have an
// upstream: no one resumes it by name, so it goes once the full inspection
// and its agent branch (CommitsOnlyOn) show nothing only it holds.
func reapable(h workspace.CopyHealth, onDemand bool) bool {
	if !h.Present || h.Dirty || h.Untracked || h.Stuck != "" {
		return false
	}
	return onDemand || h.Upstream != "" && h.Ahead == 0
}

func (c *WSPruneCmd) Run(ctx *Context) error {
	if c.Name == "" && !c.All {
		err := errors.New("give a workspace name or --all")
		return err
	}
	cfg, err := ctx.LoadConfig()
	if err != nil {
		return err
	}
	// Unlocked through inspection, prompts and removals; each workspace's
	// removals are recorded with one locked write.
	st, err := ctx.LoadState()
	if err != nil {
		return err
	}
	names := []string{c.Name}
	if c.All {
		names = slices.Sorted(maps.Keys(st.Workspaces))
	}

	if !c.Yes && !c.DryRun && ctx.JSON {
		err = errNeedsYes("ws prune")
		return err
	}
	reaped, failedRemovals := 0, 0
	var doc retiredJSON
	var would []copyRefJSON
	for _, name := range names {
		ws, ok := st.Workspaces[name]
		if !ok {
			fmt.Printf("%s: not a created workspace, skipping\n", name)
			continue
		}
		spec := workspace.FromState(cfg, st, ws)
		if spec.Shared() {
			continue
		}
		var reap []workspace.Located
		for _, h := range workspace.Health(ctx.GoCtx(), spec, spec.Copies()) {
			r := spec.Replica(h.Agent)
			onDemand := r != nil && r.OnDemand
			if !reapable(h, onDemand) {
				continue
			}
			// Health is a summary; deletion needs the full inspection, and
			// anything it can't vouch for is kept.
			work, lost, werr := workspace.UniqueWorkOf(ctx.GoCtx(), spec.Isolation, h.Copy)
			if werr != nil || lost {
				if werr == nil {
					fmt.Printf("  keeping %s: %s\n", h.Label(spec), work)
				}
				continue
			}
			if onDemand {
				// A worktree's branch outlives it, where the next replica of
				// this name would pick it up; keep the replica that shows it.
				only, oerr := gitops.CommitsOnlyOn(ctx.GoCtx(), h.Path, h.Branch)
				if oerr != nil || only > 0 {
					if oerr == nil {
						fmt.Printf("  keeping %s: %d commits only %s has\n", h.Label(spec), only, h.Branch)
					}
					continue
				}
			}
			reap = append(reap, h.Located)
		}
		if len(reap) == 0 {
			continue
		}
		if c.DryRun {
			for _, l := range reap {
				fmt.Printf("  would remove %s\n", l.Label(spec))
				would = append(would, copyRefJSON{l.Label(spec), l.Path})
			}
			reaped += len(reap)
			continue
		}
		question := fmt.Sprintf("Remove %d copies of %q (clean, nothing beyond upstream)?", len(reap), name)
		if !c.Yes && !confirm(question) {
			fmt.Println("Skipped.")
			continue
		}

		byAgent := map[string][]string{}
		for _, l := range reap {
			byAgent[l.Agent] = append(byAgent[l.Agent], l.Path)
		}
		retired := map[string]workspace.Retired{}
		opts := workspace.RetireOptions{StateDir: st.Dir(), ArchiveDir: cfg.Backup.ArchiveDir, Timeout: cfg.Sync.CloneTimeout}
		for _, agent := range slices.Sorted(maps.Keys(byAgent)) {
			r := workspace.Retire(ctx.GoCtx(), spec, ws, agent, byAgent[agent], opts)
			retired[agent] = r
			reaped += len(r.Removed)
			failedRemovals += len(r.Kept)
			reportRetired(spec, r, ctx.Quiet)
			doc.add(spec, r)
		}
		err = recordRetired(cfg, st, name, retired, true)
		if err != nil {
			err = fmt.Errorf("recording %s's removed copies: %w", name, err)
			return err
		}
	}

	if c.DryRun {
		fmt.Printf("%d copies can be removed.\n", reaped)
		if would == nil {
			would = []copyRefJSON{}
		}
		wouldRemove := map[string][]copyRefJSON{"would_remove": would}
		err = ctx.finish(wouldRemove, nil)
		return err
	}
	fmt.Printf("Removed %d copies.\n", reaped)
	if doc.Removed == nil {
		doc.Removed = []copyRefJSON{}
	}
	failed := outcome(failedRemovals, reaped+failedRemovals, "copies could not be removed")
	err = ctx.finish(doc, failed)
	return err
}
