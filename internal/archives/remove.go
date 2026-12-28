package archives

import (
	"context"
	"slices"

	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/state"
)

// Removed is what deleting archives did, by their ids.
type Removed struct {
	Deleted []string
	Failed  []string
}

// Remove deletes the archives of entries, for good, and drops them from the
// catalog. One that can't be deleted stays in it.
func (s *Service) Remove(ctx context.Context, entries []state.ArchiveEntry, report Reporter) (Removed, error) {
	var removed Removed
	for _, a := range entries {
		err := gitops.DeleteArchive(a.Path)
		report.ArchiveRemoved(a.ID, err)
		if err != nil {
			removed.Failed = append(removed.Failed, a.ID)
			continue
		}
		removed.Deleted = append(removed.Deleted, a.ID)
	}
	err := s.forget(ctx, removed.Deleted)
	return removed, err
}

// forget drops the archives with ids from the catalog.
func (s *Service) forget(ctx context.Context, ids []string) error {
	gone := make(map[string]bool, len(ids))
	for _, id := range ids {
		gone[id] = true
	}
	err := s.update(ctx, func(st *state.State) error {
		st.Archives = slices.DeleteFunc(st.Archives, func(e state.ArchiveEntry) bool {
			deleted := gone[e.ID]
			return deleted
		})
		return nil
	})
	return err
}
