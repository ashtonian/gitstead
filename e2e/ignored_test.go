package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newIgnoringWorld is a landed world whose repo ignores .env, *.log and
// build/, names .env in its .worktreeinclude, and has one in its clone;
// settings is added to the config.
func newIgnoringWorld(t *testing.T, isolation, settings string) *landedWorld {
	t.Helper()
	w := newLandedWorld(t, isolation)
	writeE2E(t, filepath.Join(w.forge, ".gitignore"), ".env\n*.log\nbuild/\n")
	writeE2E(t, filepath.Join(w.forge, ".worktreeinclude"), ".env\n")
	w.commit(t, w.forge, "app.txt")
	gitCmd(t, w.forge, "push", "-q", "origin", "HEAD:main")
	data, err := os.ReadFile(w.env.configFile)
	if err != nil {
		t.Fatal(err)
	}
	writeE2E(t, w.env.configFile, string(data)+settings)
	w.run(t, "sync")
	writeE2E(t, filepath.Join(w.env.baseDir, "local", "remotes", "app", ".env"), "SHARED=1\n")
	return w
}

func writeE2E(t *testing.T, path, content string) {
	t.Helper()
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func readE2E(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	return content
}

// TestE2E_IgnoredFiles: a subagent's worktree, claimed through Claude Code's
// hook, has the ignored files the repo names. Retiring it says which ignored
// files go, archives the one worth keeping, and restoring brings it back.
func TestE2E_IgnoredFiles(t *testing.T) {
	for _, isolation := range []string{"worktree", "clone"} {
		t.Run(isolation, func(t *testing.T) {
			w := newIgnoringWorld(t, isolation, "")
			w.inRun(t, `printf '{"hook_event_name":"WorktreeCreate","cwd":"%s","name":"bold-oak"}' "$PWD" | "$G" ws claim --hook claude-worktree-create > "$R/hook" 2> "$R/hook.err"
echo $? > "$R/hook.code"`)
			if w.result(t, "hook.code") != "0" {
				t.Fatalf("the hook failed:\n%s", w.result(t, "hook.err"))
			}
			claimed := w.result(t, "hook")
			agent := filepath.Base(claimed)
			got := readE2E(t, filepath.Join(claimed, ".env"))
			if got != "SHARED=1\n" {
				t.Errorf("the claimed copy's .env = %q, want the clone's", got)
			}

			writeE2E(t, filepath.Join(claimed, ".env"), "MINE=1\n")
			writeE2E(t, filepath.Join(claimed, "debug.log"), "log\n")
			writeE2E(t, filepath.Join(claimed, "build", "out.bin"), "out\n")

			out := w.run(t, "ws", "retire", "app", agent, "--dry-run")
			for _, want := range []string{"would remove app/" + agent, "3 ignored files", ".env", "debug.log", "build/ (1 file, ", "kept in its archive: .env"} {
				if !strings.Contains(out, want) {
					t.Errorf("ws retire --dry-run doesn't say %q:\n%s", want, out)
				}
			}
			_, err := os.Stat(claimed)
			if err != nil {
				t.Fatalf("--dry-run removed the copy: %v", err)
			}

			out = w.run(t, "ws", "retire", "app", agent, "--yes")
			if !strings.Contains(out, "deleted 3 ignored files") || !strings.Contains(out, "1 kept in its archive") {
				t.Errorf("ws retire doesn't say what became of the ignored files:\n%s", out)
			}
			_, err = os.Stat(claimed)
			if !os.IsNotExist(err) {
				t.Fatalf("the copy is still there: %v", err)
			}
			var list []struct {
				ID string `json:"id"`
			}
			listed := w.run(t, "archives", "ls", "--json")
			err = json.Unmarshal([]byte(listed), &list)
			if err != nil || len(list) != 1 {
				t.Fatalf("archives ls --json = %v, %v:\n%s", list, err, listed)
			}
			restored := filepath.Join(t.TempDir(), "restored")
			w.run(t, "archives", "restore", list[0].ID, "--to", restored)
			got = readE2E(t, filepath.Join(restored, ".env"))
			if got != "MINE=1\n" {
				t.Errorf("the restored .env = %q, want the agent's", got)
			}
			_, err = os.Stat(filepath.Join(restored, "debug.log"))
			if !os.IsNotExist(err) {
				t.Errorf("debug.log came back, which nothing names: %v", err)
			}
		})
	}
}

// TestE2E_ClaimCleansIgnoredFiles: with ignored_files.clean, a replica handed
// to the next subagent has none of the last one's ignored files, is given the
// repo's again, and is set up again.
func TestE2E_ClaimCleansIgnoredFiles(t *testing.T) {
	for _, clean := range []string{"false", "true"} {
		t.Run("clean="+clean, func(t *testing.T) {
			w := newIgnoringWorld(t, "worktree", "ignored_files:\n  clean: "+clean+"\nhooks:\n  post_create: [mkdir -p build && echo made >> build/setup]\n")
			w.inRun(t, `P=$("$G" ws claim --label first); echo "$P" > "$R/first"
echo MINE=1 > "$P/.env"; echo log > "$P/debug.log"
"$G" ws release --keep "$P"
"$G" ws claim --label next > "$R/next" 2> "$R/next.err"`)
			path := w.result(t, "next")
			if path != w.result(t, "first") {
				t.Fatalf("the second claim took %s, not the released %s", path, w.result(t, "first"))
			}
			env := readE2E(t, filepath.Join(path, ".env"))
			setup := readE2E(t, filepath.Join(path, "build", "setup"))
			_, err := os.Stat(filepath.Join(path, "debug.log"))
			if setup != "made\n" {
				t.Errorf("build/setup = %q, want the hook to have run once in what is there", setup)
			}
			if clean == "false" {
				if env != "MINE=1\n" || err != nil {
					t.Errorf(".env = %q, debug.log: %v; want both left as they were", env, err)
				}
				return
			}
			if env != "SHARED=1\n" || !os.IsNotExist(err) {
				t.Errorf(".env = %q, debug.log: %v; want the clone's .env and no log", env, err)
			}
			said := w.result(t, "next.err")
			if !strings.Contains(said, "1 ignored file") {
				t.Errorf("the claim doesn't say it archived the last .env:\n%s", said)
			}
		})
	}
}

// TestE2E_RemoveIgnoredFiles: deleting a tracked repo's clone says first which
// ignored files go with it, and keeps the one worth keeping.
func TestE2E_RemoveIgnoredFiles(t *testing.T) {
	w := newIgnoringWorld(t, "worktree", "")
	clone := filepath.Join(w.env.baseDir, "local", "remotes", "app")
	w.run(t, "ws", "rm", "app", "--delete", "--yes")
	writeE2E(t, filepath.Join(clone, "debug.log"), "log\n")
	gitCmd(t, clone, "pull", "-q", "--ff-only", "origin", "main")

	// With no answer the prompt cancels.
	out := w.run(t, "remove", "local/remotes/app", "--delete")
	for _, want := range []string{"holds 2 ignored files", "1 kept in its archive", "Cancelled"} {
		if !strings.Contains(out, want) {
			t.Errorf("remove --delete doesn't say %q before it deletes:\n%s", want, out)
		}
	}
	got := readE2E(t, filepath.Join(clone, ".env"))
	if got != "SHARED=1\n" {
		t.Fatalf("the cancelled removal left .env = %q", got)
	}

	out = w.run(t, "remove", "local/remotes/app", "--delete", "--yes")
	if !strings.Contains(out, "with 2 ignored files") {
		t.Errorf("remove --delete doesn't say what it deleted:\n%s", out)
	}
	kept, err := filepath.Glob(filepath.Join(w.archive, "*.ignored", ".env"))
	if err != nil || len(kept) != 1 {
		t.Errorf("archived .env files = %v (%v), want one", kept, err)
	}
}
