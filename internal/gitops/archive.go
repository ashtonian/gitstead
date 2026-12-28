package gitops

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/repourl"
)

// archiveRefPrefix holds the temporary refs a bundle is built from. Each
// archive gets its own sub-namespace because linked worktrees share refs.
const archiveRefPrefix = "refs/gitstead/archive/"

// ArchiveMeta describes an archive bundle and is written beside it as JSON.
type ArchiveMeta struct {
	Source  string            `json:"source"`
	Remotes map[string]string `json:"remotes,omitempty"`
	Branch  string            `json:"branch,omitempty"`
	// Head is the commit HEAD was at; "" on an unborn branch.
	Head    string    `json:"head,omitempty"`
	Work    string    `json:"work"`
	Created time.Time `json:"created"`
	// Bundle is the repository's own bundle; "" when only its submodules
	// had work to save.
	Bundle string `json:"bundle,omitempty"`
	// Complete marks a bundle holding all of the repository's history, so it
	// restores with nothing else. Otherwise the bundle holds only what Base
	// lacks, and restores into a clone of Base or of the repository's remote.
	Complete bool `json:"complete,omitempty"`
	// Shallow lists the commits a shallow repository's history stops at, whose
	// parents a complete bundle of it lacks; git fetches the bundle only into
	// a repository whose shallow file has them.
	Shallow []string `json:"shallow,omitempty"`
	Base    string   `json:"base,omitempty"`
	// Repo is the tracked repo the archived clone was, or was a copy of: a
	// deletion of that repo finds the archives leaning on it by Repo or Base.
	Repo    string `json:"repo,omitempty"`
	Restore string `json:"restore,omitempty"`
	// Submodules maps each submodule with work saved to its own archive.
	Submodules map[string]string `json:"submodules,omitempty"`
	// LFS holds the clone's Git LFS objects, which a bundle carries only
	// pointers to; copy them into the restored repo's .git/lfs/objects.
	LFS string `json:"lfs,omitempty"`
	// Ignored holds the ignored files the archive keeps (see IgnoredRules),
	// at their paths below the clone.
	Ignored string `json:"ignored,omitempty"`
	// Clone is where the whole clone was moved, for an archive that kept
	// all of it rather than a bundle of its unique work.
	Clone string `json:"clone,omitempty"`
}

// Thin reports that the archive's bundle holds only what its base lacked,
// so restoring it may need that repository's history.
func (m ArchiveMeta) Thin() bool {
	thin := m.Bundle != "" && !m.Complete
	return thin
}

// LeansOn reports whether restoring the archive may need the history of
// tracked repo, whose clone is at path: it is thin and is of that repo, or
// was based on its clone or on a submodule inside it.
func (m ArchiveMeta) LeansOn(repo, path string) bool {
	if !m.Thin() {
		return false
	}
	if repo != "" && m.Repo == repo {
		return true
	}
	if m.Base == "" || path == "" {
		return false
	}
	base, path := filepath.Clean(m.Base), filepath.Clean(path)
	inside := base == path || strings.HasPrefix(base, path+string(filepath.Separator))
	return inside
}

type archiveScope int

const (
	scopeClone    archiveScope = iota // everything deleting a whole clone would lose
	scopeWorktree                     // what removing a linked worktree would lose
)

// archiveOptions says what archive saves and what its bundle may lean on.
type archiveOptions struct {
	scope archiveScope
	// branch limits the archive to what starting that branch afresh at ref
	// drops: the commits only it and HEAD have. "" saves all that scope says.
	branch, ref string
	// base keeps the history a clone shares with its remotes; see
	// RemoveOptions.Base. A worktree's base is its own repository.
	base string
	// keepHistory archives a clone even when it has no unique work.
	keepHistory bool
	// repo is recorded as ArchiveMeta.Repo.
	repo string
	// ignored names, by path below the repository, the ignored files to keep;
	// a submodule's are kept in the submodule's own archive.
	ignored []string
	// now names and dates the archive.
	now func() time.Time
}

// archive saves the unique work of the repository at repoPath into one
// verified git bundle in dir and returns its path, or "" when there is nothing
// to save. The bundle holds the repository's refs -- branches, tags and other
// refs, every stash entry, HEAD -- and a snapshot of the index, working tree
// and untracked files that `git stash apply --index` restores. A JSON file
// beside it records the remotes and how to restore it. Each submodule with
// work of its own gets its own archive, and a clone's Git LFS objects are kept
// beside the bundle, as are the ignored files opts names. When there is no
// bundle to write -- only submodules had work, or only ignored files are kept
// -- the JSON file's path is returned.
func archive(ctx context.Context, repoPath, dir, name string, opts archiveOptions) (string, error) {
	work, lost, err := workToArchive(ctx, repoPath, opts)
	if err != nil {
		return "", err
	}
	if !lost && !opts.keepHistory && len(opts.ignored) == 0 {
		return "", nil
	}

	err = pathutil.MkdirAll(dir, 0o700)
	if err != nil {
		err = fmt.Errorf("creating archive dir: %w", err)
		return "", err
	}
	at := opts.now().UTC()
	id := newArchiveID(name, at)
	described := false
	defer func() {
		if !described {
			// Nothing names what was put beside the bundle, so nothing would
			// ever delete it.
			os.RemoveAll(filepath.Join(dir, id+".lfs"))
			os.RemoveAll(filepath.Join(dir, id+".ignored"))
		}
	}()
	bundle := filepath.Join(dir, id+".bundle")
	metaPath := filepath.Join(dir, id+".json")
	meta := ArchiveMeta{Source: repoPath, Remotes: remoteURLs(ctx, repoPath), Work: work.String(), Created: at, Repo: opts.repo}
	meta.Branch, _ = Git(ctx, repoPath, "symbolic-ref", "-q", "--short", "HEAD")
	hasHead, err := hasRef(ctx, repoPath, "HEAD")
	if err != nil {
		return "", err
	}
	if hasHead {
		meta.Head, err = Git(ctx, repoPath, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			err = fmt.Errorf("reading HEAD: %w", err)
			return "", err
		}
	}
	if !lost && opts.keepHistory {
		meta.Work = "its whole history, which other archives lean on"
	}
	if len(opts.ignored) > 0 {
		kept := countIgnored(len(opts.ignored))
		if lost || opts.keepHistory {
			kept = meta.Work + ", " + kept
		}
		meta.Work = kept
	}

	// Each immediate submodule with work, its own or a nested one's, gets an
	// archive of its own, which takes care of the submodules within it.
	immediate, err := submodulePaths(ctx, repoPath, false)
	if err != nil {
		return "", err
	}
	withWork := slices.Collect(maps.Keys(work.Submodules))
	ownIgnored := opts.ignored
	for _, sub := range immediate {
		var subIgnored []string
		subIgnored, ownIgnored = splitBelow(ownIgnored, sub)
		holdsWork := slices.ContainsFunc(withWork, func(p string) bool {
			within := p == sub || strings.HasPrefix(p, sub+"/")
			return within
		})
		if !holdsWork && len(subIgnored) == 0 {
			continue
		}
		subOpts := archiveOptions{scope: scopeClone, ignored: subIgnored, now: opts.now}
		if opts.base != "" {
			subOpts.base = filepath.Join(opts.base, sub)
		}
		path, err := archive(ctx, filepath.Join(repoPath, sub), dir, name+"-"+pathutil.FileName(sub), subOpts)
		if err != nil {
			err = fmt.Errorf("archiving submodule %s: %w", sub, err)
			return "", err
		}
		if meta.Submodules == nil {
			meta.Submodules = map[string]string{}
		}
		meta.Submodules[sub] = path
	}
	own := work
	own.Submodules = nil
	ownLost := own.LostWithClone() || opts.keepHistory
	if opts.scope == scopeWorktree && opts.branch == "" {
		ownLost = own.LostWithWorktree()
	}
	if opts.scope == scopeClone {
		lfs := filepath.Join(ResolveGitDirs(ctx, repoPath).CommonDir, "lfs", "objects")
		if hasFiles(lfs) {
			meta.LFS = filepath.Join(dir, id+".lfs")
			err = linkTree(lfs, meta.LFS)
			if err != nil {
				err = fmt.Errorf("keeping LFS objects: %w", err)
				return "", err
			}
			err = pathutil.SyncTree(meta.LFS)
			if err != nil {
				err = fmt.Errorf("keeping LFS objects: %w", err)
				return "", err
			}
		}
	}
	if len(ownIgnored) > 0 {
		meta.Ignored = filepath.Join(dir, id+".ignored")
		err = keepIgnored(ctx, repoPath, meta.Ignored, ownIgnored)
		if err != nil {
			err = fmt.Errorf("keeping ignored files: %w", err)
			return "", err
		}
	}
	if !ownLost {
		// Restored into a clone of base, or of its remote once base is gone.
		meta.Base = opts.base
		err = writeMeta(metaPath, meta)
		if err != nil {
			return "", err
		}
		described = true
		return metaPath, nil
	}

	refs := archiveRefPrefix + id + "/"
	defer deleteRefs(ctx, repoPath, refs)

	setRef := func(ref, oid string) error {
		_, err := Git(ctx, repoPath, "update-ref", refs+ref, oid)
		return err
	}
	if work.inWorkingTree() {
		// No limits: whatever the snapshot leaves out would be deleted.
		snap, err := TakeSnapshot(ctx, repoPath, SnapshotLimits{Untracked: true})
		if err != nil {
			err = fmt.Errorf("snapshotting working tree: %w", err)
			return "", err
		}
		if len(snap.Skipped) > 0 {
			err = fmt.Errorf("cannot archive %s (%s); move it out first", snap.Skipped[0].Path, snap.Skipped[0].Reason)
			return "", err
		}
		err = setRef("worktree", snap.Commit)
		if err != nil {
			return "", err
		}
	}
	if meta.Head != "" {
		err = setRef("head", meta.Head)
		if err != nil {
			return "", err
		}
	}
	if opts.scope == scopeClone {
		stashed, err := stashes(ctx, repoPath)
		if err != nil {
			return "", err
		}
		for i, oid := range stashed {
			err = setRef("stash-"+strconv.Itoa(i), oid)
			if err != nil {
				return "", err
			}
		}
	}

	thin, complete := thinBundleRevs, completeBundleRevs
	if opts.branch != "" || opts.scope == scopeWorktree {
		complete = []string{"--glob=" + refs + "*"}
		thin = complete
	}
	if opts.branch != "" {
		branch := "refs/heads/" + opts.branch
		exists, err := hasRef(ctx, repoPath, branch)
		if err != nil {
			return "", err
		}
		if exists {
			complete = append(complete, branch)
			thin = complete
		}
	}
	shared := ""
	if opts.base != "" {
		shared = sharedWithBase(ctx, repoPath, opts.base)
	}
	if shared != "" {
		leaning := append(slices.Clone(thin), "--not", shared)
		err = writeArchiveBundle(ctx, repoPath, opts.base, bundle, leaning...)
		if err == nil {
			meta.Base = opts.base
		} else if ctx.Err() != nil {
			return "", err
		}
	}
	if meta.Base == "" {
		// There is nothing sure to stay for it to lean on.
		err = writeArchiveBundle(ctx, repoPath, "", bundle, complete...)
		if err != nil {
			return "", err
		}
		meta.Complete = true
		meta.Shallow, err = shallowCommits(ctx, repoPath)
		if err != nil {
			os.Remove(bundle)
			return "", err
		}
	}

	meta.Bundle = bundle
	meta.Restore = restoreCommand(meta, bundle, strings.TrimPrefix(refs, "refs/"))
	err = writeMeta(metaPath, meta)
	if err != nil {
		os.Remove(bundle)
		return "", err
	}
	described = true
	return bundle, nil
}

// sharedWithBase returns a commit on origin's default branch in the
// repository at base that the one at repoPath has too, whose history a bundle
// can leave out because base keeps it; "" when there is none. Any other
// branch there can be deleted, and base then collects the commits an archive
// would need back. It is a commit rather than a ref's name, which could be a
// branch of repoPath's own: rev-list drops a ref it is told to leave out.
func sharedWithBase(ctx context.Context, repoPath, base string) string {
	const defaultBranch = "refs/remotes/origin/HEAD"
	tip := commitOf(ctx, base, defaultBranch)
	if tip == "" {
		return ""
	}
	if commitOf(ctx, repoPath, tip) != "" {
		return tip
	}
	// base has fetched since: what repoPath last saw, if base still has it.
	seen := commitOf(ctx, repoPath, defaultBranch)
	if seen != "" && GitExitCode(ctx, base, "merge-base", "--is-ancestor", seen, tip) == 0 {
		return seen
	}
	return ""
}

// workToArchive returns the work opts says to save, and whether there is any.
func workToArchive(ctx context.Context, repoPath string, opts archiveOptions) (work UniqueWork, lost bool, err error) {
	if opts.branch != "" {
		revs := []string{"^" + opts.ref}
		for _, ref := range []string{"HEAD", "refs/heads/" + opts.branch} {
			exists, err := hasRef(ctx, repoPath, ref)
			if err != nil {
				return work, false, err
			}
			if exists {
				revs = append(revs, ref)
			}
		}
		work.UnpushedCommits, err = countOnlyOn(ctx, repoPath, opts.base, opts.branch, revs)
		lost = work.UnpushedCommits > 0
		return work, lost, err
	}
	work, err = InspectUniqueWork(ctx, repoPath, opts.base)
	if err != nil {
		return work, false, err
	}
	lost = work.LostWithClone()
	if opts.scope == scopeWorktree {
		lost = work.LostWithWorktree()
	}
	return work, lost, nil
}

// The refs a clone's bundle holds: all of the repository's own, less what is
// sharedWithBase, and with completeBundleRevs its remote-tracking refs too.
// refs/prefetch holds copies of remote branches.
var (
	thinBundleRevs     = []string{"--exclude=refs/remotes/*", "--exclude=refs/prefetch/*", "--all"}
	completeBundleRevs = []string{"--exclude=refs/prefetch/*", "--all"}
)

// writeArchiveBundle writes the bundle of revs from repoPath to path and verifies
// it: against base, which must hold everything it leans on, or, with no base,
// that it leans on nothing at all. A bundle that fails is deleted.
func writeArchiveBundle(ctx context.Context, repoPath, base, path string, revs ...string) error {
	args := append([]string{"bundle", "create", "-q", path}, revs...)
	_, err := Git(ctx, repoPath, args...)
	if err != nil {
		os.Remove(path)
		err = fmt.Errorf("writing bundle: %w", err)
		return err
	}
	verify := func() error {
		if base != "" {
			_, err := Git(ctx, base, "bundle", "verify", "-q", path)
			return err
		}
		prereqs, err := bundlePrerequisites(path)
		if err == nil && len(prereqs) > 0 {
			err = fmt.Errorf("it needs %d commits it doesn't hold, such as %s", len(prereqs), prereqs[0])
		}
		return err
	}
	err = verify()
	if err != nil {
		os.Remove(path)
		err = fmt.Errorf("verifying bundle: %w", err)
		return err
	}
	// On disk before anything is deleted against it.
	err = pathutil.SyncFile(path)
	return err
}

// shallowFile is where, in its git directory, a shallow repository lists the
// commits its history stops at.
const shallowFile = "shallow"

// shallowCommits lists the commits the history of the repository at repoPath
// stops at: none when it isn't shallow.
func shallowCommits(ctx context.Context, repoPath string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(ResolveGitDirs(ctx, repoPath).CommonDir, shallowFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		err = fmt.Errorf("reading where the history of %s stops: %w", repoPath, err)
		return nil, err
	}
	commits := strings.Fields(string(data))
	return commits, nil
}

// bundlePrerequisites lists the commits the bundle at path needs a
// repository to hold before it can be fetched: the header lines that start
// with "-".
func bundlePrerequisites(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	signature, err := r.ReadString('\n')
	if err != nil || !strings.HasPrefix(signature, "# v") || !strings.HasSuffix(signature, " git bundle\n") {
		err = fmt.Errorf("%s is not a git bundle", path)
		return nil, err
	}
	var prereqs []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			err = fmt.Errorf("reading %s: %w", path, err)
			return nil, err
		}
		switch {
		case line == "\n":
			return prereqs, nil
		case strings.HasPrefix(line, "-"):
			oid, _, _ := strings.Cut(strings.TrimSpace(line[1:]), " ")
			prereqs = append(prereqs, oid)
		}
	}
}

// restoreCommand is how to restore a bundle archive by hand. refs is where
// its own refs are, below refs/.
func restoreCommand(meta ArchiveMeta, bundle, refs string) string {
	start := "git clone <remote> restored"
	switch {
	case len(meta.Shallow) > 0:
		start = "git init restored && printf '%s\\n' " + strings.Join(meta.Shallow, " ") + " > restored/.git/" + shallowFile
	case meta.Complete:
		start = "git init restored"
	case meta.Base != "":
		start = "git clone " + meta.Base + " restored"
	}
	command := fmt.Sprintf("%s && cd restored && git fetch %s '+refs/*:refs/restored/*'"+
		" && git stash apply --index refs/restored/%sworktree", start, bundle, refs)
	return command
}

// ReadArchive returns the description of the archive at path -- a bundle,
// an archived clone or its description -- and the archive's ID: its file
// name without extension.
func ReadArchive(path string) (ArchiveMeta, string, error) {
	base := archiveBase(path)
	var meta ArchiveMeta
	data, err := os.ReadFile(base + ".json")
	if err != nil {
		return meta, "", err
	}
	err = json.Unmarshal(data, &meta)
	if err != nil {
		err = fmt.Errorf("reading %s.json: %w", base, err)
		return meta, "", err
	}
	id := filepath.Base(base)
	return meta, id, nil
}

// DeleteArchive deletes the archive at path: its bundle or archived clone,
// its description, its LFS objects, the ignored files it keeps and its
// submodules' archives. What is
// already gone is skipped. Only files of the archive's own name, beside it,
// are deleted, whatever its description says, and a directory only when its
// description names it as the archived clone: a path recorded wrongly can't
// take someone's working copy with it.
func DeleteArchive(path string) error {
	base := archiveBase(path)
	meta, _, err := ReadArchive(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if path == base && meta.Clone != path {
		_, statErr := os.Lstat(path)
		if statErr == nil {
			err = fmt.Errorf("%s isn't described as an archived clone (no %s.json naming it), so it is left; delete it by hand if it is one", path, base)
			return err
		}
	}
	for _, sub := range slices.Sorted(maps.Values(meta.Submodules)) {
		if filepath.Dir(sub) != filepath.Dir(base) {
			err = fmt.Errorf("%s's submodule archive %s isn't beside it", path, sub)
			return err
		}
		err = DeleteArchive(sub)
		if err != nil {
			return err
		}
	}
	dirs := []string{base + ".lfs", base + ".ignored"}
	if path == base {
		dirs = append(dirs, base) // an archived clone
	}
	for _, dir := range dirs {
		err = pathutil.SafeRemoveAll(dir)
		if err != nil {
			return err
		}
	}
	for _, f := range []string{base + ".bundle", base + ".json"} {
		err = os.Remove(f)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// ArchiveSize is the bytes the archive at path takes on disk: its bundle or
// archived clone, its description, its LFS objects, the ignored files it keeps
// and its submodules' archives. What is gone counts nothing.
func ArchiveSize(path string) int64 {
	base := archiveBase(path)
	total := treeSize(base+".bundle") + treeSize(base+".json") + treeSize(base+".lfs") + treeSize(base+".ignored")
	meta, _, err := ReadArchive(path)
	if err != nil {
		return total
	}
	if path == base && meta.Clone == path {
		total += treeSize(path)
	}
	for _, sub := range meta.Submodules {
		total += ArchiveSize(sub)
	}
	return total
}

// treeSize is the bytes of the regular files at path, a file or a
// directory, without following links.
func treeSize(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// archiveBase is an archive's path without extension: its archived clone,
// or the name its bundle and description share.
func archiveBase(path string) string {
	base := strings.TrimSuffix(path, ".bundle")
	base = strings.TrimSuffix(base, ".json")
	return base
}

func writeMeta(path string, meta ArchiveMeta) error {
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false) // keep the restore command copy-pasteable
	enc.SetIndent("", "  ")
	err := enc.Encode(meta)
	if err != nil {
		return err
	}
	err = pathutil.WriteFileAtomic(path, data.Bytes(), 0o600)
	if err != nil {
		err = fmt.Errorf("writing archive metadata: %w", err)
		return err
	}
	return nil
}

// hasFiles reports whether dir holds any file, at any depth.
func hasFiles(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// linkTree makes dst a copy of the files under src: hardlinks where it can,
// which cost no space, copies across filesystems.
func linkTree(src, dst string) error {
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			err = os.MkdirAll(target, 0o700)
			return err
		}
		if os.Link(path, target) == nil {
			return nil
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		if err != nil {
			out.Close()
			return err
		}
		err = out.Close()
		return err
	})
	return err
}

// ErrHasWorktrees reports a clone with linked worktrees: deleting it would
// delete their branches and history, and leave their work unreadable.
var ErrHasWorktrees = errors.New("it has linked worktrees")

// RemoveOptions says how RemoveClone saves a clone's work before deleting it.
type RemoveOptions struct {
	// Discard deletes the clone without saving anything.
	Discard bool
	// Base is a repository that keeps the history the clone shares with its
	// remotes: the repo a workspace copy was made from. The bundle then holds
	// only what the base lacks. Without one it holds the clone's whole
	// history, so it restores with nothing else: once the clone is gone, its
	// upstream may be the only other copy, and may be gone too.
	Base string
	// KeepHistory archives the clone's whole history even when it has no
	// unique work, for archives that lean on it.
	KeepHistory bool
	// Repo is the tracked repo the clone is, or is a copy of, recorded in its
	// archive.
	Repo string
	// Guard refuses a clone or worktree whose folder is, or holds, one
	// gitstead keeps (see pathutil.NewGuard), before anything is archived.
	// Its zero value refuses only what is never gitstead's to delete.
	Guard pathutil.Guard
	// Ignored says which ignored files the archive keeps. They are no unique
	// work, so an archive is made for them alone only when Base lacks them.
	Ignored IgnoredRules
	// Now names and dates the archive: required, unless Discard is set.
	Now func() time.Time
}

// RemoveClone deletes the clone at repoPath. Unless opts.Discard is set it
// first archives the clone's unique work into archiveDir; if that work cannot
// be inspected or archived the clone is left in place and an error is
// returned. A clone opts.Guard refuses (pathutil.ErrProtected), with linked
// worktrees on disk, that git is busy in, or that a process is working in
// (ErrOccupied), is always left in place, discard or not. A clone already
// gone from disk counts as removed. It returns the archive path, or "" when
// there was nothing to save.
func RemoveClone(ctx context.Context, repoPath, archiveDir, name string, opts RemoveOptions) (string, error) {
	if !filepath.IsAbs(repoPath) {
		err := fmt.Errorf("refusing to remove clone at non-absolute path %q", repoPath)
		return "", err
	}
	_, err := os.Lstat(repoPath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	err = opts.Guard.Check(repoPath)
	if err != nil {
		return "", err
	}
	linked, err := LinkedWorktrees(ctx, repoPath)
	if err != nil {
		err = fmt.Errorf("keeping %s: listing its worktrees: %w", repoPath, err)
		return "", err
	}
	if len(linked) > 0 {
		err = fmt.Errorf("keeping %s: %w (%s); remove them first", repoPath, ErrHasWorktrees, strings.Join(linked, ", "))
		return "", err
	}
	err = CheckIdle(ctx, repoPath, true)
	if err != nil {
		err = fmt.Errorf("keeping %s: %w", repoPath, err)
		return "", err
	}
	err = CheckUnoccupied(ctx, repoPath)
	if err != nil {
		err = fmt.Errorf("keeping %s: %w", repoPath, err)
		return "", err
	}
	var archived string
	if !opts.Discard {
		ignored, err := ignoredToKeep(ctx, repoPath, opts.Base, opts.Ignored)
		if err != nil {
			err = fmt.Errorf("keeping %s: %w", repoPath, err)
			return "", err
		}
		aopts := archiveOptions{scope: scopeClone, base: opts.Base, keepHistory: opts.KeepHistory, repo: opts.Repo, ignored: ignored, now: opts.Now}
		archived, err = archive(ctx, repoPath, archiveDir, name, aopts)
		if err != nil {
			err = fmt.Errorf("keeping %s: %w", repoPath, err)
			return "", err
		}
	}
	err = opts.Guard.RemoveAll(repoPath)
	if err != nil {
		return archived, err
	}
	return archived, nil
}

// ArchiveClone moves the whole clone at repoPath into dir, as dir/<id>, with
// a JSON description beside it at dir/<id>.json, and returns its new path, or
// "" when it is already gone from disk. Moving loses nothing, so a clone
// whose work can't be inspected -- or that holds a nested repository a
// bundle can't -- is moved all the same. A clone with linked worktrees on
// disk is left in place: moving it would cut them off from their history.
// With a *pathutil.MovedError the clone is archived at the returned path,
// and what failed came after it was moved there. The archive is named and
// dated at.
func ArchiveClone(ctx context.Context, repoPath, dir, name string, at time.Time) (string, error) {
	if !filepath.IsAbs(repoPath) {
		err := fmt.Errorf("refusing to archive clone at non-absolute path %q", repoPath)
		return "", err
	}
	info, err := os.Lstat(repoPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case err != nil:
		err = fmt.Errorf("keeping %s: %w", repoPath, err)
		return "", err
	case info.Mode()&fs.ModeSymlink != 0:
		// Moving the link would leave the clone where it is.
		target, _ := os.Readlink(repoPath)
		err = fmt.Errorf("keeping %s: it is a symlink to %s; archive that instead", repoPath, target)
		return "", err
	}
	linked, err := LinkedWorktrees(ctx, repoPath)
	if err != nil {
		err = fmt.Errorf("keeping %s: listing its worktrees: %w", repoPath, err)
		return "", err
	}
	if len(linked) > 0 {
		err = fmt.Errorf("keeping %s: %w (%s); remove them first", repoPath, ErrHasWorktrees, strings.Join(linked, ", "))
		return "", err
	}
	// A rebase or merge under way moves with the clone; a running git
	// command could be cut off halfway through a copy.
	err = CheckIdle(ctx, repoPath, false)
	if err != nil {
		err = fmt.Errorf("keeping %s: %w", repoPath, err)
		return "", err
	}

	at = at.UTC()
	id := newArchiveID(name, at)
	dest := filepath.Join(dir, id)
	meta := ArchiveMeta{
		Source:  repoPath,
		Remotes: remoteURLs(ctx, repoPath),
		Work:    "the whole clone",
		Created: at,
		Clone:   dest,
		Restore: "gitstead archives restore " + id,
	}
	meta.Branch, _ = Git(ctx, repoPath, "symbolic-ref", "-q", "--short", "HEAD")
	work, err := InspectUniqueWork(ctx, repoPath, "")
	switch {
	case err != nil:
		meta.Work += fmt.Sprintf(" (its work couldn't be inspected: %v)", err)
	case work.LostWithClone():
		meta.Work += ", with " + work.String()
	}

	err = pathutil.MkdirAll(dir, 0o700)
	if err != nil {
		err = fmt.Errorf("creating archive dir: %w", err)
		return "", err
	}
	metaPath := dest + ".json"
	err = writeMeta(metaPath, meta)
	if err != nil {
		return "", err
	}
	err = pathutil.Move(repoPath, dest)
	if err != nil {
		var moved *pathutil.MovedError
		if errors.As(err, &moved) {
			return dest, err
		}
		os.Remove(metaPath)
		err = fmt.Errorf("keeping %s: %w", repoPath, err)
		return "", err
	}
	return dest, nil
}

// RemoveWorktree removes the linked worktree at path from source. Unless
// opts.Discard is set it first archives what removal would lose (the working
// tree, index and detached-HEAD commits); branches stay in source, its base.
// On an inspection or archive failure, when opts.Guard refuses it
// (pathutil.ErrProtected), or while git is busy in it or a process is
// working in it (ErrOccupied), the worktree is left in place. The
// worktree's backup refs go with it.
func RemoveWorktree(ctx context.Context, source, path, archiveDir, name string, opts RemoveOptions) (string, error) {
	err := opts.Guard.Check(path)
	if err != nil {
		return "", err
	}
	err = CheckIdle(ctx, path, true)
	if err != nil {
		err = fmt.Errorf("keeping %s: %w", path, err)
		return "", err
	}
	err = CheckUnoccupied(ctx, path)
	if err != nil {
		err = fmt.Errorf("keeping %s: %w", path, err)
		return "", err
	}
	copyID := ReadCopyID(ctx, path)
	var archived string
	if !opts.Discard {
		keeper := Keeper(ctx, path, source)
		ignored, err := ignoredToKeep(ctx, path, keeper, opts.Ignored)
		if err != nil {
			err = fmt.Errorf("keeping %s: %w", path, err)
			return "", err
		}
		aopts := archiveOptions{scope: scopeWorktree, base: keeper, repo: opts.Repo, ignored: ignored, now: opts.Now}
		archived, err = archive(ctx, path, archiveDir, name, aopts)
		if err != nil {
			err = fmt.Errorf("keeping %s: %w", path, err)
			return "", err
		}
	}
	err = WorktreeRemove(ctx, source, path, true)
	if err != nil {
		return archived, err
	}
	deleteCopyBackupRefs(ctx, source, copyID)
	return archived, nil
}

func deleteRefs(ctx context.Context, repoPath, prefix string) {
	out, err := Git(ctx, repoPath, "for-each-ref", "--format=%(refname)", prefix)
	if err != nil || out == "" {
		return
	}
	for _, ref := range strings.Split(out, "\n") {
		_, _ = Git(ctx, repoPath, "update-ref", "-d", ref) // temporary refs; a leftover is harmless
	}
}

// remoteURLs maps the repository's remotes to their URLs, without any
// credential a URL embeds: they are written where anyone reading gitstead's
// output or files can see them.
func remoteURLs(ctx context.Context, repoPath string) map[string]string {
	out, err := Git(ctx, repoPath, "config", "--get-regexp", `^remote\..*\.url$`)
	if err != nil || out == "" {
		return nil
	}
	urls := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		key, url, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		urls[strings.TrimSuffix(strings.TrimPrefix(key, "remote."), ".url")] = repourl.WithoutCredentials(url)
	}
	return urls
}

// newArchiveID names the archive of name made at the UTC time at: unique,
// sortable by time, and usable as a file name.
func newArchiveID(name string, at time.Time) string {
	made := at.Format("20060102T150405.000000000Z")
	id := pathutil.FileName(name) + "-" + made
	return id
}
