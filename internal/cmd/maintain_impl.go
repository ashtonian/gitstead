package cmd

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"golang.org/x/sync/errgroup"

	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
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
	pass, err := sel.Predicate(cfg)
	if err != nil {
		return err
	}

	var jobs []copyJob
	for _, key := range slices.Sorted(maps.Keys(st.Repos)) {
		repo := st.Repos[key]
		if pass(key, repo) && repo.Cloned && gitops.HasGitDir(repo.LocalPath) {
			jobs = append(jobs, copyJob{label: key, repoKey: key, path: repo.LocalPath})
		}
	}
	jobs = addCopyJobs(jobs, st, sel, pass, func(ws *state.WorkspaceState, agent string, cs state.CopyState) *copyJob {
		if !ownsObjects(ws) {
			return nil
		}
		job := &copyJob{label: workspace.LabelOf(ws, agent, cs.Path), workspace: ws.Name, agent: agent, path: cs.Path}
		return job
	})

	outcomes := make([]copyOutcome, len(jobs))
	var g errgroup.Group
	g.SetLimit(max(cfg.Concurrency, 1))
	for i, job := range jobs {
		g.Go(func() error {
			o := copyOutcome{job: job}
			o.upkeep, o.upkeepSkipped, o.upkeepErr = upkeep(ctx, job.path, cfg.Maintenance, c.DryRun)
			outcomes[i] = o
			return nil
		})
	}
	_ = g.Wait()

	verb := "removed"
	if c.DryRun {
		verb = "would remove"
	}
	var bytes int64
	maintained, skipped, failed := 0, 0, 0
	for _, o := range outcomes {
		switch {
		case o.upkeepErr != nil:
			failed++
			fmt.Fprintf(rt.Err, "  %s: %v\n", o.job.label, o.upkeepErr)
		case o.upkeepSkipped != "":
			skipped++
			if !rt.Quiet {
				fmt.Fprintf(rt.Out, "  %s: skipped, %s\n", o.job.label, o.upkeepSkipped)
			}
		case o.upkeep.Maintained:
			maintained++
		}
		if len(o.upkeep.Removed) == 0 {
			continue
		}
		bytes += o.upkeep.Bytes
		if !c.DryRun {
			rt.journal(ctx).Record(ctx, "maintain", o.job.repoKey, fmt.Sprintf("path=%s temp_packs=%d bytes=%d", o.job.path, len(o.upkeep.Removed), o.upkeep.Bytes))
		}
		if !rt.Quiet {
			fmt.Fprintf(rt.Out, "  %s: %s %d temporary packs, %s\n", o.job.label, verb, len(o.upkeep.Removed), human.Bytes(o.upkeep.Bytes))
		}
	}
	if !rt.Quiet {
		if c.DryRun {
			fmt.Fprintf(rt.Out, "Would remove %s of temporary packs from %d copies.\n", human.Bytes(bytes), len(jobs))
		} else {
			fmt.Fprintf(rt.Out, "Upkeep: %d copies, %s of temporary packs removed, %d maintained, %d skipped (busy), %d failed.\n",
				len(jobs), human.Bytes(bytes), maintained, skipped, failed)
		}
	}
	err = rt.finish(copiesJSON(outcomes), outcome(failed, len(jobs), "copies failed upkeep"))
	return err
}
