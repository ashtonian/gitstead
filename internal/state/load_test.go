package state_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ashtonian/gitstead/internal/state"
)

// A workspace is looked up by the name it is recorded under, so a file edited
// by hand to say another, or none, can't send work on it elsewhere.
func TestLoad_WorkspaceName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.yaml")
	edited := []byte("version: 4\nworkspaces:\n  app: {name: other, dir: /w/app}\n  lib: {dir: /w/lib}\n")
	err := os.WriteFile(path, edited, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"app", "lib"} {
		if st.Workspaces[name].Name != name {
			t.Errorf("workspace %s is named %q", name, st.Workspaces[name].Name)
		}
	}
}
