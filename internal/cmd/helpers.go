package cmd

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/ctxutil"
	"github.com/ashtonian/gitstead/internal/discovery"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// eventsPath is the operation-log file, kept next to the state file so it
// follows GITSTEAD_STATE / --state.
func eventsPath(rt *Runtime) string {
	dir := filepath.Dir(rt.StatePath())
	path := filepath.Join(dir, "events.jsonl")
	return path
}

// logEvent appends a best-effort entry to the operation log (never fails the
// caller). Honors log.events: false as an off-switch.
func logEvent(ctx context.Context, rt *Runtime, action, repo, detail string) {
	cfg, err := rt.LoadConfig(ctx)
	if err == nil && !cfg.Log.Events {
		return
	}
	event := oplog.Event{Time: time.Now(), Action: action, Repo: repo, Detail: detail}
	_ = oplog.Append(ctx, eventsPath(rt), event)
}

// stateUpdater returns a func that applies a change to st under the state
// lock: it waits up to lock_timeout for the lock, re-reads the file, applies
// change and saves. Commands that do slow work (clones, fetches, archives)
// do it unlocked and record the outcome through this, so they never hold
// up another command for longer than a write.
func stateUpdater(cfg *config.Config, st *state.State) func(ctx context.Context, change func(*state.State) error) error {
	update := func(ctx context.Context, change func(*state.State) error) error {
		err := st.Update(ctx, cfg.LockTimeout, change)
		return err
	}
	return update
}

// configuredRoots are the folders gitstead is configured to work in: where
// repos, workspaces and their caches, archives, backups, mirrors and its own
// state go. Each holds everything of its kind, so none is ever deleted.
func configuredRoots(cfg *config.Config, st *state.State) []string {
	roots := []string{
		config.ExpandHome(cfg.BaseDir), cfg.WorkspaceDefaults.Root, cfg.WorkspaceDefaults.CacheRoot,
		cfg.Backup.ArchiveDir, cfg.Backup.PatchDir, cfg.Mirror.Dir, st.Dir(),
	}
	for _, o := range cfg.Overrides {
		if o.BaseDir != "" {
			base := config.ExpandHome(o.BaseDir)
			roots = append(roots, base)
		}
	}
	for _, w := range cfg.Workspaces {
		if w.Root != "" {
			roots = append(roots, w.Root)
		}
	}
	return roots
}

// deletionGuard refuses the deletion of a folder that is, or holds, a
// configured one (see configuredRoots) or one st records, as st is now.
func deletionGuard(cfg *config.Config, st *state.State) pathutil.Guard {
	roots := configuredRoots(cfg, st)
	recorded := st.Paths()
	guard := pathutil.NewGuard(roots, recorded)
	return guard
}

// hookRunner runs hooks within hooks.timeout, logging each checkout's last
// run of each event under <state dir>/hooks; echo also gets the output.
func hookRunner(cfg *config.Config, st *state.State, echo io.Writer) hook.Runner {
	logDir := filepath.Join(st.Dir(), "hooks")
	runner := hook.Runner{LogDir: logDir, Timeout: cfg.Hooks.Timeout, Echo: echo}
	return runner
}

// agentEnv is the environment of agent's commands in workspace ws, giving
// the agent its ports first if it has none (see workspace.AgentEnv).
func agentEnv(ctx context.Context, cfg *config.Config, st *state.State, ws, agent string) ([]string, error) {
	update := stateUpdater(cfg, st)
	settings := workspace.SettingsFor(cfg, ws)
	env, err := workspace.AgentEnv(ctx, st, update, settings, ws, agent)
	return env, err
}

// staleCleanup judges tracked repos against a discovery pass under the
// configured cleanup policy, deleting clones through archivingRemover or
// moving them into the archive through cloneArchiver.
func staleCleanup(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State) discovery.Cleanup {
	take := repoTaker(cfg, st)
	remove := archivingRemover(ctx, rt.Logger(ctx), cfg.Backup.ArchiveDir, cfg.Sync.CloneTimeout, take, func(key string) gitops.IgnoredRules {
		rules := ignoredRules(cfg, key)
		return rules
	})
	if cfg.Cleanup.Policy == "archive" {
		remove = cloneArchiver(ctx, rt.Logger(ctx), cfg.Backup.ArchiveDir, cfg.Sync.CloneTimeout, take)
	}
	cleanup := discovery.Cleanup{
		Config: cfg.Cleanup,
		Remove: remove,
		Update: stateUpdater(cfg, st),
	}
	return cleanup
}

// discoveredKeys is the set of repo keys a discovery pass found.
func discoveredKeys[V any](discovered map[string]V) map[string]bool {
	keys := make(map[string]bool, len(discovered))
	for k := range discovered {
		keys[k] = true
	}
	return keys
}

// takenRepo is a tracked repo's clone, locked for deleting or archiving it,
// with whether archives lean on it and what guards its deletion, as state
// was once the lock was held.
type takenRepo struct {
	release func()
	leansOn bool
	guard   pathutil.Guard
}

// repoTaker returns what takes repo key's clone at path for deleting or
// archiving it: its lock (see gitops.LockRepo), waiting up to lock_timeout,
// then a check against state as it is now that the repo is still tracked
// at path and no workspace copy was made from it meanwhile, whether
// archives in the archive folder lean on it, and the guard against deleting
// what that state keeps. A clone not on disk needs no lock.
func repoTaker(cfg *config.Config, st *state.State) func(ctx context.Context, key, path string) (takenRepo, error) {
	statePath := st.Path()
	take := func(ctx context.Context, key, path string) (takenRepo, error) {
		taken := takenRepo{release: func() {}}
		if gitops.HasGitDir(path) {
			release, lockErr := gitops.LockRepo(ctx, path, true, cfg.LockTimeout)
			if lockErr != nil {
				return taken, lockErr
			}
			taken.release = release
		}
		fresh, err := state.Load(statePath)
		if err == nil {
			err = fresh.CheckRemovable(key)
		}
		if err == nil {
			r := fresh.Repos[key]
			if r == nil || r.LocalPath != path {
				err = errors.New("it was moved or untracked meanwhile")
			}
		}
		if err != nil {
			taken.release()
			return taken, err
		}
		taken.leansOn = leansOn(fresh, cfg.Backup.ArchiveDir, key, path)
		taken.guard = deletionGuard(cfg, fresh)
		return taken, nil
	}
	return take
}

// leansOn reports whether an archive may need repo key's history, its clone
// at path, to be restored: a thin bundle -- of a copy made from the repo, or
// of one of its submodules -- that holds only what the repo lacked. Archives
// on record count, and so does any in archiveDir that a run interrupted
// before recording it left there. An archive whose description can't be
// read might lean on it, so it counts too.
func leansOn(st *state.State, archiveDir, key, path string) bool {
	if st.LeansOn(key) {
		return true
	}
	pattern := filepath.Join(archiveDir, "*.json")
	descriptions, _ := filepath.Glob(pattern)
	for _, d := range descriptions {
		meta, _, err := gitops.ReadArchive(d)
		if err != nil {
			return true
		}
		if meta.LeansOn(key, path) {
			return true
		}
	}
	return false
}

// archivingRemover deletes stale clones through gitops.RemoveClone: unique work
// is bundled into archiveDir first, and a clone that can't be inspected or
// archived is kept. A repo other archives lean on has its whole history
// bundled. ignored says which of a repo's ignored files its archive keeps.
func archivingRemover(ctx context.Context, log *slog.Logger, archiveDir string, timeout time.Duration, take func(context.Context, string, string) (takenRepo, error), ignored func(string) gitops.IgnoredRules) discovery.RemoveFunc {
	remove := func(key string, repo *state.RepoState) (*state.ArchiveEntry, error) {
		taken, err := take(ctx, key, repo.LocalPath)
		if err != nil {
			log.Warn("stale repo kept", "repo", key, "path", repo.LocalPath, "error", err)
			return nil, err
		}
		defer taken.release()
		rctx, cancel := ctxutil.WithTimeout(ctx, timeout)
		defer cancel()
		rules := ignored(key)
		went, err := ignoredOfRepo(rctx, repo.LocalPath, rules)
		if err != nil {
			log.Warn("stale repo kept", "repo", key, "path", repo.LocalPath, "error", err)
			return nil, err
		}
		opts := gitops.RemoveOptions{KeepHistory: taken.leansOn, Repo: key, Guard: taken.guard, Ignored: rules}
		archived, err := gitops.RemoveClone(rctx, repo.LocalPath, archiveDir, key, opts)
		err = ctxutil.TimedOut(rctx, err, "archiving and deleting "+repo.LocalPath, timeout, "sync.clone_timeout")
		if err != nil {
			log.Warn("stale repo kept", "repo", key, "path", repo.LocalPath, "error", err)
			return nil, err
		}
		if went != "" {
			log.Info("deleted ignored files with stale repo", "repo", key, "path", repo.LocalPath, "files", went)
		}
		if archived == "" {
			return nil, nil
		}
		log.Info("archived stale repo's unique work before deleting it", "repo", key, "archive", archived)
		entry := archiveEntry(archived, key, repo.LocalPath)
		return &entry, nil
	}
	return remove
}

// cloneArchiver moves stale clones, whole, into archiveDir.
func cloneArchiver(ctx context.Context, log *slog.Logger, archiveDir string, timeout time.Duration, take func(context.Context, string, string) (takenRepo, error)) discovery.RemoveFunc {
	archive := func(key string, repo *state.RepoState) (*state.ArchiveEntry, error) {
		taken, err := take(ctx, key, repo.LocalPath)
		if err != nil {
			log.Warn("stale repo kept", "repo", key, "path", repo.LocalPath, "error", err)
			return nil, err
		}
		defer taken.release()
		rctx, cancel := ctxutil.WithTimeout(ctx, timeout)
		defer cancel()
		entry, err := archiveClone(rctx, log, archiveDir, key, repo.LocalPath)
		err = ctxutil.TimedOut(rctx, err, "archiving "+repo.LocalPath, timeout, "sync.clone_timeout")
		switch {
		case err != nil:
			log.Warn("stale repo kept", "repo", key, "path", repo.LocalPath, "error", err)
		case entry != nil:
			log.Info("moved stale repo into the archive", "repo", key, "archive", entry.Path)
		}
		return entry, err
	}
	return archive
}

// archiveClone moves repo key's clone at path, whole, into archiveDir and
// returns its catalog entry, nil when the clone was already gone. A clone
// moved into the archive counts as archived even when what came after the
// move failed (see pathutil.MovedError); that is logged.
func archiveClone(ctx context.Context, log *slog.Logger, archiveDir, key, path string) (*state.ArchiveEntry, error) {
	archived, err := gitops.ArchiveClone(ctx, path, archiveDir, key)
	if archived == "" {
		return nil, err
	}
	if err != nil {
		log.Warn("repo archived, but not cleanly", "repo", key, "path", path, "archive", archived, "error", err)
	}
	entry := archiveEntry(archived, key, path)
	return &entry, nil
}
