package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/reconcile"
)

// ErrUnknownSource reports a copy whose repo gitstead doesn't track and whose
// source can't be read from disk.
var ErrUnknownSource = errors.New("its repo isn't tracked, so gitstead doesn't know what to make it from")

// CreateCopy makes copy c at its path from its source, by isolation: a
// linked worktree, or a clone taking its objects from the source. It checks
// out as much of the repo as the repo's clone config asks for, and carries in
// the ignored files c.Ignored names. A copy whose submodules can't all be
// checked out, or that can't be given those files, is made otherwise, and a
// *gitops.SubmoduleError or *gitops.CarryError says so.
func CreateCopy(ctx context.Context, isolation, baseRef string, c Copy) error {
	if c.Source == "" {
		return ErrUnknownSource
	}
	if !gitops.HasGitDir(c.Source) {
		err := fmt.Errorf("the repo's clone at %s is missing; gitstead sync clones it again", c.Source)
		return err
	}
	opts := reconcile.CloneOptions(c.SSHKey, c.Clone)
	var made error
	switch isolation {
	case config.IsolationWorktree:
		// A worktree deleted by hand stays registered and blocks its path.
		_ = gitops.WorktreePrune(ctx, c.Source)
		made = gitops.AddWorktree(ctx, c.Source, c.Path, c.Branch, baseRef, opts)
	case config.IsolationClone, config.IsolationReferenceClone:
		made = gitops.CloneFromSource(ctx, c.Source, c.Path, c.URL, c.Branch, baseRef, isolation == config.IsolationReferenceClone, opts)
	default:
		err := fmt.Errorf("isolation %s makes no copies", isolation)
		return err
	}
	var submodules *gitops.SubmoduleError
	if made != nil && !errors.As(made, &submodules) {
		return made
	}
	_, err := gitops.CopyID(ctx, c.Path)
	if err != nil {
		return err
	}
	_, err = gitops.CarryIgnored(ctx, c.Source, c.Path, reconcile.IgnoredRules(c.Ignored))
	err = errors.Join(made, err)
	return err
}

// InspectIgnored lists the ignored files of copy c, which removing it
// deletes, and which of them an archive keeps. A copy missing from disk has
// none.
func InspectIgnored(ctx context.Context, c Copy) (gitops.IgnoredFiles, error) {
	if !exists(c.Path) {
		return gitops.IgnoredFiles{}, nil
	}
	found, err := gitops.InspectIgnored(ctx, c.Path, KeeperOf(ctx, c), reconcile.IgnoredRules(c.Ignored))
	return found, err
}

// SourceOf returns where copy c's repo is: its tracked clone, else what the
// copy on disk says it was made from.
func SourceOf(ctx context.Context, c Copy) string {
	if c.Source != "" {
		return c.Source
	}
	source := gitops.Source(ctx, c.Path)
	return source
}

// KeeperOf returns the repo that keeps its own history once copy c is gone:
// its source, unless that is missing or is the copy itself, as when a tracked
// clone was adopted as one. "" when there is none.
func KeeperOf(ctx context.Context, c Copy) string {
	keeper := gitops.Keeper(ctx, c.Path, SourceOf(ctx, c))
	return keeper
}

// UniqueWorkOf reports the work removing copy c would lose: a worktree's
// working tree and detached commits (its branch stays in the repo), all of a
// clone's unique work. A copy missing from disk has none.
func UniqueWorkOf(ctx context.Context, isolation string, c Copy) (work gitops.UniqueWork, lost bool, err error) {
	_, statErr := os.Lstat(c.Path)
	if errors.Is(statErr, fs.ErrNotExist) {
		return work, false, nil
	}
	work, err = gitops.InspectUniqueWork(ctx, c.Path, KeeperOf(ctx, c))
	if err != nil {
		return work, false, err
	}
	lost = work.LostWithClone()
	if isolation == config.IsolationWorktree {
		lost = work.LostWithWorktree()
	}
	return work, lost, nil
}

// UnfinishedWork is UniqueWorkOf without the commits whose work the copy's
// base already has, merged there as other commits (gitops.Landed): what
// still needs someone. lost is whether there is any. Removing the copy
// archives those commits all the same.
func (s *Spec) UnfinishedWork(ctx context.Context, l Located) (work gitops.UniqueWork, lost bool, err error) {
	work, lost, err = UniqueWorkOf(ctx, s.Isolation, l.Copy)
	if err != nil || !lost {
		return work, lost, err
	}
	rest, lost := s.besidesCommits(work)
	if lost {
		return work, true, nil
	}
	revs := gitops.LocalWork()
	if s.Isolation == config.IsolationWorktree {
		// The repo keeps the branches of a worktree that is removed.
		revs = []string{"HEAD"}
	}
	landed, err := s.landed(ctx, l, revs)
	if err != nil || !landed {
		return work, true, err
	}
	return rest, false, nil
}

// besidesCommits is work without its commits, and whether removing the copy
// would still lose some of it.
func (s *Spec) besidesCommits(work gitops.UniqueWork) (rest gitops.UniqueWork, lost bool) {
	rest = work
	rest.UnpushedCommits, rest.DetachedCommits, rest.OtherRefCommits = 0, 0, 0
	lost = rest.LostWithClone()
	if s.Isolation == config.IsolationWorktree {
		lost = rest.LostWithWorktree()
	}
	return rest, lost
}

// UnfinishedOnBranch counts the commits only copy l's agent branch has
// (gitops.CommitsOnlyOn): none when the copy's base has their work.
func (s *Spec) UnfinishedOnBranch(ctx context.Context, l Located) (int, error) {
	only, err := gitops.CommitsOnlyOn(ctx, l.Path, KeeperOf(ctx, l.Copy), l.Branch)
	if err != nil || only == 0 {
		return only, err
	}
	landed, err := s.landed(ctx, l, []string{"refs/heads/" + l.Branch})
	if err != nil {
		return only, err
	}
	if landed {
		return 0, nil
	}
	return only, nil
}

// landed reports whether copy l's base has the work of every commit revs
// reach that no remote does.
func (s *Spec) landed(ctx context.Context, l Located, revs []string) (bool, error) {
	base := s.Base(ctx, l)
	if base == "" {
		return false, nil
	}
	landed, err := gitops.Landed(ctx, l.Path, KeeperOf(ctx, l.Copy), base, revs)
	return landed, err
}

// Removal is how RemoveCopy removes a copy.
type Removal struct {
	// ArchiveDir receives the work removal would lose, as a git bundle
	// named Name.
	ArchiveDir string
	Name       string
	// Discard deletes that work instead of saving it.
	Discard bool
	// Guard refuses a copy whose folder is, or holds, one gitstead keeps.
	Guard pathutil.Guard
	// Now names and dates the archive.
	Now func() time.Time
}

// RemoveCopy deletes copy c from disk: a worktree from its repo, where its
// branch stays, or a whole clone. Unless how.Discard is set, work removal
// would lose is saved first, with the ignored files c.Ignored keeps, and on
// any failure the copy is left in place.
// It returns the archive path, or "" when nothing needed saving.
func RemoveCopy(ctx context.Context, isolation string, c Copy, how Removal) (string, error) {
	_, statErr := os.Lstat(c.Path)
	if errors.Is(statErr, fs.ErrNotExist) {
		if isolation == config.IsolationWorktree && c.Source != "" {
			_ = gitops.WorktreePrune(ctx, c.Source) // forget a deleted worktree
		}
		return "", nil
	}
	if !gitops.HasGitDir(c.Path) {
		err := fmt.Errorf("%s is not a git working copy; left in place", c.Path)
		return "", err
	}
	rules := reconcile.IgnoredRules(c.Ignored)
	opts := gitops.RemoveOptions{Discard: how.Discard, Repo: c.Repo, Guard: how.Guard, Ignored: rules, Now: how.Now}
	if isolation == config.IsolationWorktree {
		source := SourceOf(ctx, c)
		if source == "" {
			err := fmt.Errorf("%s: %w", c.Path, ErrUnknownSource)
			return "", err
		}
		archived, err := gitops.RemoveWorktree(ctx, source, c.Path, how.ArchiveDir, how.Name, opts)
		return archived, err
	}
	// The repo the copy was made from keeps what the copy shares with its
	// remotes, so its bundle needn't hold that again.
	opts.Base = KeeperOf(ctx, c)
	archived, err := gitops.RemoveClone(ctx, c.Path, how.ArchiveDir, how.Name, opts)
	return archived, err
}

// MoveCopy moves copy c to dest: with `git worktree move` for a worktree, so
// its repo follows, or a rename for a clone.
func MoveCopy(ctx context.Context, isolation string, c Copy, dest string) error {
	if exists(dest) {
		err := fmt.Errorf("cannot move %s: %s already exists", c.Path, dest)
		return err
	}
	err := os.MkdirAll(filepath.Dir(dest), 0o755)
	if err != nil {
		return err
	}
	if isolation == config.IsolationWorktree {
		source := SourceOf(ctx, c)
		if source == "" {
			err = fmt.Errorf("%s: %w", c.Path, ErrUnknownSource)
			return err
		}
		err = gitops.WorktreeMove(ctx, source, c.Path, dest)
		return err
	}
	err = os.Rename(c.Path, dest)
	return err
}
