package workspace

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
)

func TestReplicaAt(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "proj")
	inner := filepath.Join(root, "ws", "app", "agent-1")
	for _, d := range []string{filepath.Join(inner, "src"), shared} {
		err := os.MkdirAll(d, 0o755)
		if err != nil {
			t.Fatal(err)
		}
	}
	st := &state.State{Workspaces: map[string]*state.WorkspaceState{
		"app":  {Name: "app", Replicas: []state.ReplicaState{{Agent: "agent-1", Path: inner}}},
		"wide": {Name: "wide", Replicas: []state.ReplicaState{{Agent: "a", Path: root}}},
	}}
	name, agent := ReplicaAt(st, filepath.Join(inner, "src"))
	if name != "app" || agent != "agent-1" {
		t.Errorf("the deepest folder wins: %s/%s", name, agent)
	}
	name, _ = ReplicaAt(st, shared)
	if name != "wide" {
		t.Errorf("got %s", name)
	}
	name, _ = ReplicaAt(st, t.TempDir())
	if name != "" {
		t.Errorf("outside every folder: %s", name)
	}
}

// A shell can stand in a replica by another spelling of its path than the
// one recorded: on a filesystem that ignores case, /volumes/data is
// /Volumes/Data. Where the filesystem takes the spelling, so does placing
// the folder; where it doesn't, the folder is in no workspace.
func TestPlaceOfTakesTheSpellingsTheFilesystemTakes(t *testing.T) {
	// Resolved, as the CLI hands a folder on: macOS's temporary folder is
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
	wantName, wantAgent := "", ""
	if ignoresCase {
		wantName, wantAgent = "app", "agent-1"
	}
	at := filepath.Join(respelled, "agent-1", "src")

	name, agent := PlaceOf(st, at)

	if name != wantName || agent != wantAgent {
		t.Errorf("PlaceOf(%q) = %q, %q; want %q, %q", at, name, agent, wantName, wantAgent)
	}
	name, agent = PlaceOf(st, respelled)
	if name != wantName || agent != "" {
		t.Errorf("PlaceOf(%q), the workspace's own folder, = %q, %q; want %q and no agent", respelled, name, agent, wantName)
	}
}
