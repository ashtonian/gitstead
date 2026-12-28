package copies

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
)

// SyncOptions say which copies a sync covers and what it leaves out.
type SyncOptions struct {
	Selection reconcile.Selection
	// Force fetches repos fetched within min_fetch_interval too.
	Force                         bool
	NoBackup, NoFetch, NoMaintain bool
}

// Synced is what a sync did to the copies it covers. SkippedRecent counts
// the repos not fetched, having been within min_fetch_interval.
type Synced struct {
	Outcomes      []Outcome
	SkippedRecent int
}

// Sync backs up, fetches, maintains and, under remote_sync.enabled, takes
// offsite the copies opts cover: tracked repos first, since workspace clones
// are refreshed from what their repo's clone just fetched. The caller records
// the outcomes (Record).
func (s *Service) Sync(ctx context.Context, opts SyncOptions) (Synced, error) {
	pass, err := opts.Selection.Predicate(s.cfg)
	if err != nil {
		return Synced{}, err
	}
	machine := ""
	if offsiteWanted(s.cfg) {
		machine, err = s.Machine(ctx)
		if err != nil {
			err = fmt.Errorf("naming this machine for offsite refs: %w", err)
			return Synced{}, err
		}
	}
	jobs, skippedRecent := s.syncJobs(opts, pass, machine)
	repoJobs, copyJobs := splitJobs(jobs)
	outcomes := s.run(ctx, repoJobs)
	outcomes = append(outcomes, s.run(ctx, copyJobs)...)
	synced := Synced{Outcomes: outcomes, SkippedRecent: skippedRecent}
	return synced, nil
}

// syncJobs lists the copies a sync backs up, fetches and, under
// remote_sync.enabled, takes offsite: selected repos, and the workspace
// copies of selected repos (all of them when nothing is selected). Repos
// fetched within min_fetch_interval are not fetched again; stale ones are
// only backed up. Workspace clones are refreshed from their repo's clone
// instead of fetched; worktrees share their repo's fetch.
func (s *Service) syncJobs(opts SyncOptions, pass func(string, *state.RepoState) bool, machine string) (jobs []job, skippedRecent int) {
	for _, key := range slices.Sorted(maps.Keys(s.st.Repos)) {
		repo := s.st.Repos[key]
		if !pass(key, repo) || !repo.Cloned {
			continue
		}
		// A stale repo's upstream is gone, so it isn't fetched or pushed;
		// its local work is still backed up.
		stale := repo.Status == "stale"
		repoCfg := s.cfg.ResolveForRepo(key)
		var backup *gitops.BackupConfig
		if !opts.NoBackup && repoCfg.Backup.Enabled {
			b := s.backupConfigFor(repoCfg)
			backup = &b
		}
		j := s.repoJob(key, repo, backup)
		// sync.enabled: false keeps a repo tracked and backed up, never fetched.
		if !opts.NoFetch && repoCfg.Sync.Enabled && !stale {
			fetchedRecently := !opts.Force && !repo.LastFetch.IsZero() && s.now().Sub(repo.LastFetch) < repoCfg.Sync.MinFetchInterval
			if fetchedRecently {
				skippedRecent++
			} else {
				j.fetch, j.update = true, repoCfg.Sync.Update == "ff-only-clean"
			}
		}
		policy := s.cfg.RemoteSyncFor(key, repo.DiscoveredBy)
		if policy.Enabled && machine != "" && !stale {
			j.offsite = s.offsiteFor(policy, machine, identityOf(repo), j.sshKey, repo.OffsiteStatus)
		}
		j.maintain = s.maintenance(opts)
		jobs = append(jobs, j)
	}

	// Agents' copies never show up as tracked repos; without this their
	// uncommitted work -- what workspaces exist to keep -- would be
	// unprotected by the scheduled run.
	jobs = s.addCopyJobs(jobs, opts.Selection, pass, func(ws *state.WorkspaceState, agent string, c state.CopyState) *job {
		j := s.copyJob(ws, agent, c, !opts.NoBackup)
		policy := s.remoteSyncFor(ws.Name, c)
		if policy.Enabled && machine != "" {
			j.offsite = s.offsiteFor(policy, machine, IdentityOf(s.st, c), j.sshKey, c.OffsiteStatus)
		}
		if !opts.NoFetch {
			j.refresh = s.refreshSource(ws, c)
		}
		if ownsObjects(ws) {
			j.maintain = s.maintenance(opts)
		}
		if j.backup == nil && j.offsite == nil && j.refresh == "" && j.maintain == nil {
			return nil
		}
		return &j
	})
	return jobs, skippedRecent
}

// maintenance is the upkeep a sync gives each copy, nil for none.
func (s *Service) maintenance(opts SyncOptions) *config.MaintenanceConfig {
	if opts.NoMaintain || !s.cfg.Maintenance.Enabled {
		return nil
	}
	maintenance := &s.cfg.Maintenance
	return maintenance
}

// refreshSource is the clone a workspace copy is refreshed from: its repo's,
// for a clone of a repo sync fetches; "" otherwise.
func (s *Service) refreshSource(ws *state.WorkspaceState, c state.CopyState) string {
	if ws.Isolation != config.IsolationClone && ws.Isolation != config.IsolationReferenceClone {
		return ""
	}
	repo := s.st.Repos[c.Repo]
	notSynced := repo == nil || !repo.Cloned || repo.Status == "stale" || !s.cfg.ResolveForRepo(c.Repo).Sync.Enabled
	if notSynced {
		return ""
	}
	return repo.LocalPath
}

// splitJobs separates tracked repos' jobs from workspace copies'.
func splitJobs(jobs []job) (repos, copies []job) {
	for _, j := range jobs {
		if j.Repo != "" {
			repos = append(repos, j)
		} else {
			copies = append(copies, j)
		}
	}
	return repos, copies
}
