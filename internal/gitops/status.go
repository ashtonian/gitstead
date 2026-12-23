package gitops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// RepoStatus describes the working tree state of a repo.
type RepoStatus struct {
	// CurrentBranch is "HEAD" when no branch is checked out.
	CurrentBranch string
	HasStaged     bool
	HasUnstaged   bool
	HasUntracked  bool
	InRebase      bool
	InMerge       bool
	InCherryPick  bool
	// Upstream is the branch's upstream, such as "origin/main", when it has
	// one whose ref exists. Ahead counts the commits HEAD has that it lacks,
	// Behind the reverse.
	Upstream string
	Ahead    int
	Behind   int
}

// ErrNoCommits reports a repository whose branch has no commit yet.
var ErrNoCommits = errors.New("the repository has no commits yet")

// statusArgs asks git for all of a RepoStatus at once. One status reads the
// index once and walks the working tree once, and skips the directories
// git's untracked cache (core.untrackedCache) knows are unchanged, which
// ls-files --others cannot. Untracked files are asked for by name because
// status.showUntrackedFiles can hide them, and renames are left undetected
// because an add and a delete say as much here.
var statusArgs = []string{"status", "--porcelain=v2", "--branch", "--untracked-files=normal", "--no-renames"}

// ScanConcurrency is how many working trees to inspect at once, given the
// configured concurrency. git status spreads a large tree's file checks
// over threads of its own, so more of them than a third of the CPUs only
// contend for the same files' metadata: they finish no sooner and use more
// CPU.
func ScanConcurrency(configured int) int {
	cpus := runtime.GOMAXPROCS(0)
	limit := scanConcurrency(configured, cpus)
	return limit
}

func scanConcurrency(configured, cpus int) int {
	scans := max(cpus/3, 2)
	limit := min(configured, scans)
	limit = max(limit, 1)
	return limit
}

// GetStatus returns the current status of a repo's working tree.
func GetStatus(ctx context.Context, repoPath string) (*RepoStatus, error) {
	out, err := Git(ctx, repoPath, statusArgs...)
	if err != nil {
		return nil, err
	}
	report := parseStatus(out)
	if report.unborn {
		return nil, ErrNoCommits
	}
	rs := report.RepoStatus
	if report.submoduleUntracked && !rs.HasUnstaged {
		// Whether files a submodule doesn't track make this repo modified
		// is git diff's to say: it follows diff.ignoreSubmodules and
		// submodule.<name>.ignore, where status always lists them.
		code := GitExitCode(ctx, repoPath, "diff", "--quiet")
		rs.HasUnstaged = code != 0
	}

	dirs := ResolveGitDirs(ctx, repoPath)
	rebaseMerge := filepath.Join(dirs.GitDir, "rebase-merge")
	rebaseApply := filepath.Join(dirs.GitDir, "rebase-apply")
	rs.InRebase = fileExists(rebaseMerge) || fileExists(rebaseApply)
	mergeHead := filepath.Join(dirs.GitDir, "MERGE_HEAD")
	rs.InMerge = fileExists(mergeHead)
	cherryPickHead := filepath.Join(dirs.GitDir, "CHERRY_PICK_HEAD")
	rs.InCherryPick = fileExists(cherryPickHead)

	return &rs, nil
}

// statusReport is what one git status says.
type statusReport struct {
	RepoStatus
	// unborn is a branch with no commit.
	unborn bool
	// named is the upstream git names, whose ref may be gone; compared says
	// git counted commits against it, which it does only for a ref that
	// exists.
	named    string
	compared bool
	// submoduleUntracked is a submodule whose only change is files it
	// doesn't track.
	submoduleUntracked bool
}

// parseStatus reads the output of git status --porcelain=v2 --branch: "#"
// lines describe the branch, "1" and "2" a changed path, "u" an unmerged
// one and "?" an untracked one. Only the fields before a path are read, so
// a path git had to quote is no concern.
func parseStatus(out string) statusReport {
	var report statusReport
	for line := range strings.SplitSeq(out, "\n") {
		kind, rest, _ := strings.Cut(line, " ")
		switch kind {
		case "#":
			report.branch(rest)
		case "1", "2":
			report.changed(rest)
		case "u":
			report.HasStaged = true
			report.HasUnstaged = true
		case "?":
			report.HasUntracked = true
		}
	}
	if report.compared {
		report.Upstream = report.named
	}
	return report
}

// branch records a branch header, "<name> <value>".
func (r *statusReport) branch(header string) {
	name, value, _ := strings.Cut(header, " ")
	switch name {
	case "branch.oid":
		r.unborn = value == "(initial)"
	case "branch.head":
		r.CurrentBranch = value
		if value == "(detached)" {
			r.CurrentBranch = "HEAD"
		}
	case "branch.upstream":
		r.named = value
	case "branch.ab":
		r.compared = true
		r.Ahead, r.Behind = parseAheadBehind(value)
	}
}

// changed records a changed path from its entry "<XY> <sub> ...": X is the
// change staged, Y the change in the working tree, "." for none, and sub
// says "S..U" for a submodule changed only by files it doesn't track.
func (r *statusReport) changed(entry string) {
	fields := strings.SplitN(entry, " ", 3)
	if len(fields) < 2 || len(fields[0]) != 2 {
		return
	}
	xy := fields[0]
	sub := fields[1]
	if xy[0] != '.' {
		r.HasStaged = true
	}
	if xy[1] == '.' {
		return
	}
	if sub == "S..U" {
		r.submoduleUntracked = true
		return
	}
	r.HasUnstaged = true
}

// parseAheadBehind reads "+<ahead> -<behind>".
func parseAheadBehind(counts string) (ahead, behind int) {
	plus, minus, _ := strings.Cut(counts, " ")
	plus = strings.TrimPrefix(plus, "+")
	minus = strings.TrimPrefix(minus, "-")
	ahead, _ = strconv.Atoi(plus)
	behind, _ = strconv.Atoi(minus)
	return ahead, behind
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
