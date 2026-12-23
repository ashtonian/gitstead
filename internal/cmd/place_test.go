package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
)

// A shell can stand in a replica by another spelling of its path than the
// one recorded: on a filesystem that ignores case, /volumes/data is
// /Volumes/Data. Where the filesystem takes the spelling, so does placing
// the folder; where it doesn't, the folder is in no workspace.
func TestPlaceOfTakesTheSpellingsTheFilesystemTakes(t *testing.T) {
	// Resolved, as absDir hands a folder on: macOS's temporary folder is
	// reached through a symlink.
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, "Workspaces", "App")
	first := filepath.Join(dir, "agent-1")
	second := filepath.Join(dir, "agent-2")
	for _, replica := range []string{first, second} {
		err = os.MkdirAll(filepath.Join(replica, "src"), 0o755)
		if err != nil {
			t.Fatal(err)
		}
	}
	ws := &state.WorkspaceState{Name: "app", Dir: dir, Isolation: config.IsolationClone, Replicas: []state.ReplicaState{
		{Agent: "agent-1", Path: first},
		{Agent: "agent-2", Path: second},
	}}
	st := &state.State{Workspaces: map[string]*state.WorkspaceState{"app": ws}}
	respelled := filepath.Join(tmp, "workspaces", "app")
	_, err = os.Stat(respelled)
	ignoresCase := err == nil
	wantName, wantAgent, wantCounterpart := "", "", second
	if ignoresCase {
		wantName, wantAgent, wantCounterpart = "app", "agent-1", filepath.Join(second, "src")
	}
	at := filepath.Join(respelled, "agent-1", "src")

	name, agent := placeOf(st, at)

	if name != wantName || agent != wantAgent {
		t.Errorf("placeOf(%q) = %q, %q; want %q, %q", at, name, agent, wantName, wantAgent)
	}
	name, agent = placeOf(st, respelled)
	if name != wantName || agent != "" {
		t.Errorf("placeOf(%q), the workspace's own folder, = %q, %q; want %q and no agent", respelled, name, agent, wantName)
	}
	got := counterpart(ws, "agent-1", at, &ws.Replicas[1])
	if got != wantCounterpart {
		t.Errorf("counterpart of %q in agent-2 = %q, want %q", at, got, wantCounterpart)
	}
}
