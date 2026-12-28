package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestE2E_RepoFailingRunAfterRun: a repo whose upstream has gone fails every
// sync. From the second on, sync says for how long, doctor names the repo
// and what to do about it, and status counts it; a sync that works again
// clears all three.
func TestE2E_RepoFailingRunAfterRun(t *testing.T) {
	w := newLandedWorld(t, "clone")
	remote := filepath.Join(filepath.Dir(filepath.Dir(w.root)), "remotes", "app.git")
	gone := remote + ".gone"
	err := os.Rename(remote, gone)
	if err != nil {
		t.Fatal(err)
	}

	first, code := w.env.run(t, "sync", "--force")

	if code == 0 {
		t.Fatalf("sync of a repo whose upstream is gone exit 0:\n%s", first)
	}
	if strings.Contains(first, "runs in a row") {
		t.Errorf("the first failing sync already counts a streak:\n%s", first)
	}

	second, code := w.env.run(t, "sync", "--force")

	if code == 0 || !strings.Contains(second, "local/remotes/app") || !strings.Contains(second, "(failed 2 runs in a row, since ") {
		t.Errorf("the second failing sync, exit %d, should say the repo has failed 2 runs in a row:\n%s", code, second)
	}
	doctor, _ := w.env.run(t, "doctor")
	for _, want := range []string{"local/remotes/app: failed 2 runs in a row, since ", "does not appear to be a git repository", "`gitstead sync --repos local/remotes/app` tries it again", "`gitstead remove local/remotes/app` stops tracking it"} {
		if !strings.Contains(doctor, want) {
			t.Errorf("doctor doesn't say %q:\n%s", want, doctor)
		}
	}
	status, _ := w.env.run(t, "status")
	if !strings.Contains(status, "failing run after run") || !strings.Contains(status, "`gitstead doctor` says what to do") {
		t.Errorf("status doesn't count what fails run after run:\n%s", status)
	}

	err = os.Rename(gone, remote)
	if err != nil {
		t.Fatal(err)
	}
	w.run(t, "sync", "--force")

	doctor, _ = w.env.run(t, "doctor")
	if strings.Contains(doctor, "runs in a row") || !strings.Contains(doctor, "no repo or copy is failing to sync or back up") {
		t.Errorf("doctor after a sync that worked:\n%s", doctor)
	}
	status, _ = w.env.run(t, "status")
	if strings.Contains(status, "failing run after run") {
		t.Errorf("status after a sync that worked:\n%s", status)
	}
}
