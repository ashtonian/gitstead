package gitops_test

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/gitops"
)

// workIn starts a process that stays in dir, as a shell left open there
// would, and returns the function that ends it.
func workIn(t *testing.T, dir string) (end func()) {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.Dir = dir
	err := cmd.Start()
	if err != nil {
		t.Fatal(err)
	}
	end = func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	t.Cleanup(end)
	return end
}

// Deleting a folder a process is working in pulls it from under the
// process, so a clone is kept while one is, whether its work is saved or
// discarded, and removed once the process has gone.
func TestRemoveClone_KeepsACloneAProcessWorksIn(t *testing.T) {
	ctx := context.Background()
	for _, discard := range []bool{false, true} {
		_, clone := remoteAndClone(t)
		end := workIn(t, clone)
		opts := gitops.RemoveOptions{Now: time.Now, Discard: discard}

		_, err := gitops.RemoveClone(ctx, clone, t.TempDir(), "app", opts)

		if !errors.Is(err, gitops.ErrOccupied) || !strings.Contains(err.Error(), "sleep (pid ") {
			t.Fatalf("discard=%v: RemoveClone = %v, want ErrOccupied naming the process", discard, err)
		}
		if !gitops.HasGitDir(clone) {
			t.Fatalf("discard=%v: the clone was deleted from under the process", discard)
		}

		end()
		_, err = gitops.RemoveClone(ctx, clone, t.TempDir(), "app", opts)
		if err != nil || gitops.HasGitDir(clone) {
			t.Fatalf("discard=%v: RemoveClone once the process has gone = %v", discard, err)
		}
	}
}

func TestRemoveWorktree_KeepsAWorktreeAProcessWorksIn(t *testing.T) {
	ctx := context.Background()
	repo := setupTestRepo(t)
	worktree := filepath.Join(t.TempDir(), "agent-1")
	err := gitops.WorktreeAdd(ctx, repo, worktree, "agent-1", "")
	if err != nil {
		t.Fatal(err)
	}
	end := workIn(t, worktree)
	opts := gitops.RemoveOptions{Discard: true}

	_, err = gitops.RemoveWorktree(ctx, repo, worktree, t.TempDir(), "app", opts)

	if !errors.Is(err, gitops.ErrOccupied) {
		t.Fatalf("RemoveWorktree = %v, want ErrOccupied", err)
	}
	if !gitops.HasGitDir(worktree) {
		t.Fatal("the worktree was removed from under the process")
	}

	end()
	_, err = gitops.RemoveWorktree(ctx, repo, worktree, t.TempDir(), "app", opts)
	if err != nil || gitops.HasGitDir(worktree) {
		t.Fatalf("RemoveWorktree once the process has gone = %v", err)
	}
}
