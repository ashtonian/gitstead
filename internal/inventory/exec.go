package inventory

import (
	"context"
	"errors"
	"os/exec"

	"golang.org/x/sync/errgroup"

	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
)

// Ran is what a command run in one repo's clone did.
type Ran struct {
	Repo, Path string
	// Output is what it wrote to stdout and stderr, as it came.
	Output []byte
	// ExitCode is the exit status it ended with, -1 when it didn't run or was
	// killed.
	ExitCode int
	Err      error
}

// ExecOptions are how a command is run in repos' clones.
type ExecOptions struct {
	// FailFast stops the rest at the first that fails.
	FailFast bool
}

// Exec runs command in the clone of each repo sel selects, up to concurrency
// at once.
func (s *Service) Exec(ctx context.Context, sel reconcile.Selection, command []string, opts ExecOptions) ([]Ran, error) {
	keys, err := sel.Keys(s.cfg, s.st)
	if err != nil {
		return nil, err
	}
	var targets []string
	for _, key := range keys {
		repo := s.st.Repos[key]
		if repo.Cloned && gitops.HasGitDir(repo.LocalPath) {
			targets = append(targets, key)
		}
	}
	if len(targets) == 0 {
		err = errors.New("no matching cloned repos")
		return nil, err
	}
	results := make([]Ran, len(targets))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(max(s.cfg.Concurrency, 1))
	for i, key := range targets {
		group.Go(func() error {
			ran := runIn(groupCtx, s.st.Repos[key].LocalPath, command)
			ran.Repo = key
			results[i] = ran
			if opts.FailFast {
				return ran.Err // cancels groupCtx, stopping the rest
			}
			return nil
		})
	}
	_ = group.Wait() // each failure is in results
	return results, nil
}

func runIn(ctx context.Context, dir string, command []string) Ran {
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	ran := Ran{Path: dir, Output: output, ExitCode: exitStatus(err), Err: err}
	return ran
}

func exitStatus(err error) int {
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return -1
	}
	exitCode := exit.ExitCode()
	return exitCode
}
