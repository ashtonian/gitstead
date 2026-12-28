package inventory

import (
	"context"
	"io"

	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/reconcile"
)

// HookReporter hears what running repos' hooks again does while it goes on
// with the rest.
type HookReporter interface {
	// NotCloned hears of a repo passed over: nothing is at path, where its
	// clone should be.
	NotCloned(key, path string)
	// HooksStarting hears that target's hooks are about to run.
	HooksStarting(target string)
	// HooksRan hears how they went.
	HooksRan(result hook.Result)
}

// RunPostClone runs the post_clone hooks of the repos sel selects again, in
// their clones, one repo after another. Their output also goes to out, as it
// comes.
func (s *Service) RunPostClone(ctx context.Context, sel reconcile.Selection, out io.Writer, report HookReporter) ([]hook.Result, error) {
	keys, err := sel.Keys(s.cfg, s.st)
	if err != nil {
		return nil, err
	}
	runner := s.hooks
	runner.Echo = out
	var results []hook.Result
	for _, key := range keys {
		repo := s.st.Repos[key]
		commands := s.cfg.HooksFor(key, repo.DiscoveredBy).PostClone
		if len(commands) == 0 {
			continue
		}
		if !pathutil.OnDisk(repo.LocalPath) {
			report.NotCloned(key, repo.LocalPath)
			continue
		}
		report.HooksStarting(key)
		postClone := reconcile.PostCloneHook(key, repo.LocalPath, commands)
		runErr := runner.Run(ctx, postClone)
		result := hook.Result{Target: key, Path: repo.LocalPath, Err: runErr}
		report.HooksRan(result)
		results = append(results, result)
	}
	return results, nil
}
