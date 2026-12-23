package gitops

import (
	"context"
	"os"
	"path/filepath"
)

// RepoStatus describes the working tree state of a repo.
type RepoStatus struct {
	CurrentBranch string
	HasStaged     bool
	HasUnstaged   bool
	HasUntracked  bool
	InRebase      bool
	InMerge       bool
	InCherryPick  bool
}

// GetStatus returns the current status of a repo's working tree.
func GetStatus(ctx context.Context, repoPath string) (*RepoStatus, error) {
	rs := &RepoStatus{}

	branch, err := Git(ctx, repoPath, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return nil, err
	}
	rs.CurrentBranch = branch

	stagedCode := GitExitCode(ctx, repoPath, "diff", "--cached", "--quiet")
	rs.HasStaged = stagedCode != 0
	unstagedCode := GitExitCode(ctx, repoPath, "diff", "--quiet")
	rs.HasUnstaged = unstagedCode != 0

	untracked, _ := Git(ctx, repoPath, "ls-files", "--others", "--exclude-standard")
	rs.HasUntracked = untracked != ""

	dirs := ResolveGitDirs(ctx, repoPath)
	rebaseMerge := filepath.Join(dirs.GitDir, "rebase-merge")
	rebaseApply := filepath.Join(dirs.GitDir, "rebase-apply")
	rs.InRebase = fileExists(rebaseMerge) || fileExists(rebaseApply)
	mergeHead := filepath.Join(dirs.GitDir, "MERGE_HEAD")
	rs.InMerge = fileExists(mergeHead)
	cherryPickHead := filepath.Join(dirs.GitDir, "CHERRY_PICK_HEAD")
	rs.InCherryPick = fileExists(cherryPickHead)

	return rs, nil
}

// StatusString returns a summary status string for state tracking.
func (rs *RepoStatus) StatusString() string {
	if rs.InMerge || rs.InRebase || rs.InCherryPick {
		return "conflict"
	}
	if rs.HasStaged || rs.HasUnstaged || rs.HasUntracked {
		return "dirty"
	}
	return "clean"
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	exists := err == nil
	return exists
}
