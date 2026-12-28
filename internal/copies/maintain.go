package copies

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"golang.org/x/sync/errgroup"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Maintain gives each copy sel covers the upkeep sync gives it under
// maintenance.enabled, whether or not that is on, and journals the temporary
// packs it removed. With dryRun it only finds them. Nothing goes in the state.
func (s *Service) Maintain(ctx context.Context, sel reconcile.Selection, dryRun bool) ([]Outcome, error) {
	pass, err := sel.Predicate(s.cfg)
	if err != nil {
		return nil, err
	}
	var jobs []job
	for _, key := range slices.Sorted(maps.Keys(s.st.Repos)) {
		repo := s.st.Repos[key]
		if pass(key, repo) && repo.Cloned && gitops.HasGitDir(repo.LocalPath) {
			jobs = append(jobs, job{Copy: Copy{Name: key, Repo: key, Path: repo.LocalPath}})
		}
	}
	jobs = s.addCopyJobs(jobs, sel, pass, func(ws *state.WorkspaceState, agent string, c state.CopyState) *job {
		if !ownsObjects(ws) {
			return nil
		}
		name := workspace.LabelOf(ws, agent, c.Path)
		j := &job{Copy: Copy{Name: name, Workspace: ws.Name, Agent: agent, Path: c.Path}}
		return j
	})

	outcomes := make([]Outcome, len(jobs))
	var g errgroup.Group
	g.SetLimit(max(s.cfg.Concurrency, 1))
	for i, j := range jobs {
		g.Go(func() error {
			o := Outcome{Copy: j.Copy, job: j}
			o.Upkeep, o.UpkeepSkipped, o.UpkeepErr = upkeep(ctx, j.Path, s.cfg.Maintenance, dryRun)
			outcomes[i] = o
			return nil
		})
	}
	_ = g.Wait()
	if dryRun {
		return outcomes, nil
	}
	for _, o := range outcomes {
		if len(o.Upkeep.Removed) > 0 {
			detail := fmt.Sprintf("path=%s temp_packs=%d bytes=%d", o.Path, len(o.Upkeep.Removed), o.Upkeep.Bytes)
			s.journal.Record(ctx, "maintain", o.Repo, detail)
		}
	}
	return outcomes, nil
}

// ownsObjects reports that ws's copies keep objects of their own, which
// upkeep looks after; a worktree's are its repo's clone's, looked after
// with the clone.
func ownsObjects(ws *state.WorkspaceState) bool {
	ok := ws.Isolation != config.IsolationWorktree
	return ok
}
