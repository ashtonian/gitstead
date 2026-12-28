package cmd

import (
	"context"
	"fmt"
	"io"

	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/shellutil"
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
		fmt.Fprintf(out, "  (not in this backup: %s)\n", copies.SkippedSummary(b.Meta.Skipped))
	}
	fmt.Fprintln(out)
}

// printRestored prints what restoring a backup did, or the steps that restore
// it by hand when that is all it was to do.
func printRestored(out io.Writer, r copies.Restored) {
	switch {
	case r.Err != nil:
	case r.Into != "":
		fmt.Fprintf(out, "Restored backup %s of %s into %s.\n", r.Backup.ID, r.Name, r.Into)
	case r.Applied:
		fmt.Fprintf(out, "Applied backup %s onto %s.\n", r.Backup.ID, r.Name)
	default:
		printRestoreSteps(out, r.Path, r.Name, *r.Backup)
	}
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
	opts := copies.RestoreOptions{Into: c.Into, Apply: c.Apply, Force: c.Force}
	restored, err := rt.copies(ctx, cfg, st).Restore(ctx, c.Repo, c.ID, opts)
	if err != nil {
		return err
	}
	printRestored(rt.Out, restored)
	err = rt.finish(restoredJSON(restored), restored.Err)
	return err
}
