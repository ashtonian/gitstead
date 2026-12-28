package gitops_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ashtonian/gitstead/internal/gitops"
)

func TestDiffText(t *testing.T) {
	tests := []struct {
		name, before, after, want string
	}{
		{"the same", "a: 1\n", "a: 1\n", ""},
		{"a line changed", "a: 1\nb: 2\n", "a: 1\nb: 3\n", "@@ -1,2 +1,2 @@\n a: 1\n-b: 2\n+b: 3"},
		{"a new file", "", "a: 1\n", "@@ -0,0 +1 @@\n+a: 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := gitops.DiffText(t.Context(), []byte(tt.before), []byte(tt.after))
			if err != nil || got != tt.want {
				t.Errorf("diff = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

// Someone's own diff tool prints whatever it likes, which holds no hunks.
func TestDiffText_ExternalDiff(t *testing.T) {
	t.Setenv("GIT_EXTERNAL_DIFF", "echo side by side")
	got, err := gitops.DiffText(t.Context(), []byte("a: 1\n"), []byte("a: 2\n"))
	want := "@@ -1 +1 @@\n-a: 1\n+a: 2"
	if err != nil || got != want {
		t.Errorf("diff = %q, %v; want %q", got, err, want)
	}
}

// A git that can't diff isn't one that found a difference, or none.
func TestDiffText_GitFails(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	_, err := gitops.DiffText(t.Context(), []byte("a"), []byte("b"))
	if err == nil {
		t.Error("no error without git")
	}

	broken := []byte("#!/bin/sh\necho '@@ no diff'\nexit 128\n")
	err = os.WriteFile(filepath.Join(bin, "git"), broken, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	diff, err := gitops.DiffText(t.Context(), []byte("a"), []byte("b"))
	if err == nil {
		t.Errorf("no error from a git that failed; diff = %q", diff)
	}
}
