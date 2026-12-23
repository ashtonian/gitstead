package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestE2E_DoctorWarnsOfAnOldGit: doctor says when the git on PATH is older
// than gitstead needs, and what that costs. The git here is a stand-in that
// gives an old version and is git for everything else.
func TestE2E_DoctorWarnsOfAnOldGit(t *testing.T) {
	w := newLandedWorld(t, "clone")
	current, _ := w.env.run(t, "doctor")
	if !strings.Contains(current, "ok   git version ") {
		t.Fatalf("doctor doesn't pass the git the tests run on:\n%s", current)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	standIns := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then\n  echo 'git version 2.30.2'\n  exit 0\nfi\nexec \"$REAL_GIT\" \"$@\"\n"
	err = os.WriteFile(filepath.Join(standIns, "git"), []byte(script), 0o700)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", git)
	t.Setenv("PATH", standIns+string(os.PathListSeparator)+os.Getenv("PATH"))

	old, _ := w.env.run(t, "doctor")

	for _, want := range []string{"WARN git version 2.30.2 is older than git 2.39", "a replica holding landed work is kept until git is upgraded"} {
		if !strings.Contains(old, want) {
			t.Errorf("doctor doesn't say %q:\n%s", want, old)
		}
	}
}
