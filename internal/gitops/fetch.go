package gitops

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// Fetch fetches all remotes with pruning and tags using the given SSH key.
// fetch.pruneTags doesn't apply: the commits a tag made here reaches may be
// nowhere else. Only a remote's own refspec into refs/tags still prunes tags.
// It returns ErrLocked (without fetching) if the repo has an active git lock.
func Fetch(ctx context.Context, repoPath, sshKeyPath string) error {
	locked, file := IsLocked(ctx, repoPath)
	if locked {
		err := fmt.Errorf("%w: %s", ErrLocked, file)
		return err
	}
	_, err := GitWithSSHKey(ctx, repoPath, sshKeyPath, "fetch", "--all", "--prune", "--no-prune-tags", "--tags")
	return err
}

// FetchPushed fetches, with pruning, the branches that tell which commits are
// pushed (see pushed) and where base, what new branches start from, is:
// origin's, and those of the remote base names a branch of, if it names one.
// Nothing else can fail it or be changed by it: not another remote, which may
// be gone or fetch over the repo's own branches, nor a tag that moved or that
// fetch.pruneTags would delete, nor a submodule's remotes. Like Fetch, it
// returns ErrLocked for a locked repo.
func FetchPushed(ctx context.Context, repoPath, sshKeyPath, base string) error {
	locked, file := IsLocked(ctx, repoPath)
	if locked {
		err := fmt.Errorf("%w: %s", ErrLocked, file)
		return err
	}
	remotes, err := pushedRemotes(ctx, repoPath, base)
	if err != nil {
		return err
	}
	for _, remote := range remotes {
		_, err = GitWithSSHKey(ctx, repoPath, sshKeyPath, "fetch", "--prune", "--no-prune-tags", "--no-recurse-submodules", remote)
		if err != nil {
			return err
		}
	}
	return nil
}

// pushedRemotes lists the remotes FetchPushed fetches. A repo that has no
// origin, nor any branch of one, is local: nothing in it is pushed.
func pushedRemotes(ctx context.Context, repoPath, base string) ([]string, error) {
	out, err := Git(ctx, repoPath, "remote")
	if err != nil {
		err = fmt.Errorf("listing remotes of %s: %w", repoPath, err)
		return nil, err
	}
	all := strings.Fields(out)
	tracked, err := Git(ctx, repoPath, "for-each-ref", "--count=1", "refs/remotes/origin")
	if err != nil {
		err = fmt.Errorf("listing origin's branches in %s: %w", repoPath, err)
		return nil, err
	}
	var remotes []string
	if slices.Contains(all, "origin") || tracked != "" {
		remotes = append(remotes, "origin")
	}
	ref, err := remoteBranch(ctx, repoPath, base)
	if err != nil {
		return nil, err
	}
	for _, remote := range all {
		if remote != "origin" && strings.HasPrefix(ref, "refs/remotes/"+remote+"/") {
			remotes = append(remotes, remote)
		}
	}
	return remotes, nil
}

// remoteBranch returns the full name of the remote-tracking branch that base
// names in the repo at repoPath, "" when it names something else or nothing.
func remoteBranch(ctx context.Context, repoPath, base string) (string, error) {
	if base == "" {
		return "", nil
	}
	ref, err := Git(ctx, repoPath, "rev-parse", "--verify", "--quiet", "--symbolic-full-name", base)
	if exitedWith(err, 1) {
		return "", nil
	}
	if err != nil {
		err = fmt.Errorf("looking for %s in %s: %w", base, repoPath, err)
		return "", err
	}
	if !strings.HasPrefix(ref, "refs/remotes/") {
		return "", nil
	}
	return ref, nil
}
