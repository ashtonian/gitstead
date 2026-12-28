package agent

import "testing"

// The run a command was started under is another workspace's agent's only
// when the workspace matches too.
func TestCallerRunOf(t *testing.T) {
	tests := []struct {
		name             string
		caller           Caller
		workspace, agent string
		wantPID          int
	}{
		{"its own run", Caller{Workspace: "app", Agent: "agent-1", RunPID: "42"}, "app", "agent-1", 42},
		{"another workspace's agent of the same name", Caller{Workspace: "tools", Agent: "agent-1", RunPID: "42"}, "app", "agent-1", 0},
		{"another agent of its workspace", Caller{Workspace: "app", Agent: "agent-2", RunPID: "42"}, "app", "agent-1", 0},
		{"a replica's shell, with no run", Caller{Workspace: "app", Agent: "agent-1", RunPID: ""}, "app", "agent-1", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.caller.RunOf(tt.workspace, tt.agent)
			pid := 0
			if got != nil {
				pid = got.PID
			}
			if pid != tt.wantPID {
				t.Errorf("RunOf(%q, %q) is the run with pid %d, want %d", tt.workspace, tt.agent, pid, tt.wantPID)
			}
		})
	}
}
