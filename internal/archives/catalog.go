package archives

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/state"
)

// Catalog is every archive: the catalog in state, then any archive in
// backup.archive_dir it lacks -- one a run made and was interrupted before
// recording, which would otherwise be on disk with nothing to find it by.
// A submodule's archive is reached through its parent's.
func (s *Service) Catalog() []state.ArchiveEntry {
	entries := slices.Clone(s.st.Archives)
	known := map[string]bool{}
	for _, a := range entries {
		known[a.ID] = true
	}
	metas := map[string]gitops.ArchiveMeta{}
	for _, d := range descriptions(s.cfg.Backup.ArchiveDir) {
		meta, id, err := gitops.ReadArchive(d)
		if err != nil {
			continue
		}
		metas[id] = meta
		for _, sub := range meta.Submodules {
			subID := ID(sub)
			known[subID] = true
		}
	}
	for _, id := range slices.Sorted(maps.Keys(metas)) {
		if known[id] {
			continue
		}
		meta := metas[id]
		path := filepath.Join(s.cfg.Backup.ArchiveDir, id+".json")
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

// Uncatalogued counts the archives of a catalog not on record.
func Uncatalogued(all []state.ArchiveEntry) int {
	n := 0
	for _, a := range all {
		if a.Uncatalogued {
			n++
		}
	}
	return n
}

// Find is the catalog's entry for archive id.
func (s *Service) Find(id string) (state.ArchiveEntry, error) {
	all := s.Catalog()
	i := slices.IndexFunc(all, func(a state.ArchiveEntry) bool {
		same := a.ID == id
		return same
	})
	if i < 0 {
		err := fmt.Errorf("no archive %q on record or in %s; gitstead archives ls lists them", id, s.cfg.Backup.ArchiveDir)
		return state.ArchiveEntry{}, err
	}
	return all[i], nil
}

// Describe is archive id's catalog entry, and what it says of itself.
func (s *Service) Describe(id string) (state.ArchiveEntry, gitops.ArchiveMeta, error) {
	entry, err := s.Find(id)
	if err != nil {
		return state.ArchiveEntry{}, gitops.ArchiveMeta{}, err
	}
	meta, _, err := gitops.ReadArchive(entry.Path)
	if err != nil {
		err = fmt.Errorf("reading %s: %w (was the archive moved or deleted?)", entry.Path, err)
		return entry, gitops.ArchiveMeta{}, err
	}
	return entry, meta, nil
}

// ID is the id of the archive at path: its bundle, its description or its
// clone.
func ID(path string) string {
	base := path[strings.LastIndex(path, "/")+1:]
	id := strings.TrimSuffix(strings.TrimSuffix(base, ".bundle"), ".json")
	return id
}

// entry is the catalog entry of an archive made of a tracked repo before it
// was deleted or moved.
func (s *Service) entry(path, repo, source string) state.ArchiveEntry {
	e := state.ArchiveEntry{Path: path, Repo: repo, Source: source, ID: ID(path), Created: s.now()}
	meta, id, err := gitops.ReadArchive(path)
	if err == nil {
		e.ID, e.Work, e.Branch, e.Created, e.Clone = id, meta.Work, meta.Branch, meta.Created, meta.Clone != ""
	}
	return e
}

// descriptions are the archive descriptions in dir.
func descriptions(dir string) []string {
	pattern := filepath.Join(dir, "*.json")
	found, _ := filepath.Glob(pattern) // the pattern is well-formed
	return found
}
