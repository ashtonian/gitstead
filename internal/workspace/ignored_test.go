package workspace_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/workspace"
)

const ignoringApp = "local/remotes/app"

// ignoringWorld is a world with one tracked repo that ignores .env files and
// *.log, names .env in its .worktreeinclude, and has one in its clone.
func ignoringWorld(t *testing.T) *world {
	t.Helper()
	root := t.TempDir()
	remote := bareRemote(t, root, "app")
	seed := filepath.Join(root, "seed-app")
	writeFile(t, filepath.Join(seed, ".gitignore"), ".env\n*.log\n")
	writeFile(t, filepath.Join(seed, gitops.IncludeFile), ".env\n")
	mustGit(t, seed, "add", ".")
	mustGit(t, seed, "commit", "-qm", "ignore")
	mustGit(t, seed, "push", "-q", remote, "main")
	w := newWorld(t, root)
	w.cfg.Repos = []config.ManualRepo{{URL: remote}}
	w.converge()
	writeFile(t, filepath.Join(w.st.Repos[ignoringApp].LocalPath, ".env"), "SHARED=1\n")
	return w
}

func (w *world) copyPath(agent string) string {
	path := filepath.Join(w.cfg.WorkspaceDefaults.Root, "app", agent)
	return path
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Errorf("%s = %q, %v; want %q", path, got, err, want)
	}
}

// A new copy has the repo's ignored files before its hooks run.
func TestApply_CarriesIgnoredFiles(t *testing.T) {
	for _, isolation := range []string{config.IsolationWorktree, config.IsolationClone} {
		t.Run(isolation, func(t *testing.T) {
			w := ignoringWorld(t)
			seen := []string{"cat .env > seen.log"}
			w.cfg.Workspaces = []config.Workspace{{Name: "app", Repos: []string{ignoringApp}, Agents: 1, Isolation: isolation,
				Hooks: config.WorkspaceHooks{PostCreate: &seen}}}
			w.converge()
			assertFile(t, filepath.Join(w.copyPath("agent-1"), ".env"), "SHARED=1\n")
			assertFile(t, filepath.Join(w.copyPath("agent-1"), "seen.log"), "SHARED=1\n")
		})
	}
}

// A copy that can't be given a file is made and recorded, and says what it
// lacks.
func TestApply_ReportsAnIgnoredFileItCannotCarry(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	w := ignoringWorld(t)
	err := os.Chmod(filepath.Join(w.st.Repos[ignoringApp].LocalPath, ".env"), 0)
	if err != nil {
		t.Fatal(err)
	}
	w.cfg.Workspaces = []config.Workspace{{Name: "app", Repos: []string{ignoringApp}, Agents: 1}}
	w.tolerate = true
	results := w.apply(w.plan(), reconcile.All)
	var said string
	for _, r := range results {
		if r.Err != nil {
			said += r.Err.Error()
		}
	}
	if !strings.Contains(said, "carrying ignored files") || !strings.Contains(said, ".env") {
		t.Errorf("the failure says %q, want the file it couldn't carry", said)
	}
	if w.st.CopyAt("app", "agent-1", w.copyPath("agent-1")) == nil {
		t.Error("the copy isn't recorded")
	}
}

func TestStartAfresh_IgnoredFiles(t *testing.T) {
	tests := []struct {
		name        string
		clean, used bool
		// env and log are the copy's files afterwards; "" for none.
		env, log string
		archived int
	}{
		{"not cleaned", false, true, "MINE=1\n", "log\n", 0},
		{"cleaned, then given them again", true, true, "SHARED=1\n", "", 1},
		{"just made", true, false, "MINE=1\n", "log\n", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := ignoringWorld(t)
			w.cfg.IgnoredFiles.Clean = tt.clean
			w.cfg.Workspaces = []config.Workspace{{Name: "app", Repos: []string{ignoringApp}, Agents: 1}}
			w.converge()
			path := w.copyPath("agent-1")
			writeFile(t, filepath.Join(path, ".env"), "MINE=1\n")
			writeFile(t, filepath.Join(path, "debug.log"), "log\n")
			ws := w.st.Workspaces["app"]
			spec := workspace.FromState(w.cfg, w.st, ws)
			if !isVacant(t, spec, "agent-1") {
				t.Fatal("ignored files hold the replica as work")
			}
			archives, err := spec.StartAfresh(context.Background(), ws, "agent-1", t.TempDir(), tt.used, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			if len(archives) != tt.archived {
				t.Errorf("archives = %+v, want %d", archives, tt.archived)
			}
			assertFile(t, filepath.Join(path, ".env"), tt.env)
			if tt.log != "" {
				assertFile(t, filepath.Join(path, "debug.log"), tt.log)
				return
			}
			_, err = os.Stat(filepath.Join(path, "debug.log"))
			if !os.IsNotExist(err) {
				t.Errorf("debug.log: %v, want it cleaned", err)
			}
		})
	}
}

func TestRetire_ReportsIgnoredFiles(t *testing.T) {
	w := ignoringWorld(t)
	w.cfg.Workspaces = []config.Workspace{{Name: "app", Repos: []string{ignoringApp}, Agents: 1}}
	w.converge()
	path := w.copyPath("agent-1")
	writeFile(t, filepath.Join(path, ".env"), "MINE=1\n")
	writeFile(t, filepath.Join(path, "debug.log"), "log\n")
	ws := w.st.Workspaces["app"]
	spec := workspace.FromState(w.cfg, w.st, ws)
	opts := workspace.RetireOptions{StateDir: w.st.Dir(), ArchiveDir: w.cfg.Backup.ArchiveDir, Now: time.Now}
	r := workspace.Retire(context.Background(), spec, ws, "agent-1", nil, opts)
	found := r.Ignored[path]
	if found.Files != 2 || len(found.Keep) != 1 || found.Keep[0] != ".env" {
		t.Errorf("ignored files = %+v, want 2 with .env kept", found)
	}
	if len(r.Archives) != 1 || r.Archives[0].Work != "1 ignored file" {
		t.Errorf("archives = %+v, want one of the ignored file", r.Archives)
	}
}

// A plan's removals go by config's rules, which its actions don't read
// themselves.
func TestApply_RemovalKeepsIgnoredFilesAsConfigured(t *testing.T) {
	w := ignoringWorld(t)
	keep := []string{"*.log"}
	w.cfg.IgnoredFiles.Keep = &keep
	w.cfg.Workspaces = []config.Workspace{{Name: "app", Repos: []string{ignoringApp}, Agents: 1}}
	w.converge()
	path := w.copyPath("agent-1")
	writeFile(t, filepath.Join(path, ".env"), "MINE=1\n")
	writeFile(t, filepath.Join(path, "debug.log"), "log\n")
	w.cfg.Workspaces = nil
	results := w.apply(w.plan(), reconcile.All)
	if len(results) != 1 || !strings.Contains(results[0].Info, "1 ignored file archived to") || !strings.Contains(results[0].Info, "deleted 2 ignored files") {
		t.Fatalf("results = %+v, want what was deleted and what was kept", results)
	}
	restored := filepath.Join(t.TempDir(), "restored")
	err := gitops.RestoreArchive(context.Background(), w.st.Archives[0].Path, restored, "")
	if err != nil {
		t.Fatal(err)
	}
	assertFile(t, filepath.Join(restored, "debug.log"), "log\n")
	_, err = os.Stat(filepath.Join(restored, ".env"))
	if !os.IsNotExist(err) {
		t.Errorf(".env: %v, want it not kept", err)
	}
}
