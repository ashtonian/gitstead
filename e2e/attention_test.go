package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestE2E_OnlyWhatNeedsAPersonNeedsAttention: an agent at work is on a
// branch of its task and falls behind what it started from, which ws status
// notes and counts as nothing to act on; a copy gone from disk is counted.
// ws check, which asks whether every copy is as it was set up and up to
// date, fails on either.
func TestE2E_OnlyWhatNeedsAPersonNeedsAttention(t *testing.T) {
	w := newReclaimWorld(t, "clone", "")
	replica := filepath.Join(w.root, "agent-1")
	gitCmd(t, replica, "checkout", "-q", "-b", "task")
	w.commit(t, replica, "work")

	status := w.run(t, "ws", "status", "app")
	if !strings.Contains(status, "app: 3 copies, none needs attention") {
		t.Errorf("ws status with one agent on its task's branch:\n%s", status)
	}
	if !strings.Contains(status, `on branch "task", not "agents/app/agent-1"`) {
		t.Errorf("ws status doesn't note the branch agent-1 is on:\n%s", status)
	}
	var rows []struct {
		Agent  string
		Issues []string
		Notes  []string
	}
	stderr, code := w.env.runJSON(t, &rows, "ws", "status", "app")
	if code != 0 || len(rows) != 3 {
		t.Fatalf("ws status --json exit %d, %d rows:\n%s", code, len(rows), stderr)
	}
	if len(rows[0].Issues) != 0 || !slices.Contains(rows[0].Notes, `on branch "task", not "agents/app/agent-1"`) {
		t.Errorf("agent-1: issues %q, notes %q, want the branch noted and no issue", rows[0].Issues, rows[0].Notes)
	}
	checked, code := w.env.run(t, "ws", "check", "app")
	if code != 2 || !strings.Contains(checked, "1 of 3 copies are not set up and up to date") {
		t.Errorf("ws check exit %d, want 2 for the copy on another branch:\n%s", code, checked)
	}

	err := os.RemoveAll(filepath.Join(w.root, "agent-2"))
	if err != nil {
		t.Fatal(err)
	}

	status = w.run(t, "ws", "status", "app")
	if !strings.Contains(status, "app: 1 of 3 copies need attention") {
		t.Errorf("ws status with agent-2's copy gone:\n%s", status)
	}
}
