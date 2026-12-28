package copies

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/ctxutil"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// ErrRepoUnfetched reports a copy whose repo couldn't be fetched, as none of
// the repo's copies then can.
var ErrRepoUnfetched = errors.New("fetching its repo")

// ErrMissing reports a workspace copy that isn't on disk.
var ErrMissing = errors.New("not present")

// Fetch fetches the repos targets are copies of, each once, then brings each
// copy up to date from its repo's clone (see fetchCopies).
func (s *Service) Fetch(ctx context.Context, spec *workspace.Spec, targets []workspace.Located) []workspace.OpResult {
	results := s.fetchCopies(ctx, spec, targets, gitops.Fetch)
	return results
}

// FetchPushed is Fetch of only what says which commits of targets are pushed
// and where their base is: all that deciding whether a copy can be started
// afresh or removed needs.
func (s *Service) FetchPushed(ctx context.Context, spec *workspace.Spec, targets []workspace.Located) []workspace.OpResult {
	fetch := func(ctx context.Context, repoPath, sshKey string) error {
		err := FetchPushedAt(ctx, spec, repoPath, sshKey)
		return err
	}
	results := s.fetchCopies(ctx, spec, targets, fetch)
	return results
}

// FetchPushedAt fetches, in the repo at repoPath, what says which commits of
// spec's copies are pushed and where their base is.
func FetchPushedAt(ctx context.Context, spec *workspace.Spec, repoPath, sshKey string) error {
	base := spec.BaseRef
	if base == "" {
		base = gitops.DefaultBase(ctx, repoPath)
	}
	err := gitops.FetchPushed(ctx, repoPath, sshKey, base)
	return err
}

// fetchCopies runs fetch on the repos targets are copies of, each once --
// worktrees share their repo's fetch -- then brings each clone up to date
// from its repo's clone. A copy of a repo gitstead can't find is fetched on
// its own. Each repo and each copy has sync.timeout_per_repo. A repo's fetch
// is retried as sync retries it: one that another command is fetching too can
// fail on a ref both update.
func (s *Service) fetchCopies(ctx context.Context, spec *workspace.Spec, targets []workspace.Located, fetch fetchFunc) []workspace.OpResult {
	sourceOf := make(map[string]string, len(targets)) // by the copy's path
	var sources []string
	for _, t := range targets {
		src := workspace.SourceOf(ctx, t.Copy)
		sourceOf[t.Path] = src
		if src != "" && !slices.Contains(sources, src) {
			sources = append(sources, src)
		}
	}
	errs := make([]error, len(sources))
	var g errgroup.Group
	g.SetLimit(max(s.cfg.Concurrency, 1))
	for i, src := range sources {
		g.Go(func() error {
			key, rule := repoAt(s.st, src)
			sync := s.cfg.ResolveForRepo(key).Sync
			errs[i] = fetchWithin(ctx, sync.TimeoutPerRepo, func(ctx context.Context) error {
				err := fetchWithRetry(ctx, fetch, src, s.cfg.ResolveSSHKey(key, rule), sync)
				return err
			})
			return nil
		})
	}
	_ = g.Wait()
	fetched := make(map[string]error, len(sources))
	for i, src := range sources {
		fetched[src] = errs[i]
	}
	results := workspace.ForEach(ctx, targets, s.cfg.Concurrency, func(ctx context.Context, t workspace.Located) (string, bool, error) {
		src := sourceOf[t.Path]
		if src != "" && fetched[src] != nil {
			err := fmt.Errorf("%w at %s: %w", ErrRepoUnfetched, src, fetched[src])
			return "", false, err
		}
		// A worktree has what its repo just fetched.
		worktree := spec.Isolation == config.IsolationWorktree || spec.Shared()
		if src != "" && worktree {
			return "", false, nil
		}
		err := fetchWithin(ctx, s.cfg.ResolveForRepo(t.Repo).Sync.TimeoutPerRepo, func(ctx context.Context) error {
			if src == "" {
				err := fetch(ctx, t.Path, t.SSHKey)
				return err
			}
			err := gitops.RefreshFromSource(ctx, t.Path, src)
			return err
		})
		return "", false, err
	})
	return results
}

// fetchWithin runs fetch within limit, sync.timeout_per_repo's.
func fetchWithin(ctx context.Context, limit time.Duration, fetch func(context.Context) error) error {
	fctx, cancel := ctxutil.WithTimeout(ctx, limit)
	defer cancel()
	err := fetch(fctx)
	err = ctxutil.TimedOut(fctx, err, "fetch", limit, "sync.timeout_per_repo")
	return err
}

// repoAt is the key of the tracked repo whose clone is at path, and the rule
// that discovered it; "" when there is none.
func repoAt(st *state.State, path string) (key, rule string) {
	for k, r := range st.Repos {
		if r.LocalPath == path {
			return k, r.DiscoveredBy
		}
	}
	return "", ""
}

// Commit commits the changes in each target; addAll stages untracked files
// too. A target with nothing to commit is skipped.
func (s *Service) Commit(ctx context.Context, targets []workspace.Located, message string, addAll bool) []workspace.OpResult {
	results := workspace.ForEach(ctx, targets, s.cfg.Concurrency, func(ctx context.Context, t workspace.Located) (string, bool, error) {
		committed, err := gitops.Commit(ctx, t.Path, message, addAll)
		if err != nil {
			return "", false, err
		}
		if !committed {
			return "nothing to commit", true, nil
		}
		return "committed", false, nil
	})
	return results
}

// PullOptions say how Pull brings a copy up to date.
type PullOptions struct {
	// Rebase rebases a copy's commits instead of only fast-forwarding.
	Rebase bool
	// BackupFirst backs up a copy with uncommitted work before pulling it; a
	// copy whose backup fails is left alone.
	BackupFirst bool
}

// Pull brings each of spec's copies up to its upstream or, for a branch
// without one, the base it started from. report hears of each safety backup.
func (s *Service) Pull(ctx context.Context, spec *workspace.Spec, opts PullOptions, report Reporter) []workspace.OpResult {
	targets := spec.Targets()
	var unsaved map[string]error
	if opts.BackupFirst {
		unsaved = s.backupDirtyCopies(ctx, targets, report)
	}

	// git pull fetches a branch's upstream itself. A branch without one is
	// brought up to what it started from instead, which is fetched first as
	// ws fetch fetches it: its repo's clone once, then each clone copy's view
	// of origin from that.
	baselines := map[string]workspace.Baseline{}
	var fromBase []workspace.Located
	for _, t := range targets {
		if !gitops.HasGitDir(t.Path) || unsaved[t.Path] != nil {
			continue
		}
		b := spec.Baseline(ctx, t)
		baselines[t.Path] = b
		if b.Upstream == "" && b.Ref != "" {
			fromBase = append(fromBase, t)
		}
	}
	unfetched := map[string]error{}
	for _, r := range s.Fetch(ctx, spec, fromBase) {
		if r.Err != nil {
			unfetched[r.Path] = r.Err
		}
	}

	results := workspace.ForEachByRepo(ctx, targets, s.cfg.Concurrency, func(ctx context.Context, t workspace.Located) (string, bool, error) {
		b, present := baselines[t.Path]
		switch {
		case unsaved[t.Path] != nil:
			err := fmt.Errorf("not pulled, safety backup failed: %w", unsaved[t.Path])
			return "", false, err
		case !present:
			err := fmt.Errorf("not pulled: it is missing; 'gitstead ws ensure %s' makes missing copies", spec.Name)
			return "", false, err
		case unfetched[t.Path] != nil:
			err := fmt.Errorf("not pulled: %w", unfetched[t.Path])
			return "", false, err
		case b.Upstream != "":
			out, err := gitops.Pull(ctx, t.Path, t.SSHKey, !opts.Rebase, opts.Rebase)
			last := human.LastLine(out)
			return last, false, err
		}
		out, skipped, err := workspace.UpdateToBase(ctx, t.Path, b.Ref, opts.Rebase)
		return out, skipped, err
	})
	return results
}

// backupDirtyCopies backs up every copy with uncommitted work before an
// operation that changes it, so a bad pull never loses it. It returns the
// copies, by path, whose backup failed, which the operation must leave alone.
func (s *Service) backupDirtyCopies(ctx context.Context, targets []workspace.Located, report Reporter) map[string]error {
	failed := map[string]error{}
	for _, t := range targets {
		if !gitops.HasGitDir(t.Path) {
			continue
		}
		how := s.backupConfigFor(s.cfg.ResolveForRepo(t.Repo))
		backup, err := gitops.Backup(ctx, t.Path, how)
		if err != nil {
			failed[t.Path] = err
			continue
		}
		if backup.Dirty() {
			report.SafetyBackup(t, backup)
		}
	}
	return failed
}

// Push pushes each target; setUpstream publishes its branch as
// origin/<branch>.
func (s *Service) Push(ctx context.Context, targets []workspace.Located, setUpstream bool) []workspace.OpResult {
	results := workspace.ForEach(ctx, targets, s.cfg.Concurrency, func(ctx context.Context, t workspace.Located) (string, bool, error) {
		out, err := gitops.Push(ctx, t.Path, t.SSHKey, setUpstream)
		last := human.LastLine(out)
		return last, false, err
	})
	return results
}

// Exec runs command in each target with its agent's environment. A result's
// output is all the command printed.
func (s *Service) Exec(ctx context.Context, targets []workspace.Located, command []string) ([]workspace.OpResult, error) {
	// Each agent's environment, made before the commands run at once: giving
	// an agent its ports writes the state.
	envs := map[string][]string{}
	for _, t := range targets {
		_, made := envs[t.Agent]
		if made {
			continue
		}
		settings := workspace.SettingsFor(s.cfg, t.Workspace)
		env, err := workspace.AgentEnv(ctx, s.st, s.update, settings, t.Workspace, t.Agent)
		if err != nil {
			return nil, err
		}
		envs[t.Agent] = env
	}
	results := workspace.ForEach(ctx, targets, s.cfg.Concurrency, func(ctx context.Context, t workspace.Located) (string, bool, error) {
		cmd := exec.CommandContext(ctx, command[0], command[1:]...)
		cmd.Dir = t.Path
		cmd.Env = append(config.Environ(), envs[t.Agent]...)
		out, err := cmd.CombinedOutput()
		text := strings.TrimRight(string(out), "\n")
		return text, false, err
	})
	return results, nil
}

// BackupWorkspace backs up ws's copies, or only agent's when it isn't "", and
// records the outcomes. With offsite it also pushes each copy's WIP and
// unpushed commits, whether or not remote_sync is on for it.
func (s *Service) BackupWorkspace(ctx context.Context, ws *state.WorkspaceState, agent string, offsite bool) ([]Outcome, error) {
	machine := ""
	if offsite {
		var err error
		machine, err = s.Machine(ctx)
		if err != nil {
			return nil, err
		}
	}
	var jobs []job
	for _, r := range ws.Replicas {
		if agent != "" && r.Agent != agent {
			continue
		}
		for _, c := range r.Copies {
			if !gitops.HasGitDir(c.Path) {
				continue
			}
			j := s.copyJob(ws, r.Agent, c, true)
			if offsite {
				j.offsite = s.copyOffsite(machine, ws.Name, c, j.sshKey)
			}
			if j.backup != nil || j.offsite != nil {
				jobs = append(jobs, j)
			}
		}
	}
	outcomes, err := s.backUp(ctx, jobs)
	return outcomes, err
}

// RestoreCopies restores the latest backup of each target. A target with
// nothing to restore has no Backup, and ErrMissing, gitops.ErrNoBackup or
// what kept its backups from being read as Err. report hears of each before
// the next is changed.
func (s *Service) RestoreCopies(ctx context.Context, spec *workspace.Spec, targets []workspace.Located, opts RestoreOptions, report Reporter) []Restored {
	results := make([]Restored, 0, len(targets))
	for _, t := range targets {
		restored := s.restoreCopy(ctx, t.Label(spec), t, opts)
		report.CopyRestored(restored)
		results = append(results, restored)
	}
	return results
}

func (s *Service) restoreCopy(ctx context.Context, name string, target workspace.Located, opts RestoreOptions) Restored {
	if !gitops.HasGitDir(target.Path) {
		missing := Restored{Name: name, Path: target.Path, Err: ErrMissing}
		return missing
	}
	patchDir := s.cfg.ResolveForRepo(target.Repo).Backup.PatchDir
	backup, err := gitops.FindBackup(ctx, target.Path, patchDir, "latest")
	if err != nil {
		unread := Restored{Name: name, Path: target.Path, Err: err}
		return unread
	}
	restored := restoreBackup(ctx, name, target.Path, backup, opts)
	return restored
}
