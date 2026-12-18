package gitops

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// FastForward brings the checked-out branch of the clone at repoPath up to
// its upstream, as git merge --ff-only does, when nothing can be lost: the
// branch is behind and not ahead, no tracked file has changes, and git is
// not busy in it. Untracked and ignored files stay where they are: git
// refuses rather than overwrite one (--no-overwrite-ignore, as by default it
// would overwrite an ignored file the upstream starts tracking). A clone it
// leaves behind its upstream gets a reason in skipped; one that is up to
// date, detached or without an upstream has nothing to do.
func FastForward(ctx context.Context, repoPath string) (updated bool, skipped string, err error) {
	if !onBranch(ctx, repoPath) {
		return false, "", nil
	}
	upstream, err := Git(ctx, repoPath, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "HEAD@{upstream}")
	if err != nil {
		return false, "", nil
	}
	updated, skipped, err = fastForward(ctx, repoPath, upstream, true)
	return updated, skipped, err
}

// FastForwardTo brings the checked-out branch of the repo at repoPath up to
// ref, as git merge --ff-only does, when it is behind ref and not ahead and
// git is not busy in it. Uncommitted changes carry across, as git pull
// --ff-only carries them; git refuses, and leaves everything as it was, when
// a change, an untracked file or an ignored one is in the way. A branch it
// leaves behind ref, or a detached HEAD, gets a reason in skipped; a branch
// up to date with ref has nothing to do.
func FastForwardTo(ctx context.Context, repoPath, ref string) (updated bool, skipped string, err error) {
	if !onBranch(ctx, repoPath) {
		return false, "it is not on a branch", nil
	}
	updated, skipped, err = fastForward(ctx, repoPath, ref, false)
	return updated, skipped, err
}

// fastForward fast-forwards the checked-out branch to ref; with
// requireClean, only when no tracked file has changes.
func fastForward(ctx context.Context, repoPath, ref string, requireClean bool) (updated bool, skipped string, err error) {
	ahead, behind, err := AheadBehind(ctx, repoPath, ref)
	switch {
	case err != nil:
		return false, "", err
	case behind == 0:
		return false, "", nil
	case ahead > 0:
		skipped = fmt.Sprintf("it has diverged from %s: %d ahead, %d behind", ref, ahead, behind)
		return false, skipped, nil
	}
	skipped, err = busy(ctx, repoPath)
	if skipped != "" || err != nil {
		return false, skipped, err
	}
	if requireClean {
		var changes []byte
		changes, err = GitOutput(ctx, repoPath, "status", "--porcelain=v1", "-z", "--untracked-files=no")
		if err != nil {
			err = fmt.Errorf("reading status of %s: %w", repoPath, err)
			return false, "", err
		}
		if len(changes) > 0 {
			return false, "it has uncommitted changes", nil
		}
	}
	_, err = Git(ctx, repoPath, "merge", "--ff-only", "--no-overwrite-ignore", "--quiet", ref)
	if err != nil {
		// Such as a change, an untracked file or an ignored one in the way:
		// git kept everything.
		skipped = fmt.Sprintf("git left it as it was: %v", err)
		return false, skipped, nil
	}
	return true, "", nil
}

// Rebase replays the commits the checked-out branch of the repo at repoPath
// has and ref lacks onto ref, as git rebase does, when the branch is behind
// ref and git is not busy in it. A branch git refuses to rebase, over
// uncommitted changes without rebase.autoStash say, is left as it was with
// the reason in skipped; so is one whose rebase stops, on a conflict say,
// which is aborted. A detached HEAD gets a reason too; a branch up to date
// with ref has nothing to do.
func Rebase(ctx context.Context, repoPath, ref string) (updated bool, skipped string, err error) {
	if !onBranch(ctx, repoPath) {
		return false, "it is not on a branch", nil
	}
	_, behind, err := AheadBehind(ctx, repoPath, ref)
	if err != nil || behind == 0 {
		return false, "", err
	}
	skipped, err = busy(ctx, repoPath)
	if skipped != "" || err != nil {
		return false, skipped, err
	}
	_, rebaseErr := Git(ctx, repoPath, "rebase", "--quiet", ref)
	if rebaseErr == nil {
		return true, "", nil
	}
	// busy found no operation under way, so one now is the rebase just
	// started, and aborting it can't touch anyone else's.
	if operationInProgress(ResolveGitDirs(ctx, repoPath).GitDir) == "" {
		skipped = fmt.Sprintf("git left it as it was: %v", rebaseErr)
		return false, skipped, nil
	}
	_, err = Git(ctx, repoPath, "rebase", "--abort")
	if err != nil {
		err = fmt.Errorf("aborting the rebase onto %s that stopped (%v): %w", ref, rebaseErr, err)
		return false, "", err
	}
	skipped = fmt.Sprintf("rebasing onto %s stopped, so it was aborted and left as it was: %v", ref, rebaseErr)
	return false, skipped, nil
}

// busy returns what git is doing in the repo at repoPath, as a reason to
// leave it alone; "" when git is idle there.
func busy(ctx context.Context, repoPath string) (reason string, err error) {
	err = CheckIdle(ctx, repoPath, true)
	if errors.Is(err, ErrBusy) {
		reason = err.Error()
		return reason, nil
	}
	return "", err
}

// onBranch reports whether the repo at repoPath has a branch checked out.
func onBranch(ctx context.Context, repoPath string) bool {
	_, err := Git(ctx, repoPath, "symbolic-ref", "-q", "HEAD")
	return err == nil
}

// StartAfresh puts the clean copy at repoPath on branch, started over at
// ref with no upstream, and brings its submodules to what ref records: a
// copy handed to a new agent starts where a new copy would. Everything the
// branch held before must be reachable elsewhere (CommitsOnlyOn is 0); git
// refuses, and leaves the copy as it was, when a change is in the way.
func StartAfresh(ctx context.Context, repoPath, branch, ref string) error {
	_, err := Git(ctx, repoPath, "switch", "--quiet", "--no-track", "--force-create", branch, ref)
	if err != nil {
		err = fmt.Errorf("starting %s afresh at %s: %w", branch, ref, err)
		return err
	}
	// --force-create keeps an existing branch's upstream: the last agent's
	// published branch, which status, pull and publish would then follow.
	if GitExitCode(ctx, repoPath, "config", "--get", "branch."+branch+".merge") == 0 {
		_, err = Git(ctx, repoPath, "branch", "--unset-upstream", branch)
		if err != nil {
			err = fmt.Errorf("dropping %s's upstream: %w", branch, err)
			return err
		}
	}
	if !fileExists(filepath.Join(repoPath, ".gitmodules")) {
		return nil
	}
	_, err = Git(ctx, repoPath, "submodule", "update", "--init", "--recursive", "--quiet")
	if err != nil {
		err = fmt.Errorf("checking out %s's submodules: %w", ref, err)
		return err
	}
	return nil
}

// CommitsOnlyOn counts the commits local branch reaches that no other
// branch, remote-tracking branch, tag or stash does: what moving the branch
// would orphan. A branch that doesn't exist reaches none.
func CommitsOnlyOn(ctx context.Context, repoPath, branch string) (int, error) {
	ref := "refs/heads/" + branch
	if GitExitCode(ctx, repoPath, "rev-parse", "--verify", "-q", ref) != 0 {
		return 0, nil
	}
	others, err := Git(ctx, repoPath, "for-each-ref", "--format=%(refname)", "refs/heads", "refs/remotes", "refs/tags", "refs/stash")
	if err != nil {
		err = fmt.Errorf("listing refs of %s: %w", repoPath, err)
		return 0, err
	}
	// On stdin: a repository can have more refs than a command line holds.
	var revs strings.Builder
	revs.WriteString(ref + "\n")
	for _, other := range strings.Split(others, "\n") {
		if other != "" && other != ref {
			revs.WriteString("^" + other + "\n")
		}
	}
	out, err := gitWithStdin(ctx, repoPath, nil, []byte(revs.String()), "rev-list", "--count", "--stdin")
	if err != nil {
		err = fmt.Errorf("counting commits only %s reaches: %w", branch, err)
		return 0, err
	}
	n, err := strconv.Atoi(out)
	if err != nil {
		err = fmt.Errorf("counting commits only %s reaches: unexpected output %q", branch, out)
		return 0, err
	}
	return n, nil
}
