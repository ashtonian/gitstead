package copies

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
)

// RestoreOptions say what to do with a backup. With neither Into nor Apply it
// is only found, for restoring by hand.
type RestoreOptions struct {
	// Into is a folder to clone the copy into and restore the backup in.
	Into string
	// Apply restores the backup onto the copy itself, which must have no
	// uncommitted changes unless Force is set.
	Apply, Force bool
}

// Restored is what restoring a backup of one copy did.
type Restored struct {
	Name string // the copy's (Copy.Name)
	Path string
	// Backup is nil when there was none to restore; Err then says why.
	Backup *gitops.BackupInfo
	// Into is the folder it was restored into, if it was; Applied reports it
	// was restored onto the copy.
	Into    string
	Applied bool
	Err     error
}

// Restore restores backup id, or "latest", of the one tracked repo ref names
// by its key or a glob. The error is one from before there was a backup to
// restore: the restore's own is in what it returns.
func (s *Service) Restore(ctx context.Context, ref, id string, opts RestoreOptions) (Restored, error) {
	key, repo, err := resolveOneRepo(s.st, ref)
	if err != nil {
		return Restored{}, err
	}
	patchDir := s.cfg.ResolveForRepo(key).Backup.PatchDir
	backup, err := gitops.FindBackup(ctx, repo.LocalPath, patchDir, id)
	if err != nil {
		return Restored{}, err
	}
	restored := restoreBackup(ctx, key, repo.LocalPath, backup, opts)
	return restored, nil
}

// restoreBackup restores backup for the copy called name at path, as opts
// ask.
func restoreBackup(ctx context.Context, name, path string, backup gitops.BackupInfo, opts RestoreOptions) Restored {
	restored := Restored{Name: name, Path: path, Backup: &backup}
	switch {
	case opts.Into != "":
		into := config.ExpandHome(opts.Into)
		err := gitops.RestoreBackupInto(ctx, path, backup, into)
		if err != nil {
			restored.Err = fmt.Errorf("restoring backup %s of %s into %s: %w", backup.ID, name, into, err)
			return restored
		}
		restored.Into = into
	case opts.Apply:
		restored.Err = applyBackup(ctx, name, path, backup, opts.Force)
		restored.Applied = restored.Err == nil
	}
	return restored
}

// applyBackup restores backup onto the copy at path, which must have no
// uncommitted changes unless force is set.
func applyBackup(ctx context.Context, name, path string, backup gitops.BackupInfo, force bool) error {
	if !force {
		status, err := gitops.GetStatus(ctx, path)
		if err != nil {
			err = fmt.Errorf("reading status of %s: %w", name, err)
			return err
		}
		tree := status.StatusString()
		if tree == "dirty" || tree == "conflict" {
			err = fmt.Errorf("%s has uncommitted changes; commit or stash them, use --into, or pass --force", name)
			return err
		}
	}
	err := gitops.ApplyBackup(ctx, path, backup)
	if err != nil {
		err = fmt.Errorf("applying backup %s onto %s: %w", backup.ID, name, err)
		return err
	}
	return nil
}

// resolveOneRepo finds the single tracked repo matching ref (exact key or glob).
func resolveOneRepo(st *state.State, ref string) (string, *state.RepoState, error) {
	exact, tracked := st.Repos[ref]
	if tracked {
		return ref, exact, nil
	}
	var matches []string
	for key := range st.Repos {
		if repourl.MatchKey(ref, key) {
			matches = append(matches, key)
		}
	}
	switch len(matches) {
	case 0:
		err := fmt.Errorf("no tracked repo matches %q", ref)
		return "", nil, err
	case 1:
		key := matches[0]
		return key, st.Repos[key], nil
	default:
		sort.Strings(matches)
		listed := strings.Join(matches, ", ")
		err := fmt.Errorf("%q matches %d repos; be more specific: %s", ref, len(matches), listed)
		return "", nil, err
	}
}
