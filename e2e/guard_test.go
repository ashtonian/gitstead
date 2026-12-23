package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestE2E_RepoHoldingTheWorkspaceRootIsKept: a tracked repo whose folder
// holds the workspace root is not deleted. Its own work is one commit; what
// it ignores is every replica, with the work in them.
func TestE2E_RepoHoldingTheWorkspaceRootIsKept(t *testing.T) {
	w := newLandedWorld(t, "clone")
	replica := filepath.Join(w.root, "agent-1")
	w.commit(t, replica, "unpushed.txt")
	outer := filepath.Dir(filepath.Dir(w.root))
	upstream := filepath.Join(outer, "remotes", "outer.git")
	gitCmd(t, outer, "init", "-q", "--bare", "-b", "main", upstream)
	gitCmd(t, outer, "init", "-q", "-b", "main")
	gitCmd(t, outer, "remote", "add", "origin", upstream)
	err := os.WriteFile(filepath.Join(outer, ".gitignore"), []byte("/*\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	gitCmd(t, outer, "add", "-f", ".gitignore")
	gitCmd(t, outer, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "ignore what is here")
	w.run(t, "adopt", outer)

	out, code := w.env.run(t, "remove", "local/remotes/outer", "--delete", "--yes")

	if code == 0 {
		t.Errorf("remove --delete of a repo holding the workspace root exit 0:\n%s", out)
	}
	if !strings.Contains(out, "a folder gitstead is configured to work in") {
		t.Errorf("remove --delete should say why the repo is kept:\n%s", out)
	}
	_, err = os.Stat(filepath.Join(replica, "unpushed.txt"))
	if err != nil {
		t.Errorf("the replica's work went with the repo: %v", err)
	}
	status, _ := w.env.run(t, "status")
	if !strings.Contains(status, "local/remotes/outer") {
		t.Errorf("the repo kept should still be tracked:\n%s", status)
	}
}
