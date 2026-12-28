package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestE2E_SyncPrunesHookLogs: a hook's log outlives its checkout by a week
// and is then removed by the sync, which keeps the logs of the checkouts
// that are still there, however old.
func TestE2E_SyncPrunesHookLogs(t *testing.T) {
	env := newLocalEnv(t)
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remotes", "app.git")
	gitCmd(t, tmp, "init", "-q", "--bare", "-b", "main", remote)
	seed := filepath.Join(tmp, "seed")
	gitCmd(t, tmp, "clone", "-q", remote, seed)
	err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("# app"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	gitCmd(t, seed, "add", ".")
	gitCmd(t, seed, "-c", "user.name=e2e", "-c", "user.email=e2e@test.local", "commit", "-qm", "init")
	gitCmd(t, seed, "push", "-q", "origin", "HEAD:main")
	cfg := fmt.Sprintf(`base_dir: %s
hooks:
  post_clone: ['true']
workspace_defaults:
  root: %s
  hooks:
    post_create: ['true']
repos:
  - url: %s
`, env.baseDir, filepath.Join(tmp, "workspaces"), remote)
	err = os.WriteFile(env.configFile, []byte(cfg), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	must := func(args ...string) {
		t.Helper()
		out, code := env.run(t, args...)
		if code != 0 {
			t.Fatalf("gitstead %v exit %d:\n%s", args, code, out)
		}
	}
	hooksDir := filepath.Join(filepath.Dir(env.stateFile), "hooks")
	logs := func() []string {
		t.Helper()
		entries, err := os.ReadDir(hooksDir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}
	age := func() {
		t.Helper()
		old := time.Now().Add(-8 * 24 * time.Hour)
		for _, name := range logs() {
			err := os.Chtimes(filepath.Join(hooksDir, name), old, old)
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	must("sync")
	must("ws", "create", "kept", "--repo", "local/remotes/app")
	must("ws", "create", "gone", "--repo", "local/remotes/app", "--agents", "2")
	clone := "local_remotes_app.post_clone.log"
	kept := "kept_agent-1_local_remotes_app.post_create.log"
	all := []string{
		"gone_agent-1_local_remotes_app.post_create.log",
		"gone_agent-2_local_remotes_app.post_create.log",
		kept,
		clone,
	}
	got := logs()
	if !slices.Equal(got, all) {
		t.Fatalf("hook logs %q, want %q", got, all)
	}

	must("ws", "rm", "gone", "--delete", "--yes")
	must("sync")
	got = logs()
	if !slices.Equal(got, all) {
		t.Errorf("hook logs after the workspace went %q, want all of %q kept for a week", got, all)
	}

	age()
	must("sync")
	got = logs()
	want := []string{kept, clone}
	if !slices.Equal(got, want) {
		t.Errorf("hook logs a week on %q, want only those of the checkouts still there, %q", got, want)
	}
}
