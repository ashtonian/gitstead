package claims

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ashtonian/gitstead/internal/state"
)

// A shell can stand in a replica by another spelling of its path than the
// one recorded, on a filesystem that ignores case. Where the filesystem
// takes the spelling, the other replica's folder is the one that
// corresponds; where it doesn't, it is that replica's root.
func TestCounterpartTakesTheSpellingsTheFilesystemTakes(t *testing.T) {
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
	ws := &state.WorkspaceState{Name: "app", Dir: dir, Replicas: []state.ReplicaState{
		{Agent: "agent-1", Path: first},
		{Agent: "agent-2", Path: second},
	}}
	respelled := filepath.Join(tmp, "workspaces", "app")
	_, err = os.Stat(respelled)
	ignoresCase := err == nil
	want := second
	if ignoresCase {
		want = filepath.Join(second, "src")
	}
	at := filepath.Join(respelled, "agent-1", "src")

	got := counterpart(ws, "agent-1", at, &ws.Replicas[1])

	if got != want {
		t.Errorf("counterpart of %q in agent-2 = %q, want %q", at, got, want)
	}
}
