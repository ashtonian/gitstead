package state_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ashtonian/gitstead/internal/state"
)

func TestCompareAgents(t *testing.T) {
	tests := []struct {
		name string
		want []string // in order
	}{
		{"numbers by value", []string{"agent-1", "agent-2", "agent-9", "agent-10", "agent-11", "agent-100"}},
		{"numbers before what follows them", []string{"agent-2", "agent-2-b", "agent-10"}},
		{"several numbers", []string{"w1-agent-2", "w1-agent-10", "w2-agent-1", "w10-agent-1"}},
		{"no numbers", []string{"alpha", "beta", "betas", "gamma"}},
		{"a number against a letter", []string{"agent-1", "agent-a"}},
		{"leading zeros", []string{"agent-01", "agent-1", "agent-02", "agent-2"}},
		{"numbers longer than an integer", []string{"a99999999999999999999", "a100000000000000000000"}},
		{"a prefix first", []string{"agent", "agent-1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := slices.Clone(tt.want)
			slices.Reverse(got)
			slices.SortFunc(got, state.CompareAgents)
			if !slices.Equal(got, tt.want) {
				t.Errorf("sorted = %v, want %v", got, tt.want)
			}
			for i := range tt.want {
				for j := range tt.want {
					forward := state.CompareAgents(tt.want[i], tt.want[j])
					back := state.CompareAgents(tt.want[j], tt.want[i])
					if forward != -back {
						t.Errorf("CompareAgents(%q, %q) = %d, but %d the other way round", tt.want[i], tt.want[j], forward, back)
					}
				}
			}
		})
	}
}

// agentsOf lists the agents of workspace name in st, as recorded.
func agentsOf(st *state.State, name string) []string {
	var agents []string
	for _, r := range st.Workspaces[name].Replicas {
		agents = append(agents, r.Agent)
	}
	return agents
}

// A state file written with replicas in the order they were made is read
// in name order, and a replica added later takes its place among them.
func TestReplicasAreInNameOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.yaml")
	file := fmt.Sprintf("version: %d\n", state.CurrentVersion) + `workspaces:
  app:
    name: app
    dir: /w/app
    isolation: clone
    replicas:
      - {agent: agent-10, path: /w/app/agent-10}
      - {agent: agent-7, path: /w/app/agent-7}
      - {agent: agent-1, path: /w/app/agent-1}
`
	err := os.WriteFile(path, []byte(file), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	got := agentsOf(st, "app")
	want := []string{"agent-1", "agent-7", "agent-10"}
	if !slices.Equal(got, want) {
		t.Fatalf("replicas loaded as %v, want %v", got, want)
	}

	added := st.Workspaces["app"].UpsertReplica("agent-2", "/w/app/agent-2")

	if added.Agent != "agent-2" || added.Path != "/w/app/agent-2" {
		t.Errorf("UpsertReplica returned %+v, want the replica it added", *added)
	}
	got = agentsOf(st, "app")
	want = []string{"agent-1", "agent-2", "agent-7", "agent-10"}
	if !slices.Equal(got, want) {
		t.Errorf("replicas after adding agent-2 are %v, want %v", got, want)
	}
}
