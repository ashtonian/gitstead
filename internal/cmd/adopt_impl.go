package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
)

func (c *AdoptCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}

	// Adopting locks the state per change, so this reads it unlocked.
	st, err := rt.LoadState()
	if err != nil {
		return err
	}

	if c.Scan {
		err = rt.finishChanges(c.scanAndAdopt(ctx, rt, cfg, st))
		return err
	}
	err = rt.finishChanges(c.adoptSingle(ctx, rt, cfg, st, c.Path))
	return err
}

func (c *AdoptCmd) adoptSingle(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, repoPath string) error {
	absPath, err := filepath.Abs(repoPath)
	if err != nil {
		err = fmt.Errorf("resolving path: %w", err)
		return err
	}
	if !gitops.HasGitDir(absPath) {
		err = fmt.Errorf("%s is not a git repository", absPath)
		return err
	}
	identity, err := gitops.ParseRemoteURL(ctx, absPath)
	if err != nil {
		err = fmt.Errorf("parsing remote URL: %w", err)
		return err
	}
	err = repourl.CheckNoCredentials(identity.URL)
	if err != nil {
		err = fmt.Errorf("origin of %s: %w", absPath, err)
		return err
	}
	_, tracked := st.Repos[identity.Key()]
	if tracked {
		fmt.Fprintf(rt.Out, "Already tracked: %s\n", identity.Key())
		return nil
	}
	err = addByHand(ctx, rt, cfg, st, reconcile.HandAdded(cfg, identity, absPath, splitTags(c.Tag)), c.DryRun)
	return err
}

func (c *AdoptCmd) scanAndAdopt(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State) error {
	absPath, err := filepath.Abs(c.Path)
	if err != nil {
		err = fmt.Errorf("resolving path: %w", err)
		return err
	}

	var found []string
	err = filepath.WalkDir(absPath, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // skip errors
		}
		if d.IsDir() && gitops.IsStaging(d.Name()) {
			return filepath.SkipDir // a clone in progress
		}
		if d.IsDir() && path == cfg.Backup.ArchiveDir {
			return filepath.SkipDir // clones archived on purpose
		}
		if d.IsDir() && d.Name() == ".git" {
			found = append(found, filepath.Dir(path))
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		err = fmt.Errorf("scanning directory: %w", err)
		return err
	}

	if len(found) == 0 {
		fmt.Fprintln(rt.Out, "No git repos found.")
		return nil
	}

	fmt.Fprintf(rt.Out, "Found %d git repos\n", len(found))
	failed := 0
	for _, repoPath := range found {
		err = c.adoptSingle(ctx, rt, cfg, st, repoPath)
		if err != nil {
			fmt.Fprintf(rt.Err, "  %s: %v\n", repoPath, err)
			rt.noteError(repoPath, err)
			failed++
		}
	}
	err = outcome(failed, len(found), "repos could not be adopted")
	return err
}
