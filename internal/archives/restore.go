package archives

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/state"
)

// RestoreOptions says where an archive goes and what completes it.
type RestoreOptions struct {
	// To is where it goes instead of where it was.
	To string
	// Base is cloned, for a bundle that holds only what its base lacked,
	// instead of the base it records.
	Base string
}

// Restored is an archive put back.
type Restored struct {
	Entry state.ArchiveEntry
	Path  string
	// Repo is the repo the clone is to be tracked as: "" for a workspace
	// copy's archive, which comes back as a clone of its own.
	Repo string
	// Tracked is that repo when it is tracked already, elsewhere.
	Tracked *state.RepoState
}

// TrackedError refuses to restore a repo's archive where the repo was: it is
// tracked again, at Path.
type TrackedError struct {
	Repo, Path string
}

func (e *TrackedError) Error() string {
	text := fmt.Sprintf("%s is tracked again, at %s", e.Repo, e.Path)
	return text
}

// Restore puts archive id back. An archived clone is moved, and leaves the
// catalog; a bundle stays in it: restoring it copies it out. It returns a
// *TrackedError for a repo tracked again, without somewhere else to put it.
func (s *Service) Restore(ctx context.Context, id string, opts RestoreOptions) (Restored, error) {
	entry, err := s.Find(id)
	if err != nil {
		return Restored{}, err
	}
	restored := Restored{Entry: entry, Path: entry.Source}
	if opts.To != "" {
		restored.Path = opts.To
	}
	if entry.Workspace == "" {
		restored.Repo = entry.Repo
	}
	restored.Tracked = s.st.Repos[restored.Repo]
	if restored.Tracked != nil && opts.To == "" {
		err = &TrackedError{Repo: restored.Repo, Path: restored.Tracked.LocalPath}
		return Restored{}, err
	}
	if entry.Clone {
		err = s.moveBack(ctx, entry, restored.Path)
	} else {
		err = gitops.RestoreArchive(ctx, entry.Path, restored.Path, opts.Base)
	}
	if err != nil {
		return Restored{}, err
	}
	s.journal.Record(ctx, "restore", entry.Repo, restored.Path)
	return restored, nil
}

// moveBack moves an archived clone to dest and drops it from the catalog.
func (s *Service) moveBack(ctx context.Context, entry state.ArchiveEntry, dest string) error {
	err := pathutil.Move(entry.Path, dest)
	if err != nil {
		moved := (*pathutil.MovedError)(nil)
		if !errors.As(err, &moved) {
			err = fmt.Errorf("restoring %s: %w", entry.ID, err)
			return err
		}
		s.logger.Warn("archive restored, but not cleanly", "archive", entry.ID, "path", dest, "error", err)
	}
	err = os.Remove(entry.Path + ".json")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.logger.Warn("restored archive's description left behind", "archive", entry.ID, "error", err)
	}
	err = s.update(ctx, func(st *state.State) error {
		st.Archives = slices.DeleteFunc(st.Archives, func(e state.ArchiveEntry) bool {
			same := e.ID == entry.ID
			return same
		})
		return nil
	})
	if err != nil {
		err = fmt.Errorf("restored %s to %s, but dropping it from the catalog: %w", entry.ID, dest, err)
		return err
	}
	return nil
}
