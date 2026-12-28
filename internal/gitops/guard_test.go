package gitops_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/pathutil"
)

// A clone whose folder holds another gitstead keeps is left as it is,
// whether its work is saved or discarded, with nothing archived: the other
// would go with it. It is removed once the other has gone.
func TestRemoveClone_KeepsACloneHoldingAKeptFolder(t *testing.T) {
	ctx := context.Background()
	for _, discard := range []bool{false, true} {
		_, clone := remoteAndClone(t)
		inner := filepath.Join(clone, "vendor", "lib")
		err := os.MkdirAll(inner, 0o755)
		if err != nil {
			t.Fatal(err)
		}
		archives := t.TempDir()
		guard := pathutil.NewGuard(nil, []string{clone, inner})
		opts := gitops.RemoveOptions{Now: time.Now, Discard: discard, Guard: guard}

		archived, err := gitops.RemoveClone(ctx, clone, archives, "app", opts)

		if !errors.Is(err, pathutil.ErrProtected) {
			t.Fatalf("discard=%v: RemoveClone = %v, want ErrProtected", discard, err)
		}
		_, err = os.Stat(inner)
		if err != nil {
			t.Fatalf("discard=%v: the kept folder went with the clone: %v", discard, err)
		}
		left, err := os.ReadDir(archives)
		if err != nil || archived != "" || len(left) > 0 {
			t.Fatalf("discard=%v: a clone kept was archived (%q, %d files, %v)", discard, archived, len(left), err)
		}

		err = os.RemoveAll(inner)
		if err != nil {
			t.Fatal(err)
		}
		_, err = gitops.RemoveClone(ctx, clone, archives, "app", gitops.RemoveOptions{Discard: true, Guard: guard})
		if err != nil || gitops.HasGitDir(clone) {
			t.Fatalf("discard=%v: RemoveClone once the kept folder has gone = %v", discard, err)
		}
	}
}

// A worktree that is a folder gitstead is configured to work in is left as
// it is.
func TestRemoveWorktree_KeepsAConfiguredFolder(t *testing.T) {
	ctx := context.Background()
	repo := setupTestRepo(t)
	worktree := filepath.Join(t.TempDir(), "agent-1")
	err := gitops.WorktreeAdd(ctx, repo, worktree, "agent-1", "")
	if err != nil {
		t.Fatal(err)
	}
	guard := pathutil.NewGuard([]string{worktree}, nil)
	opts := gitops.RemoveOptions{Discard: true, Guard: guard}

	_, err = gitops.RemoveWorktree(ctx, repo, worktree, t.TempDir(), "app", opts)

	if !errors.Is(err, pathutil.ErrProtected) {
		t.Fatalf("RemoveWorktree = %v, want ErrProtected", err)
	}
	if !gitops.HasGitDir(worktree) {
		t.Fatal("the worktree was removed")
	}
}
