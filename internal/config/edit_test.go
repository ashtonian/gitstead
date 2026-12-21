package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/config"
)

func TestDocument_EditsInPlaceKeepingComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	original := `# my repos
base_dir: ~/code # where they live
path_template: "{{.Name}}"
accounts:
  # the work one
  - name: work
    hosts: [github.com] # only github
    ssh_key: ~/.ssh/old
  - name: other
    hosts: [gitlab.com]
`
	err := os.WriteFile(path, []byte(original), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := config.OpenDocument(path)
	if err != nil {
		t.Fatal(err)
	}
	must(t, doc.Set("base_dir", "~/projects"))
	must(t, doc.Set("layout", "owner/name"))
	must(t, doc.Delete("path_template"))
	must(t, doc.Set("backup.enabled", false))
	must(t, doc.Upsert("accounts", config.Named("work"), config.Account{Name: "work", Hosts: []string{"github.com"}, SSHKey: "~/.ssh/id_work"}))
	must(t, doc.Upsert("accounts", config.Named("new"), config.Account{Name: "new", Hosts: []string{"example.com"}}))
	must(t, doc.Save(t.Context()))

	data, _ := os.ReadFile(path)
	got := string(data)
	for _, want := range []string{
		"# my repos", "base_dir: ~/projects # where they live", "layout: owner/name",
		"# the work one", "hosts: [github.com] # only github", "ssh_key: ~/.ssh/id_work",
		"- name: other", "- name: new",
		// Written back indented as it was.
		"backup:\n  enabled: false", "accounts:\n  # the work one\n  - name: work\n    hosts:",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "path_template") || strings.Contains(got, "~/.ssh/old") {
		t.Errorf("stale values left in:\n%s", got)
	}
	work := strings.Index(got, "name: work")
	other := strings.Index(got, "name: other")
	if work > other {
		t.Errorf("an upsert must replace the entry in place:\n%s", got)
	}
	cfg, err := config.Load(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PathTemplate != "{{.Owner}}/{{.Name}}" || cfg.Backup.Enabled {
		t.Errorf("loaded %q backup=%v", cfg.PathTemplate, cfg.Backup.Enabled)
	}
}

// A file indented four spaces is written back so, whatever its comments
// are indented by, and one that indents nothing gets four.
func TestDocument_KeepsTheFilesIndent(t *testing.T) {
	tests := []struct {
		name, original, want string
	}{
		{"four spaces", "sync:\n    update: ff-only\naccounts:\n    - name: work\n", "sync:\n    update: ff-only\n    backup_timeout: 10m\naccounts:\n    - name: work\n"},
		{"four spaces, a comment two", "sync:\n  # how to update\n    update: ff-only\n", "sync:\n    # how to update\n    update: ff-only\n    backup_timeout: 10m\n"},
		{"none", "base_dir: ~/code\n", "base_dir: ~/code\nsync:\n    backup_timeout: 10m\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			err := os.WriteFile(path, []byte(tt.original), 0o600)
			if err != nil {
				t.Fatal(err)
			}
			doc, err := config.OpenDocument(path)
			if err != nil {
				t.Fatal(err)
			}
			must(t, doc.Set("sync.backup_timeout", "10m"))
			got, err := doc.Bytes()
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Errorf("written:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
