package e2e

import (
	"strings"
	"testing"
)

// TestE2E_ExecRunsInEachRepo: exec runs a command in the folder of every
// tracked repo, prints what each wrote under the repo's name, and fails when
// the command fails in one.
func TestE2E_ExecRunsInEachRepo(t *testing.T) {
	w := newLandedWorld(t, "clone")

	out := w.run(t, "exec", "--", "git", "rev-parse", "--abbrev-ref", "HEAD")

	for _, want := range []string{"== local/remotes/app (ok) ==\nmain\n", "ran in 1 repos, 0 failed"} {
		if !strings.Contains(out, want) {
			t.Errorf("exec doesn't print %q:\n%s", want, out)
		}
	}

	failing, code := w.env.run(t, "exec", "--", "sh", "-c", "echo broken; exit 3")

	if code == 0 {
		t.Errorf("exec of a command that fails exit 0:\n%s", failing)
	}
	for _, want := range []string{"== local/remotes/app (FAIL: exit status 3) ==\nbroken\n", "ran in 1 repos, 1 failed"} {
		if !strings.Contains(failing, want) {
			t.Errorf("exec of a command that fails doesn't print %q:\n%s", want, failing)
		}
	}

	var ran []struct {
		Repo     string `json:"repo"`
		OK       bool   `json:"ok"`
		ExitCode int    `json:"exit_code"`
		Output   string `json:"output"`
	}
	w.env.runJSON(t, &ran, "exec", "--", "sh", "-c", "echo broken; exit 3")
	if len(ran) != 1 || ran[0].Repo != "local/remotes/app" || ran[0].OK || ran[0].ExitCode != 3 || ran[0].Output != "broken\n" {
		t.Errorf("exec --json of a command that fails: %+v", ran)
	}
}
