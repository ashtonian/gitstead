package workspace_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// A replica is handed on only when starting it afresh orphans nothing.
// Under worktree isolation a commit only the agent branch reaches isn't
// work removal would lose -- the branch stays in the repo -- but resetting
// the branch would, so Pick passes the replica over.
func TestPickPassesOverABranchOnlyItsAgentHas(t *testing.T) {
	for _, isolation := range []string{config.IsolationWorktree, config.IsolationClone} {
		t.Run(isolation, func(t *testing.T) {
			root := t.TempDir()
			remote := bareRemote(t, root, "app")
			w := newWorld(t, root)
			w.cfg.Repos = []config.ManualRepo{{URL: remote}}
			w.cfg.Workspaces = []config.Workspace{{
				Name: "app", Repos: []string{"local/remotes/app"}, Isolation: isolation, Agents: 1, MaxAgents: 2,
			}}
			w.converge()
			ws := w.st.Workspaces["app"]
			a1 := ws.Replica("agent-1").Path
			writeFile(t, filepath.Join(a1, "work.txt"), "unpushed\n")
			mustGit(t, a1, "add", ".")
			mustGit(t, a1, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "unpushed work")

			ctx := context.Background()
			spec := workspace.FromState(w.cfg, w.st, ws)
			if workspace.Vacant(ctx, spec, "agent-1") {
				t.Error("agent-1, with a commit only its branch has, counts as vacant")
			}
			picked, err := workspace.Pick(ctx, spec, ws, w.st.Dir(), agents.Holder{PID: os.Getpid(), Started: time.Now()})
			if err != nil {
				t.Fatal(err)
			}
			defer picked.Release()
			if picked.Agent != "agent-2" || !picked.New {
				t.Errorf("Pick = %s (new %v); want a new agent-2, agent-1 passed over", picked.Agent, picked.New)
			}

			// Pushed, the commit is safe elsewhere and agent-1 can be handed on.
			mustGit(t, a1, "push", "-q", "origin", "HEAD:refs/heads/kept")
			mustGit(t, a1, "fetch", "-q", "origin")
			if !workspace.Vacant(ctx, spec, "agent-1") {
				t.Error("agent-1, whose commit a remote has, isn't vacant")
			}
		})
	}
}
