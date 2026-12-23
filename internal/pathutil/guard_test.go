package pathutil_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/pathutil"
)

func TestGuard(t *testing.T) {
	data := t.TempDir()
	base := filepath.Join(data, "src")
	workspaces := filepath.Join(data, "workspaces")
	archive := filepath.Join(data, "archive")
	owner := filepath.Join(base, "acme")
	app := filepath.Join(owner, "app")
	lib := filepath.Join(app, "vendor", "lib")
	other := filepath.Join(owner, "other")
	old := filepath.Join(owner, "old")
	gone := filepath.Join(old, "inner")
	replica := filepath.Join(workspaces, "app", "agent-1")
	api := filepath.Join(replica, "api")
	for _, dir := range []string{lib, other, old, api} {
		err := os.MkdirAll(dir, 0o755)
		if err != nil {
			t.Fatal(err)
		}
	}
	roots := []string{base, workspaces, archive, ""}
	kept := []string{app, lib, old, gone, replica, api}
	guard := pathutil.NewGuard(roots, kept)
	tests := []struct {
		name string
		path string
		why  string // "" when it may be deleted
	}{
		{"a repo", other, ""},
		{"a copy", api, ""},
		{"a repo recorded and nothing in it", lib, ""},
		{"a repo whose recorded inner one is gone from disk", old, ""},
		{"a configured folder", base, "it is, or holds, " + base},
		{"a configured folder, unclean", owner + "/..", "it is, or holds, " + base},
		{"the folder above configured ones", data, "it is, or holds, " + base},
		{"a repo holding another", app, "it holds " + lib},
		{"a replica holding a copy", replica, "it holds " + api},
		{"an owner's folder holding repos", owner, "it holds " + app},
		{"the root", "/", "never gitstead's to delete"},
		{"right below the root", "/srv", "never gitstead's to delete"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := guard.Check(tt.path)
			if tt.why == "" {
				if err != nil {
					t.Fatalf("Check(%q) = %v, want it allowed", tt.path, err)
				}
				return
			}
			if !errors.Is(err, pathutil.ErrProtected) || !strings.Contains(err.Error(), tt.why) {
				t.Errorf("Check(%q) = %v, want ErrProtected saying %q", tt.path, err, tt.why)
			}
		})
	}
}

// A folder the guard refuses is left whole, and one it allows is removed.
func TestGuardRemoveAll(t *testing.T) {
	root := filepath.Join(t.TempDir(), "src")
	outer := filepath.Join(root, "acme", "app")
	inner := filepath.Join(outer, "vendor", "lib")
	err := os.MkdirAll(inner, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	guard := pathutil.NewGuard([]string{root}, []string{outer, inner})

	err = guard.RemoveAll(outer)

	if !errors.Is(err, pathutil.ErrProtected) {
		t.Fatalf("RemoveAll of a folder holding a kept one = %v, want ErrProtected", err)
	}
	_, err = os.Stat(inner)
	if err != nil {
		t.Fatalf("the kept folder is gone: %v", err)
	}
	err = guard.RemoveAll(inner)
	if err != nil {
		t.Fatalf("RemoveAll(%q) = %v", inner, err)
	}
	_, err = os.Stat(inner)
	if !os.IsNotExist(err) {
		t.Errorf("%s should be gone: %v", inner, err)
	}
	_, err = os.Stat(outer)
	if err != nil {
		t.Errorf("the folder around it went too: %v", err)
	}
}
