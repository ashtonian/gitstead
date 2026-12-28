package converge

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Workspaces creates workspaces -- declared in config, made without being
// declared, or adopted from existing checkouts -- and runs their post_create
// hooks again.
type Workspaces struct {
	cfg     *config.Config
	file    config.File
	st      *state.State
	changes *Planner
	hooks   hook.Runner
	journal *oplog.Journal
	now     func() time.Time
}

// NewWorkspaces returns the Workspaces of cfg, loaded from file, and st.
// changes makes their copies, hooks runs post_create hooks, and each
// workspace created goes in journal; now is the time one is adopted at.
func NewWorkspaces(
	cfg *config.Config, file config.File, st *state.State,
	changes *Planner, hooks hook.Runner,
	journal *oplog.Journal, now func() time.Time,
) *Workspaces {
	workspaces := &Workspaces{
		cfg: cfg, file: file, st: st,
		changes: changes, hooks: hooks,
		journal: journal, now: now,
	}
	return workspaces
}

func (w *Workspaces) update(ctx context.Context, change func(*state.State) error) error {
	err := w.st.Update(ctx, w.cfg.LockTimeout, change)
	return err
}

// Declare writes decl to the config file, in place of a workspace of its name
// there with replace, and returns the config as it is then. It makes none of
// its copies.
func (w *Workspaces) Declare(ctx context.Context, decl config.Workspace, replace bool) (*config.Config, error) {
	err := config.SaveWorkspace(ctx, w.file.Path(), decl, replace)
	if err != nil {
		return nil, err
	}
	cfg, err := w.file.Load(ctx)
	if err != nil {
		return nil, err
	}
	w.journal.Record(ctx, "ws_create", decl.Name, "saved")
	return cfg, nil
}

// Create makes the workspace decl describes, which config doesn't declare.
func (w *Workspaces) Create(ctx context.Context, decl config.Workspace) Applied {
	w.journal.Record(ctx, "ws_create", decl.Name, "")
	scope := only(decl.Name)
	scope.Extra = []config.Workspace{decl}
	applied := w.changes.Ensure(ctx, scope)
	return applied
}

// Ensure makes what is missing of the named workspace, or of every one when
// name is "" (see Planner.Ensure).
func (w *Workspaces) Ensure(ctx context.Context, name string) Applied {
	scope := workspace.Scope{}
	if name != "" {
		scope = only(name)
	}
	applied := w.changes.Ensure(ctx, scope)
	return applied
}

// only covers the workspace with name.
func only(name string) workspace.Scope {
	named := func(n string) bool {
		same := n == name
		return same
	}
	scope := workspace.Scope{Only: named}
	return scope
}

// Adopt records the git checkouts directly in dir as workspace name, as they
// are.
func (w *Workspaces) Adopt(ctx context.Context, name, dir string) (*state.WorkspaceState, error) {
	adopted, err := w.scan(ctx, name, dir)
	if err != nil {
		return nil, err
	}
	err = w.update(ctx, func(st *state.State) error {
		if st.Workspaces[name] != nil {
			exists := fmt.Errorf("workspace %q already exists", name)
			return exists
		}
		st.Workspaces[name] = adopted
		return nil
	})
	if err != nil {
		return nil, err
	}
	w.journal.Record(ctx, "ws_create", name, "adopted "+adopted.Dir)
	return adopted, nil
}

// scan is the workspace the git checkouts directly in dir would be: one agent
// per checkout, named after its folder. They are worktrees when every one is
// a linked worktree, else clones.
func (w *Workspaces) scan(ctx context.Context, name, dir string) (*state.WorkspaceState, error) {
	abs, err := filepath.Abs(config.ExpandHome(dir))
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		err = fmt.Errorf("scanning %s: %w", abs, err)
		return nil, err
	}
	found := &state.WorkspaceState{Name: name, Dir: abs, Isolation: config.IsolationWorktree, CreatedAt: w.now()}
	for _, e := range entries {
		path := filepath.Join(abs, e.Name())
		notRepo := !e.IsDir() || gitops.IsStaging(e.Name()) || !gitops.HasGitDir(path)
		if notRepo {
			continue
		}
		dirs := gitops.ResolveGitDirs(ctx, path)
		if dirs.GitDir == dirs.CommonDir {
			found.Isolation = config.IsolationClone
		}
		checkout := w.copyAt(ctx, path)
		replica := state.ReplicaState{Agent: e.Name(), Path: path, Copies: []state.CopyState{checkout}}
		found.Replicas = append(found.Replicas, replica)
	}
	if len(found.Replicas) == 0 {
		err = fmt.Errorf("no git repositories found under %s", abs)
		return nil, err
	}
	if found.Isolation == config.IsolationWorktree {
		for i := range found.Replicas {
			found.Replicas[i].Copies[0].URL = ""
		}
	}
	return found, nil
}

// copyAt describes the checkout at path. Its repo is recorded when it is
// tracked, and its URL unless that holds a credential.
func (w *Workspaces) copyAt(ctx context.Context, path string) state.CopyState {
	checkout := state.CopyState{Path: path, CopyID: gitops.ReadCopyID(ctx, path)}
	id, err := gitops.ParseRemoteURL(ctx, path)
	if err == nil && !repourl.HasCredentials(id.URL) {
		if w.st.Repos[id.Key()] != nil {
			checkout.Repo = id.Key()
		}
		checkout.URL = id.URL
	}
	branch, err := gitops.Git(ctx, path, "symbolic-ref", "--short", "-q", "HEAD")
	if err == nil {
		checkout.Branch = branch
	}
	return checkout
}
