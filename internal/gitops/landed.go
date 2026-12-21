package gitops

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

// maxTrialMerges bounds the merges one branch costs. Where a branch landed
// is nearly always among the first few commits tried; the bound is for a
// branch that hasn't, in files every commit on its base changes.
const maxTrialMerges = 100

// Landed reports whether base has the work of every commit revs reach that
// isn't pushed (see pushed; keeper is InspectUniqueWork's). A pull request
// merged by squash or rebase puts its changes on base in new commits; once its
// branch is deleted from the remote, the original commits look as if they had
// never been pushed.
//
// A branch's work has landed when merging the branch into some commit on
// base's first-parent line changes nothing there: that commit has every
// change the branch makes. Asking each commit rather than only base's tip
// finds work whose lines base has changed again since.
//
// Each commit revs name is asked about by itself, though another is built on
// it: a branch or tag left on an earlier commit may keep what later ones
// took out again. What no name points at is what its branch made of it.
//
// What can't be shown to have landed hasn't: a branch whose changes cancel
// out, one merged with conflicts resolved on the way or by a merge driver,
// one that shares no history with base, one not found in maxTrialMerges. It
// needs git 2.39 (merge-tree --stdin).
func Landed(ctx context.Context, repoPath, keeper, base string, revs []string) (bool, error) {
	tips, err := unpushedTips(ctx, repoPath, keeper, base, revs)
	if err != nil {
		return false, err
	}
	// One tip that hasn't landed settles it, and one with nowhere to have
	// landed takes no merge to tell, so every tip is asked that first.
	candidates := make([][]string, 0, len(tips))
	for _, tip := range tips {
		commits, err := landingCandidates(ctx, repoPath, base, tip)
		if err != nil {
			err = fmt.Errorf("looking for %s's work in %s: %w", tip, base, err)
			return false, err
		}
		if len(commits) == 0 {
			return false, nil
		}
		candidates = append(candidates, commits)
	}
	for i, tip := range tips {
		landed, err := landedIn(ctx, repoPath, candidates[i], tip)
		if err != nil {
			err = fmt.Errorf("merging %s into %s's commits: %w", tip, base, err)
			return false, err
		}
		if !landed {
			return false, nil
		}
	}
	return true, nil
}

// unpushedTips returns the commits revs name that aren't pushed, nor on base
// when that is a branch of a remote: a copy can start from one that isn't
// origin's. Every other commit revs reach is one of them or under one. A base
// that is a local branch may be the agent's own, so it vouches for nothing.
func unpushedTips(ctx context.Context, repoPath, keeper, base string, revs []string) ([]string, error) {
	onRemote, err := remoteBranch(ctx, repoPath, base)
	if err != nil {
		return nil, err
	}
	safe, err := pushed(ctx, repoPath, keeper)
	if err != nil {
		return nil, err
	}
	var landing []string
	if onRemote != "" {
		landing = []string{onRemote}
	}
	out, err := safe.revList(ctx, repoPath, revs, landing)
	if err != nil || out == "" {
		return nil, err
	}
	unpushed := map[string]bool{}
	for _, commit := range strings.Fields(out) {
		unpushed[commit] = true
	}
	args := append([]string{"rev-list", "--no-walk=unsorted"}, revs...)
	out, err = Git(ctx, repoPath, args...)
	if err != nil {
		return nil, err
	}
	named := strings.Fields(out)
	pushedOrBase := func(commit string) bool {
		drop := !unpushed[commit]
		return drop
	}
	tips := slices.DeleteFunc(named, pushedOrBase)
	return tips, nil
}

// landedIn reports whether one of commits has every change tip makes.
func landedIn(ctx context.Context, repoPath string, commits []string, tip string) (bool, error) {
	merger, err := newTrialMerger(ctx, repoPath)
	if err != nil {
		return false, err
	}
	defer merger.Close()
	landed, err := merger.anyAddsNothing(ctx, commits, tip)
	return landed, err
}

// landingCandidates returns up to maxTrialMerges commits on base's
// first-parent line since tip forked from it that could have all of tip's
// changes: those where no file tip changes is still as it was at the fork.
// It costs one walk of the history, where a trial merge of every commit
// would cost one merge each.
//
// They come likeliest first: oldest first from when tip was written, so a
// branch is found where it landed however far base has moved on since, then
// the earlier ones, latest first, for a tip written again after it landed.
func landingCandidates(ctx context.Context, repoPath, base, tip string) ([]string, error) {
	fork, err := Git(ctx, repoPath, "merge-base", tip, base)
	if exitedWith(err, 1) {
		return nil, nil // no history in common
	}
	if err != nil {
		return nil, err
	}
	out, err := GitOutput(ctx, repoPath, "diff-tree", "-r", "-z", "--raw", "--no-renames", "--no-abbrev", fork, tip)
	if err != nil {
		return nil, err
	}
	atFork := map[string]fileVersion{}
	walk := bytes.NewBufferString(base + "\n^" + fork + "\n--\n")
	for _, change := range parseRawDiff(out) {
		if strings.ContainsAny(change.path, "\r\n") {
			return nil, nil // rev-list reads a path per line, so it can't be asked about
		}
		atFork[change.path] = change.before
		walk.WriteString(change.path + "\n")
	}
	if len(atFork) == 0 {
		return nil, nil
	}
	written, err := writtenAt(ctx, repoPath, tip)
	if err != nil {
		return nil, err
	}
	listed, err := gitWithStdin(ctx, repoPath, nil, walk.Bytes(),
		"--literal-pathspecs", "rev-list", "--first-parent", "--reverse", "--timestamp", "--stdin")
	if err != nil || listed == "" {
		return nil, err
	}
	var commits strings.Builder
	before := map[string]bool{} // commits made before tip was written
	for line := range strings.Lines(listed) {
		stamp, commit, _ := strings.Cut(strings.TrimSpace(line), " ")
		made, err := strconv.ParseInt(stamp, 10, 64)
		if err != nil {
			err = fmt.Errorf("git rev-list --timestamp: unexpected output %q", line)
			return nil, err
		}
		before[commit] = made < written
		commits.WriteString(commit + "\n")
	}
	args := []string{"diff-tree", "--stdin", "-r", "-z", "--raw", "--no-renames", "--no-abbrev", "--diff-merges=first-parent"}
	cmd := gitCommand(ctx, repoPath, nil, args...)
	cmd.Stdin = strings.NewReader(commits.String())
	out, err = runGit(cmd, args)
	if err != nil {
		return nil, err
	}

	untouched := map[string]bool{}
	for path := range atFork {
		untouched[path] = true
	}
	var candidates, earlier []string
	changes := parseRawDiff(out)
	for i, change := range changes {
		original, ours := atFork[change.path]
		switch {
		case !ours:
		case change.after == original:
			untouched[change.path] = true
		default:
			delete(untouched, change.path)
		}
		lastOfCommit := i+1 == len(changes) || changes[i+1].commit != change.commit
		switch {
		case !lastOfCommit || len(untouched) > 0:
		case before[change.commit]:
			earlier = append(earlier, change.commit)
		default:
			candidates = append(candidates, change.commit)
		}
	}
	slices.Reverse(earlier)
	candidates = append(candidates, earlier...)
	candidates = candidates[:min(len(candidates), maxTrialMerges)]
	return candidates, nil
}

// writtenAt returns when commit's change was first made, in Unix seconds:
// its author date, which amending or rebasing it keeps.
func writtenAt(ctx context.Context, repoPath, commit string) (int64, error) {
	stamp, err := Git(ctx, repoPath, "rev-list", "--no-commit-header", "--format=%at", "--max-count=1", commit)
	if err != nil {
		return 0, err
	}
	written, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil {
		err = fmt.Errorf("reading %s's author date: unexpected output %q", commit, stamp)
		return 0, err
	}
	return written, nil
}

// fileVersion is a file's mode and object at one commit.
type fileVersion struct{ mode, object string }

// fileChange is one entry of a raw diff.
type fileChange struct {
	commit        string // the commit, in a diff of several; "" otherwise
	path          string
	before, after fileVersion
}

// parseRawDiff reads `git diff-tree --raw -z --no-renames` output: per
// change, ":<mode> <mode> <object> <object> <status>" and the path, each
// ended by a NUL, with a commit's id ahead of its changes under --stdin.
func parseRawDiff(out []byte) []fileChange {
	var changes []fileChange
	var commit string
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	for i := 0; i < len(fields); i++ {
		header, isChange := strings.CutPrefix(fields[i], ":")
		if !isChange {
			commit = strings.TrimSpace(fields[i])
			continue
		}
		parts := strings.Fields(header)
		if len(parts) < 5 || i+1 == len(fields) {
			continue
		}
		i++
		changes = append(changes, fileChange{
			commit: commit,
			path:   fields[i],
			before: fileVersion{mode: parts[0], object: parts[2]},
			after:  fileVersion{mode: parts[1], object: parts[3]},
		})
	}
	return changes
}

// trialMerger merges commits of a repository without writing to it: what a
// merge makes goes to a directory of its own, removed by Close.
type trialMerger struct {
	repoPath string
	objects  string
	env      []string
	// config has every merge driver report a conflict. A driver decides for
	// itself what a merge keeps -- union, both sides; a common "ours", only
	// base's -- so one that leaves base as it is says nothing about whether
	// base has the branch's change; and it is a command, which a look at a
	// repository has no business running.
	config []string
}

func newTrialMerger(ctx context.Context, repoPath string) (*trialMerger, error) {
	shared, err := Git(ctx, repoPath, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return nil, err
	}
	config, err := withoutMergeDrivers(ctx, repoPath)
	if err != nil {
		return nil, err
	}
	objects, err := os.MkdirTemp("", "gitstead-landed-")
	if err != nil {
		err = fmt.Errorf("making a directory for trial merges: %w", err)
		return nil, err
	}
	env := []string{
		"GIT_OBJECT_DIRECTORY=" + objects,
		// Quoted as git quotes, so the path may hold the list separator.
		`GIT_ALTERNATE_OBJECT_DIRECTORIES="` + cQuote.Replace(shared) + `"`,
	}
	merger := &trialMerger{repoPath: repoPath, objects: objects, env: env, config: config}
	return merger, nil
}

// cQuote escapes what git's C-style quoting gives a meaning of its own.
var cQuote = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// withoutMergeDrivers returns the git arguments under which each merge
// driver the repository could use, configured or git's own union, conflicts
// on every file it is given.
func withoutMergeDrivers(ctx context.Context, repoPath string) ([]string, error) {
	out, err := GitOutput(ctx, repoPath, "config", "--null", "--name-only", "--get-regexp", `^merge\..*\.driver$`)
	if err != nil && !exitedWith(err, 1) { // 1: none is configured
		return nil, err
	}
	config := []string{"-c", "merge.default=text", "-c", "merge.renormalize=false", "-c", "merge.union.driver=false"}
	for key := range strings.SplitSeq(string(out), "\x00") {
		if strings.Contains(key, "=") {
			err = fmt.Errorf("git can't be told to leave out the merge driver %s", key)
			return nil, err
		}
		if key != "" {
			config = append(config, "-c", key+"=false")
		}
	}
	return config, nil
}

func (m *trialMerger) Close() { os.RemoveAll(m.objects) }

// anyAddsNothing reports whether merging tip into one of commits is clean and
// leaves that commit's files as they are. One git process makes the merges,
// in order, and is stopped at the first that does: a process per merge would
// cost more than most merges do.
func (m *trialMerger) anyAddsNothing(ctx context.Context, commits []string, tip string) (bool, error) {
	trees, err := treesOf(ctx, m.repoPath, commits)
	if err != nil {
		return false, err
	}
	var input strings.Builder
	for _, commit := range commits {
		input.WriteString(commit + " " + tip + "\n")
	}
	mergeCtx, stop := context.WithCancel(ctx)
	defer stop()
	args := append(slices.Clone(m.config), "merge-tree", "--write-tree", "--stdin", "--name-only", "--no-messages")
	cmd := gitCommand(mergeCtx, m.repoPath, m.env, args...)
	// All of it at once: git before 2.49 holds its answers until its input ends.
	cmd.Stdin = strings.NewReader(input.String())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		err = fmt.Errorf("git merge-tree --stdin: %w", err)
		return false, err
	}
	err = cmd.Start()
	if err != nil {
		err = fmt.Errorf("git merge-tree --stdin: %w", err)
		return false, err
	}
	answers := bufio.NewReader(stdout)
	found := false
	var readErr error
	for i := range commits {
		clean, merged, err := readMergeResult(answers)
		if err != nil {
			readErr = err
			break
		}
		if clean && merged == trees[i] {
			found = true
			stop() // the merges after it can't change the answer
			break
		}
	}
	waitErr := cmd.Wait()
	if found {
		return true, nil
	}
	if waitErr != nil {
		err = fmt.Errorf("git merge-tree --stdin: %w\n%s", waitErr, strings.TrimSpace(stderr.String()))
		return false, err
	}
	if readErr != nil {
		err = fmt.Errorf("git merge-tree --stdin: %w", readErr)
		return false, err
	}
	return false, nil
}

// treesOf returns the tree of each of commits, in their order.
func treesOf(ctx context.Context, repoPath string, commits []string) ([]string, error) {
	args := []string{"rev-parse"}
	for _, commit := range commits {
		args = append(args, commit+"^{tree}")
	}
	out, err := Git(ctx, repoPath, args...)
	if err != nil {
		return nil, err
	}
	trees := strings.Fields(out)
	if len(trees) != len(commits) {
		err = fmt.Errorf("git rev-parse: %d trees for %d commits", len(trees), len(commits))
		return nil, err
	}
	return trees, nil
}

// readMergeResult reads one merge's answer from git merge-tree --stdin
// --name-only --no-messages: its status (1 clean, 0 conflicted) and tree,
// then the paths in conflict, each ended by a NUL, and a NUL ending it.
func readMergeResult(r *bufio.Reader) (bool, string, error) {
	status, err := readNULField(r)
	if err != nil {
		return false, "", err
	}
	if status != "0" && status != "1" {
		err = fmt.Errorf("unexpected merge status %q", status)
		return false, "", err
	}
	tree, err := readNULField(r)
	if err != nil {
		return false, "", err
	}
	for {
		path, err := readNULField(r)
		if err != nil {
			return false, "", err
		}
		if path == "" {
			break
		}
	}
	clean := status == "1"
	return clean, tree, nil
}

// readNULField reads up to and through the next NUL, and returns what came
// before it.
func readNULField(r *bufio.Reader) (string, error) {
	field, err := r.ReadString(0)
	if err != nil {
		return "", err
	}
	value := strings.TrimSuffix(field, "\x00")
	return value, nil
}

// exitedWith reports whether err is a command's exit with the given status.
func exitedWith(err error, status int) bool {
	var exit *exec.ExitError
	exited := errors.As(err, &exit) && exit.ExitCode() == status
	return exited
}
