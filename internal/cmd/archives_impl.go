package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/pathutil"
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
	for _, a := range catalog(cfg, st) {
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
	a, err := catalogEntry(cfg, st, c.ID)
	if err != nil {
		return err
	}
	meta, _, err := gitops.ReadArchive(a.Path)
	if err != nil {
		err = fmt.Errorf("reading %s: %w (was the archive moved or deleted?)", a.Path, err)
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
		fmt.Fprintf(rt.Out, "  submodule %s: gitstead archives show %s\n", sub, archiveID(meta.Submodules[sub]))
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
	a, err := catalogEntry(cfg, st, c.ID)
	if err != nil {
		return err
	}
	dest := a.Source
	if c.To != "" {
		dest = c.To
	}
	// A workspace copy's archive comes back as a clone of its own; only a
	// repo's is tracked again.
	repoKey := a.Repo
	if a.Workspace != "" {
		repoKey = ""
	}
	tracked := st.Repos[repoKey]
	if tracked != nil && c.To == "" {
		err = fmt.Errorf("%s is tracked again, at %s; restore the archive elsewhere with --to", repoKey, rt.tildify(tracked.LocalPath))
		return err
	}

	if a.Clone {
		err = pathutil.Move(a.Path, dest)
		if err != nil {
			moved := (*pathutil.MovedError)(nil)
			if !errors.As(err, &moved) {
				err = fmt.Errorf("restoring %s: %w", a.ID, err)
				return err
			}
			rt.Logger(ctx).Warn("archive restored, but not cleanly", "archive", a.ID, "path", dest, "error", err)
		}
		err = os.Remove(a.Path + ".json")
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			rt.Logger(ctx).Warn("restored archive's description left behind", "archive", a.ID, "error", err)
		}
		err = st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
			st.Archives = slices.DeleteFunc(st.Archives, func(e state.ArchiveEntry) bool {
				same := e.ID == a.ID
				return same
			})
			return nil
		})
		if err != nil {
			err = fmt.Errorf("restored %s to %s, but dropping it from the catalog: %w", a.ID, dest, err)
			return err
		}
	} else {
		// A bundle stays in the catalog: restoring it copies it out.
		err = gitops.RestoreArchive(ctx, a.Path, dest, c.Base)
		if err != nil {
			return err
		}
	}
	rt.journal(ctx).Record(ctx, "restore", a.Repo, dest)
	fmt.Fprintf(rt.Out, "Restored %s to %s\n", a.ID, rt.tildify(dest))
	doc := map[string]any{"id": a.ID, "repo": a.Repo, "path": dest, "tracked": false}
	if tracked != nil {
		fmt.Fprintf(rt.Out, "  Not tracked: %s is already tracked at %s\n", repoKey, rt.tildify(tracked.LocalPath))
		err = rt.finish(doc, nil)
		return err
	}
	if repoKey == "" {
		err = rt.finish(doc, nil)
		return err
	}
	// Tracked by hand, its repo is never judged stale again: it is gone
	// upstream, and you asked for it back.
	err = (&AdoptCmd{}).adoptSingle(ctx, rt, cfg, st, dest)
	if err != nil {
		err = rt.finish(doc, fmt.Errorf("restored %s to %s, but tracking it: %w; run gitstead adopt %s", a.ID, dest, err, dest))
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
	var doomed []state.ArchiveEntry
	for _, id := range c.IDs {
		a, err := catalogEntry(cfg, st, id)
		if err != nil {
			return err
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
	deleted := map[string]bool{}
	var failed []string
	for _, a := range doomed {
		err = gitops.DeleteArchive(a.Path)
		if err != nil {
			fmt.Fprintf(rt.Err, "  %s: %v\n", a.ID, err)
			failed = append(failed, a.ID)
			continue
		}
		deleted[a.ID] = true
		fmt.Fprintf(rt.Out, "  Deleted %s\n", a.ID)
	}
	err = st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
		st.Archives = slices.DeleteFunc(st.Archives, func(e state.ArchiveEntry) bool { return deleted[e.ID] })
		return nil
	})
	if err != nil {
		return err
	}
	removed := slices.Sorted(maps.Keys(deleted))
	if removed == nil {
		removed = []string{}
	}
	err = rt.finish(map[string][]string{"deleted": removed, "failed": failed},
		outcome(len(failed), len(doomed), "archives could not be deleted: %s", strings.Join(failed, ", ")))
	return err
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
	res, err := pruneArchives(ctx, rt, cfg, st, rt.Now(), c.DryRun)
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

// pruneArchives deletes the archives made before now less
// backup.archive_retention, on record or not, and drops them from the
// catalog. An archive of a repo's whole history stays while an archive that
// holds only what that repo lacked stays, since restoring that one may need
// it; so does every whole-history archive while a description in the
// archive directory can't be read, since that one might. dryRun deletes
// nothing. Weighing the whole-history archives is O(whole x thin): retention
// bounds both, and whole-history archives are made only of a deleted repo
// other archives lean on, or by cleanup's archive-clone.
func pruneArchives(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, now time.Time, dryRun bool) (archivePrune, error) {
	res := archivePrune{Deleted: []prunedArchive{}}
	cutoff := now.Add(-cfg.Backup.ArchiveRetention)

	var expired, expiredWhole []prunable
	var leaners []prunable // thin archives that stay
	for _, e := range catalog(cfg, st) {
		a, err := describeArchive(e)
		if err != nil {
			res.Kept = append(res.Kept, keptArchive{e.ID, fmt.Sprintf("its description can't be read: %v", err)})
			continue
		}
		old := !a.created.IsZero() && a.created.Before(cutoff)
		switch {
		case a.created.IsZero():
			res.Kept = append(res.Kept, keptArchive{e.ID, "it records no creation time"})
			if a.meta.Thin() {
				leaners = append(leaners, a)
			}
		case old && a.whole():
			expiredWhole = append(expiredWhole, a)
		case old:
			expired = append(expired, a)
		case a.meta.Thin():
			leaners = append(leaners, a)
		}
	}

	deleted := map[string]bool{}
	remove := func(a prunable) bool {
		if !dryRun {
			err := gitops.DeleteArchive(a.entry.Path)
			if err != nil {
				res.Failed = append(res.Failed, targetError{a.entry.ID, err.Error()})
				return false
			}
			deleted[a.entry.ID] = true
			rt.journal(ctx).Record(ctx, "archive-prune", a.entry.Repo, a.entry.ID)
		}
		res.Deleted = append(res.Deleted, prunedArchive{ID: a.entry.ID, Repo: a.entry.Repo, Created: a.created, Bytes: a.bytes})
		res.Bytes += a.bytes
		return true
	}
	// Whole-history archives last: a thin one that fails to go still needs
	// its repo's.
	for _, a := range expired {
		if !remove(a) && a.meta.Thin() {
			leaners = append(leaners, a)
		}
	}
	unreadable := unreadableDescriptions(cfg.Backup.ArchiveDir)
	for _, a := range expiredWhole {
		if len(unreadable) > 0 {
			res.Kept = append(res.Kept, keptArchive{a.entry.ID, fmt.Sprintf("it holds a repo's whole history, and %s can't be read to tell whether that archive needs it", unreadable[0])})
			continue
		}
		repo := cmp.Or(a.entry.Repo, a.meta.Repo)
		i := slices.IndexFunc(leaners, func(l prunable) bool {
			leans := l.meta.LeansOn(repo, a.meta.Source)
			return leans
		})
		if i >= 0 {
			res.Kept = append(res.Kept, keptArchive{a.entry.ID, fmt.Sprintf("archive %s, which stays, may need it to restore", leaners[i].entry.ID)})
			continue
		}
		remove(a)
	}

	if len(deleted) == 0 {
		return res, nil
	}
	err := st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
		st.Archives = slices.DeleteFunc(st.Archives, func(e state.ArchiveEntry) bool { return deleted[e.ID] })
		return nil
	})
	if err != nil {
		err = fmt.Errorf("dropping %d deleted archives from the catalog: %w", len(deleted), err)
		return res, err
	}
	return res, nil
}

// prunable is a catalog entry with what pruning weighs it by.
type prunable struct {
	entry   state.ArchiveEntry
	meta    gitops.ArchiveMeta
	created time.Time
	bytes   int64
}

// describeArchive reads e's description. One whose files are gone reads as
// empty, so its entry can go from the catalog.
func describeArchive(e state.ArchiveEntry) (prunable, error) {
	a := prunable{entry: e, created: e.Created}
	meta, _, err := gitops.ReadArchive(e.Path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return a, err
	default:
		a.meta = meta
	}
	if a.created.IsZero() {
		a.created = meta.Created
	}
	a.bytes = gitops.ArchiveSize(e.Path)
	return a, nil
}

// whole reports that a holds a repo's whole history: a complete bundle or
// the clone itself.
func (a prunable) whole() bool {
	whole := a.entry.Clone || a.meta.Clone != "" || a.meta.Complete
	return whole
}

// unreadableDescriptions lists the archive descriptions in dir that can't
// be read.
func unreadableDescriptions(dir string) []string {
	var bad []string
	descriptions, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, d := range descriptions {
		_, _, err := gitops.ReadArchive(d)
		if err != nil {
			bad = append(bad, d)
		}
	}
	return bad
}

// catalog is every archive: the catalog in state, then any archive in
// backup.archive_dir it lacks -- one a run made and was interrupted before
// recording, which would otherwise be on disk with nothing to find it by.
// A submodule's archive is reached through its parent's.
func catalog(cfg *config.Config, st *state.State) []state.ArchiveEntry {
	entries := slices.Clone(st.Archives)
	known := map[string]bool{}
	for _, a := range entries {
		known[a.ID] = true
	}
	descriptions, _ := filepath.Glob(filepath.Join(cfg.Backup.ArchiveDir, "*.json"))
	metas := map[string]gitops.ArchiveMeta{}
	for _, d := range descriptions {
		meta, id, err := gitops.ReadArchive(d)
		if err != nil {
			continue
		}
		metas[id] = meta
		for _, sub := range meta.Submodules {
			known[archiveID(sub)] = true
		}
	}
	for _, id := range slices.Sorted(maps.Keys(metas)) {
		if known[id] {
			continue
		}
		meta := metas[id]
		path := filepath.Join(cfg.Backup.ArchiveDir, id+".json")
		switch {
		case meta.Clone != "":
			path = meta.Clone
		case meta.Bundle != "":
			path = meta.Bundle
		}
		entries = append(entries, state.ArchiveEntry{
			ID: id, Path: path, Repo: meta.Repo, Clone: meta.Clone != "", Source: meta.Source, Branch: meta.Branch,
			Work: meta.Work, Created: meta.Created, Uncatalogued: true,
		})
	}
	return entries
}

// uncatalogued counts the archives of a catalog not on record.
func uncatalogued(all []state.ArchiveEntry) int {
	n := 0
	for _, a := range all {
		if a.Uncatalogued {
			n++
		}
	}
	return n
}

// catalogEntry is the catalog's entry for archive id.
func catalogEntry(cfg *config.Config, st *state.State, id string) (state.ArchiveEntry, error) {
	all := catalog(cfg, st)
	i := slices.IndexFunc(all, func(a state.ArchiveEntry) bool {
		same := a.ID == id
		return same
	})
	if i < 0 {
		err := fmt.Errorf("no archive %q on record or in %s; gitstead archives ls lists them", id, cfg.Backup.ArchiveDir)
		return state.ArchiveEntry{}, err
	}
	return all[i], nil
}

func archiveID(path string) string {
	base := path[strings.LastIndex(path, "/")+1:]
	id := strings.TrimSuffix(strings.TrimSuffix(base, ".bundle"), ".json")
	return id
}

// archiveEntry is the catalog entry of an archive made of a tracked repo
// before it was deleted or moved.
func archiveEntry(path, repo, source string) state.ArchiveEntry {
	e := state.ArchiveEntry{Path: path, Repo: repo, Source: source, ID: archiveID(path), Created: time.Now()}
	meta, id, err := gitops.ReadArchive(path)
	if err == nil {
		e.ID, e.Work, e.Branch, e.Created, e.Clone = id, meta.Work, meta.Branch, meta.Created, meta.Clone != ""
	}
	return e
}
