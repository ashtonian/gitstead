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

// reapable reports whether a copy can be removed without losing anything:
// present, clean, nothing under way, and nothing beyond an upstream it has.
// A copy of a replica made past the workspace's agents needn't have an
// upstream: no one resumes it by name, so it goes once the full inspection
// and its agent branch (UnfinishedOnBranch) show no work left in it.
func reapable(h workspace.CopyHealth, onDemand bool) bool {
	if !h.Present || h.Dirty || h.Untracked || h.Stuck != "" {
		return false
	}
	landed := onDemand || h.Upstream != "" && h.Ahead == 0
	return landed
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
		if spec.Shared() {
			continue
		}
		onDemand := func(agent string) bool {
			r := spec.Replica(agent)
			extra := r != nil && r.OnDemand
			return extra
		}
		var candidates []workspace.CopyHealth
		var targets []workspace.Located
		for _, h := range workspace.Health(ctx, spec, spec.Copies()) {
			if reapable(h, onDemand(h.Agent)) {
				candidates = append(candidates, h)
				targets = append(targets, h.Located)
			}
		}
		// A remote branch deleted since the last fetch no longer keeps the
		// commits it had, so each is fetched before it is asked about.
		fetched := fetchCopies(ctx, cfg, st, spec, targets, fetchPushed(spec))
		var reap []workspace.Located
		for i, h := range candidates {
			if fetched[i].Err != nil {
				fmt.Fprintf(rt.Out, "  keeping %s: can't tell what its remote still has: %v\n", h.Label(spec), fetched[i].Err)
				continue
			}
			// Health is a summary; deletion needs the full inspection, and
			// anything it can't vouch for is kept.
			work, lost, werr := spec.UnfinishedWork(ctx, h.Located)
			if werr != nil {
				fmt.Fprintf(rt.Out, "  keeping %s: %s, and can't tell whether it can go: %v\n", h.Label(spec), work, werr)
				continue
			}
			if lost {
				fmt.Fprintf(rt.Out, "  keeping %s: %s\n", h.Label(spec), work)
				continue
			}
			if onDemand(h.Agent) {
				// A worktree's branch outlives it, where the next replica of
				// this name would pick it up; keep the replica that shows it.
				only, oerr := spec.UnfinishedOnBranch(ctx, h.Located)
				if oerr != nil {
					fmt.Fprintf(rt.Out, "  keeping %s: can't tell whether %s's commits can go: %v\n", h.Label(spec), h.Branch, oerr)
					continue
				}
				if only > 0 {
					fmt.Fprintf(rt.Out, "  keeping %s: %d commits only %s has\n", h.Label(spec), only, h.Branch)
					continue
				}
			}
			reap = append(reap, h.Located)
		}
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

		byAgent := map[string][]string{}
		for _, l := range reap {
			byAgent[l.Agent] = append(byAgent[l.Agent], l.Path)
		}
		retired := map[string]workspace.Retired{}
		guard := deletionGuard(cfg, st)
		opts := workspace.RetireOptions{StateDir: st.Dir(), ArchiveDir: cfg.Backup.ArchiveDir, Timeout: cfg.Sync.CloneTimeout, Guard: guard, Now: rt.Now}
		for _, agent := range slices.Sorted(maps.Keys(byAgent)) {
			r := workspace.Retire(ctx, spec, ws, agent, byAgent[agent], opts)
			retired[agent] = r
			reaped += len(r.Removed)
			failedRemovals += len(r.Kept)
			reportRetired(rt.Out, rt.Err, rt.home(), spec, r, rt.Quiet)
			doc.add(spec, r)
		}
		err = recordRetired(ctx, cfg, st, name, retired, true)
		if err != nil {
			err = fmt.Errorf("recording %s's removed copies: %w", name, err)
			return err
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
