package inventory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
)

// Each account's file is included for the folders it alone puts repos in,
// written so git reads it, and once from the global git config.
func TestAccountConfigs(t *testing.T) {
	// By owner alone, both's repos on either host go in one folder.
	root := t.TempDir()
	path := filepath.Join(root, "config.yaml")
	write(t, path, `path_template: "{{.Owner}}/{{.Name}}"
accounts:
  - {name: work, hosts: [example.com], owners: [acme, both], git: {email: me@work.test}}
  - {name: home, hosts: [example.org], owners: [me, both], git: {email: me@home.test}}
  - {name: quiet, hosts: [example.net], owners: [other]}
`)
	cfg, err := config.NewFile(path).Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "gitconfig"))

	configs, err := AccountConfigsOf(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	if len(configs.Accounts) != 3 || configs.Accounts[2].Skipped == "" || configs.Accounts[2].Path != "" {
		t.Errorf("accounts = %+v, want quiet skipped", configs.Accounts)
	}
	if len(configs.Shared) != 1 || strings.Join(configs.Shared[0].Accounts, " ") != "work home" {
		t.Errorf("shared = %+v, want both's folder", configs.Shared)
	}
	if configs.Included != 2 || strings.Contains(configs.Text, "/both/") || strings.Count(configs.Text, "includeIf") != 2 {
		t.Errorf("includes %d:\n%s", configs.Included, configs.Text)
	}

	err = configs.Write(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	email, err := gitops.Git(t.Context(), root, "config", "--file", configs.Accounts[0].Path, "user.email")
	if err != nil || email != "me@work.test" {
		t.Errorf("work's file gives %q, %v", email, err)
	}
	for _, want := range []bool{true, false} {
		added, installErr := configs.Install(t.Context())
		if installErr != nil || added != want {
			t.Errorf("Install = %t, %v, want %t", added, installErr, want)
		}
	}
	included, err := os.ReadFile(configs.File)
	if err != nil || string(included) != configs.Text {
		t.Errorf("the including file: %v\n%s", err, included)
	}
}

// Two names that differ in case alone still get files of their own.
func TestAccountFileName_KeepsNamesApart(t *testing.T) {
	upper, lower := accountFileName("Work"), accountFileName("work")
	if strings.EqualFold(upper, lower) {
		t.Errorf("both get %s", upper)
	}
}
