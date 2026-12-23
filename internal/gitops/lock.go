package gitops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/proclist"
)

// ErrLocked indicates an operation was skipped because a git lock file
// (e.g. .git/index.lock) was present, signalling another git process is
// active on the repo. It is transient, not a failure.
var ErrLocked = errors.New("repo locked")

// GitDirs holds a repo's resolved git directories. For a normal repo (or the
// main worktree) GitDir and CommonDir are both <repo>/.git. For a LINKED
// worktree -- where .git is a file, not a directory -- GitDir is the
// per-worktree dir (HEAD, index, MERGE_HEAD, rebase state, index.lock) and
// CommonDir is the shared dir (config, packed-refs, refs/stash and their locks).
type GitDirs struct {
	GitDir    string
	CommonDir string
}

// ResolveGitDirs resolves a repo's per-worktree and common git directories so
// lock and in-progress-operation checks are correct for linked worktrees (where
// .git is a file pointing at .git/worktrees/<name>). When .git is a real
// directory -- the common case -- it is both dirs and no git process is spawned;
// only linked worktrees pay for the rev-parse calls. Falls back to <repo>/.git.
func ResolveGitDirs(ctx context.Context, repoPath string) GitDirs {
	dotGit := filepath.Join(repoPath, ".git")
	dirs := GitDirs{GitDir: dotGit, CommonDir: dotGit}
	info, err := os.Stat(dotGit)
	if err == nil && info.IsDir() {
		return dirs
	}

	gitDir, err := Git(ctx, repoPath, "rev-parse", "--absolute-git-dir")
	if err != nil || gitDir == "" {
		return dirs
	}
	dirs.GitDir = filepath.Clean(gitDir)
	dirs.CommonDir = dirs.GitDir

	commonDir, err := Git(ctx, repoPath, "rev-parse", "--git-common-dir")
	if err != nil || commonDir == "" {
		return dirs
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(repoPath, commonDir)
	}
	dirs.CommonDir = filepath.Clean(commonDir)
	return dirs
}

// Lock files whose presence signals an in-progress git operation, split by
// where they live: per-worktree state vs. state shared across all worktrees.
var (
	perWorktreeLockFiles = []string{"index.lock", "HEAD.lock"}
	sharedLockFiles      = []string{"config.lock", "packed-refs.lock", "shallow.lock", filepath.Join("refs", "stash.lock")}
)

// IsLocked reports whether any git lock file is present, resolving the repo's
// real git directories first so it is correct for linked worktrees. The
// returned string is the lock file's name (e.g. "index.lock").
func IsLocked(ctx context.Context, repoPath string) (bool, string) {
	dirs := ResolveGitDirs(ctx, repoPath)
	for _, lf := range perWorktreeLockFiles {
		path := filepath.Join(dirs.GitDir, lf)
		if fileExists(path) {
			return true, lf
		}
	}
	for _, lf := range sharedLockFiles {
		path := filepath.Join(dirs.CommonDir, lf)
		if fileExists(path) {
			return true, lf
		}
	}
	return false, ""
}

// ErrLockAbandoned reports a git lock file that outlived the command that
// made it. git refuses to work in the repository until someone deletes it.
var ErrLockAbandoned = errors.New("a git lock was left behind")

// AbandonedLock returns an error wrapping ErrLockAbandoned, naming the file,
// when a lock file IsLocked finds in the repository at repoPath was last
// written more than after before now and no git command is working in the
// repository: in the worktree at repoPath for a lock of its own, in any of
// the repository's worktrees for one they share. It returns nil otherwise,
// when after is 0, and when the file's age, the worktrees or the processes
// can't be read: a lock is only called abandoned on evidence.
func AbandonedLock(ctx context.Context, repoPath string, after time.Duration, now time.Time) error {
	if after <= 0 {
		return nil
	}
	lock, shared := lockedFile(ctx, repoPath)
	if lock == "" {
		return nil
	}
	info, err := os.Stat(lock)
	if err != nil {
		return nil
	}
	written := info.ModTime()
	if now.Sub(written) < after {
		return nil
	}
	worktrees := []string{repoPath}
	if shared {
		list, listErr := WorktreeList(ctx, repoPath)
		if listErr != nil {
			return nil
		}
		worktrees = worktrees[:0]
		for _, w := range list {
			worktrees = append(worktrees, w.Path)
		}
	}
	for _, worktree := range worktrees {
		working, listErr := proclist.WorkingIn(ctx, worktree)
		if listErr != nil {
			return nil
		}
		if slices.ContainsFunc(working, isGitCommand) {
			return nil
		}
	}
	since := written.Local().Format(time.DateTime)
	err = fmt.Errorf("%w: %s has been there since %s and no git command is running in the repository; delete it", ErrLockAbandoned, lock, since)
	return err
}

// isGitCommand reports whether p is git or one of its helpers, such as
// git-remote-https.
func isGitCommand(p proclist.Process) bool {
	is := p.Command == "git" || strings.HasPrefix(p.Command, "git-")
	return is
}

// lockedFile returns the path of the lock file IsLocked finds in the
// repository at repoPath, and whether the repository's worktrees share it;
// "" when there is none.
func lockedFile(ctx context.Context, repoPath string) (path string, shared bool) {
	locked, name := IsLocked(ctx, repoPath)
	if !locked {
		return "", false
	}
	dirs := ResolveGitDirs(ctx, repoPath)
	if slices.Contains(perWorktreeLockFiles, name) {
		path = filepath.Join(dirs.GitDir, name)
		return path, false
	}
	path = filepath.Join(dirs.CommonDir, name)
	return path, true
}

// ErrBusy reports a repository a git command is working in: it holds one of
// the repository's locks, or a rebase, merge, cherry-pick or revert is under
// way. Archiving or deleting it then could catch it half-changed.
var ErrBusy = errors.New("git is busy in it")

// CheckIdle returns an error wrapping ErrBusy when git is busy in the
// repository at repoPath or in one of its checked-out submodules. A lock a
// crashed git command left behind counts too: only a person can tell it is
// stale. Without operations, in-progress rebases and the like are allowed:
// moving a whole clone keeps them.
func CheckIdle(ctx context.Context, repoPath string, operations bool) error {
	repos := []string{repoPath}
	subs, err := Submodules(ctx, repoPath)
	if err != nil {
		return err
	}
	for _, sub := range subs {
		subPath := filepath.Join(repoPath, sub)
		repos = append(repos, subPath)
	}
	for _, repo := range repos {
		lock := heldLock(ctx, repo)
		if lock != "" {
			err = fmt.Errorf("%w: %s exists; if no git command is running there, delete it", ErrBusy, lock)
			return err
		}
		if !operations {
			continue
		}
		dirs := ResolveGitDirs(ctx, repo)
		op := operationInProgress(dirs.GitDir)
		if op != "" {
			err = fmt.Errorf("%w: a %s is in progress in %s; finish or abort it first", ErrBusy, op, repo)
			return err
		}
	}
	return nil
}

// heldLock returns the path of a lock git holds in the repository at
// repoPath, or "": the locks IsLocked checks, a lock on any ref, and gc's.
func heldLock(ctx context.Context, repoPath string) string {
	lock, _ := lockedFile(ctx, repoPath)
	if lock != "" {
		return lock
	}
	dirs := ResolveGitDirs(ctx, repoPath)
	gcPID := filepath.Join(dirs.CommonDir, "gc.pid")
	if fileExists(gcPID) {
		return gcPID
	}
	var found string
	firstLock := func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr == nil && !d.IsDir() && strings.HasSuffix(path, ".lock") {
			found = path
			return filepath.SkipAll
		}
		return nil
	}
	refs := filepath.Join(dirs.CommonDir, "refs")
	_ = filepath.WalkDir(refs, firstLock)
	return found
}

// operationInProgress names the rebase, merge, cherry-pick or revert under
// way in a worktree's git dir, or "".
func operationInProgress(gitDir string) string {
	operations := []struct{ marker, name string }{
		{"rebase-merge", "rebase"}, {"rebase-apply", "rebase"},
		{"MERGE_HEAD", "merge"}, {"CHERRY_PICK_HEAD", "cherry-pick"}, {"REVERT_HEAD", "revert"},
	}
	for _, op := range operations {
		marker := filepath.Join(gitDir, op.marker)
		if fileExists(marker) {
			return op.name
		}
	}
	return ""
}

// IsBareRepo checks if the repo at repoPath is a bare repository.
func IsBareRepo(ctx context.Context, repoPath string) bool {
	out, err := Git(ctx, repoPath, "rev-parse", "--is-bare-repository")
	bare := err == nil && out == "true"
	return bare
}

// HasGitDir checks if the path contains a .git directory or file.
func HasGitDir(path string) bool {
	dotGit := filepath.Join(path, ".git")
	_, err := os.Stat(dotGit)
	found := err == nil
	return found
}
