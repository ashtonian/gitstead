package gitops

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// RestoreArchive makes dest a clone holding what the archive at path -- its
// bundle or its description -- saved: branches, tags and other refs, stashes,
// HEAD, and the index, working tree and untracked files it had, with its Git
// LFS objects, the ignored files it keeps and its submodules' archives in
// their places. A complete bundle
// restores on its own. Any other archive is restored into a clone of base --
// by default the one it records -- or of its origin remote when the base is
// gone. dest must not exist, or be an empty directory. The clone is built
// beside dest and published as clones are, so a failed restore leaves
// nothing there, and whatever appears at dest meanwhile is kept.
func RestoreArchive(ctx context.Context, path, dest, base string) error {
	meta, id, err := ReadArchive(path)
	if err != nil {
		err = fmt.Errorf("reading archive %s: %w", path, err)
		return err
	}
	if meta.Clone != "" {
		err = fmt.Errorf("archive %s is a whole clone, at %s: move it back instead", id, meta.Clone)
		return err
	}
	if !filepath.IsAbs(dest) {
		err = fmt.Errorf("restoring %s: %q is not an absolute path", id, dest)
		return err
	}
	err = os.MkdirAll(filepath.Dir(dest), 0o755)
	if err != nil {
		return err
	}
	err = staged(dest, func(staging string) error {
		err = restoreArchiveInto(ctx, meta, id, staging, base)
		return err
	})
	if err != nil {
		err = fmt.Errorf("restoring %s: %w", id, err)
		return err
	}
	return nil
}

// restoreArchiveInto restores archive id, described by meta, into the empty
// directory dest.
func restoreArchiveInto(ctx context.Context, meta ArchiveMeta, id, dest, base string) error {
	if meta.Complete {
		_, err := Git(ctx, dest, "init", "-q")
		if err != nil {
			return err
		}
		if len(meta.Shallow) > 0 {
			commits := strings.Join(meta.Shallow, "\n") + "\n"
			err = os.WriteFile(filepath.Join(dest, ".git", shallowFile), []byte(commits), 0o644)
			if err != nil {
				return err
			}
		}
	} else {
		source := meta.Base
		if base != "" {
			source = base
		}
		if source == "" || !HasGitDir(source) {
			source = meta.Remotes["origin"]
		}
		if source == "" {
			err := fmt.Errorf("it leans on the history of %s, which is gone, and records no origin to clone instead", meta.Base)
			return err
		}
		_, err := Git(ctx, filepath.Dir(dest), "clone", "-q", "--no-checkout", source, dest)
		if err != nil {
			err = fmt.Errorf("cloning %s, which holds the history it leans on: %w", source, err)
			return err
		}
	}
	if meta.Bundle != "" {
		_, err := Git(ctx, dest, "fetch", "-q", "--update-head-ok", meta.Bundle, "+refs/*:refs/*")
		if err != nil {
			err = fmt.Errorf("fetching its bundle: %w", err)
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(meta.Remotes)) {
		verb := "add"
		code := GitExitCode(ctx, dest, "remote", "get-url", name)
		if code == 0 {
			verb = "set-url"
		}
		_, err := Git(ctx, dest, "remote", verb, name, meta.Remotes[name])
		if err != nil {
			err = fmt.Errorf("remote %s: %w", name, err)
			return err
		}
	}
	// Before checking anything out: a checkout looks for LFS objects locally
	// first.
	if meta.LFS != "" {
		err := linkTree(meta.LFS, filepath.Join(dest, ".git", "lfs", "objects"))
		if err != nil {
			err = fmt.Errorf("its LFS objects: %w", err)
			return err
		}
	}

	refs := archiveRefPrefix + id + "/"
	err := fetchHead(ctx, dest, meta)
	if err != nil {
		return err
	}
	err = restoreHead(ctx, dest, meta)
	if err != nil {
		return err
	}
	// The snapshot is applied as a backup's is: with git stash apply, or
	// tree by tree on an unborn branch, where git stash can't.
	snapshot, err := Git(ctx, dest, "rev-parse", "--verify", "-q", refs+"worktree")
	if err == nil {
		err = applySnapshot(ctx, dest, snapshot)
		if err != nil {
			err = fmt.Errorf("its working tree: %w", err)
			return err
		}
	}
	err = restoreStashes(ctx, dest, refs)
	if err != nil {
		return err
	}
	deleteRefs(ctx, dest, refs)

	for _, sub := range slices.Sorted(maps.Keys(meta.Submodules)) {
		err = RestoreArchive(ctx, meta.Submodules[sub], filepath.Join(dest, sub), "")
		if err != nil {
			err = fmt.Errorf("submodule %s: %w", sub, err)
			return err
		}
	}
	if meta.Ignored != "" {
		err = restoreIgnored(ctx, meta.Ignored, dest)
		if err != nil {
			err = fmt.Errorf("its ignored files, kept in %s: %w", meta.Ignored, err)
			return err
		}
	}
	return nil
}

// fetchHead brings into dest the commit the archived repository's HEAD was
// at when neither its bundle nor the clone dest was made from has it: an
// archive with no bundle, because every commit was pushed, relies on origin
// for those its base never fetched.
func fetchHead(ctx context.Context, dest string, meta ArchiveMeta) error {
	if meta.Head == "" || commitOf(ctx, dest, meta.Head) != "" {
		return nil
	}
	if meta.Remotes["origin"] == "" {
		err := fmt.Errorf("it was at commit %s, which its base no longer has, and records no origin to fetch it from%s", meta.Head, keptAt(meta))
		return err
	}
	_, err := Git(ctx, dest, "fetch", "--quiet", "origin", meta.Head)
	if err != nil {
		err = fmt.Errorf("fetching commit %s, which it was at, from origin%s: %w", meta.Head, keptAt(meta), err)
		return err
	}
	return nil
}

// keptAt says where an archive's ignored files are, for whoever can't have
// the rest of it back.
func keptAt(meta ArchiveMeta) string {
	if meta.Ignored == "" {
		return ""
	}
	where := " (the ignored files it keeps are in " + meta.Ignored + ")"
	return where
}

// restoreHead points dest's HEAD where the archived repository's was -- its
// branch, or the commit it was detached at -- and checks it out.
func restoreHead(ctx context.Context, dest string, meta ArchiveMeta) error {
	if meta.Branch != "" {
		branch := "refs/heads/" + meta.Branch
		// A bundle leaves out a branch whose commits its base has, and the
		// clone of base has the branch where base does.
		if meta.Head != "" {
			_, err := Git(ctx, dest, "update-ref", branch, meta.Head)
			if err != nil {
				err = fmt.Errorf("branch %s: %w", meta.Branch, err)
				return err
			}
		}
		_, err := Git(ctx, dest, "symbolic-ref", "HEAD", branch)
		if err != nil {
			err = fmt.Errorf("branch %s: %w", meta.Branch, err)
			return err
		}
	} else if meta.Head != "" {
		_, err := Git(ctx, dest, "update-ref", "--no-deref", "HEAD", meta.Head)
		if err != nil {
			err = fmt.Errorf("HEAD: %w", err)
			return err
		}
	}
	code := GitExitCode(ctx, dest, "rev-parse", "--verify", "-q", "HEAD")
	if code != 0 {
		return nil // an unborn branch: nothing to check out
	}
	_, err := Git(ctx, dest, "reset", "-q", "--hard")
	if err != nil {
		err = fmt.Errorf("checking out HEAD: %w", err)
		return err
	}
	return nil
}

// restoreStashes rebuilds dest's stash list from the archive's stash-<n>
// refs under refs, stash@{0} last so it stays the newest.
func restoreStashes(ctx context.Context, dest, refs string) error {
	var stashes []string
	for i := 0; ; i++ {
		oid, err := Git(ctx, dest, "rev-parse", "--verify", "-q", refs+"stash-"+strconv.Itoa(i))
		if err != nil {
			break
		}
		stashes = append(stashes, oid)
	}
	if len(stashes) == 0 {
		return nil
	}
	// The bundle's refs/stash has no reflog: it is rebuilt entry by entry.
	_, err := Git(ctx, dest, "update-ref", "-d", "refs/stash")
	if err != nil {
		err = fmt.Errorf("stashes: %w", err)
		return err
	}
	for i := len(stashes) - 1; i >= 0; i-- {
		message, err := Git(ctx, dest, "log", "-1", "--format=%s", stashes[i])
		if err != nil {
			err = fmt.Errorf("stash %d: %w", i, err)
			return err
		}
		message = strings.TrimSpace(message)
		_, err = Git(ctx, dest, "stash", "store", "-q", "-m", message, stashes[i])
		if err != nil {
			err = fmt.Errorf("stash %d: %w", i, err)
			return err
		}
	}
	return nil
}
