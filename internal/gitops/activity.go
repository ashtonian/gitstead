package gitops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// NewestReflogEntry is when the newest entry of the reflogs of refs, in the
// repository at repoPath, was written: zero when none of them has an entry,
// as with core.logAllRefUpdates off. refs are what `git log --walk-reflogs`
// takes, such as HEAD, refs/stash and --branches; one that doesn't exist is
// passed over.
func NewestReflogEntry(ctx context.Context, repoPath string, refs ...string) (time.Time, error) {
	args := []string{"log", "--walk-reflogs", "--date=unix", "--format=%gd", "--ignore-missing"}
	args = append(args, refs...)
	cmd := gitCommand(ctx, repoPath, noLazyFetch, args...)
	out, err := runGit(cmd, args)
	if err != nil {
		err = fmt.Errorf("reading the reflogs of %s: %w", repoPath, err)
		return time.Time{}, err
	}
	selectors := strings.Fields(string(out))
	newest, err := latestSelector(selectors)
	if err != nil {
		err = fmt.Errorf("reading the reflogs of %s: %w", repoPath, err)
		return time.Time{}, err
	}
	return newest, nil
}

// NewestCommit is the latest committer date of the commits refs point at,
// in the repository at repoPath: zero when none of them names a commit, as
// on an unborn branch. refs are what `git log --no-walk` takes, such as
// HEAD, refs/stash and --branches; one that doesn't exist is passed over.
// A branch moves only by work in the repository, at or after its commit's
// date, so the date bounds that work from below where its reflog has been
// expired or was never written.
func NewestCommit(ctx context.Context, repoPath string, refs ...string) (time.Time, error) {
	args := []string{"log", "--no-walk", "--format=%ct", "--ignore-missing"}
	args = append(args, refs...)
	cmd := gitCommand(ctx, repoPath, noLazyFetch, args...)
	out, err := runGit(cmd, args)
	if err != nil {
		err = fmt.Errorf("reading the commits of %s: %w", repoPath, err)
		return time.Time{}, err
	}
	dates := strings.Fields(string(out))
	var newest time.Time
	for _, field := range dates {
		seconds, parseErr := strconv.ParseInt(field, 10, 64)
		if parseErr != nil {
			err = fmt.Errorf("reading the commits of %s: unexpected committer date %q", repoPath, field)
			return time.Time{}, err
		}
		at := time.Unix(seconds, 0)
		if at.After(newest) {
			newest = at
		}
	}
	return newest, nil
}

// latestSelector is the latest time among reflog selectors,
// <ref>@{<unix time>}. Entries come in the order they were written, which a
// clock set back or a committer date given doesn't keep in time order, so
// every one is read.
func latestSelector(selectors []string) (time.Time, error) {
	var latest time.Time
	for _, selector := range selectors {
		at, err := reflogTime(selector)
		if err != nil {
			return time.Time{}, err
		}
		if at.After(latest) {
			latest = at
		}
	}
	return latest, nil
}

// reflogTime is the time in a reflog selector, <ref>@{<unix time>}.
func reflogTime(selector string) (time.Time, error) {
	start := strings.LastIndex(selector, "@{")
	if start < 0 || !strings.HasSuffix(selector, "}") {
		err := fmt.Errorf("unexpected reflog selector %q", selector)
		return time.Time{}, err
	}
	digits := selector[start+2 : len(selector)-1]
	seconds, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		err = fmt.Errorf("unexpected reflog selector %q", selector)
		return time.Time{}, err
	}
	at := time.Unix(seconds, 0)
	return at, nil
}

// NewestChange is the latest modification time of the files git status
// reports changed or untracked in the working tree whose top is repoPath --
// ignored files aside -- and zero when it reports none, or only files
// deleted. The index's own time is no sign of work: git status rewrites it.
func NewestChange(ctx context.Context, repoPath string) (time.Time, error) {
	status, err := GitOutput(ctx, repoPath, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		err = fmt.Errorf("reading status of %s: %w", repoPath, err)
		return time.Time{}, err
	}
	entries := statusEntries(status)
	var newest time.Time
	for _, e := range entries {
		path := filepath.Join(repoPath, filepath.FromSlash(e.path))
		info, statErr := os.Lstat(path)
		if errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		if statErr != nil {
			err = fmt.Errorf("reading the changes in %s: %w", repoPath, statErr)
			return time.Time{}, err
		}
		modified := info.ModTime()
		if modified.After(newest) {
			newest = modified
		}
	}
	return newest, nil
}
