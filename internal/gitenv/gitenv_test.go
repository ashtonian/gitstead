package gitenv_test

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/gitenv"
	"github.com/ashtonian/gitstead/internal/testenv"
)

func TestMain(m *testing.M) {
	code := testenv.Main(m)
	os.Exit(code)
}

func TestUnsetRemovesRepositoryVariables(t *testing.T) {
	for _, name := range gitenv.RepositoryVars() {
		t.Setenv(name, "/somewhere/else")
	}
	t.Setenv("GIT_CONFIG_COUNT", "0")
	t.Setenv("GIT_AUTHOR_NAME", "kept")

	err := gitenv.Unset()
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range gitenv.RepositoryVars() {
		_, set := os.LookupEnv(name)
		if set {
			t.Errorf("%s is still set", name)
		}
	}
	count := os.Getenv("GIT_CONFIG_COUNT")
	if count != "0" {
		t.Errorf("GIT_CONFIG_COUNT = %q: the caller's git -c settings are kept", count)
	}
	author := os.Getenv("GIT_AUTHOR_NAME")
	if author != "kept" {
		t.Errorf("GIT_AUTHOR_NAME = %q: variables that name no repository are kept", author)
	}
}

// TestRepositoryVarsCoverGit holds the list to the installed git's: a git
// that learns a new repository variable fails this until the list has it.
func TestRepositoryVarsCoverGit(t *testing.T) {
	out, err := exec.Command("git", "rev-parse", "--local-env-vars").Output()
	if err != nil {
		t.Fatal(err)
	}
	known := gitenv.RepositoryVars()
	known = append(known, "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT")
	for _, name := range strings.Fields(string(out)) {
		if !slices.Contains(known, name) {
			t.Errorf("git ties itself to a repository through %s, which Unset leaves set", name)
		}
	}
}
