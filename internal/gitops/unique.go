package gitops

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// UniqueWork is local work in a repository that exists nowhere else, so
// deleting the repository would lose it.
type UniqueWork struct {
	Changed         int // tracked files with staged or unstaged changes
	Untracked       int // untracked files; ignored files don't count
	Stashes         int // stash entries
	UnpushedCommits int // commits on local branches or HEAD that aren't pushed
	DetachedCommits int // commits reachable only from a detached HEAD
	// OtherRefCommits counts commits that only tags or other refs of the
	// repository's own reach: no branch, HEAD, stash or remote does, nor a tag
	// of the repo it was made from.
	OtherRefCommits int
	InProgress      string // "rebase", "merge", "cherry-pick" or "revert" when one is under way
	// Submodules holds, by path, the unique work of each checked-out
	// submodule that has some. A submodule's repository goes with the copy
	// that checked it out, so all of it is lost.
	Submodules map[string]UniqueWork
}

// notWork are refs that hold no work of their own: what remotes have, and
// gitstead's backups of work counted where it is. Stashes are counted apart.
var notWork = []string{"refs/remotes/*", "refs/stash", "refs/gitstead/*", "refs/prefetch/*"}

// LocalWork returns the rev-list arguments for all a clone's commits that
// could be work: what HEAD, its branches, tags and any other ref but notWork
// reach.
func LocalWork() []string {
	revs := make([]string, 0, len(notWork)+1)
	for _, ref := range notWork {
		revs = append(revs, "--exclude="+ref)
	}
	revs = append(revs, "--all")
	return revs
}

// LostWithClone reports whether deleting a whole clone would lose work.
func (u UniqueWork) LostWithClone() bool {
	lost := u.inWorkingTree() || u.Stashes > 0 || u.UnpushedCommits > 0 || u.OtherRefCommits > 0 || len(u.Submodules) > 0
	return lost
}

// LostWithWorktree reports whether removing a linked worktree would lose work.
// Its branches, tags and stashes live in the shared repository and survive; its
// working tree, index, submodules and commits reachable only from a detached
// HEAD don't.
func (u UniqueWork) LostWithWorktree() bool {
	lost := u.inWorkingTree() || u.DetachedCommits > 0 || len(u.Submodules) > 0
	return lost
}

func (u UniqueWork) inWorkingTree() bool {
	changed := u.Changed > 0 || u.Untracked > 0 || u.InProgress != ""
	return changed
}

func (u UniqueWork) String() string {
	var parts []string
	add := func(n int, one, many string) {
		switch {
		case n == 1:
			parts = append(parts, "1 "+one)
		case n > 1:
			parts = append(parts, strconv.Itoa(n)+" "+many)
		}
	}
	add(u.Changed, "changed file", "changed files")
	add(u.Untracked, "untracked file", "untracked files")
	add(u.Stashes, "stash", "stashes")
	add(u.UnpushedCommits, "unpushed commit", "unpushed commits")
	add(u.DetachedCommits, "commit on a detached HEAD", "commits on a detached HEAD")
	add(u.OtherRefCommits, "commit only a tag or other ref reaches", "commits only tags or other refs reach")
	if u.InProgress != "" {
		parts = append(parts, u.InProgress+" in progress")
	}
	for _, path := range slices.Sorted(maps.Keys(u.Submodules)) {
		parts = append(parts, "submodule "+path+": "+u.Submodules[path].String())
	}
	if len(parts) == 0 {
		return "no unique work"
	}
	work := strings.Join(parts, ", ")
	return work
}

// InspectUniqueWork reports the unique work in the repository at repoPath and
// in its checked-out submodules. keeper is the repository it was made from,
// which keeps its own branches, or "" (see Keeper). Any git failure is
// returned as an error: a caller deciding whether to delete must treat "could
// not tell" as unsafe.
func InspectUniqueWork(ctx context.Context, repoPath, keeper string) (UniqueWork, error) {
	safe, err := pushed(ctx, repoPath, keeper)
	if err != nil {
		err = fmt.Errorf("looking for what is pushed from %s: %w", repoPath, err)
		return UniqueWork{}, err
	}
	u, err := inspectRepo(ctx, repoPath, safe)
	if err != nil {
		return u, err
	}
	subs, err := Submodules(ctx, repoPath)
	if err != nil {
		return u, err
	}
	if len(subs) == 0 {
		return u, nil
	}
	keeper = Keeper(ctx, repoPath, keeper)
	for _, sub := range subs {
		w, err := inspectSubmodule(ctx, repoPath, keeper, sub)
		if err != nil {
			err = fmt.Errorf("submodule %s: %w", sub, err)
			return u, err
		}
		if w.LostWithClone() {
			if u.Submodules == nil {
				u.Submodules = map[string]UniqueWork{}
			}
			u.Submodules[sub] = w
		}
	}
	return u, nil
}

// inspectSubmodule reports the unique work in submodule sub of the repository
// at repoPath. Git named its remote, and it is seldom given another. keeper's
// tags are those of the same submodule checked out there.
func inspectSubmodule(ctx context.Context, repoPath, keeper, sub string) (UniqueWork, error) {
	path := filepath.Join(repoPath, sub)
	if keeper != "" {
		keeper = filepath.Join(keeper, sub)
	}
	safe := elsewhere{remotes: "--remotes"}
	tagged, err := keptTags(ctx, keeper, path, safe)
	if err != nil {
		return UniqueWork{}, err
	}
	safe.commits = tagged
	w, err := inspectRepo(ctx, path, safe)
	return w, err
}

// Submodules lists the paths of the repository's checked-out submodules,
// nested ones included, relative to it.
func Submodules(ctx context.Context, repoPath string) ([]string, error) {
	paths, err := submodulePaths(ctx, repoPath, true)
	return paths, err
}

// submodulePaths lists the repository's checked-out submodules, relative to
// it: with recursive, nested ones too.
func submodulePaths(ctx context.Context, repoPath string, recursive bool) ([]string, error) {
	gitmodules := filepath.Join(repoPath, ".gitmodules")
	if !fileExists(gitmodules) {
		return nil, nil
	}
	args := []string{"submodule", "foreach", "--quiet"}
	if recursive {
		args = append(args, "--recursive")
	}
	// foreach visits only checked-out submodules; NUL-separated paths survive
	// spaces and newlines.
	args = append(args, `printf '%s\0' "$displaypath"`)
	out, err := GitOutput(ctx, repoPath, args...)
	if err != nil {
		err = fmt.Errorf("listing submodules of %s: %w", repoPath, err)
		return nil, err
	}
	var paths []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// elsewhere is what of a repository's history is safe outside it.
type elsewhere struct {
	remotes string   // the rev-list option for the remotes whose branches keep it
	commits []string // more commits, each with its ancestors
}

// revList runs rev-list with revs in the repository at repoPath, leaving out
// what e and without name. e's commits go on stdin: there can be more than a
// command line holds.
func (e elsewhere) revList(ctx context.Context, repoPath string, revs, without []string) (string, error) {
	args := append([]string{"rev-list"}, revs...)
	args = append(args, "--stdin", "--not", e.remotes)
	args = append(args, without...)
	out, err := gitWithStdin(ctx, repoPath, nil, []byte(e.excluded()), args...)
	return out, err
}

// excluded is e's commits as rev-list reads, on stdin, commits to leave out.
func (e elsewhere) excluded() string {
	var lines strings.Builder
	for _, commit := range e.commits {
		lines.WriteString("^" + commit + "\n")
	}
	excluded := lines.String()
	return excluded
}

// count counts what revList lists.
func (e elsewhere) count(ctx context.Context, repoPath string, revs, without []string) (int, error) {
	revs = append([]string{"--count"}, revs...)
	out, err := e.revList(ctx, repoPath, revs, without)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(out)
	if err != nil {
		command := strings.Join(revs, " ")
		err = fmt.Errorf("git rev-list %s: unexpected output %q", command, out)
		return 0, err
	}
	return n, nil
}

// pushed returns what of the repository at repoPath is safe elsewhere: what is
// on a branch of origin, as FetchPushed and RefreshFromSource last saw it, or
// of keeper, the repo a workspace clone was made from (see keptBy), or under a
// tag of keeper's (see keptTags). A branch on any other remote, such as a fork
// an agent added, doesn't count: nothing says when it is deleted there, and the
// remote can be anything, the clone itself included.
func pushed(ctx context.Context, repoPath, keeper string) (elsewhere, error) {
	kept, err := keptBy(ctx, keeper, repoPath)
	if err != nil {
		return elsewhere{}, err
	}
	safe := elsewhere{remotes: "--remotes=origin", commits: kept}
	tagged, err := keptTags(ctx, keeper, repoPath, safe)
	if err != nil {
		return elsewhere{}, err
	}
	safe.commits = append(safe.commits, tagged...)
	return safe, nil
}

// keptBy returns the commits SourceRemote's branches name in the workspace
// clone at repoPath that keeper, the repo it was made from, still has on a
// branch: those the clone started with, pushed there or fetched. None when keeper isn't
// there or isn't whole without the clone (see survives). What keeper has of
// the clone's besides isn't looked for, since having a commit doesn't mean
// having all of it: one fetched from the clone comes without its LFS objects,
// and without its history or files where keeper is shallow or partial.
func keptBy(ctx context.Context, keeper, repoPath string) ([]string, error) {
	if !outlives(ctx, keeper, repoPath) {
		return nil, nil
	}
	// Seldom has keeper anything that origin doesn't.
	beyond, err := Git(ctx, repoPath, "rev-list", "--max-count=1", "--remotes="+SourceRemote, "--not", "--remotes=origin")
	if err != nil || beyond == "" {
		return nil, err
	}
	out, err := Git(ctx, repoPath, "for-each-ref", "--format=%(objectname)", "refs/remotes/"+SourceRemote)
	if err != nil {
		return nil, err
	}
	named := strings.Fields(out)
	slices.Sort(named)
	named = slices.Compact(named)
	kept, err := reachedFrom(ctx, keeper, "--branches", named)
	if err != nil {
		err = fmt.Errorf("looking in %s for what %s has from it: %w", keeper, repoPath, err)
		return nil, err
	}
	return kept, nil
}

// outlives reports whether there is a repository at keeper that stays whole
// when the one at repoPath is deleted (see survives).
func outlives(ctx context.Context, keeper, repoPath string) bool {
	if keeper == "" || !HasGitDir(keeper) {
		return false
	}
	deleted := []string{repoPath, ResolveGitDirs(ctx, repoPath).CommonDir}
	whole := survives(ctx, keeper, deleted)
	return whole
}

// noLazyFetch keeps git from fetching into a partial clone what it is only
// asked about.
var noLazyFetch = []string{"GIT_NO_LAZY_FETCH=1"}

// reachedFrom returns those of commits that refs, --branches or --tags, of the
// repository at repoPath reach.
func reachedFrom(ctx context.Context, repoPath, refs string, commits []string) ([]string, error) {
	input := []byte(strings.Join(commits, "\n") + "\n")
	out, err := gitWithStdin(ctx, repoPath, noLazyFetch, input, "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	var present []string
	for _, line := range strings.Split(out, "\n") {
		commit, found := strings.CutSuffix(line, " commit")
		if found {
			present = append(present, commit)
		}
	}
	if len(present) == 0 {
		return nil, nil
	}
	input = []byte(strings.Join(present, "\n") + "\n")
	out, err = gitWithStdin(ctx, repoPath, noLazyFetch, input, "rev-list", "--stdin", "--not", refs)
	if err != nil {
		return nil, err
	}
	unreached := make(map[string]bool)
	for _, commit := range strings.Fields(out) {
		unreached[commit] = true
	}
	reached := slices.DeleteFunc(present, func(commit string) bool {
		gone := unreached[commit]
		return gone
	})
	return reached, nil
}

// stashes returns the commits of the stash entries of the repository at
// repoPath, latest first. The latest is refs/stash itself, which the log the
// others are in may not list, as after 'git reflog expire'.
func stashes(ctx context.Context, repoPath string) ([]string, error) {
	exists, err := hasRef(ctx, repoPath, "refs/stash")
	if err != nil {
		return nil, err
	}
	if !exists {
		stashLog := filepath.Join(ResolveGitDirs(ctx, repoPath).CommonDir, "logs", "refs", "stash")
		if fileHasContent(stashLog) {
			err = fmt.Errorf("%s has stashes git can't list: refs/stash is damaged", repoPath)
			return nil, err
		}
		return nil, nil
	}
	latest, err := Git(ctx, repoPath, "rev-parse", "--verify", "refs/stash")
	if err != nil {
		err = fmt.Errorf("reading refs/stash of %s: %w", repoPath, err)
		return nil, err
	}
	logged, err := Git(ctx, repoPath, "rev-list", "--walk-reflogs", "refs/stash")
	if err != nil {
		err = fmt.Errorf("listing stashes of %s: %w", repoPath, err)
		return nil, err
	}
	entries := strings.Fields(logged)
	if !slices.Contains(entries, latest) {
		entries = append([]string{latest}, entries...)
	}
	return entries, nil
}

// inspectRepo reports the unique work of one repository, not its submodules;
// safe is what of its commits is kept elsewhere.
func inspectRepo(ctx context.Context, repoPath string, safe elsewhere) (UniqueWork, error) {
	var u UniqueWork

	status, err := GitOutput(ctx, repoPath, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		err = fmt.Errorf("reading status of %s: %w", repoPath, err)
		return u, err
	}
	u.Changed, u.Untracked = countStatus(status)

	stashed, err := stashes(ctx, repoPath)
	if err != nil {
		return u, err
	}
	u.Stashes = len(stashed)

	hasHead, err := hasRef(ctx, repoPath, "HEAD")
	if err != nil {
		return u, err
	}
	var head []string
	if hasHead {
		head = []string{"HEAD"}
	}
	checkedOut := append([]string{"--branches"}, head...)
	u.UnpushedCommits, err = safe.count(ctx, repoPath, checkedOut, nil)
	if err != nil {
		return u, err
	}
	u.OtherRefCommits, err = safe.count(ctx, repoPath, LocalWork(), checkedOut)
	if err != nil {
		return u, err
	}
	detached := hasHead && GitExitCode(ctx, repoPath, "symbolic-ref", "-q", "HEAD") != 0
	if detached {
		u.DetachedCommits, err = safe.count(ctx, repoPath, head, []string{"--branches"})
		if err != nil {
			return u, err
		}
	}

	u.InProgress = operationInProgress(ResolveGitDirs(ctx, repoPath).GitDir)
	return u, nil
}

// fileHasContent reports whether the file at path exists and isn't empty.
func fileHasContent(path string) bool {
	info, err := os.Stat(path)
	found := err == nil && info.Size() > 0
	return found
}

// countStatus counts changed and untracked entries in `git status
// --porcelain=v1 -z` output.
func countStatus(out []byte) (changed, untracked int) {
	entries := statusEntries(out)
	for _, e := range entries {
		if e.untracked() {
			untracked++
			continue
		}
		changed++
	}
	return changed, untracked
}

// statusEntry is one entry of `git status --porcelain=v1 -z` output.
type statusEntry struct {
	code string // XY: the index's and the working tree's status
	path string // from the top of the working tree, with '/'
}

func (e statusEntry) untracked() bool {
	untracked := e.code == "??"
	return untracked
}

// statusEntries parses `git status --porcelain=v1 -z` output. A rename or
// copy entry is followed by a separate field holding its original path,
// which is not an entry of its own.
func statusEntries(out []byte) []statusEntry {
	trimmed := bytes.TrimSuffix(out, []byte{0})
	fields := bytes.Split(trimmed, []byte{0})
	var entries []statusEntry
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if len(f) < 4 {
			continue
		}
		e := statusEntry{code: string(f[:2]), path: string(f[3:])}
		entries = append(entries, e)
		if f[0] == 'R' || f[0] == 'C' {
			i++
		}
	}
	return entries
}
