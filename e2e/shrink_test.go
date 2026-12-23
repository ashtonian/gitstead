package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newShrinkWorld is a workspace of one agent that grew to four as a run's
// claims made three more, on a base five days old, and the run ended:
// agent-2 has shown no work since that base, agent-3 was checked out a
// moment ago, and agent-4 holds a commit and a file of five days ago.
// setting is the workspace's shrink_after line, or "" for the default.
func newShrinkWorld(t *testing.T, isolation, setting string) *landedWorld {
	t.Helper()
	w := newLandedWorld(t, isolation)
	data, err := os.ReadFile(w.env.configFile)
	if err != nil {
		t.Fatal(err)
	}
	declared := "    agents: 1\n    max_agents: 3\n"
	cfg := strings.Replace(string(data), declared, "    agents: 1\n    max_agents: 4\n"+setting, 1)
	err = os.WriteFile(w.env.configFile, []byte(cfg), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-5 * 24 * time.Hour)
	w.commitAt(t, w.forge, old, "the base, five days ago")
	gitCmd(t, w.forge, "push", "-q", "origin", "HEAD:main")
	w.run(t, "sync")
	w.inRun(t, `"$G" ws claim --label a > "$R/a" && "$G" ws claim --label b > "$R/b" && "$G" ws claim --label c > "$R/c"`)
	for _, agent := range []string{"agent-2", "agent-3", "agent-4"} {
		_, err := os.Stat(filepath.Join(w.root, agent))
		if err != nil {
			t.Fatalf("the claims didn't make %s: %v", agent, err)
		}
	}

	w.leaveWork(t, "agent-4", old)
	two := filepath.Join(w.root, "agent-2")
	branch := gitCmd(t, two, "symbolic-ref", "HEAD")
	gitCmd(t, two, "reflog", "expire", "--expire=all", "HEAD", branch)
	three := filepath.Join(w.root, "agent-3")
	gitCmd(t, three, "checkout", "-q", "--detach")
	gitCmd(t, three, "checkout", "-q", "-")
	return w
}

// TestE2E_SyncShrinksAWorkspace: a sync retires the replica made past the
// workspace's agents that is vacant and has shown no work for shrink_after,
// and keeps the agent the workspace always has, the replica that worked
// since and the one holding work.
func TestE2E_SyncShrinksAWorkspace(t *testing.T) {
	for _, isolation := range []string{"clone", "worktree"} {
		t.Run(isolation, func(t *testing.T) {
			w := newShrinkWorld(t, isolation, "")

			synced := w.run(t, "sync")

			if !strings.Contains(synced, "1 idle replica retired (app/agent-2)") {
				t.Errorf("sync doesn't say it retired app/agent-2:\n%s", synced)
			}
			_, err := os.Stat(filepath.Join(w.root, "agent-2"))
			if !os.IsNotExist(err) {
				t.Errorf("agent-2 is still there, vacant and idle five days: %v", err)
			}
			for _, agent := range []string{"agent-1", "agent-3", "agent-4"} {
				_, err := os.Stat(filepath.Join(w.root, agent, "README.md"))
				if err != nil {
					t.Errorf("%s must stay: %v", agent, err)
				}
			}
			status := w.run(t, "ws", "status", "app")
			if strings.Contains(status, "\nagent-2 ") || !strings.Contains(status, "retired app/agent-2") {
				t.Errorf("ws status must list agent-2 as retired and no longer as an agent:\n%s", status)
			}

			again := w.run(t, "sync")
			if strings.Contains(again, "retired") {
				t.Errorf("a second sync retired more:\n%s", again)
			}
		})
	}
}

// TestE2E_SyncKeepsReplicasWithShrinkAfterZero: with shrink_after 0 a sync
// retires no replica, however long it has been vacant.
func TestE2E_SyncKeepsReplicasWithShrinkAfterZero(t *testing.T) {
	w := newShrinkWorld(t, "clone", "    shrink_after: 0\n")

	synced := w.run(t, "sync")

	if strings.Contains(synced, "retired") {
		t.Errorf("sync retired a replica with shrink_after 0:\n%s", synced)
	}
	_, err := os.Stat(filepath.Join(w.root, "agent-2", "README.md"))
	if err != nil {
		t.Errorf("agent-2 must stay: %v", err)
	}
}
