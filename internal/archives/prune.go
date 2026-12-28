package archives

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/state"
)

// Pruned is what pruning the archives did, or would do.
type Pruned struct {
	Deleted []Expired
	// Bytes is what the deleted took on disk.
	Bytes int64
	// Kept are archives past their retention left in place, with why.
	Kept   []Kept
	Failed []Failure
}

// Expired is an archive past its retention.
type Expired struct {
	ID, Repo string
	Created  time.Time
	Bytes    int64
}

// Kept is an archive left in place, and why.
type Kept struct {
	ID, Reason string
}

// Failure is an archive that couldn't be deleted, and why.
type Failure struct {
	ID  string
	Err error
}

// Prune deletes the archives made longer than backup.archive_retention ago,
// on record or not, and drops them from the catalog; a retention of 0 keeps
// every one. An archive of a repo's whole history stays while an archive that
// holds only what that repo lacked stays, since restoring that one may need
// it; so does every whole-history archive while a description in the
// archive directory can't be read, since that one might. dryRun deletes
// nothing. Weighing the whole-history archives is O(whole x thin): retention
// bounds both, and whole-history archives are made only of a deleted repo
// other archives lean on, or by cleanup's archive-clone.
func (s *Service) Prune(ctx context.Context, dryRun bool) (Pruned, error) {
	var pruned Pruned
	if s.cfg.Backup.ArchiveRetention == 0 {
		return pruned, nil
	}
	cutoff := s.now().Add(-s.cfg.Backup.ArchiveRetention)

	var expired, expiredWhole []prunable
	var leaners []prunable // thin archives that stay
	for _, e := range s.Catalog() {
		a, err := describe(e)
		if err != nil {
			pruned.Kept = append(pruned.Kept, Kept{e.ID, fmt.Sprintf("its description can't be read: %v", err)})
			continue
		}
		old := !a.created.IsZero() && a.created.Before(cutoff)
		switch {
		case a.created.IsZero():
			pruned.Kept = append(pruned.Kept, Kept{e.ID, "it records no creation time"})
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

	var deleted []string
	remove := func(a prunable) bool {
		if !dryRun {
			err := gitops.DeleteArchive(a.entry.Path)
			if err != nil {
				pruned.Failed = append(pruned.Failed, Failure{a.entry.ID, err})
				return false
			}
			deleted = append(deleted, a.entry.ID)
			s.journal.Record(ctx, "archive-prune", a.entry.Repo, a.entry.ID)
		}
		pruned.Deleted = append(pruned.Deleted, Expired{ID: a.entry.ID, Repo: a.entry.Repo, Created: a.created, Bytes: a.bytes})
		pruned.Bytes += a.bytes
		return true
	}
	// Whole-history archives last: a thin one that fails to go still needs
	// its repo's.
	for _, a := range expired {
		if !remove(a) && a.meta.Thin() {
			leaners = append(leaners, a)
		}
	}
	unreadable := unreadableDescriptions(s.cfg.Backup.ArchiveDir)
	for _, a := range expiredWhole {
		if len(unreadable) > 0 {
			pruned.Kept = append(pruned.Kept, Kept{a.entry.ID, fmt.Sprintf("it holds a repo's whole history, and %s can't be read to tell whether that archive needs it", unreadable[0])})
			continue
		}
		repo := cmp.Or(a.entry.Repo, a.meta.Repo)
		i := slices.IndexFunc(leaners, func(l prunable) bool {
			leans := l.meta.LeansOn(repo, a.meta.Source)
			return leans
		})
		if i >= 0 {
			pruned.Kept = append(pruned.Kept, Kept{a.entry.ID, fmt.Sprintf("archive %s, which stays, may need it to restore", leaners[i].entry.ID)})
			continue
		}
		remove(a)
	}

	if len(deleted) == 0 {
		return pruned, nil
	}
	err := s.forget(ctx, deleted)
	if err != nil {
		err = fmt.Errorf("dropping %d deleted archives from the catalog: %w", len(deleted), err)
		return pruned, err
	}
	return pruned, nil
}

// prunable is a catalog entry with what pruning weighs it by.
type prunable struct {
	entry   state.ArchiveEntry
	meta    gitops.ArchiveMeta
	created time.Time
	bytes   int64
}

// describe reads e's description. One whose files are gone reads as empty, so
// its entry can go from the catalog.
func describe(e state.ArchiveEntry) (prunable, error) {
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
	for _, d := range descriptions(dir) {
		_, _, err := gitops.ReadArchive(d)
		if err != nil {
			bad = append(bad, d)
		}
	}
	return bad
}
