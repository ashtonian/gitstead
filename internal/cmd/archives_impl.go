package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ashtonian/gitstead/internal/archives"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/inventory"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
)

// ArchivesCmd groups the archive catalog's subcommands.
type ArchivesCmd struct {
	List    ArchivesListCmd    `cmd:"" name:"ls" help:"List the archives saved before copies and repos were taken away: bundles of unique work, and whole clones."`
	Show    ArchivesShowCmd    `cmd:"" help:"Show an archive: what it saved, and how to restore it."`
	Restore ArchivesRestoreCmd `cmd:"" help:"Put an archive back: move an archived clone back, or rebuild a clone from a bundle, and track a repo's again."`
	Remove  ArchivesRemoveCmd  `cmd:"" name:"rm" help:"Delete archives, for good, and drop them from the catalog."`
	Prune   ArchivesPruneCmd   `cmd:"" help:"Delete archives older than backup.archive_retention, keeping any a younger copy's archive needs to restore."`
}

// ArchivesListCmd lists the catalog.
type ArchivesListCmd struct {
	Workspace string `help:"Only this workspace's archives." predictor:"workspace"`
	Repo      string `help:"Only archives of repos matching this glob."`
}

func (c *ArchivesListCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	var rows []state.ArchiveEntry
	for _, a := range rt.archives(ctx, cfg, st).Catalog() {
		if c.Workspace != "" && a.Workspace != c.Workspace {
			continue
		}
		if c.Repo != "" {
			if !repourl.MatchKey(c.Repo, a.Repo) {
				continue
			}
		}
		rows = append(rows, a)
	}
	slices.SortFunc(rows, func(a, b state.ArchiveEntry) int {
		newestFirst := b.Created.Compare(a.Created)
		return newestFirst
	})
	if rt.JSON {
		if rows == nil {
			rows = []state.ArchiveEntry{}
		}
		err = rt.Emit(rows)
		return err
	}
	if len(rows) == 0 {
		fmt.Fprintln(rt.Out, "No archives on record.")
		return nil
	}
	tw := tabwriter.NewWriter(rt.Out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tCREATED\tFROM\tREPO\tSAVED")
	for _, a := range rows {
		from := rt.tildify(a.Source)
		if a.Workspace != "" {
			from = a.Workspace + "/" + a.Agent
		}
		work := a.Work
		if a.Uncatalogued {
			work += " (not on record: found in the archive directory)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", a.ID, a.Created.Local().Format(time.DateTime), from, cmp.Or(a.Repo, "-"), work)
	}
	err = tw.Flush()
	return err
}

// ArchivesShowCmd shows one archive.
type ArchivesShowCmd struct {
	ID string `arg:"" help:"Archive ID, from archives ls." predictor:"archive"`
}

func (c *ArchivesShowCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	a, meta, err := rt.archives(ctx, cfg, st).Describe(c.ID)
	if err != nil {
		return err
	}
	if rt.JSON {
		err = rt.Emit(struct {
			state.ArchiveEntry
			Description gitops.ArchiveMeta `json:"description"`
		}{a, meta})
		return err
	}
	fmt.Fprintf(rt.Out, "Archive %s, made %s\n", a.ID, a.Created.Local().Format(time.DateTime))
	if a.Workspace != "" {
		fmt.Fprintf(rt.Out, "  from:      %s/%s's copy at %s\n", a.Workspace, a.Agent, rt.tildify(a.Source))
	} else {
		fmt.Fprintf(rt.Out, "  from:      %s\n", rt.tildify(a.Source))
	}
	if a.Repo != "" {
		fmt.Fprintf(rt.Out, "  repo:      %s\n", a.Repo)
	}
	if meta.Branch != "" {
		fmt.Fprintf(rt.Out, "  branch:    %s\n", meta.Branch)
	}
	fmt.Fprintf(rt.Out, "  saved:     %s\n", meta.Work)
	for name, url := range meta.Remotes {
		fmt.Fprintf(rt.Out, "  remote:    %s %s\n", name, url)
	}
	switch {
	case meta.Clone != "":
		fmt.Fprintf(rt.Out, "  clone:     %s\n", rt.tildify(meta.Clone))
		fmt.Fprintf(rt.Out, "\nRestore:\n  gitstead archives restore %s\n", a.ID)
	case meta.Bundle != "":
		fmt.Fprintf(rt.Out, "  bundle:    %s\n", rt.tildify(meta.Bundle))
		switch {
		case meta.Complete:
			fmt.Fprintln(rt.Out, "             all of the repository's history: it restores on its own")
		case meta.Base != "":
			fmt.Fprintf(rt.Out, "             only what %s lacked: it restores into a clone of that, or of origin\n", rt.tildify(meta.Base))
		}
		fmt.Fprintf(rt.Out, "\nRestore:\n  gitstead archives restore %s --to <dir>\nor by hand:\n  %s\n", a.ID, strings.ReplaceAll(meta.Restore, " && ", " &&\n    "))
	}
	if meta.Ignored != "" {
		fmt.Fprintf(rt.Out, "  ignored files: %s -- restoring puts them back\n", rt.tildify(meta.Ignored))
	}
	if meta.Clone == "" && meta.Bundle == "" {
		fmt.Fprintf(rt.Out, "\nRestore:\n  gitstead archives restore %s --to <dir>\n", a.ID)
	}
	for _, sub := range slices.Sorted(maps.Keys(meta.Submodules)) {
		fmt.Fprintf(rt.Out, "  submodule %s: gitstead archives show %s\n", sub, archives.ID(meta.Submodules[sub]))
	}
	if meta.LFS != "" {
		fmt.Fprintf(rt.Out, "  LFS objects: %s -- copy them into the restored repo's .git/lfs/objects\n", rt.tildify(meta.LFS))
	}
	return nil
}

// ArchivesRestoreCmd puts an archive back.
type ArchivesRestoreCmd struct {
	ID   string `arg:"" help:"Archive ID, from archives ls." predictor:"archive"`
	To   string `help:"Restore it here instead of where it was." type:"path"`
	Base string `help:"For a bundle that holds only what its base lacked: clone this instead of the base it records, such as a restored archive of that repo." type:"path"`
}

func (c *ArchivesRestoreCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	restored, err := rt.archives(ctx, cfg, st).Restore(ctx, c.ID, archives.RestoreOptions{To: c.To, Base: c.Base})
	if err != nil {
		tracked := (*archives.TrackedError)(nil)
		if errors.As(err, &tracked) {
			err = fmt.Errorf("%s is tracked again, at %s; restore the archive elsewhere with --to", tracked.Repo, rt.tildify(tracked.Path))
		}
		return err
	}
	id, dest := restored.Entry.ID, restored.Path
	fmt.Fprintf(rt.Out, "Restored %s to %s\n", id, rt.tildify(dest))
	doc := map[string]any{"id": id, "repo": restored.Entry.Repo, "path": dest, "tracked": false}
	if restored.Tracked != nil {
		fmt.Fprintf(rt.Out, "  Not tracked: %s is already tracked at %s\n", restored.Repo, rt.tildify(restored.Tracked.LocalPath))
		err = rt.finish(doc, nil)
		return err
	}
	if restored.Repo == "" {
		err = rt.finish(doc, nil)
		return err
	}
	// Tracked by hand, its repo is never judged stale again: it is gone
	// upstream, and you asked for it back.
	added, err := rt.inventory(ctx, cfg, st).Adopt(ctx, dest, inventory.AdoptOptions{}, addReporter{rt})
	err = addedOutcome(added, err)
	if err != nil {
		err = rt.finish(doc, fmt.Errorf("restored %s to %s, but tracking it: %w; run gitstead adopt %s", id, dest, err, dest))
		return err
	}
	doc["tracked"] = true
	err = rt.finish(doc, nil)
	return err
}

// ArchivesRemoveCmd deletes archives.
type ArchivesRemoveCmd struct {
	IDs []string `arg:"" name:"id" help:"Archive IDs, from archives ls." predictor:"archive"`
	Yes bool     `help:"Skip confirmation."`
}

func (c *ArchivesRemoveCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	service := rt.archives(ctx, cfg, st)
	var doomed []state.ArchiveEntry
	for _, id := range c.IDs {
		a, findErr := service.Find(id)
		if findErr != nil {
			return findErr
		}
		doomed = append(doomed, a)
	}
	if !c.Yes {
		if rt.JSON || !isTerminal(rt.In) {
			err = errors.New("deleting archives needs confirmation; pass --yes")
			return err
		}
		fmt.Fprintf(rt.Out, "Will delete %d archives for good:\n", len(doomed))
		for _, a := range doomed {
			fmt.Fprintf(rt.Out, "  %s  %s\n", a.ID, a.Work)
		}
		fmt.Fprint(rt.Out, "Continue? (y/n): ")
		if !readYes(rt.In) {
			fmt.Fprintln(rt.Out, "Cancelled.")
			return nil
		}
	}
	removed, err := service.Remove(ctx, doomed, archiveReporter{rt})
	if err != nil {
		return err
	}
	// The same archive named twice was deleted once.
	deleted := append([]string{}, removed.Deleted...)
	slices.Sort(deleted)
	deleted = slices.Compact(deleted)
	doc := map[string][]string{"deleted": deleted, "failed": removed.Failed}
	err = outcome(len(removed.Failed), len(doomed), "archives could not be deleted: %s", strings.Join(removed.Failed, ", "))
	err = rt.finish(doc, err)
	return err
}

// archiveReporter prints what became of each archive as it is deleted.
type archiveReporter struct{ rt *Runtime }

func (r archiveReporter) ArchiveRemoved(id string, err error) {
	if err != nil {
		fmt.Fprintf(r.rt.Err, "  %s: %v\n", id, err)
		return
	}
	fmt.Fprintf(r.rt.Out, "  Deleted %s\n", id)
}

// ArchivesPruneCmd deletes archives past their retention.
type ArchivesPruneCmd struct {
	DryRun bool `help:"List what would be deleted, and what is kept past its retention and why." name:"dry-run"`
}

func (c *ArchivesPruneCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	if cfg.Backup.ArchiveRetention == 0 {
		fmt.Fprintln(rt.Out, "backup.archive_retention is 0: archives are kept forever.")
		err = rt.finish(archivePrune{Deleted: []prunedArchive{}}, nil)
		return err
	}
	pruned, err := rt.archives(ctx, cfg, st).Prune(ctx, c.DryRun)
	res := newArchivePrune(pruned)
	verb := "Deleted"
	if c.DryRun {
		verb = "Would delete"
	}
	for _, a := range res.Deleted {
		fmt.Fprintf(rt.Out, "  %s %s, made %s (%s)\n", verb, a.ID, a.Created.Local().Format(time.DateOnly), human.Bytes(a.Bytes))
	}
	for _, k := range res.Kept {
		fmt.Fprintf(rt.Out, "  Kept %s: %s\n", k.ID, k.Reason)
	}
	for _, f := range res.Failed {
		fmt.Fprintf(rt.Err, "  %s: %s\n", f.Target, f.Error)
	}
	fmt.Fprintf(rt.Out, "%s %d archives older than %s, %s.\n", verb, len(res.Deleted), cfg.Backup.ArchiveRetention, human.Bytes(res.Bytes))
	if err != nil {
		err = rt.finish(res, err)
		return err
	}
	err = rt.finish(res, outcome(len(res.Failed), len(res.Deleted)+len(res.Failed), "archives could not be deleted"))
	return err
}

// archivePrune is what pruning the archives did, or would do.
type archivePrune struct {
	Deleted []prunedArchive `json:"deleted"`
	Bytes   int64           `json:"bytes"`
	// Kept are archives past their retention left in place, with why.
	Kept   []keptArchive `json:"kept,omitempty"`
	Failed []targetError `json:"failed,omitempty"`
}

type prunedArchive struct {
	ID      string    `json:"id"`
	Repo    string    `json:"repo,omitempty"`
	Created time.Time `json:"created"`
	Bytes   int64     `json:"bytes"`
}

type keptArchive struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

func newArchivePrune(pruned archives.Pruned) archivePrune {
	res := archivePrune{Deleted: []prunedArchive{}, Bytes: pruned.Bytes}
	for _, a := range pruned.Deleted {
		res.Deleted = append(res.Deleted, prunedArchive(a))
	}
	for _, k := range pruned.Kept {
		res.Kept = append(res.Kept, keptArchive(k))
	}
	for _, f := range pruned.Failed {
		res.Failed = append(res.Failed, targetError{f.ID, f.Err.Error()})
	}
	return res
}
