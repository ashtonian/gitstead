package copies

import (
	"context"
	"fmt"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
)

// backupConfigFor is the backup configuration a repo resolves to.
func (s *Service) backupConfigFor(repoCfg *config.Config) gitops.BackupConfig {
	b := repoCfg.Backup
	backup := gitops.NewBackupConfig(
		gitops.WithStrategy(b.Strategy),
		gitops.WithIncludeUntracked(b.IncludeUntracked),
		gitops.WithUntrackedLimits(int64(b.MaxUntrackedFileMB)<<20, int64(b.MaxUntrackedTotalMB)<<20),
		gitops.WithRetention(gitops.Retention{KeepAll: b.KeepAll, KeepDaily: b.KeepDaily, Max: b.MaxPerCopy}),
		gitops.WithPatchDir(b.PatchDir),
		gitops.WithLogger(s.logger),
	)
	return backup
}

// SkippedSummary names the first few untracked paths a backup left out, and
// why, and counts the rest.
func SkippedSummary(skipped []gitops.SkippedFile) string {
	const show = 3
	var names []string
	for i, file := range skipped {
		if i == show {
			names = append(names, fmt.Sprintf("and %d more", len(skipped)-show))
			break
		}
		names = append(names, file.Path+" ("+file.Reason+")")
	}
	joined := strings.Join(names, ", ")
	return joined
}

// Backup backs up each tracked repo sel covers, whether or not backup is on
// for it, records the outcomes and journals each new backup.
func (s *Service) Backup(ctx context.Context, sel reconcile.Selection) ([]Outcome, error) {
	keys, err := s.clones(sel)
	if err != nil {
		return nil, err
	}
	var jobs []job
	for _, key := range keys {
		backup := s.backupConfigFor(s.cfg.ResolveForRepo(key))
		jobs = append(jobs, s.repoJob(key, s.st.Repos[key], &backup))
	}
	outcomes, err := s.backUp(ctx, jobs)
	if err != nil {
		return nil, err
	}
	for _, o := range outcomes {
		if o.Backup != nil && o.Backup.Outcome == gitops.BackupSaved {
			s.journal.Record(ctx, "backup", o.Name, o.Backup.ID)
		}
	}
	return outcomes, nil
}

// backUp runs jobs without the state lock, then records every outcome in one
// write.
func (s *Service) backUp(ctx context.Context, jobs []job) ([]Outcome, error) {
	outcomes := s.run(ctx, jobs)
	err := s.update(ctx, func(st *state.State) error {
		Record(st, outcomes)
		return nil
	})
	if err != nil {
		err = fmt.Errorf("recording backups: %w", err)
		return nil, err
	}
	return outcomes, nil
}

// RepoBackups are the backups there are of one tracked repo, oldest first, or
// why they couldn't be read.
type RepoBackups struct {
	Repo    string
	Backups []gitops.BackupInfo
	Err     error
}

// Backups lists the backups of each tracked repo sel covers.
func (s *Service) Backups(ctx context.Context, sel reconcile.Selection) ([]RepoBackups, error) {
	keys, err := s.clones(sel)
	if err != nil {
		return nil, err
	}
	var listed []RepoBackups
	for _, key := range keys {
		patchDir := s.cfg.ResolveForRepo(key).Backup.PatchDir
		backups, listErr := gitops.ListBackups(ctx, s.st.Repos[key].LocalPath, patchDir)
		listed = append(listed, RepoBackups{Repo: key, Backups: backups, Err: listErr})
	}
	return listed, nil
}

// RepoBackup is one backup of a tracked repo, whose clone is at Path.
type RepoBackup struct {
	Repo, Path string
	Backup     gitops.BackupInfo
}

// FindBackups finds backup id, or "latest", of each tracked repo sel covers.
// A repo without it is left out.
func (s *Service) FindBackups(ctx context.Context, sel reconcile.Selection, id string) ([]RepoBackup, error) {
	keys, err := s.clones(sel)
	if err != nil {
		return nil, err
	}
	var found []RepoBackup
	for _, key := range keys {
		path := s.st.Repos[key].LocalPath
		patchDir := s.cfg.ResolveForRepo(key).Backup.PatchDir
		backup, findErr := gitops.FindBackup(ctx, path, patchDir, id)
		if findErr != nil {
			continue
		}
		found = append(found, RepoBackup{Repo: key, Path: path, Backup: backup})
	}
	return found, nil
}
