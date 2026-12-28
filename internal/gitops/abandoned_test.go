package gitops_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/gitops"
)

// lockWritten leaves git's lock file name in the repo's .git, last written
// at when.
func lockWritten(t *testing.T, repo, name string, when time.Time) string {
	t.Helper()
	path := filepath.Join(repo, ".git", name)
	err := os.WriteFile(path, nil, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Chtimes(path, when, when)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// gitWorkingIn starts a git command that works in dir until the test ends
// or stop is called.
func gitWorkingIn(t *testing.T, dir string) (stop func()) {
	t.Helper()
	cmd := exec.Command("git", "hash-object", "--stdin")
	cmd.Dir = dir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	err = cmd.Start()
	if err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		stdin.Close()
		cmd.Wait()
	}
	t.Cleanup(stop)
	return stop
}

func TestAbandonedLock(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	old := now.Add(-2 * time.Hour)
	recent := now.Add(-10 * time.Minute)

	t.Run("a repo with no lock", func(t *testing.T) {
		repo := setupTestRepo(t)
		err := gitops.AbandonedLock(ctx, repo, time.Hour, now)
		if err != nil {
			t.Errorf("AbandonedLock = %v, want nil", err)
		}
	})

	t.Run("an old lock no git command holds", func(t *testing.T) {
		repo := setupTestRepo(t)
		lock := lockWritten(t, repo, "index.lock", old)
		err := gitops.AbandonedLock(ctx, repo, time.Hour, now)
		if !errors.Is(err, gitops.ErrLockAbandoned) {
			t.Fatalf("AbandonedLock = %v, want ErrLockAbandoned", err)
		}
		if errors.Is(err, gitops.ErrLocked) {
			t.Errorf("an abandoned lock still reads as one to wait for: %v", err)
		}
		resolved, resolveErr := filepath.EvalSymlinks(lock)
		if resolveErr != nil {
			t.Fatal(resolveErr)
		}
		if !strings.Contains(err.Error(), lock) && !strings.Contains(err.Error(), resolved) {
			t.Errorf("the error doesn't name the file to delete, %s: %v", lock, err)
		}
	})

	t.Run("a lock written lately", func(t *testing.T) {
		repo := setupTestRepo(t)
		lockWritten(t, repo, "index.lock", recent)
		err := gitops.AbandonedLock(ctx, repo, time.Hour, now)
		if err != nil {
			t.Errorf("AbandonedLock = %v, want nil: its command may still be starting", err)
		}
	})

	t.Run("detection turned off", func(t *testing.T) {
		repo := setupTestRepo(t)
		lockWritten(t, repo, "index.lock", old)
		err := gitops.AbandonedLock(ctx, repo, 0, now)
		if err != nil {
			t.Errorf("AbandonedLock = %v, want nil", err)
		}
	})

	t.Run("an old lock while git works in the repo", func(t *testing.T) {
		repo := setupTestRepo(t)
		lockWritten(t, repo, "index.lock", old)
		stop := gitWorkingIn(t, repo)
		err := gitops.AbandonedLock(ctx, repo, time.Hour, now)
		if err != nil {
			t.Errorf("AbandonedLock = %v, want nil: a long rebase holds its lock for hours", err)
		}
		stop()
		err = gitops.AbandonedLock(ctx, repo, time.Hour, now)
		if !errors.Is(err, gitops.ErrLockAbandoned) {
			t.Errorf("AbandonedLock = %v once git has ended, want ErrLockAbandoned", err)
		}
	})

	t.Run("a lock the worktrees share while git works in another of them", func(t *testing.T) {
		repo := setupTestRepo(t)
		worktree := filepath.Join(t.TempDir(), "agent-1")
		err := gitops.WorktreeAdd(ctx, repo, worktree, "agent-1", "")
		if err != nil {
			t.Fatal(err)
		}
		lockWritten(t, repo, "packed-refs.lock", old)
		stop := gitWorkingIn(t, worktree)
		err = gitops.AbandonedLock(ctx, repo, time.Hour, now)
		if err != nil {
			t.Errorf("AbandonedLock = %v, want nil: the command in the other worktree may hold it", err)
		}
		stop()
		err = gitops.AbandonedLock(ctx, worktree, time.Hour, now)
		if !errors.Is(err, gitops.ErrLockAbandoned) {
			t.Errorf("AbandonedLock from the worktree = %v once git has ended, want ErrLockAbandoned", err)
		}
	})
}
