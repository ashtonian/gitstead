package gitops

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// DiffText returns the hunks of the unified diff from before to after, texts
// that are in no repository; "" when they are the same.
func DiffText(ctx context.Context, before, after []byte) (string, error) {
	dir, err := os.MkdirTemp("", "gitstead-diff-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	was, is := filepath.Join(dir, "now"), filepath.Join(dir, "after")
	err = os.WriteFile(was, before, 0o600)
	if err != nil {
		return "", err
	}
	err = os.WriteFile(is, after, 0o600)
	if err != nil {
		return "", err
	}
	args := []string{"--no-pager", "diff", "--no-index", "--no-color", "--no-ext-diff", "--", was, is}
	cmd := newGit(ctx, nil, args...)
	out, err := runGit(cmd, args)
	if err != nil {
		var failed *CommandError
		if !errors.As(err, &failed) || !foundDifferences(failed) {
			return "", err
		}
		out = failed.Output
	}
	// The headers name the temporary files.
	text := strings.TrimRight(string(out), "\n")
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "@@") {
			hunks := strings.Join(lines[i:], "\n")
			return hunks, nil
		}
	}
	return "", nil
}

// foundDifferences reports whether a diff that failed only says, with exit
// status 1, that the two sides differ.
func foundDifferences(failed *CommandError) bool {
	var exit *exec.ExitError
	if !errors.As(failed, &exit) {
		return false
	}
	differ := exit.ExitCode() == 1
	return differ
}
