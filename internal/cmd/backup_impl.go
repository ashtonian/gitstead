package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
)

// backupConfigFor is the backup configuration a repo resolves to, logging to
// log.
func backupConfigFor(repoCfg *config.Config, log *slog.Logger) gitops.BackupConfig {
	b := repoCfg.Backup
	backup := gitops.NewBackupConfig(
		gitops.WithStrategy(b.Strategy),
		gitops.WithIncludeUntracked(b.IncludeUntracked),
		gitops.WithUntrackedLimits(int64(b.MaxUntrackedFileMB)<<20, int64(b.MaxUntrackedTotalMB)<<20),
		gitops.WithRetention(gitops.Retention{KeepAll: b.KeepAll, KeepDaily: b.KeepDaily, Max: b.MaxPerCopy}),
		gitops.WithPatchDir(b.PatchDir),
		gitops.WithLogger(log),
	)
	return backup
}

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
		parts = append(parts, fmt.Sprintf("%d untracked path(s) left out: %s", n, skippedSummary(br.Skipped)))
	}
	joined := strings.Join(parts, "; ")
	return joined
}

func skippedSummary(skipped []gitops.SkippedFile) string {
	const show = 3
	var names []string
	for i, s := range skipped {
		if i == show {
			names = append(names, fmt.Sprintf("and %d more", len(skipped)-show))
			break
		}
		names = append(names, s.Path+" ("+s.Reason+")")
	}
	joined := strings.Join(names, ", ")
	return joined
}

func (c *BackupCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}

	// --list and --restore are read-only; load without the lock so they don't
	// fail while a sync is running.
	if c.List || c.Restore != "" {
		st, err := rt.LoadState()
		if err != nil {
			return err
		}
		if c.List {
			err = c.runList(ctx, rt, cfg, st)
			return err
		}
		err = c.runRestore(ctx, rt, cfg, st)
		return err
	}

	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	pass, err := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}.Predicate(cfg)
	if err != nil {
		return err
	}

	// Back up without the state lock, then record every outcome in one write.
	var jobs []copyJob
	for _, key := range slices.Sorted(maps.Keys(st.Repos)) {
		repo := st.Repos[key]
		if !pass(key, repo) || !repo.Cloned {
			continue
		}
		b := backupConfigFor(cfg.ResolveForRepo(key), rt.Logger(ctx))
		jobs = append(jobs, repoJob(cfg, key, repo, &b))
	}
	outcomes := runCopies(ctx, rt.Logger(ctx), jobs, cfg.Concurrency)
	err = st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
		recordCopies(st, outcomes)
		return nil
	})
	if err != nil {
		err = fmt.Errorf("recording backups: %w", err)
		return err
	}

	saved, failed := 0, 0
	for _, o := range outcomes {
		if o.backupErr != nil {
			failed++
			fmt.Fprintf(rt.Err, "  %s: %v\n", o.job.label, o.backupErr)
		}
		br := o.backup
		if br == nil || !br.Dirty() {
			continue
		}
		if br.Outcome == gitops.BackupSaved {
			saved++
			rt.journal(ctx).Record(ctx, "backup", o.job.label, br.ID)
		}
		if !rt.Quiet || len(br.Skipped) > 0 {
			fmt.Fprintf(rt.Out, "  %s: %s\n", o.job.label, describeBackup(br))
		}
	}
	if !rt.Quiet {
		fmt.Fprintf(rt.Out, "Saved %d new backup(s)\n", saved)
	}
	err = rt.finish(copiesJSON(outcomes), outcome(failed, len(jobs), "repos failed to back up"))
	return err
}

func (c *BackupCmd) runList(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State) error {
	pass, err := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}.Predicate(cfg)
	if err != nil {
		return err
	}
	doc := map[string][]backupJSON{}
	failed := 0
	for _, key := range slices.Sorted(maps.Keys(st.Repos)) {
		repo := st.Repos[key]
		if !pass(key, repo) || !repo.Cloned {
			continue
		}
		backups, err := gitops.ListBackups(ctx, repo.LocalPath, cfg.ResolveForRepo(key).Backup.PatchDir)
		if err != nil {
			failed++
			fmt.Fprintf(rt.Err, "  %s: %v\n", key, err)
			continue
		}
		if len(backups) == 0 {
			continue
		}
		fmt.Fprintf(rt.Out, "%s:\n", key)
		for _, b := range backups {
			fmt.Fprintf(rt.Out, "  %s  %s\n", b.ID, backupKinds(b))
			doc[key] = append(doc[key], backupInfoJSON(b))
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

func (c *BackupCmd) runRestore(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State) error {
	pass, err := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}.Predicate(cfg)
	if err != nil {
		return err
	}
	docs := []restoreJSON{}
	for _, key := range slices.Sorted(maps.Keys(st.Repos)) {
		repo := st.Repos[key]
		if !pass(key, repo) || !repo.Cloned {
			continue
		}
		b, err := gitops.FindBackup(ctx, repo.LocalPath, cfg.ResolveForRepo(key).Backup.PatchDir, c.Restore)
		if err != nil {
			continue
		}
		docs = append(docs, restoreJSON{Target: key, Path: repo.LocalPath, Backup: backupInfoJSON(b)})
		printRestoreSteps(rt.Out, repo.LocalPath, key, b)
	}
	if len(docs) == 0 {
		fmt.Fprintf(rt.Out, "No backup %q found for the selected repos.\n", c.Restore)
	} else {
		fmt.Fprintln(rt.Out, "Tip: `gitstead restore <repo> [id]` can apply a backup, or --into a scratch dir.")
	}
	err = rt.finish(docs, nil)
	return err
}
