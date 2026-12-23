package e2e

import (
	"os"
	"path/filepath"
	"testing"
)

// TestE2E_WorkspaceRestore: ws restore puts back the uncommitted work that
// ws backup kept of a copy, and only with --apply: without it the copy stays
// as it is.
func TestE2E_WorkspaceRestore(t *testing.T) {
	w := newLandedWorld(t, "clone")
	file := filepath.Join(w.root, "agent-1", "README.md")
	committed, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	const unfinished = "unfinished work\n"
	err = os.WriteFile(file, []byte(unfinished), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	w.run(t, "ws", "backup", "app")
	gitCmd(t, filepath.Dir(file), "checkout", "--", "README.md")

	w.run(t, "ws", "restore", "app")

	shown, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(shown) != string(committed) {
		t.Errorf("ws restore without --apply changed the copy: %q", shown)
	}

	w.run(t, "ws", "restore", "app", "--apply")

	restored, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(restored) != unfinished {
		t.Errorf("ws restore --apply left %q, want %q", restored, unfinished)
	}
}
