package cmd

import (
	"maps"
	"slices"
	"testing"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
)

// A sync keeps what opening left of the fleets and groups config still has
// and of the workspaces there are, and forgets the rest.
func TestForgetFleets(t *testing.T) {
	cfg := &config.Config{Fleets: []config.Fleet{
		{Name: "whole", Workspaces: []string{"app"}},
		{Name: "split", Groups: []config.FleetGroup{
			{Name: "review", Workspaces: []string{"app"}},
			{Agent: "codex", Workspaces: []string{"app"}},
		}},
	}}
	st := &state.State{
		Workspaces: map[string]*state.WorkspaceState{"app": {Name: "app"}},
		Fleets: map[string]*state.FleetState{
			"whole":        {Name: "whole"},
			"split-review": {Name: "split-review"},
			"split-codex":  {Name: "split-codex"},
			"app":          {Name: "app"},
			"split":        {Name: "split"},
			"split-gone":   {Name: "split-gone"},
			"left-config":  {Name: "left-config", MuxyProjects: map[string]string{"app": "p1"}},
			"removed-ws":   {Name: "removed-ws"},
		},
	}

	forgetFleets(cfg, st)

	got := slices.Sorted(maps.Keys(st.Fleets))
	want := []string{"app", "split-codex", "split-review", "whole"}
	if !slices.Equal(got, want) {
		t.Errorf("kept %v, want %v", got, want)
	}
}
