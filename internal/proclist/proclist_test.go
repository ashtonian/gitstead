package proclist_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ashtonian/gitstead/internal/proclist"
	"github.com/ashtonian/gitstead/internal/testenv"
)

func TestMain(m *testing.M) {
	code := testenv.Main(m)
	os.Exit(code)
}

// sleeper starts a process that stays in dir until the test ends, holding
// files open as its descriptors 3 and up.
func sleeper(t *testing.T, dir string, files ...*os.File) int {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.Dir = dir
	cmd.ExtraFiles = files
	err := cmd.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

func pidsOf(processes []proclist.Process) []int {
	pids := make([]int, 0, len(processes))
	for _, p := range processes {
		pids = append(pids, p.PID)
	}
	return pids
}

func TestWorkingIn(t *testing.T) {
	ctx := context.Background()
	replica := filepath.Join(t.TempDir(), "replica")
	inside := filepath.Join(replica, "repo", "pkg")
	beside := filepath.Join(filepath.Dir(replica), "replica-2")
	for _, dir := range []string{inside, beside} {
		err := os.MkdirAll(dir, 0o755)
		if err != nil {
			t.Fatal(err)
		}
	}
	atRoot := sleeper(t, replica)
	below := sleeper(t, inside)
	sleeper(t, beside)
	// This process stands in the folder too, as the shell a command is typed
	// in may.
	t.Chdir(replica)

	found, err := proclist.WorkingIn(ctx, replica)
	if err != nil {
		t.Fatal(err)
	}

	pids := pidsOf(found)
	want := []int{atRoot, below}
	slices.Sort(want)
	if !slices.Equal(pids, want) {
		t.Fatalf("WorkingIn = %v, want the two processes in the folder, %v", found, want)
	}
	for _, p := range found {
		if p.Command != "sleep" {
			t.Errorf("pid %d is named %q, want sleep", p.PID, p.Command)
		}
	}
}

func TestWorkingInAFolderThatIsGone(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "gone")

	found, err := proclist.WorkingIn(context.Background(), gone)

	if err != nil || len(found) != 0 {
		t.Fatalf("WorkingIn = %v, %v; want none", found, err)
	}
}

func TestHoldingOpen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "agent-1.lease")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	holder := sleeper(t, dir, file)
	sleeper(t, dir)

	found, err := proclist.HoldingOpen(ctx, path)
	if err != nil {
		t.Fatal(err)
	}

	// This process has it open too, and is left out.
	pids := pidsOf(found)
	if !slices.Equal(pids, []int{holder}) {
		t.Fatalf("HoldingOpen = %v, want only pid %d", found, holder)
	}

	missing, err := proclist.HoldingOpen(ctx, filepath.Join(dir, "missing.lease"))
	if err != nil || len(missing) != 0 {
		t.Fatalf("HoldingOpen of a missing file = %v, %v; want none", missing, err)
	}
}
