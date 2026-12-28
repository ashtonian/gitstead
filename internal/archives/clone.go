package archives

import (
	"context"
	"errors"

	"github.com/ashtonian/gitstead/internal/ctxutil"
	"github.com/ashtonian/gitstead/internal/discovery"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/state"
)

// Deleted is what deleting a tracked repo's clone saved, and what went with
// it.
type Deleted struct {
	// Archive is the catalog entry of the archive its unique work is in, nil
	// when it had none.
	Archive *state.ArchiveEntry
	// Ignored describes the ignored files deleted with it, "" when it had
	// none.
	Ignored string
}

// DeleteClone deletes repo key's clone at path. Its unique work is bundled
// into the archive directory first, or its whole history when other archives
// lean on it, and a clone that can't be inspected or archived is kept. The
// clone is taken -- locked, and checked against state as it is then -- for as
// long as that takes, so no workspace copy is made from it meanwhile. The
// caller untracks the repo and records the archive.
func (s *Service) DeleteClone(ctx context.Context, key, path string) (Deleted, error) {
	deleted, err := s.deleteClone(ctx, key, path, "archiving "+path)
	return deleted, err
}

// deleteClone is DeleteClone; doing says what timed out when it did.
func (s *Service) deleteClone(ctx context.Context, key, path, doing string) (Deleted, error) {
	taken, err := s.take(ctx, key, path)
	if err != nil {
		return Deleted{}, err
	}
	defer taken.release()
	timeout := s.cfg.Sync.CloneTimeout
	bounded, cancel := ctxutil.WithTimeout(ctx, timeout)
	defer cancel()
	deleted, err := s.deleteTaken(bounded, key, path, taken)
	err = ctxutil.TimedOut(bounded, err, doing, timeout, "sync.clone_timeout")
	return deleted, err
}

func (s *Service) deleteTaken(ctx context.Context, key, path string, taken takenRepo) (Deleted, error) {
	var deleted Deleted
	found, err := s.InspectRepo(ctx, key, path)
	if err != nil {
		return Deleted{}, err
	}
	if found.Files > 0 {
		deleted.Ignored = found.String() + found.Fate()
	}
	rules := ignoredRules(s.cfg, key)
	opts := gitops.RemoveOptions{KeepHistory: taken.leansOn, Repo: key, Guard: taken.guard, Ignored: rules, Now: s.now}
	archived, err := gitops.RemoveClone(ctx, path, s.cfg.Backup.ArchiveDir, key, opts)
	if err != nil {
		return Deleted{}, err
	}
	if archived != "" {
		entry := s.entry(archived, key, path)
		deleted.Archive = &entry
	}
	return deleted, nil
}

// ArchiveClone moves repo key's clone at path, whole, into the archive
// directory and returns its catalog entry, nil when the clone was already
// gone. The clone is taken as DeleteClone takes it, and the caller untracks
// the repo and records the archive. A clone moved into the archive counts as
// archived even when what came after the move failed (see
// pathutil.MovedError); that is logged.
func (s *Service) ArchiveClone(ctx context.Context, key, path string) (*state.ArchiveEntry, error) {
	taken, err := s.take(ctx, key, path)
	if err != nil {
		return nil, err
	}
	defer taken.release()
	timeout := s.cfg.Sync.CloneTimeout
	bounded, cancel := ctxutil.WithTimeout(ctx, timeout)
	defer cancel()
	archived, err := gitops.ArchiveClone(bounded, path, s.cfg.Backup.ArchiveDir, key, s.now())
	if archived == "" {
		err = ctxutil.TimedOut(bounded, err, "archiving "+path, timeout, "sync.clone_timeout")
		return nil, err
	}
	if err != nil {
		s.logger.Warn("repo archived, but not cleanly", "repo", key, "path", path, "archive", archived, "error", err)
	}
	entry := s.entry(archived, key, path)
	return &entry, nil
}

// DeleteStale deletes the clones cleanup judges stale, as DeleteClone does.
func (s *Service) DeleteStale(ctx context.Context) discovery.RemoveFunc {
	remove := func(key string, repo *state.RepoState) (*state.ArchiveEntry, error) {
		deleted, err := s.deleteClone(ctx, key, repo.LocalPath, "archiving and deleting "+repo.LocalPath)
		if err != nil {
			s.logger.Warn("stale repo kept", "repo", key, "path", repo.LocalPath, "error", err)
			return nil, err
		}
		if deleted.Ignored != "" {
			s.logger.Info("deleted ignored files with stale repo", "repo", key, "path", repo.LocalPath, "files", deleted.Ignored)
		}
		if deleted.Archive != nil {
			s.logger.Info("archived stale repo's unique work before deleting it", "repo", key, "archive", deleted.Archive.Path)
		}
		return deleted.Archive, nil
	}
	return remove
}

// ArchiveStale moves the clones cleanup judges stale into the archive, as
// ArchiveClone does.
func (s *Service) ArchiveStale(ctx context.Context) discovery.RemoveFunc {
	archive := func(key string, repo *state.RepoState) (*state.ArchiveEntry, error) {
		entry, err := s.ArchiveClone(ctx, key, repo.LocalPath)
		if err != nil {
			s.logger.Warn("stale repo kept", "repo", key, "path", repo.LocalPath, "error", err)
			return nil, err
		}
		if entry != nil {
			s.logger.Info("moved stale repo into the archive", "repo", key, "archive", entry.Path)
		}
		return entry, nil
	}
	return archive
}

// takenRepo is a tracked repo's clone, locked for deleting or archiving it,
// with whether archives lean on it and what guards its deletion, as state
// was once the lock was held.
type takenRepo struct {
	release func()
	leansOn bool
	guard   pathutil.Guard
}

// take takes repo key's clone at path for deleting or archiving it: its lock
// (see gitops.LockRepo), waiting up to lock_timeout, then a check against
// state as it is now that the repo is still tracked at path and no workspace
// copy was made from it meanwhile, whether archives in the archive folder
// lean on it, and the guard against deleting what that state keeps. A clone
// not on disk needs no lock.
func (s *Service) take(ctx context.Context, key, path string) (takenRepo, error) {
	taken := takenRepo{release: func() {}}
	if gitops.HasGitDir(path) {
		release, err := gitops.LockRepo(ctx, path, true, s.cfg.LockTimeout)
		if err != nil {
			return taken, err
		}
		taken.release = release
	}
	fresh, err := state.Load(s.st.Path())
	if err == nil {
		err = fresh.CheckRemovable(key)
	}
	if err == nil {
		r := fresh.Repos[key]
		if r == nil || r.LocalPath != path {
			err = errors.New("it was moved or untracked meanwhile")
		}
	}
	if err != nil {
		taken.release()
		return taken, err
	}
	taken.leansOn = leansOn(fresh, s.cfg.Backup.ArchiveDir, key, path)
	keep := s.cfg.KeepDirs(fresh.Dir())
	recorded := fresh.Paths()
	taken.guard = pathutil.NewGuard(keep, recorded)
	return taken, nil
}

// leansOn reports whether an archive may need repo key's history, its clone
// at path, to be restored: a thin bundle -- of a copy made from the repo, or
// of one of its submodules -- that holds only what the repo lacked. Archives
// on record count, and so does any in archiveDir that a run interrupted
// before recording it left there. An archive whose description can't be
// read might lean on it, so it counts too.
func leansOn(st *state.State, archiveDir, key, path string) bool {
	if st.LeansOn(key) {
		return true
	}
	for _, d := range descriptions(archiveDir) {
		meta, _, err := gitops.ReadArchive(d)
		if err != nil {
			return true
		}
		if meta.LeansOn(key, path) {
			return true
		}
	}
	return false
}
