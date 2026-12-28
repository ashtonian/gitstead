package inventory

import (
	"context"
	"errors"

	"github.com/ashtonian/gitstead/internal/state"
)

// CloneFate is what becomes of a repo's clone when it stops being tracked.
type CloneFate int

const (
	// LeaveClone leaves it where it is.
	LeaveClone CloneFate = iota
	// DeleteClone deletes it, its unique work archived first.
	DeleteClone
	// ArchiveClone moves it, whole, into the archive directory.
	ArchiveClone
)

// RemoveReporter hears what removing repos does while it goes on with the
// rest.
type RemoveReporter interface {
	// CloneTaken hears that a repo's clone was deleted or archived. The repo
	// is still tracked then.
	CloneTaken(taken TakenClone)
	// RepoKept hears why a repo stays tracked.
	RepoKept(kept KeptRepo)
	// RepoRemoved hears that a repo isn't tracked anymore.
	RepoRemoved(key string)
}

// TakenClone is a clone that was deleted or archived.
type TakenClone struct {
	Repo, Path string
	Fate       CloneFate
	// Archive is the catalog entry of what was archived; nil when a deleted
	// clone had no unique work.
	Archive *state.ArchiveEntry
	// Ignored describes the ignored files deleted with it, "" when there were
	// none.
	Ignored string
}

// KeptRepo is a repo that stays tracked, and why.
type KeptRepo struct {
	Repo string
	Err  error
}

// Removed is what removing repos did.
type Removed struct {
	// Repos are the keys of those not tracked anymore.
	Repos    []string
	Kept     []KeptRepo
	Archives []state.ArchiveEntry
	// ManifestErr is why they are still in the shared manifest.
	ManifestErr error
}

// errChangedMeanwhile keeps a repo whose clone was taken.
var errChangedMeanwhile = errors.New("its clone was taken, but it changed in state meanwhile -- moved, or a workspace copy made from it")

// Remove stops tracking the repos with keys, once their clones have met fate,
// and takes them out of the shared manifest: other machines reading it no
// longer clone them, and the ones that have them keep them, as with a repos:
// entry dropped. A repo whose clone can't be taken stays tracked.
//
// Clones are taken without the state lock; the untracking is one locked write
// at the end.
func (s *Service) Remove(ctx context.Context, keys []string, fate CloneFate, report RemoveReporter) (Removed, error) {
	var removed Removed
	keep := func(key string, cause error) {
		kept := KeptRepo{Repo: key, Err: cause}
		report.RepoKept(kept)
		removed.Kept = append(removed.Kept, kept)
	}
	untrack := map[string]string{} // key -> the path it was removed at
	for _, key := range keys {
		path := s.st.Repos[key].LocalPath
		archive, err := s.takeClone(ctx, key, path, fate, report)
		if err != nil {
			keep(key, err)
			continue
		}
		if archive != nil {
			removed.Archives = append(removed.Archives, *archive)
		}
		untrack[key] = path
	}

	var stillTracked []string
	err := s.update(ctx, func(st *state.State) error {
		st.Archives = append(st.Archives, removed.Archives...)
		stillTracked = nil
		for key, path := range untrack {
			repo := st.Repos[key]
			if repo == nil {
				continue
			}
			// A repo moved meanwhile wasn't the one deleted, and one a
			// workspace started using meanwhile is still needed.
			unmoved := fate == LeaveClone || repo.LocalPath == path
			removable := st.CheckRemovable(key) == nil
			if unmoved && removable {
				delete(st.Repos, key)
				continue
			}
			stillTracked = append(stillTracked, key)
		}
		return nil
	})
	if err != nil {
		return Removed{}, err
	}
	for _, key := range stillTracked {
		keep(key, errChangedMeanwhile)
	}
	for _, key := range keys {
		_, ok := untrack[key]
		if !ok || s.st.Repos[key] != nil {
			continue
		}
		removed.Repos = append(removed.Repos, key)
		s.journal.Record(ctx, "remove", key, "")
		report.RepoRemoved(key)
	}
	removed.ManifestErr = s.dropFromManifest(ctx, removed.Repos)
	return removed, nil
}

// takeClone has repo key's clone at path meet fate, and returns the catalog
// entry of what was archived, nil when nothing was.
func (s *Service) takeClone(ctx context.Context, key, path string, fate CloneFate, report RemoveReporter) (*state.ArchiveEntry, error) {
	err := s.st.CheckRemovable(key)
	if err != nil {
		return nil, err
	}
	if path == "" || fate == LeaveClone {
		return nil, nil
	}
	if fate == ArchiveClone {
		archive, archiveErr := s.archives.ArchiveClone(ctx, key, path)
		if archiveErr != nil || archive == nil {
			return nil, archiveErr
		}
		report.CloneTaken(TakenClone{Repo: key, Path: path, Fate: fate, Archive: archive})
		return archive, nil
	}
	deleted, err := s.archives.DeleteClone(ctx, key, path)
	if err != nil {
		return nil, err
	}
	report.CloneTaken(TakenClone{Repo: key, Path: path, Fate: fate, Archive: deleted.Archive, Ignored: deleted.Ignored})
	return deleted.Archive, nil
}
