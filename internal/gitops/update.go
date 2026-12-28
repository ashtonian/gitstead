package gitops

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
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
	on := err == nil
	return on
}

// FreshStart says where StartAfresh starts a copy, and where it saves what
// that drops.
type FreshStart struct {
	// Branch is the branch the copy starts on, at Ref.
	Branch, Ref string
	// ArchiveDir is where an archive is written, its ID starting with
	// ArchiveName.
	ArchiveDir, ArchiveName string
	// Base and Repo are RemoveOptions' for that archive.
	Base, Repo string
	// Clean deletes the copy's ignored files, those Ignored keeps archived
	// first, so that nothing of its last agent's is left.
	Clean   bool
	Ignored IgnoredRules
	// Now names and dates that archive. Required.
	Now func() time.Time
}

// StartAfresh puts the clean copy at repoPath on opts.Branch, started over
// at opts.Ref with no upstream, and brings its submodules to what that ref
// records: a copy handed to a new agent starts where a new copy would.
// Commits only the branch or HEAD has (Landed ones, when the copy is one
// nobody needs) are archived first, since nothing but reflogs would hold
// them, with the ignored files opts keeps of those it cleans; it returns the
// archive's path, "" when there was nothing to save. A copy git is busy in, or
// that can't be archived, is left as it was, and git refuses, leaving it on
// its branch, when a change is in the way.
func StartAfresh(ctx context.Context, repoPath string, opts FreshStart) (archived string, err error) {
	branch, ref := opts.Branch, opts.Ref
	err = checkSwitchable(ctx, repoPath, branch)
	if err != nil {
		err = fmt.Errorf("starting %s afresh: %w", branch, err)
		return "", err
	}
	scope := scopeClone
	dirs := ResolveGitDirs(ctx, repoPath)
	if dirs.GitDir != dirs.CommonDir {
		scope = scopeWorktree
	}
	aopts := archiveOptions{scope: scope, branch: branch, ref: ref, base: opts.Base, repo: opts.Repo, now: opts.Now}
	if opts.Clean {
		aopts.ignored, err = ignoredToKeep(ctx, repoPath, opts.Base, opts.Ignored)
		if err != nil {
			err = fmt.Errorf("starting %s afresh: %w", branch, err)
			return "", err
		}
	}
	archived, err = archive(ctx, repoPath, opts.ArchiveDir, opts.ArchiveName, aopts)
	if err != nil {
		err = fmt.Errorf("archiving what starting %s afresh drops: %w", branch, err)
		return "", err
	}
	if opts.Clean {
		// Before the switch, by the rules that ignored them: one the new
		// checkout doesn't ignore would show as a change there.
		err = cleanIgnored(ctx, repoPath)
		if err != nil {
			return archived, err
		}
	}
	_, err = Git(ctx, repoPath, "switch", "--quiet", "--no-track", "--force-create", branch, ref)
	if err != nil {
		err = fmt.Errorf("starting %s afresh at %s: %w", branch, ref, err)
		return archived, err
	}
	// --force-create keeps an existing branch's upstream: the last agent's
	// published branch, which status, pull and publish would then follow.
	if GitExitCode(ctx, repoPath, "config", "--get", "branch."+branch+".merge") == 0 {
		_, err = Git(ctx, repoPath, "branch", "--unset-upstream", branch)
		if err != nil {
			err = fmt.Errorf("dropping %s's upstream: %w", branch, err)
			return archived, err
		}
	}
	if !fileExists(filepath.Join(repoPath, ".gitmodules")) {
		return archived, nil
	}
	_, err = Git(ctx, repoPath, "submodule", "update", "--init", "--recursive", "--quiet")
	if err != nil {
		err = &SubmoduleError{Path: repoPath, Err: err}
		return archived, err
	}
	return archived, nil
}

// checkSwitchable returns an error wrapping ErrBusy when git is using what
// switching the copy at repoPath to branch changes: its index or HEAD or one
// of its submodules', or the branch, which another worktree may have checked
// out, or when a rebase, merge, cherry-pick or revert is under way in one.
// Other locks are no reason to wait: the
// repository of a linked worktree is every agent's, and one of them is often
// committing or collecting garbage there.
func checkSwitchable(ctx context.Context, repoPath, branch string) error {
	ref := "refs/heads/" + branch
	current, _ := Git(ctx, repoPath, "symbolic-ref", "-q", "HEAD")
	if current != ref {
		elsewhere, err := Git(ctx, repoPath, "for-each-ref", "--format=%(worktreepath)", ref)
		if err != nil {
			err = fmt.Errorf("looking for %s's worktree: %w", branch, err)
			return err
		}
		if elsewhere != "" {
			err = fmt.Errorf("%w: %s is checked out at %s", ErrBusy, branch, elsewhere)
			return err
		}
	}
	subs, err := Submodules(ctx, repoPath)
	if err != nil {
		return err
	}
	shared := ResolveGitDirs(ctx, repoPath).CommonDir
	locks := []string{filepath.Join(shared, filepath.FromSlash(ref)+".lock")}
	copies := []string{repoPath}
	for _, sub := range subs {
		copies = append(copies, filepath.Join(repoPath, sub))
	}
	for _, path := range copies {
		gitDir := ResolveGitDirs(ctx, path).GitDir
		for _, name := range perWorktreeLockFiles {
			locks = append(locks, filepath.Join(gitDir, name))
		}
		op := operationInProgress(gitDir)
		if op != "" {
			err = fmt.Errorf("%w: a %s is in progress in %s; finish or abort it first", ErrBusy, op, path)
			return err
		}
	}
	for _, lock := range locks {
		if fileExists(lock) {
			err = fmt.Errorf("%w: %s exists; if no git command is running there, delete it", ErrBusy, lock)
			return err
		}
	}
	return nil
}

// CommitsOnlyOn counts the commits local branch reaches that no other
// branch or tag does and that aren't on a branch of origin or of keeper (see
// keptBy): what moving the branch would orphan. A stash made on top of them doesn't count, since
// popping it would let them go. A branch that doesn't exist reaches none.
func CommitsOnlyOn(ctx context.Context, repoPath, keeper, branch string) (int, error) {
	exists, err := hasRef(ctx, repoPath, "refs/heads/"+branch)
	if err != nil || !exists {
		return 0, err
	}
	n, err := countOnlyOn(ctx, repoPath, keeper, branch, []string{"refs/heads/" + branch})
	return n, err
}

// hasRef reports whether ref, a full name or HEAD, exists in the repository
// at repoPath; HEAD doesn't on a branch with no commits yet. Failing to tell
// is an error: work a missing ref would hold must not be taken for none.
func hasRef(ctx context.Context, repoPath, ref string) (bool, error) {
	_, err := Git(ctx, repoPath, "rev-parse", "--verify", "--quiet", ref)
	if exitedWith(err, 1) {
		return false, nil
	}
	if err != nil {
		err = fmt.Errorf("looking for %s in %s: %w", ref, repoPath, err)
		return false, err
	}
	return true, nil
}

// countOnlyOn counts the commits revs reach that aren't on a branch of origin
// or of keeper (see keptBy) and that no tag or local branch but branch does.
func countOnlyOn(ctx context.Context, repoPath, keeper, branch string, revs []string) (int, error) {
	kept, err := keptBy(ctx, keeper, repoPath)
	if err != nil {
		return 0, err
	}
	others, err := Git(ctx, repoPath, "for-each-ref", "--format=%(refname)", "refs/heads", "refs/tags", "refs/remotes/origin")
	if err != nil {
		err = fmt.Errorf("listing refs of %s: %w", repoPath, err)
		return 0, err
	}
	// On stdin: a repository can have more refs than a command line holds.
	var walk strings.Builder
	for _, rev := range revs {
		walk.WriteString(rev + "\n")
	}
	for _, other := range strings.Split(others, "\n") {
		if other != "" && other != "refs/heads/"+branch {
			walk.WriteString("^" + other + "\n")
		}
	}
	for _, commit := range kept {
		walk.WriteString("^" + commit + "\n")
	}
	out, err := gitWithStdin(ctx, repoPath, nil, []byte(walk.String()), "rev-list", "--count", "--stdin")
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
