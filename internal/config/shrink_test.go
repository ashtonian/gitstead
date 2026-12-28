package config

import (
	"strings"
	"testing"
	"time"
)

// shrink_after comes from the workspace's own key, a machine's for the
// workspace first, else workspace_defaults, a machine's first, else 72h;
// 0 is a setting of its own, never shrinking.
func TestShrinkAfterLayers(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want time.Duration
	}{
		{"the default", ``, 72 * time.Hour},
		{"workspace_defaults", `
workspace_defaults: {shrink_after: 24h}`, 24 * time.Hour},
		{"the workspace's own, 0 included", `
workspace_defaults: {shrink_after: 24h}
workspaces:
  - {name: app, repos: [github.com/me/app], shrink_after: 0}`, 0},
		{"a machine's workspace_defaults", `
workspace_defaults: {shrink_after: 24h}
machines:
  desktop:
    workspace_defaults: {shrink_after: 48h}`, 48 * time.Hour},
		{"the workspace's own over a machine's workspace_defaults", `
workspaces:
  - {name: app, repos: [github.com/me/app], shrink_after: 12h}
machines:
  desktop:
    workspace_defaults: {shrink_after: 48h}`, 12 * time.Hour},
		{"a machine's workspace", `
workspaces:
  - {name: app, repos: [github.com/me/app], shrink_after: 12h}
machines:
  desktop:
    workspaces:
      - {name: app, shrink_after: 2h}`, 2 * time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			yaml := tt.yaml
			if !strings.Contains(yaml, "workspaces:\n  -") {
				yaml += "\nworkspaces:\n  - {name: app, repos: [github.com/me/app]}"
			}
			path := writeMachinesConfig(t, yaml)
			t.Setenv("GITSTEAD_MACHINE", "desktop")
			cfg, err := Load(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			decl := cfg.FindWorkspace("app")
			if decl == nil {
				t.Fatalf("no workspace app in %+v", cfg.Workspaces)
			}
			w := cfg.WithDefaults(*decl)
			if *w.ShrinkAfter != tt.want {
				t.Errorf("shrink_after = %v, want %v", *w.ShrinkAfter, tt.want)
			}
		})
	}
	for _, yaml := range []string{
		"workspace_defaults: {shrink_after: -1h}",
		"workspaces:\n  - {name: app, repos: [github.com/me/app], shrink_after: -1h}",
		"machines:\n  desktop:\n    workspace_defaults: {shrink_after: -1h}",
	} {
		path := writeMachinesConfig(t, yaml)
		t.Setenv("GITSTEAD_MACHINE", "desktop")
		_, err := Load(t.Context(), path)
		if err == nil {
			t.Errorf("Load accepted a negative shrink_after: %s", yaml)
		}
	}
}
