package cmd

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
)

// describeBackup summarises a backup run for one line of output.
func describeBackup(br *gitops.BackupResult) string {
	var parts []string
	switch br.Outcome {
	case gitops.BackupSaved:
		parts = append(parts, "backed up "+br.ID)
	case gitops.BackupUnchanged:
		parts = append(parts, "unchanged since "+br.ID)
	default:
		parts = append(parts, "clean")
	}
	if br.IndexUnmerged {
		parts = append(parts, "index had conflicts, kept as unstaged")
	}
	n := len(br.Submodules)
	if n > 0 {
		parts = append(parts, fmt.Sprintf("with %d submodule(s): %s", n, strings.Join(slices.Sorted(maps.Keys(br.Submodules)), ", ")))
	}
	n = len(br.Skipped)
	if n > 0 {
		parts = append(parts, fmt.Sprintf("%d untracked path(s) left out: %s", n, copies.SkippedSummary(br.Skipped)))
	}
	joined := strings.Join(parts, "; ")
	return joined
}

func (c *BackupCmd) Run(ctx context.Context, rt *Runtime) error {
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
	switch {
	case c.List:
		err = listBackups(ctx, rt, service, sel)
		return err
	case c.Restore != "":
		err = findBackups(ctx, rt, service, sel, c.Restore)
		return err
	}
	outcomes, err := service.Backup(ctx, sel)
	if err != nil {
		return err
	}

	saved, failed := 0, 0
	for _, o := range outcomes {
		if o.BackupErr != nil {
			failed++
			fmt.Fprintf(rt.Err, "  %s: %v\n", o.Name, o.BackupErr)
		}
		if o.Backup == nil || !o.Backup.Dirty() {
			continue
		}
		if o.Backup.Outcome == gitops.BackupSaved {
			saved++
		}
		if !rt.Quiet || len(o.Backup.Skipped) > 0 {
			fmt.Fprintf(rt.Out, "  %s: %s\n", o.Name, describeBackup(o.Backup))
		}
	}
	if !rt.Quiet {
		fmt.Fprintf(rt.Out, "Saved %d new backup(s)\n", saved)
	}
	err = rt.finish(copiesJSON(outcomes), outcome(failed, len(outcomes), "repos failed to back up"))
	return err
}

func listBackups(ctx context.Context, rt *Runtime, service *copies.Service, sel reconcile.Selection) error {
	repos, err := service.Backups(ctx, sel)
	if err != nil {
		return err
	}
	doc := map[string][]backupJSON{}
	failed := 0
	for _, repo := range repos {
		if repo.Err != nil {
			failed++
			fmt.Fprintf(rt.Err, "  %s: %v\n", repo.Repo, repo.Err)
			continue
		}
		if len(repo.Backups) == 0 {
			continue
		}
		fmt.Fprintf(rt.Out, "%s:\n", repo.Repo)
		for _, b := range repo.Backups {
			fmt.Fprintf(rt.Out, "  %s  %s\n", b.ID, backupKinds(b))
			doc[repo.Repo] = append(doc[repo.Repo], backupInfoJSON(b))
		}
	}
	err = rt.finish(doc, outcome(failed, failed+len(doc), "repos' backups could not be read"))
	return err
}

// backupKinds says what a backup consists of.
func backupKinds(b gitops.BackupInfo) string {
	var kinds []string
	if b.Ref != "" {
		kinds = append(kinds, "snapshot")
	}
	if b.PatchDir != "" {
		kinds = append(kinds, "patch")
	}
	if b.Meta != nil && len(b.Meta.Skipped) > 0 {
		kinds = append(kinds, fmt.Sprintf("%d untracked path(s) left out", len(b.Meta.Skipped)))
	}
	joined := strings.Join(kinds, ", ")
	return joined
}

// findBackups prints how to restore backup id of each selected repo that has
// it.
func findBackups(ctx context.Context, rt *Runtime, service *copies.Service, sel reconcile.Selection, id string) error {
	found, err := service.FindBackups(ctx, sel, id)
	if err != nil {
		return err
	}
	docs := []restoreJSON{}
	for _, f := range found {
		docs = append(docs, restoreJSON{Target: f.Repo, Path: f.Path, Backup: backupInfoJSON(f.Backup)})
		printRestoreSteps(rt.Out, f.Path, f.Repo, f.Backup)
	}
	if len(docs) == 0 {
		fmt.Fprintf(rt.Out, "No backup %q found for the selected repos.\n", id)
	} else {
		fmt.Fprintln(rt.Out, "Tip: `gitstead restore <repo> [id]` can apply a backup, or --into a scratch dir.")
	}
	err = rt.finish(docs, nil)
	return err
}
