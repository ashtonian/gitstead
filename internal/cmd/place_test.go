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

// TestCallerRunOf: the run a command was started under is another
// workspace's agent's only when the workspace matches too.
func TestCallerRunOf(t *testing.T) {
	tests := []struct {
		name             string
		env              map[string]string
		workspace, agent string
		wantPID          int
	}{
		{"its own run", map[string]string{"GITSTEAD_WORKSPACE": "app", "GITSTEAD_AGENT": "agent-1", "GITSTEAD_RUN": "42"}, "app", "agent-1", 42},
		{"another workspace's agent of the same name", map[string]string{"GITSTEAD_WORKSPACE": "tools", "GITSTEAD_AGENT": "agent-1", "GITSTEAD_RUN": "42"}, "app", "agent-1", 0},
		{"another agent of its workspace", map[string]string{"GITSTEAD_WORKSPACE": "app", "GITSTEAD_AGENT": "agent-2", "GITSTEAD_RUN": "42"}, "app", "agent-1", 0},
		{"a replica's shell, with no run", map[string]string{"GITSTEAD_WORKSPACE": "app", "GITSTEAD_AGENT": "agent-1", "GITSTEAD_RUN": ""}, "app", "agent-1", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			got := callerRunOf(tt.workspace, tt.agent)
			pid := 0
			if got != nil {
				pid = got.PID
			}
			if pid != tt.wantPID {
				t.Errorf("callerRunOf(%q, %q) is the run with pid %d, want %d", tt.workspace, tt.agent, pid, tt.wantPID)
			}
		})
	}
}
