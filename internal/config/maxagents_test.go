package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A workspace's max_agents comes from the most specific layer that sets one
// at or above its agents, and raising it writes there, keeping the file's
// comments; with none, its agents are its max_agents, and its own entry is
// where a higher one goes.
func TestRaiseMaxAgents(t *testing.T) {
	tests := []struct {
		name   string
		yaml   string
		key    string
		shared bool
		value  int
		// written is what the file says after the raise.
		written string
	}{
		{
			name:    "workspace_defaults",
			yaml:    "workspace_defaults:\n  max_agents: 12 # every workspace\nworkspaces:\n  - {name: app, repos: [github.com/me/app]}\n",
			key:     "workspace_defaults.max_agents",
			shared:  true,
			value:   12,
			written: "max_agents: 13 # every workspace",
		},
		{
			name:    "a machine's workspace_defaults",
			yaml:    "workspace_defaults: {max_agents: 12}\nworkspaces:\n  - {name: app, repos: [github.com/me/app]}\nmachines:\n  desktop:\n    workspace_defaults:\n      max_agents: 8\n",
			key:     "machines.desktop.workspace_defaults.max_agents",
			shared:  true,
			value:   8,
			written: "desktop:\n    workspace_defaults:\n      max_agents: 9",
		},
		{
			name:    "a machine's workspace_defaults, keyed by its alias",
			yaml:    "workspaces:\n  - {name: app, repos: [github.com/me/app]}\nmachines:\n  desktop:\n    aliases: [big]\n  big:\n    workspace_defaults:\n      max_agents: 8\n",
			key:     "machines.desktop.workspace_defaults.max_agents",
			shared:  true,
			value:   8,
			written: "big:\n    workspace_defaults:\n      max_agents: 9",
		},
		{
			name:    "the workspace's own",
			yaml:    "workspace_defaults: {max_agents: 12}\nworkspaces:\n  - name: app\n    repos: [github.com/me/app]\n    max_agents: 6\n",
			key:     `workspaces entry "app" max_agents`,
			value:   6,
			written: "max_agents: 7",
		},
		{
			name:    "a machine's workspace",
			yaml:    "workspaces:\n  - {name: app, repos: [github.com/me/app], max_agents: 6}\nmachines:\n  desktop:\n    workspaces:\n      - name: app\n        max_agents: 5\n",
			key:     `machines.desktop.workspaces entry "app" max_agents`,
			value:   5,
			written: "      - name: app\n        max_agents: 6",
		},
		{
			name:    "one below its agents",
			yaml:    "workspace_defaults: {max_agents: 2}\nworkspaces:\n  - name: app\n    repos: [github.com/me/app]\n    agents: 4\n",
			key:     `workspaces entry "app" max_agents`,
			value:   4,
			written: "agents: 4\n    max_agents: 5",
		},
		{
			name:    "none",
			yaml:    "machines:\n  desktop:\n    workspaces:\n      - name: app\n        repos: [github.com/me/app]\n        agents: 2\n",
			key:     `machines.desktop.workspaces entry "app" max_agents`,
			value:   2,
			written: "agents: 2\n        max_agents: 3",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeMachinesConfig(t, tt.yaml)
			t.Setenv("GITSTEAD_MACHINE", "desktop")
			cfg, err := Load(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			s, err := cfg.MaxAgentsSetting("app")
			if err != nil {
				t.Fatal(err)
			}
			if s.Key != tt.key || s.Shared != tt.shared || s.Value != tt.value {
				t.Errorf("setting = %s (shared %v) = %d; want %s (shared %v) = %d", s.Key, s.Shared, s.Value, tt.key, tt.shared, tt.value)
			}
			err = s.RaisableIn(path)
			if err != nil {
				t.Errorf("RaisableIn = %v; want it raisable", err)
			}

			raised, err := cfg.RaiseMaxAgents(t.Context(), path, "app")
			if err != nil {
				t.Fatal(err)
			}
			if raised.Value != tt.value+1 || raised.File != path {
				t.Errorf("raised to %d in %s; want %d in %s", raised.Value, raised.File, tt.value+1, path)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), tt.written) {
				t.Errorf("config after the raise:\n%s\nwant it to hold:\n%s", data, tt.written)
			}
			reloaded, err := Load(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			w := reloaded.WithDefaults(*reloaded.FindWorkspace("app"))
			if w.MaxAgents != tt.value+1 {
				t.Errorf("max_agents loaded after the raise = %d; want %d", w.MaxAgents, tt.value+1)
			}
		})
	}
}

// A max_agents a fragment sets, or a workspace a fragment declares, is its
// owner's to change, and one at 64 can go no higher: neither is raised, and
// the config file is left as it was.
func TestRaiseMaxAgentsRefuses(t *testing.T) {
	tests := []struct {
		name     string
		files    map[string]string
		fragment bool
		limit    bool
	}{
		{
			name: "workspace_defaults in a fragment",
			files: map[string]string{
				"config.yaml":        "workspaces:\n  - {name: app, repos: [github.com/me/app]}\n",
				"config.d/team.yaml": "workspace_defaults: {max_agents: 12}\n",
			},
			fragment: true,
		},
		{
			name: "a machine's workspace in a fragment",
			files: map[string]string{
				"config.yaml":        "workspace_defaults: {max_agents: 1}\n",
				"config.d/team.yaml": "machines:\n  desktop:\n    workspaces:\n      - {name: app, repos: [github.com/me/app], agents: 4}\n",
			},
			fragment: true,
		},
		{
			name: "at 64",
			files: map[string]string{
				"config.yaml": "workspace_defaults: {max_agents: 64}\nworkspaces:\n  - {name: app, repos: [github.com/me/app]}\n",
			},
			limit: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeConfigDir(t, tt.files)
			t.Setenv("GITSTEAD_MACHINE", "desktop")
			cfg, err := Load(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			s, err := cfg.MaxAgentsSetting("app")
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			_, raiseErr := cfg.RaiseMaxAgents(t.Context(), path, "app")
			refusals := map[string]error{"RaisableIn": s.RaisableIn(path), "RaiseMaxAgents": raiseErr}
			for what, refusal := range refusals {
				var frag *FragmentError
				isFragment := errors.As(refusal, &frag)
				if isFragment != tt.fragment {
					t.Errorf("%s = %v; want a fragment's refusal: %v", what, refusal, tt.fragment)
				}
				if isFragment {
					named := filepath.Base(frag.Fragment)
					if named != "team.yaml" {
						t.Errorf("%s names fragment %s; want team.yaml", what, frag.Fragment)
					}
				}
				atLimit := errors.Is(refusal, ErrMaxAgentsAtLimit)
				if atLimit != tt.limit {
					t.Errorf("%s = %v; want the limit's refusal: %v", what, refusal, tt.limit)
				}
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) {
				t.Errorf("config changed on a refused raise:\n%s", after)
			}
		})
	}
}
