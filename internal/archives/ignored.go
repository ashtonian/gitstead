package archives

import (
	"context"

	"golang.org/x/sync/errgroup"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Ignored is the ignored files a copy holds, or why they couldn't be listed.
type Ignored struct {
	Found gitops.IgnoredFiles
	Err   error
}

// InspectCopies lists the ignored files of each of copies, several at once.
func InspectCopies(ctx context.Context, spec *workspace.Spec, copies []workspace.Located) []Ignored {
	out := make([]Ignored, len(copies))
	var g errgroup.Group
	limit := gitops.ScanConcurrency(spec.Concurrency)
	g.SetLimit(limit)
	for i, l := range copies {
		g.Go(func() error {
			out[i].Found, out[i].Err = workspace.InspectIgnored(ctx, l.Copy)
			return nil
		})
	}
	_ = g.Wait()
	return out
}

// InspectRepo lists the ignored files of repo key's clone at path, and what
// an archive of it keeps of them: none when there is no clone.
func (s *Service) InspectRepo(ctx context.Context, key, path string) (gitops.IgnoredFiles, error) {
	if !gitops.HasGitDir(path) {
		return gitops.IgnoredFiles{}, nil
	}
	rules := ignoredRules(s.cfg, key)
	found, err := gitops.InspectIgnored(ctx, path, "", rules)
	return found, err
}

// ignoredRules is how config has a tracked repo's ignored files kept.
func ignoredRules(cfg *config.Config, key string) gitops.IgnoredRules {
	ignored := cfg.IgnoredFor(key)
	rules := reconcile.IgnoredRules(ignored)
	return rules
}
