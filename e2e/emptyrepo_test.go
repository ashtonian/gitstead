package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestE2E_EmptyRepoIsEmpty: a repository nobody has committed to is tracked
// like any other and shows as empty, in the status a sync recorded and in the
// live one, and neither counts it as an error.
func TestE2E_EmptyRepoIsEmpty(t *testing.T) {
	env := newLocalEnv(t)
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remotes", "empty.git")
	gitCmd(t, tmp, "init", "-q", "--bare", "-b", "main", remote)
	cfg := fmt.Sprintf("base_dir: %s\nrepos:\n  - url: %s\n", env.baseDir, remote)
	err := os.WriteFile(env.configFile, []byte(cfg), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	synced, code := env.run(t, "sync")
	if code != 0 {
		t.Fatalf("sync of an empty repository exit %d:\n%s", code, synced)
	}

	recorded, _ := env.run(t, "status")
	live, _ := env.run(t, "status", "--live")
	failing, _ := env.run(t, "status", "--live", "--errors")

	for name, said := range map[string]string{"status": recorded, "status --live": live} {
		if !strings.Contains(said, "1 repos (1 empty)") || strings.Contains(said, "error") {
			t.Errorf("%s doesn't show the repository as empty:\n%s", name, said)
		}
	}
	if !strings.Contains(failing, "0 repos") {
		t.Errorf("status --live --errors lists an empty repository:\n%s", failing)
	}
}

// TestE2E_RestoreOntoAnEmptyRepo: work backed up in a repository nobody has
// committed to is put back onto its working tree.
func TestE2E_RestoreOntoAnEmptyRepo(t *testing.T) {
	env := newLocalEnv(t)
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remotes", "empty.git")
	gitCmd(t, tmp, "init", "-q", "--bare", "-b", "main", remote)
	cfg := fmt.Sprintf("base_dir: %s\nrepos:\n  - url: %s\n", env.baseDir, remote)
	err := os.WriteFile(env.configFile, []byte(cfg), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	synced, code := env.run(t, "sync", "--no-backup")
	if code != 0 {
		t.Fatalf("sync of an empty repository exit %d:\n%s", code, synced)
	}
	var key, clone string
	for k, repo := range env.statusJSON(t) {
		key = k
		clone, _ = repo["local_path"].(string)
	}
	work := filepath.Join(clone, "notes.txt")
	err = os.WriteFile(work, []byte("work in progress\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	saved, code := env.run(t, "backup")
	if code != 0 {
		t.Fatalf("backup exit %d:\n%s", code, saved)
	}
	err = os.Remove(work)
	if err != nil {
		t.Fatal(err)
	}

	restored, code := env.run(t, "restore", key, "--apply")

	if code != 0 {
		t.Fatalf("restore --apply exit %d:\n%s", code, restored)
	}
	got, err := os.ReadFile(work)
	if err != nil || string(got) != "work in progress\n" {
		t.Errorf("after restore --apply the file holds %q (%v), want the work back:\n%s", got, err, restored)
	}
}
