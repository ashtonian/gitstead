// Package testenv isolates a package's tests from the machine they run on:
// the user's git config, any repository the temporary directory sits inside,
// and the real home directory, where caches and lock files would otherwise
// land. Temporary directories and the home directory tests get are made
// under one directory, deleted once they have run.
package testenv

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/gitenv"
)

// Main isolates the environment, runs the tests and returns their exit code;
// call it from TestMain as os.Exit(testenv.Main(m)).
func Main(m *testing.M) int {
	// Run from a git hook, the tests would otherwise act on the repository
	// the hook belongs to.
	err := gitenv.Unset()
	if err != nil {
		fmt.Fprintln(os.Stderr, "testenv:", err)
		return 1
	}
	// Run by an agent gitstead started, the tests would otherwise act as
	// that agent: gitstead reads whose run it is in from these.
	err = unsetOwnVars()
	if err != nil {
		fmt.Fprintln(os.Stderr, "testenv:", err)
		return 1
	}
	root, err := os.MkdirTemp("", "gitstead-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "testenv:", err)
		return 1
	}
	defer os.RemoveAll(root)
	home := filepath.Join(root, "home")
	tmp := filepath.Join(root, "tmp")
	for _, dir := range []string{home, tmp} {
		err = os.Mkdir(dir, 0o700)
		if err != nil {
			fmt.Fprintln(os.Stderr, "testenv:", err)
			return 1
		}
	}

	// Every test's temporary directory is made under tmp, and git stops
	// looking for a repository there, so a test's directory never turns out
	// to be inside a repository -- the checkout running it, or one the
	// system's temporary directory happens to be in.
	ceilings := []string{tmp}
	resolved, err := filepath.EvalSymlinks(tmp)
	if err == nil && resolved != tmp {
		ceilings = append(ceilings, resolved)
	}
	ceilingList := strings.Join(ceilings, string(os.PathListSeparator))
	for k, v := range map[string]string{
		"TMPDIR":                  tmp,
		"GIT_CONFIG_GLOBAL":       os.DevNull,
		"GIT_CONFIG_NOSYSTEM":     "1",
		"GIT_CEILING_DIRECTORIES": ceilingList,
		"GIT_AUTHOR_NAME":         "t",
		"GIT_AUTHOR_EMAIL":        "t@t",
		"GIT_COMMITTER_NAME":      "t",
		"GIT_COMMITTER_EMAIL":     "t@t",
		"HOME":                    home,
		"XDG_CACHE_HOME":          filepath.Join(home, ".cache"),
		"XDG_CONFIG_HOME":         filepath.Join(home, ".config"),
		"XDG_DATA_HOME":           filepath.Join(home, ".local", "share"),
	} {
		err = os.Setenv(k, v)
		if err != nil {
			fmt.Fprintln(os.Stderr, "testenv:", err)
			return 1
		}
	}
	code := m.Run()
	return code
}

// unsetOwnVars removes gitstead's own variables, every GITSTEAD_ one, from
// the environment.
func unsetOwnVars() error {
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, "GITSTEAD_") {
			continue
		}
		err := os.Unsetenv(name)
		if err != nil {
			return err
		}
	}
	return nil
}
