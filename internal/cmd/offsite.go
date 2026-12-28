package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/workspace"
)

func (c *RemoteSyncCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	sel := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}
	service := rt.copies(ctx, cfg, st)
	if c.List {
		err = listOffsite(ctx, rt, service, sel)
		return err
	}
	outcomes, err := service.PushOffsite(ctx, sel, c.DryRun)
	if err != nil {
		return err
	}

	pushed, failed := 0, 0
	for _, o := range outcomes {
		errs := o.Failures()
		if len(errs) > 0 {
			failed++
			fmt.Fprintf(rt.Err, "  %s: %v\n", o.Name, errors.Join(errs...))
			continue
		}
		if !o.WentOffsite() {
			continue
		}
		pushed++
		if !rt.Quiet || c.DryRun {
			if !o.OffsitePlan.Empty() {
				fmt.Fprintf(rt.Out, "  %s: %s\n", o.Name, describeOffsite(o.OffsitePlan, c.DryRun))
			}
			for _, path := range slices.Sorted(maps.Keys(o.OffsiteSubs)) {
				planned := o.OffsiteSubs[path].Plan
				if !planned.Empty() {
					fmt.Fprintf(rt.Out, "  %s, submodule %s: %s\n", o.Name, path, describeOffsite(planned, c.DryRun))
				}
			}
		}
	}
	if !rt.Quiet {
		verb := "Updated"
		if c.DryRun {
			verb = "Would update"
		}
		fmt.Fprintf(rt.Out, "%s offsite copies of %d of %d working copies\n", verb, pushed, len(outcomes))
	}
	err = rt.finish(copiesJSON(outcomes), outcome(failed, len(outcomes), "working copies failed to go offsite"))
	return err
}

func describeOffsite(p gitops.OffsitePlan, dryRun bool) string {
	var wrote, deleted []string
	for _, r := range p.Push {
		src, dst, _ := strings.Cut(r, ":")
		if src == "" {
			deleted = append(deleted, dst)
		} else {
			wrote = append(wrote, dst)
		}
	}
	var parts []string
	if len(wrote) > 0 {
		parts = append(parts, "push "+strings.Join(wrote, ", "))
	}
	if len(deleted) > 0 {
		parts = append(parts, "delete "+strings.Join(deleted, ", "))
	}
	switch {
	case p.Bundle == nil:
	case len(p.Bundle) == 0:
		parts = append(parts, "remove the unpushed-commits bundle")
	default:
		parts = append(parts, fmt.Sprintf("bundle %s", strings.Join(slices.Sorted(maps.Keys(p.Bundle)), ", ")))
	}
	s := strings.Join(parts, "; ")
	if !dryRun {
		s = strings.NewReplacer("push ", "pushed ", "delete ", "deleted ", "remove ", "removed ", "bundle ", "bundled ").Replace(s)
	}
	return s
}

// copyReporter prints what an operation on copies did while it goes on with
// the rest. spec is the workspace whose copies they are, if they are one's.
type copyReporter struct {
	rt   *Runtime
	spec *workspace.Spec
}

func (r copyReporter) SafetyBackup(target workspace.Located, backup *gitops.BackupResult) {
	if r.rt.Quiet {
		return
	}
	fmt.Fprintf(r.rt.Out, "  safety backup: %s (%s)\n", shortLabel(r.spec, target, r.rt.home()), describeBackup(backup))
}

func (r copyReporter) OffsiteListed(repo copies.RepoOffsite) {
	if repo.Err != nil {
		fmt.Fprintf(r.rt.Err, "  %s: %v\n", repo.Repo, repo.Err)
		return
	}
	printOffsiteRefs(r.rt.Out, repo.Repo, repo.Refs)
}

func (r copyReporter) CopyRestored(restored copies.Restored) {
	switch {
	case errors.Is(restored.Err, copies.ErrMissing):
		fmt.Fprintf(r.rt.Out, "  %s: not present (run 'gitstead ws ensure %s' to make it again, then restore)\n", restored.Name, r.spec.Name)
		return
	case nothingToRestore(restored):
		fmt.Fprintf(r.rt.Out, "  %s: no local backup found\n", restored.Name)
		return
	}
	if restored.Backup != nil {
		printRestored(r.rt.Out, restored)
	}
	if restored.Err != nil {
		fmt.Fprintf(r.rt.Err, "  %s: %v\n", restored.Name, restored.Err)
	}
}

// nothingToRestore reports whether a copy was passed over: it isn't there, or
// has no backup.
func nothingToRestore(restored copies.Restored) bool {
	unsaved := restored.Backup == nil && errors.Is(restored.Err, gitops.ErrNoBackup)
	nothing := unsaved || errors.Is(restored.Err, copies.ErrMissing)
	return nothing
}

// listOffsite shows, for each selected repo, what every machine and copy left
// on its backup remote, and how to get it back.
func listOffsite(ctx context.Context, rt *Runtime, service *copies.Service, sel reconcile.Selection) error {
	repos, err := service.ListOffsite(ctx, sel, copyReporter{rt: rt})
	if err != nil {
		return err
	}
	failed := 0
	doc := map[string]remoteRefsJSON{}
	for _, repo := range repos {
		switch {
		case repo.Err != nil:
			failed++
		case len(repo.Refs.Refs) > 0 || len(repo.Refs.Submodules) > 0:
			doc[repo.Repo] = offsiteRefsJSON(repo.Refs)
		}
	}
	if len(repos) > failed {
		fmt.Fprintln(rt.Out, `
Restore from inside a clone of the repo (a submodule's, from inside it):
  uncommitted work:   git fetch <remote> <.../wip/<id>> && git stash apply --index FETCH_HEAD
  a visible WIP ref:  git fetch <remote> <refs/heads/gitstead/wip/...> && git cherry-pick --no-commit FETCH_HEAD
  unpushed commits:   git fetch <remote> <.../heads/<branch>>:refs/heads/<branch>-recovered`)
	}
	err = rt.finish(doc, outcome(failed, len(repos), "repos' remotes could not be listed"))
	return err
}

func printOffsiteRefs(out io.Writer, key string, refs copies.OffsiteRefs) {
	if len(refs.Refs) > 0 {
		fmt.Fprintf(out, "%s (%s):\n", key, refs.Remote)
		for _, ref := range refs.Refs {
			fmt.Fprintf(out, "  %s\n", ref)
		}
	}
	for _, sub := range slices.Sorted(maps.Keys(refs.Submodules)) {
		fmt.Fprintf(out, "%s, submodule %s (%s):\n", key, sub, refs.Submodules[sub].Remote)
		for _, ref := range refs.Submodules[sub].Refs {
			fmt.Fprintf(out, "  %s\n", ref)
		}
	}
}
