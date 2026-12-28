package workspace_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// A workspace shrinks by the replicas made past its agents that have shown
// no work for shrink_after: never one it always has, one that worked
// since, or one being retired, and none at all with shrink_after 0.
func TestShrinkable(t *testing.T) {
	root := t.TempDir()
	w := newWorld(t, root)
	w.cfg.Repos = []config.ManualRepo{{URL: bareRemote(t, root, "app")}}
	w.cfg.Workspaces = []config.Workspace{{Name: "app", Repos: []string{"local/remotes/app"}, Isolation: config.IsolationClone, Agents: 3}}
	w.converge()
	// The workspace always has agent-1; the others are as claims past it
	// leave them.
	after := 48 * time.Hour
	w.cfg.Workspaces[0].Agents = 1
	w.cfg.Workspaces[0].MaxAgents = 3
	w.cfg.Workspaces[0].ShrinkAfter = &after
	// Everything was made a moment ago: three days on, only a replica that
	// worked since has a sign of work within shrink_after.
	now := time.Now().Add(72 * time.Hour)
	w.updateReplica("agent-3", func(r *state.ReplicaState) {
		r.RecordRun(state.RunState{Command: "agent", Started: now.Add(-2 * time.Hour), Ended: now.Add(-time.Hour)})
	})
	names := []string{"agent-1", "agent-2", "agent-3"}
	shrinkable := func() []string {
		ws := w.st.Workspaces["app"]
		spec := workspace.FromState(w.cfg, w.st, ws)
		due := spec.Shrinkable(context.Background(), ws, names, now)
		return due
	}

	due := shrinkable()
	if !slices.Equal(due, []string{"agent-2"}) {
		t.Errorf("due %q, want only agent-2: made on demand and idle for shrink_after", due)
	}

	never := time.Duration(0)
	w.cfg.Workspaces[0].ShrinkAfter = &never
	due = shrinkable()
	if len(due) != 0 {
		t.Errorf("due %q with shrink_after 0, want none", due)
	}

	w.cfg.Workspaces[0].ShrinkAfter = &after
	w.updateReplica("agent-2", func(r *state.ReplicaState) {
		r.Retiring = now
	})
	due = shrinkable()
	if len(due) != 0 {
		t.Errorf("due %q, want none: agent-2 is ws retire's to finish", due)
	}
}
