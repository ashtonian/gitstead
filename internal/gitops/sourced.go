package gitops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// SourceRemote is a workspace clone's remote for the repo's own clone, its
// source, whose branches it fetches as gitstead/<branch>.
const SourceRemote = "gitstead"

// sourceRefspec maps a source's view of origin onto the copy's, so upstream
// objects cross the network once, into the source. It is given on the fetch
// command line, never as a remote's refspec: two remotes writing origin's
// refs would make git refuse to track origin's branches.
const sourceRefspec = "+refs/remotes/origin/*:refs/remotes/origin/*"

// ErrPartialSource reports a source made with a partial clone filter: a copy
// can't fetch through it the objects it lacks.
var ErrPartialSource = errors.New("the repo's clone is partial (clone.filter); only worktree copies can be made from it")

// CloneFromSource makes a clone at dest of the repo whose clone is at source,
// on branch, with origin set to upstream. Its objects come from source:
// hardlinked (copied across filesystems), or with shared borrowed through
// git's alternates, in which case git gc in source is stopped from pruning
// objects the copy may need. branch is checked out tracking origin's when
// origin has it, else made at base (see ResolveBase). The clone is staged,
// as Clone's are.
func CloneFromSource(ctx context.Context, source, dest, upstream, branch, base string, shared bool, opts CloneOptions) error {
	if IsPartial(ctx, source) {
		return ErrPartialSource
	}
	if shared {
		err := SetLocalConfig(ctx, source, "gc.pruneExpire", "never")
		if err != nil {
			return err
		}
	}
	env := opts.env()
	err := staged(dest, func(staging string) error {
		mode := "--local"
		if shared {
			mode = "--shared"
		}
		args := append([]string{"clone", "--quiet", mode, "--no-checkout", "--origin", SourceRemote}, opts.cloneConfig()...)
		args = append(args, source, staging)
		err := runClone(ctx, nil, source, args...)
		if err != nil {
			return err
		}
		err = shareLFSObjects(ctx, source, staging, opts.Shape)
		if err != nil {
			return err
		}
		err = opts.setSparse(ctx, staging, env)
		if err != nil {
			return err
		}
		cloned, err := Git(ctx, staging, "for-each-ref", "--format=%(refname)", "refs/heads")
		if err != nil {
			return err
		}
		steps := [][]string{
			{"remote", "add", "origin", upstream},
			{"fetch", "--quiet", "--no-tags", source, sourceRefspec},
		}
		for _, step := range steps {
			_, err = Git(ctx, staging, step...)
			if err != nil {
				return err
			}
		}
		head, err := Git(ctx, source, "symbolic-ref", "-q", "refs/remotes/origin/HEAD")
		if err == nil && head != "" {
			_, err = Git(ctx, staging, "symbolic-ref", "refs/remotes/origin/HEAD", head)
			if err != nil {
				return err
			}
		}
		err = checkoutBranch(ctx, staging, source, branch, base, env)
		if err != nil {
			return err
		}
		// Drop the local branch the clone made of source's checkout: the copy
		// works on its own branch, against origin.
		var drop []string
		for _, ref := range strings.Fields(cloned) {
			if ref != "refs/heads/"+branch {
				drop = append(drop, "delete "+ref)
			}
		}
		if len(drop) > 0 {
			updates := strings.Join(drop, "\n") + "\n"
			_, err = gitWithStdin(ctx, staging, nil, []byte(updates), "update-ref", "--no-deref", "--stdin")
			if err != nil {
				return err
			}
		}
		_, err = CopyID(ctx, staging)
		return err
	})
	if err != nil {
		return err
	}
	err = opts.checkoutSubmodules(ctx, dest, env, opts.Filter, opts.Depth)
	return err
}

// shareLFSObjects gives a clone made from source the Git LFS content source
// already has, hardlinked, so checking it out downloads none of it again.
func shareLFSObjects(ctx context.Context, source, clone string, s Shape) error {
	if s.SkipLFS {
		return nil
	}
	objects := filepath.Join(ResolveGitDirs(ctx, source).CommonDir, "lfs", "objects")
	if !hasFiles(objects) {
		return nil
	}
	err := linkTree(objects, filepath.Join(clone, ".git", "lfs", "objects"))
	if err != nil {
		err = fmt.Errorf("sharing LFS objects: %w", err)
		return err
	}
	return nil
}

// checkoutBranch checks out branch in the copy at path: tracking origin's
// branch when there is one, else made at base, resolved in path and then in
// source.
func checkoutBranch(ctx context.Context, path, source, branch, base string, env []string) error {
	if remoteBranchExists(ctx, path, branch) {
		_, err := gitWithEnv(ctx, path, env, "checkout", "--quiet", "-b", branch, "--track", "origin/"+branch)
		return err
	}
	start, err := ResolveBase(ctx, path, base)
	if err != nil {
		start, err = ResolveBase(ctx, source, base)
	}
	if err != nil {
		return err
	}
	_, err = gitWithEnv(ctx, path, env, "checkout", "--quiet", "--no-track", "-b", branch, start)
	return err
}

// AddWorktree adds a linked worktree of the repo at source at dest, on
// branch: the existing local branch, origin's branch when only origin has it,
// else a new branch at base (see ResolveBase). It checks out what opts.Shape
// asks for; opts' key, filter and depth clone its submodules. A worktree
// whose submodules can't all be checked out stays, and a *SubmoduleError
// says so.
func AddWorktree(ctx context.Context, source, dest, branch, base string, opts CloneOptions) error {
	err := os.MkdirAll(filepath.Dir(dest), 0o755)
	if err != nil {
		return err
	}
	args := []string{"worktree", "add", "--quiet"}
	if opts.noCheckout() {
		args = append(args, "--no-checkout")
	}
	switch {
	case BranchExists(ctx, source, branch):
		args = append(args, dest, branch)
	case remoteBranchExists(ctx, source, branch):
		args = append(args, "--track", "-b", branch, dest, "origin/"+branch)
	default:
		start, err := ResolveBase(ctx, source, base)
		if err != nil {
			return err
		}
		args = append(args, "--no-track", "-b", branch, dest, start)
	}
	env := opts.env()
	_, err = gitWithEnv(ctx, source, env, args...)
	if err != nil {
		return err
	}
	err = opts.setSparse(ctx, dest, env)
	if err == nil {
		err = opts.fill(ctx, dest, env)
	}
	if err != nil {
		// Left empty, it would later pass for a finished copy; it holds no
		// work yet, so it goes.
		_ = WorktreeRemove(ctx, source, dest, true)
		return err
	}
	err = opts.checkoutSubmodules(ctx, dest, env, opts.Filter, opts.Depth)
	return err
}

// ResolveBase returns the commit new branches in repo start from: base, or
// origin's branch of that name; with base empty, origin's default branch, or
// HEAD when origin has none.
func ResolveBase(ctx context.Context, repo, base string) (string, error) {
	for _, ref := range baseCandidates(base) {
		oid := commitOf(ctx, repo, ref)
		if oid != "" {
			return oid, nil
		}
	}
	if base == "" {
		err := fmt.Errorf("%s has no commits to start a branch from", repo)
		return "", err
	}
	err := fmt.Errorf("base ref %q is neither a ref nor a branch of origin in %s", base, repo)
	return "", err
}

// NameBase names the ref a non-empty base resolves to in repo, as
// ResolveBase resolves it: base itself, else origin's branch of that name,
// shortened as git shortens it (origin/<base>). A clone copy has no local
// branch but its own, so there a base of main is origin/main. A base that
// resolves to neither is returned as it is, for whoever uses it to report.
func NameBase(ctx context.Context, repo, base string) string {
	for _, ref := range baseCandidates(base) {
		if commitOf(ctx, repo, ref) == "" {
			continue
		}
		if ref != base {
			short, err := Git(ctx, repo, "rev-parse", "--abbrev-ref", ref)
			if err == nil && short != "" {
				return short
			}
		}
		return ref
	}
	return base
}

// baseCandidates are the refs base may name, in the order they are tried:
// with base empty, origin's default branch, else HEAD.
func baseCandidates(base string) []string {
	candidates := []string{base, "refs/remotes/origin/" + base}
	if base == "" {
		candidates = []string{"refs/remotes/origin/HEAD", "HEAD"}
	}
	return candidates
}

// commitOf returns the commit ref resolves to in repo; "" when it resolves
// to none.
func commitOf(ctx context.Context, repo, ref string) string {
	oid, err := Git(ctx, repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return ""
	}
	return oid
}

// DefaultBase names the branch a repo's work is compared with when no base
// ref is configured: origin's default branch, else the upstream of source's
// checked-out branch -- for a workspace copy, source is the repo it was made
// from. "" when neither is known.
func DefaultBase(ctx context.Context, source string) string {
	if GitExitCode(ctx, source, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/HEAD") == 0 {
		return "origin/HEAD"
	}
	upstream, err := Git(ctx, source, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "HEAD@{upstream}")
	if err != nil {
		return ""
	}
	return upstream
}

func remoteBranchExists(ctx context.Context, repo, branch string) bool {
	exists := GitExitCode(ctx, repo, "show-ref", "--verify", "--quiet", "refs/remotes/origin/"+branch) == 0
	return exists
}

// RefreshFromSource updates the copy's view of origin from its source
// without the network: whatever the source last fetched.
func RefreshFromSource(ctx context.Context, copyPath, source string) error {
	_, err := Git(ctx, copyPath, "fetch", "--quiet", "--prune", "--no-tags", "--no-recurse-submodules", source, sourceRefspec)
	return err
}

// IsPartial reports whether the repo at path was made with a partial clone
// filter: it has a promisor remote, which lends it the objects it lacks.
func IsPartial(ctx context.Context, path string) bool {
	extension, err := Git(ctx, path, "config", "--get", "extensions.partialclone")
	if err == nil && extension != "" {
		return true
	}
	promisors, err := Git(ctx, path, "config", "--type=bool", "--get-regexp", `^remote\..*\.promisor$`)
	partial := err == nil && slices.Contains(strings.Fields(promisors), "true")
	return partial
}

// RepointSource points the copy at copyPath at its source's new path to: its
// gitstead remote, and the alternates it borrows objects through.
func RepointSource(ctx context.Context, copyPath, from, to string) error {
	url, err := Git(ctx, copyPath, "config", "--get", "remote."+SourceRemote+".url")
	if err == nil && url == from {
		_, err = Git(ctx, copyPath, "remote", "set-url", SourceRemote, to)
		if err != nil {
			return err
		}
	}
	alternates := filepath.Join(ResolveGitDirs(ctx, copyPath).CommonDir, "objects", "info", "alternates")
	data, err := os.ReadFile(alternates)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	oldObjects, newObjects := filepath.Join(from, ".git", "objects"), filepath.Join(to, ".git", "objects")
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	changed := false
	for i, line := range lines {
		if filepath.Clean(line) == oldObjects {
			lines[i], changed = newObjects, true
		}
	}
	if !changed {
		return nil
	}
	tmp := alternates + ".tmp"
	repointed := strings.Join(lines, "\n") + "\n"
	err = os.WriteFile(tmp, []byte(repointed), 0o644)
	if err != nil {
		return err
	}
	err = os.Rename(tmp, alternates)
	return err
}

// Source returns the path of the repo the copy at path was made from: the
// main worktree of a linked worktree, the gitstead remote of a workspace
// clone; "" when it is neither.
func Source(ctx context.Context, path string) string {
	dirs := ResolveGitDirs(ctx, path)
	if dirs.CommonDir != dirs.GitDir {
		main := filepath.Dir(dirs.CommonDir)
		return main
	}
	url, err := Git(ctx, path, "config", "--get", "remote."+SourceRemote+".url")
	if err != nil {
		return ""
	}
	return url
}

// Keeper returns source, where the repo of the checkout at repoPath is, when
// that keeps its own history once the checkout is deleted. It returns "" when
// no repository is there, and when deleting the checkout takes it or objects
// of its along (see survives): a tracked clone can be a workspace's copy too.
func Keeper(ctx context.Context, repoPath, source string) string {
	if source == "" || !HasGitDir(source) {
		return ""
	}
	deleted := []string{repoPath}
	dirs := ResolveGitDirs(ctx, repoPath)
	if dirs.GitDir == dirs.CommonDir {
		deleted = append(deleted, dirs.CommonDir)
	}
	if !survives(ctx, source, deleted) {
		return ""
	}
	return source
}

// survives reports whether the repository at repoPath is whole without the
// directories deleted: neither it nor an object directory it reads, its own or
// one it borrows from, is one of them or inside one. Failing to tell counts as
// no.
func survives(ctx context.Context, repoPath string, deleted []string) bool {
	var gone []os.FileInfo
	for _, dir := range deleted {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			return false
		}
		gone = append(gone, info)
	}
	common := ResolveGitDirs(ctx, repoPath).CommonDir
	stores, err := objectDirs(common)
	if err != nil {
		return false
	}
	needed := append([]string{repoPath, common}, stores...)
	for _, path := range needed {
		inside, err := isInside(path, gone)
		if err != nil || inside {
			return false
		}
	}
	return true
}

// isInside reports whether path is one of dirs or below one, wherever
// symlinks lead and however the paths are written.
func isInside(path string, dirs []os.FileInfo) (bool, error) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false, err
	}
	for {
		info, err := os.Stat(path)
		if err != nil {
			return false, err
		}
		for _, dir := range dirs {
			if os.SameFile(info, dir) {
				return true, nil
			}
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false, nil
		}
		path = parent
	}
}

// objectDirs lists the object directories the repository with the common git
// directory commonDir reads: its own, and those it and they borrow from
// through git's alternates. One that is gone is left out, as git passes over
// it.
func objectDirs(commonDir string) ([]string, error) {
	own := filepath.Join(commonDir, "objects")
	dirs := []string{own}
	for i := 0; i < len(dirs); i++ {
		data, err := os.ReadFile(filepath.Join(dirs[i], "info", "alternates"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(data), "\n") {
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			// Git quotes a path with unusual characters as C does.
			if strings.HasPrefix(line, `"`) {
				line, err = strconv.Unquote(line)
				if err != nil {
					err = fmt.Errorf("reading the alternates of %s: %w", dirs[i], err)
					return nil, err
				}
			}
			if !filepath.IsAbs(line) {
				line = filepath.Join(dirs[i], line)
			}
			_, err = os.Stat(line)
			if errors.Is(err, fs.ErrNotExist) || slices.Contains(dirs, line) {
				continue
			}
			dirs = append(dirs, line)
		}
	}
	return dirs, nil
}
