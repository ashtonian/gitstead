package config

import (
	"reflect"
	"strings"
	"testing"
)

func TestIgnoredFor(t *testing.T) {
	path := writeMachinesConfig(t, `
ignored_files:
  carry: [.env]
overrides:
  - repos: ["github.com/acme/*"]
    ignored_files:
      keep: ["*.db"]
      keep_max_mb: 5
  - repos: [github.com/acme/api]
    ignored_files:
      keep: []
      clean: true
`)
	cfg, err := Load(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		repo string
		want IgnoredConfig
	}{
		{"github.com/other/web", IgnoredConfig{Carry: []string{".env"}, KeepMaxMB: 100}},
		{"github.com/acme/web", IgnoredConfig{Carry: []string{".env"}, Keep: &[]string{"*.db"}, KeepMaxMB: 5}},
		{"github.com/acme/api", IgnoredConfig{Carry: []string{".env"}, Keep: &[]string{}, KeepMaxMB: 5, Clean: true}},
	}
	for _, tt := range tests {
		t.Run(tt.repo, func(t *testing.T) {
			got := cfg.IgnoredFor(tt.repo)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("IgnoredFor = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// Every key of ignored_files can be set for a repo alone: one added there and
// not to its override, or to its merge, fails here.
func TestIgnoredOverrideSetsEveryKey(t *testing.T) {
	o := nonZero(reflect.TypeFor[IgnoredOverride]()).Interface().(IgnoredOverride)
	var got IgnoredConfig
	o.apply(&got)
	set := reflect.ValueOf(got)
	for i := range set.NumField() {
		if set.Field(i).IsZero() {
			t.Errorf("an override can't set %s", set.Type().Field(i).Name)
		}
	}
}

func TestLoad_IgnoredFilesAreValidated(t *testing.T) {
	tests := []struct {
		name, yaml, want string
	}{
		{"empty pattern", "ignored_files:\n  carry: [\" \"]\n", "ignored_files.carry[0]"},
		{"two patterns in one", "ignored_files:\n  keep: [\".env\\n*.db\"]\n", "ignored_files.keep[0]"},
		{"in an override", "overrides:\n  - repos: [a/b/c]\n    ignored_files:\n      keep: [\"\"]\n", "override [a/b/c]"},
		{"negative limit", "ignored_files:\n  keep_max_mb: -1\n", "ignored_files.keep_max_mb must be >= 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(t.Context(), writeMachinesConfig(t, tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Load = %v, want an error naming %q", err, tt.want)
			}
		})
	}
}
