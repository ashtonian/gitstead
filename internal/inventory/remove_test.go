package inventory

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/state"
)

// A repo is untracked once its clone met its fate, and leaves the manifest.
func TestRemove(t *testing.T) {
	for _, tt := range []struct {
		name            string
		fate            CloneFate
		cloned, archive bool
	}{
		{name: "left", fate: LeaveClone, cloned: true},
		{name: "deleted", fate: DeleteClone},
		{name: "archived", fate: ArchiveClone, archive: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := newMachine(t, "manifest: \"{root}/shared.yaml\"\n")
			clone := m.cloned(t, m.remote(t, "app"))

			removed, err := m.Remove(t.Context(), []string{appKey}, tt.fate, m)

			if err != nil || removed.ManifestErr != nil || !slices.Equal(removed.Repos, []string{appKey}) {
				t.Fatalf("Remove = %+v, %v", removed, err)
			}
			if m.st.Repos[appKey] != nil || exists(clone) != tt.cloned || (len(removed.Archives) == 1) != tt.archive {
				t.Errorf("tracking %v, clone there: %t, archived %+v", m.st.Repos, exists(clone), removed.Archives)
			}
			if len(m.st.Archives) != len(removed.Archives) {
				t.Errorf("the catalog has %+v", m.st.Archives)
			}
			listed := m.listed(t, m.cfg.Manifest)
			if len(listed) > 0 {
				t.Errorf("the manifest still lists %+v", listed)
			}
		})
	}
}

// A repo that another run moved while its clone was being deleted isn't the
// one that was deleted, so it stays tracked.
func TestRemove_KeepsARepoMovedMeanwhile(t *testing.T) {
	m := newMachine(t, "")
	m.cloned(t, m.remote(t, "app"))
	m.onTaken = func() {
		other, err := state.Load(m.st.Path())
		if err != nil {
			t.Fatal(err)
		}
		err = other.Update(t.Context(), time.Minute, func(st *state.State) error {
			st.Repos[appKey].LocalPath = filepath.Join(m.root, "moved")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	removed, err := m.Remove(t.Context(), []string{appKey}, DeleteClone, m)

	if err != nil || len(removed.Repos) > 0 || len(removed.Kept) != 1 {
		t.Fatalf("Remove = %+v, %v", removed, err)
	}
	if !errors.Is(removed.Kept[0].Err, errChangedMeanwhile) || m.st.Repos[appKey] == nil {
		t.Errorf("kept %+v, tracking %v", removed.Kept, m.st.Repos)
	}
	want := []string{"taken " + appKey, "kept " + appKey}
	if !slices.Equal(m.heard, want) {
		t.Errorf("heard %q, want %q", m.heard, want)
	}
}

// A repo a workspace's copies are made from stays, its clone untouched, and
// one removed while the manifest can't be written is said to be in it still.
func TestRemove_WhatItCannotFinish(t *testing.T) {
	m := newMachine(t, "manifest: \"{root}/ro/shared.yaml\"\n")
	appClone := m.cloned(t, m.remote(t, "app"))
	m.cloned(t, m.remote(t, "lib"))
	err := m.update(t.Context(), func(st *state.State) error {
		replica := state.ReplicaState{Agent: "agent-1", Copies: []state.CopyState{{Repo: appKey, Path: filepath.Join(m.root, "ws")}}}
		st.Workspaces = map[string]*state.WorkspaceState{"ws": {Name: "ws", Replicas: []state.ReplicaState{replica}}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	readOnly := filepath.Dir(m.cfg.Manifest)
	err = os.Chmod(readOnly, 0o500)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnly, 0o700) })

	removed, err := m.Remove(t.Context(), []string{appKey, libKey}, DeleteClone, m)

	if err != nil || len(removed.Kept) != 1 || removed.Kept[0].Repo != appKey || !exists(appClone) {
		t.Errorf("Remove = %+v, %v; app's clone there: %t", removed, err, exists(appClone))
	}
	if !slices.Equal(removed.Repos, []string{libKey}) {
		t.Errorf("removed %q, want lib alone", removed.Repos)
	}
	if removed.ManifestErr == nil || !strings.Contains(removed.ManifestErr.Error(), "removed, but still in the manifest") {
		t.Errorf("ManifestErr = %v", removed.ManifestErr)
	}
}
