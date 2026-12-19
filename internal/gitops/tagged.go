package gitops

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// maxLFSPointer is the size in bytes a Git LFS pointer file stays under.
const maxLFSPointer = 1024

var lfsPointerID = regexp.MustCompile(`(?m)^oid sha256:([0-9a-f]{64})$`)

// keptTags returns commits of the repository at repoPath that cover, with
// their ancestors, what keeper, the repo it was made from, keeps by its tags
// beyond safe. A clone starts with every tag of that repo, and git doesn't tell
// those from tags made in it since, so keeper is asked. It can also have
// fetched a tag from the clone, so none counts unless keeper has all that the
// clone has of them: every ancestor, file, tag message and LFS object. None
// does either where git prunes keeper's tags: the next fetch can delete them.
func keptTags(ctx context.Context, keeper, repoPath string, safe elsewhere) ([]string, error) {
	if keeper == "" {
		return nil, nil
	}
	revs := append([]string{"--parents"}, LocalWork()...)
	out, err := safe.revList(ctx, repoPath, revs, nil)
	if err != nil || out == "" {
		return nil, err
	}
	if !outlives(ctx, keeper, repoPath) {
		return nil, nil
	}
	pruned, err := prunesTags(ctx, keeper)
	if err != nil || pruned {
		return nil, err
	}
	var commits []string
	parents := make(map[string][]string)
	for _, line := range strings.Split(out, "\n") {
		named := strings.Fields(line)
		commits = append(commits, named[0])
		parents[named[0]] = named[1:]
	}
	tagged, err := reachedFrom(ctx, keeper, "--tags", commits)
	if err != nil {
		err = fmt.Errorf("looking for commits of %s under the tags of %s: %w", repoPath, keeper, err)
		return nil, err
	}
	tips := wholeTips(tagged, parents)
	if len(tips) == 0 {
		return nil, nil
	}
	own := make(map[string]bool, len(commits))
	for _, commit := range commits {
		own[commit] = true
	}
	for _, commit := range tagged {
		delete(own, commit)
	}
	messages, err := tagObjects(ctx, repoPath, own)
	if err != nil {
		return nil, err
	}
	kept, err := tagObjects(ctx, keeper, nil)
	if err != nil {
		return nil, err
	}
	named := make(map[string]bool, len(kept))
	for _, object := range kept {
		named[object] = true
	}
	for _, object := range messages {
		if !named[object] {
			return nil, nil // keeper may have it still, but no tag keeps it there
		}
	}
	whole, err := hasContentOf(ctx, keeper, repoPath, append(messages, tips...), safe)
	if err != nil {
		err = fmt.Errorf("comparing tagged commits of %s with %s: %w", repoPath, keeper, err)
		return nil, err
	}
	if !whole {
		return nil, nil
	}
	return tips, nil
}

// wholeTips returns those of commits that are no parent of another. parents
// holds the parents of every commit in question: when one of those is the
// parent of one of commits without being among them, there are no tips, since
// leaving out a commit leaves out its ancestors too.
func wholeTips(commits []string, parents map[string][]string) []string {
	listed := make(map[string]bool, len(commits))
	for _, commit := range commits {
		listed[commit] = true
	}
	under := make(map[string]bool)
	for _, commit := range commits {
		for _, parent := range parents[commit] {
			_, inQuestion := parents[parent]
			if inQuestion && !listed[parent] {
				return nil
			}
			under[parent] = true
		}
	}
	tips := slices.DeleteFunc(slices.Clone(commits), func(commit string) bool { return under[commit] })
	return tips
}

// prunesTags reports whether git is set up to delete tags of the repository at
// repoPath that a remote doesn't have: by fetch.pruneTags or a remote's, or by
// fetching into refs/tags, which pruning then covers as it does branches.
func prunesTags(ctx context.Context, repoPath string) (bool, error) {
	settings, err := GitOutput(ctx, repoPath, "config", "-z", "--get-regexp", `^(fetch|remote\..*)\.prunetags$|^remote\..*\.fetch$`)
	if exitedWith(err, 1) {
		return false, nil
	}
	if err != nil {
		err = fmt.Errorf("reading how %s fetches tags: %w", repoPath, err)
		return false, err
	}
	prunes := make(map[string]bool) // by setting, whose last value counts
	for _, setting := range strings.Split(string(settings), "\x00") {
		key, value, _ := strings.Cut(setting, "\n")
		if strings.HasSuffix(key, ".fetch") {
			_, into, _ := strings.Cut(value, ":")
			if strings.HasPrefix(into, "refs/tags/") || into == "refs/*" {
				return true, nil
			}
			continue
		}
		if key != "" {
			off := []string{"false", "no", "off", "0"}
			prunes[key] = !slices.Contains(off, strings.ToLower(value))
		}
	}
	for _, on := range prunes {
		if on {
			return true, nil
		}
	}
	return false, nil
}

// tagObjects returns what tags of the repository at repoPath name other than
// commits: annotated tags, which hold a message, and files. It leaves out tags
// on the commits own, since those already hold the repository.
func tagObjects(ctx context.Context, repoPath string, own map[string]bool) ([]string, error) {
	out, err := Git(ctx, repoPath, "for-each-ref", "--format=%(objecttype) %(objectname) %(*objectname)", "refs/tags")
	if err != nil {
		err = fmt.Errorf("listing tags of %s: %w", repoPath, err)
		return nil, err
	}
	var objects []string
	for _, line := range strings.Split(out, "\n") {
		tag := strings.Fields(line)
		if len(tag) < 2 || tag[0] == "commit" {
			continue
		}
		onOwn := len(tag) == 3 && own[tag[2]]
		if !onOwn {
			objects = append(objects, tag[1])
		}
	}
	return objects, nil
}

// hasContentOf reports whether the repository at keeper has every object and
// LFS object that the one at repoPath has of what objects reach and safe
// doesn't have. What repoPath lacks itself isn't asked for.
func hasContentOf(ctx context.Context, keeper, repoPath string, objects []string, safe elsewhere) (bool, error) {
	walk := []byte(strings.Join(objects, "\n") + "\n" + safe.excluded())
	out, err := gitWithStdin(ctx, repoPath, noLazyFetch, walk,
		"rev-list", "--objects", "--no-object-names", "--missing=print", "--stdin", "--not", safe.remotes)
	if err != nil {
		return false, err
	}
	reached := slices.DeleteFunc(strings.Fields(out), func(object string) bool { return strings.HasPrefix(object, "?") })
	input := []byte(strings.Join(reached, "\n") + "\n")
	out, err = gitWithStdin(ctx, keeper, noLazyFetch, input, "cat-file", "--batch-check=%(objecttype) %(objectsize) %(objectname)")
	if err != nil {
		return false, err
	}
	var small []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasSuffix(line, " missing") {
			return false, nil
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			err = fmt.Errorf("git cat-file: unexpected output %q", line)
			return false, err
		}
		size, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			err = fmt.Errorf("git cat-file: unexpected output %q", line)
			return false, err
		}
		if fields[0] == "blob" && size < maxLFSPointer {
			small = append(small, fields[2])
		}
	}
	lacking, err := lacksLFSOf(ctx, keeper, repoPath)
	if err != nil {
		return false, err
	}
	if len(lacking) == 0 || len(small) == 0 {
		return true, nil
	}
	input = []byte(strings.Join(small, "\n") + "\n")
	out, err = gitWithStdin(ctx, repoPath, noLazyFetch, input, "cat-file", "--batch")
	if err != nil {
		return false, err
	}
	for _, pointer := range lfsPointerID.FindAllStringSubmatch(out, -1) {
		if lacking[pointer[1]] {
			return false, nil
		}
	}
	return true, nil
}

// lacksLFSOf returns the ids of the Git LFS objects that the repository at
// repoPath has and the one at keeper doesn't.
func lacksLFSOf(ctx context.Context, keeper, repoPath string) (map[string]bool, error) {
	store := filepath.Join(ResolveGitDirs(ctx, repoPath).CommonDir, "lfs", "objects")
	if !hasFiles(store) {
		return nil, nil
	}
	kept := filepath.Join(ResolveGitDirs(ctx, keeper).CommonDir, "lfs", "objects")
	lacking := make(map[string]bool)
	err := filepath.WalkDir(store, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(store, path)
		if err != nil {
			return err
		}
		if !fileExists(filepath.Join(kept, rel)) {
			lacking[d.Name()] = true
		}
		return nil
	})
	if err != nil {
		err = fmt.Errorf("listing LFS objects of %s: %w", repoPath, err)
		return nil, err
	}
	return lacking, nil
}
