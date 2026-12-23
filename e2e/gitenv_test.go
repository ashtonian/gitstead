package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestE2E_CallersRepositoryVariablesAreIgnored: under a git hook or `rebase
// --exec`, git names its own repository in the environment, and those
// variables override the directory a git command is run in. gitstead still
// inspects each copy itself: a replica holding an unpushed commit is kept by
// prune, though the repository the variables name holds no work at all.
func TestE2E_CallersRepositoryVariablesAreIgnored(t *testing.T) {
	w := newLandedWorld(t, "clone")
	w.inRun(t, `"$G" ws claim --label work`)
	replica := filepath.Join(w.root, "agent-2")
	w.commit(t, replica, "unpushed")
	w.env.extraEnv = append(w.env.extraEnv,
		"GIT_DIR="+filepath.Join(w.forge, ".git"),
		"GIT_WORK_TREE="+w.forge,
		"GIT_INDEX_FILE="+filepath.Join(w.forge, ".git", "index"),
	)

	out := w.run(t, "ws", "prune", "app", "--yes")

	if !strings.Contains(out, "keeping app/agent-2: 1 unpushed commit") {
		t.Errorf("prune should say agent-2 holds a commit:\n%s", out)
	}
	_, err := os.Stat(replica)
	if err != nil {
		t.Errorf("prune removed agent-2, whose commit no remote has: %v\n%s", err, out)
	}
}
