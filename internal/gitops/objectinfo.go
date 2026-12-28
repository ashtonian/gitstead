package gitops

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"regexp"
	"slices"
	"strings"
)

// noLazyFetch keeps git from fetching into a partial clone what it is only
// asked about.
var noLazyFetch = []string{"GIT_NO_LAZY_FETCH=1"}

// askingObjects is the environment objectInfo asks in: nothing is fetched,
// and git says why it stopped in the words refusedFetch reads.
var askingObjects = append([]string{"LC_ALL=C"}, noLazyFetch...)

// refusedFetch is how git before 2.45 ends when asked about an object a
// partial clone left with its remote. From 2.45 GIT_NO_LAZY_FETCH makes git
// call the object missing; before, it only refuses the fetch, and git dies
// naming the object.
var refusedFetch = regexp.MustCompile(`could not fetch ([0-9a-f]+) from promisor remote`)

// objectInfo asks the repository at repoPath about each of ids without
// fetching any, and yields a line per id, in their order: what git's
// --batch-check prints for format, or "<id> missing" for an object the
// repository doesn't have. Git before 2.45 is run again for the ids after
// each one it stops at, so a caller that has its answer breaks off.
func objectInfo(ctx context.Context, repoPath, format string, ids []string) iter.Seq2[string, error] {
	args := []string{"cat-file", "--batch-check=" + format}
	return func(yield func(string, error) bool) {
		rest := ids
		for len(rest) > 0 {
			lines, after, err := askObjects(ctx, repoPath, args, rest)
			if err != nil {
				yield("", err)
				return
			}
			for _, line := range lines {
				if !yield(line, nil) {
					return
				}
			}
			rest = after
		}
	}
}

// askObjects runs git cat-file with args once, over ids. It returns the
// lines git answered with and the ids left to ask about: none, unless git
// stopped at an object it would not fetch, whose line then says it is
// missing and ends lines.
func askObjects(ctx context.Context, repoPath string, args, ids []string) (lines, rest []string, err error) {
	input := []byte(strings.Join(ids, "\n") + "\n")
	cmd := gitCommand(ctx, repoPath, askingObjects, args...)
	cmd.Stdin = bytes.NewReader(input)
	out, err := runGit(cmd, args)
	if err == nil {
		lines = outputLines(out)
		return lines, nil, nil
	}
	var failed *CommandError
	if !errors.As(err, &failed) {
		return nil, nil, err
	}
	refused := refusedFetch.FindStringSubmatch(failed.Stderr)
	if refused == nil {
		return nil, nil, err
	}
	// git answered for the ids ahead of the one it stopped at.
	answered := outputLines(failed.Output)
	at := slices.Index(ids, refused[1])
	if at < 0 || at != len(answered) {
		return nil, nil, err
	}
	lines = append(answered, refused[1]+" missing")
	rest = ids[at+1:]
	return lines, rest, nil
}

// outputLines returns the lines of what git wrote, none for nothing.
func outputLines(out []byte) []string {
	text := strings.TrimSuffix(string(out), "\n")
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	return lines
}
