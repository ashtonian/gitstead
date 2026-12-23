package pathutil_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/pathutil"
)

func TestWithin(t *testing.T) {
	tests := []struct {
		name      string
		dir, path string
		want      bool
	}{
		{"the folder itself", "/work/app/agent-1", "/work/app/agent-1", true},
		{"a folder inside", "/work/app/agent-1", "/work/app/agent-1/repo/pkg", true},
		{"unclean spellings", "/work/app/agent-1/", "/work/app/./agent-1/repo/..", true},
		{"a sibling with the same prefix", "/work/app/agent-1", "/work/app/agent-10", false},
		{"the folder above", "/work/app/agent-1", "/work/app", false},
		{"another tree", "/work/app/agent-1", "/home/app/agent-1", false},
		{"everything is inside the root", "/", "/work/app", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pathutil.Within(tt.dir, tt.path)
			if got != tt.want {
				t.Errorf("Within(%q, %q) = %v, want %v", tt.dir, tt.path, got, tt.want)
			}
		})
	}
}

// Names that differ only by case are one folder exactly when the filesystem
// says so.
func TestWithinFollowsTheFilesystemOnCase(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Workspaces", "App")
	inside := filepath.Join(dir, "agent-1")
	err := os.MkdirAll(inside, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	respelled := filepath.Join(filepath.Dir(filepath.Dir(dir)), "workspaces", "app")
	_, err = os.Stat(respelled)
	ignoresCase := err == nil

	got := pathutil.Within(respelled, inside)

	if got != ignoresCase {
		t.Errorf("Within(%q, %q) = %v on a filesystem where that spelling exists = %v", respelled, inside, got, ignoresCase)
	}
	other := strings.Replace(respelled, "app", "apq", 1)
	if pathutil.Within(other, inside) {
		t.Errorf("Within(%q, %q) = true for another name", other, inside)
	}
}
