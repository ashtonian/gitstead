package cmd

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/shellutil"
	"github.com/ashtonian/gitstead/internal/state"
)

// printRestoreSteps prints the commands that restore backup b by hand onto the
// copy at localPath.
func printRestoreSteps(out io.Writer, localPath, label string, b gitops.BackupInfo) {
	fmt.Fprintf(out, "To restore backup %s of %s (onto a clean tree):\n", b.ID, label)
	fmt.Fprintf(out, "  cd %s\n", shellutil.Quote(localPath))
	for _, cmd := range b.RestoreCommands() {
		fmt.Fprintf(out, "  %s\n", cmd)
	}
	if b.Meta != nil && len(b.Meta.Skipped) > 0 {
		fmt.Fprintf(out, "  (not in this backup: %s)\n", skippedSummary(b.Meta.Skipped))
	}
	fmt.Fprintln(out)
}

// restoreBackup restores b for the copy at localPath into a scratch directory,
// onto the copy itself, or prints how to, and says which.
func restoreBackup(ctx context.Context, out io.Writer, localPath, label string, b gitops.BackupInfo, into string, apply, force bool) (restoreJSON, error) {
	doc := restoreJSON{Target: label, Path: localPath, Backup: backupInfoJSON(b)}
	err := func() error {
		switch {
		case into != "":
			into = config.ExpandHome(into)
			err := gitops.RestoreBackupInto(ctx, localPath, b, into)
			if err != nil {
				err = fmt.Errorf("restoring backup %s of %s into %s: %w", b.ID, label, into, err)
				return err
			}
			doc.Into = into
			fmt.Fprintf(out, "Restored backup %s of %s into %s.\n", b.ID, label, into)
		case apply:
			if !force {
				rs, err := gitops.GetStatus(ctx, localPath)
				if err != nil {
					err = fmt.Errorf("reading status of %s: %w", label, err)
					return err
				}
				state := rs.StatusString()
				if state == "dirty" || state == "conflict" {
					err = fmt.Errorf("%s has uncommitted changes; commit or stash them, use --into, or pass --force", label)
					return err
				}
			}
			err := gitops.ApplyBackup(ctx, localPath, b)
			if err != nil {
				err = fmt.Errorf("applying backup %s onto %s: %w", b.ID, label, err)
				return err
			}
			doc.Applied = true
			fmt.Fprintf(out, "Applied backup %s onto %s.\n", b.ID, label)
		default:
			printRestoreSteps(out, localPath, label, b)
		}
		return nil
	}()
	doc.Error = human.ErrText(err)
	return doc, err
}

func (c *RestoreCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}

	key, repo, err := resolveOneRepo(st, c.Repo)
	if err != nil {
		return err
	}
	patchDir := cfg.ResolveForRepo(key).Backup.PatchDir
	b, err := gitops.FindBackup(ctx, repo.LocalPath, patchDir, c.ID)
	if err != nil {
		return err
	}
	doc, err := restoreBackup(ctx, rt.Out, repo.LocalPath, key, b, c.Into, c.Apply, c.Force)
	err = rt.finish(doc, err)
	return err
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
