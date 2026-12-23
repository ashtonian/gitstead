// Package gitenv keeps the environment of gitstead's caller from pointing
// git at one repository.
//
// git reads a set of variables that tie it to a repository -- GIT_DIR,
// GIT_WORK_TREE, GIT_INDEX_FILE and the rest of `git rev-parse
// --local-env-vars` -- and they override the directory -C names. git sets
// them itself for hooks, aliases and `rebase --exec`. gitstead works on many
// repositories at once, so one of them reaching its git commands, or the
// hooks, agents and commands it runs, sends all of those to the wrong
// repository.
package gitenv

import (
	"fmt"
	"os"
	"slices"
)

// repositoryVars is what `git rev-parse --local-env-vars` lists, less
// GIT_CONFIG_PARAMETERS and GIT_CONFIG_COUNT. Those two carry the caller's
// `git -c` settings, and git keeps them when it runs a command in another
// repository (sanitize_repo_env in git's run-command.c).
var repositoryVars = []string{
	"GIT_ALTERNATE_OBJECT_DIRECTORIES",
	"GIT_CONFIG",
	"GIT_OBJECT_DIRECTORY",
	"GIT_DIR",
	"GIT_WORK_TREE",
	"GIT_IMPLICIT_WORK_TREE",
	"GIT_GRAFT_FILE",
	"GIT_INDEX_FILE",
	"GIT_NO_REPLACE_OBJECTS",
	"GIT_REPLACE_REF_BASE",
	"GIT_PREFIX",
	// Listed by git before 2.40, which passed a superproject's path to
	// the commands it ran in submodules through it.
	"GIT_INTERNAL_SUPER_PREFIX",
	"GIT_SHALLOW_FILE",
	"GIT_COMMON_DIR",
}

// RepositoryVars returns the names of the variables Unset removes.
func RepositoryVars() []string {
	names := slices.Clone(repositoryVars)
	return names
}

// Unset removes every repository variable from the process environment, so
// nothing the process starts inherits one. Call it before anything reads the
// environment or starts a child.
func Unset() error {
	for _, name := range repositoryVars {
		err := os.Unsetenv(name)
		if err != nil {
			err = fmt.Errorf("unsetting %s: %w", name, err)
			return err
		}
	}
	return nil
}
