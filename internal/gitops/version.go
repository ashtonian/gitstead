package gitops

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// Version is a git release, as far as gitstead tells them apart.
type Version struct {
	Major int
	Minor int
}

// MinVersion is the oldest git that does all gitstead asks of it: telling
// which work has landed takes merge-tree --stdin, new in 2.39.
var MinVersion = Version{Major: 2, Minor: 39}

func (v Version) String() string {
	text := fmt.Sprintf("%d.%d", v.Major, v.Minor)
	return text
}

// Before reports whether v is an older release than other.
func (v Version) Before(other Version) bool {
	older := v.Major < other.Major
	if v.Major == other.Major {
		older = v.Minor < other.Minor
	}
	return older
}

// Find returns the path of the git gitstead runs, the first on PATH.
func Find() (string, error) {
	path, err := exec.LookPath("git")
	return path, err
}

// SaidVersion returns what the git at path answers `--version` with.
func SaidVersion(ctx context.Context, path string) (string, error) {
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		err = fmt.Errorf("asking %s its version: %w", path, err)
		return "", err
	}
	said := strings.TrimSpace(string(out))
	return said, nil
}

// ParseVersion reads the release out of what `git --version` prints, such as
// "git version 2.39.5 (Apple Git-154)".
func ParseVersion(said string) (Version, error) {
	fields := strings.Fields(said)
	if len(fields) < 3 || fields[0] != "git" || fields[1] != "version" {
		err := fmt.Errorf("reading git's version: unexpected %q", said)
		return Version{}, err
	}
	parts := strings.Split(fields[2], ".")
	if len(parts) < 2 {
		err := fmt.Errorf("reading git's version: unexpected %q", said)
		return Version{}, err
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		err = fmt.Errorf("reading git's version: unexpected %q", said)
		return Version{}, err
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		err = fmt.Errorf("reading git's version: unexpected %q", said)
		return Version{}, err
	}
	version := Version{Major: major, Minor: minor}
	return version, nil
}
