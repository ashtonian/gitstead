package gitops_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/gitops"
)

// ignoringRepo returns a bare remote and a clone of it whose repository
// ignores .env files, logs, node_modules and local.db, and names .env and
// local.db in its .worktreeinclude.
func ignoringRepo(t *testing.T) (remote, source string) {
	t.Helper()
	remote, source = remoteAndClone(t)
	writeFile(t, filepath.Join(source, ".gitignore"), []byte(".env\n*.log\nnode_modules/\nlocal.db\n"))
	writeFile(t, filepath.Join(source, gitops.IncludeFile), []byte("# what a checkout needs\n.env\nlocal.db\n"))
	mustGit(t, source, "add", ".")
	mustGit(t, source, "commit", "-qm", "ignore")
	mustGit(t, source, "push", "-q", "origin", "HEAD:main")
	return remote, source
}

func put(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, []byte(content))
}

func assertContent(t *testing.T, dir, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Errorf("%s: %v", name, err)
		return
	}
	if string(got) != want {
		t.Errorf("%s = %q, want %q", name, got, want)
	}
}

func assertGone(t *testing.T, path string) {
	t.Helper()
	_, err := os.Lstat(path)
	if !os.IsNotExist(err) {
		t.Errorf("%s is there (%v), want it gone", path, err)
	}
}

// cloneOf clones source as an agent's copy.
func cloneOf(t *testing.T, source string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "copy")
	mustGit(t, t.TempDir(), "clone", "-q", source, path)
	return path
}

func TestInspectIgnored(t *testing.T) {
	ctx := context.Background()
	_, source := ignoringRepo(t)
	put(t, source, ".env", "SHARED=1\n")
	path := cloneOf(t, source)
	put(t, path, ".env", "SHARED=1\n")
	put(t, path, "app/.env", "APP=1\n")
	put(t, path, "local.db", strings.Repeat("x", 4096))
	put(t, path, "debug.log", "log\n")
	put(t, path, "node_modules/a/index.js", "a\n")
	put(t, path, "node_modules/b/index.js", "b\n")
	put(t, path, "draft.txt", "untracked, not ignored\n")

	found, err := gitops.InspectIgnored(ctx, path, source, gitops.IgnoredRules{KeepMaxBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if found.Files != 6 || found.Bytes != 9+6+4096+4+2+2 {
		t.Errorf("found %d files, %d bytes; want 6 and 4119", found.Files, found.Bytes)
	}
	var where []string
	for _, e := range found.Entries {
		where = append(where, e.Path)
	}
	slices.Sort(where)
	want := []string{".env", "app/.env", "debug.log", "local.db", "node_modules/"}
	if !slices.Equal(where, want) {
		t.Errorf("entries = %v, want %v", where, want)
	}
	// .env is as source has it.
	if !slices.Equal(found.Keep, []string{"app/.env"}) {
		t.Errorf("keep = %v, want app/.env alone", found.Keep)
	}
	if !slices.Equal(found.Over, []string{"local.db"}) {
		t.Errorf("over the limit = %v, want local.db", found.Over)
	}

	tests := []struct {
		name  string
		rules gitops.IgnoredRules
		base  string
		want  []string
	}{
		{"no base to have them", gitops.IgnoredRules{}, "", []string{".env", "app/.env", "local.db"}},
		{"carry adds", gitops.IgnoredRules{Carry: []string{"*.log"}}, source, []string{"app/.env", "debug.log", "local.db"}},
		{"carry takes back", gitops.IgnoredRules{Carry: []string{"!local.db"}}, source, []string{"app/.env"}},
		{"keep replaces", gitops.IgnoredRules{Keep: &[]string{"*.log"}}, source, []string{"debug.log"}},
		{"keep nothing", gitops.IgnoredRules{Keep: &[]string{}}, source, nil},
		{"never what isn't ignored", gitops.IgnoredRules{Keep: &[]string{"draft.txt", "a.txt"}}, source, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			found, err := gitops.InspectIgnored(ctx, path, tt.base, tt.rules)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(found.Keep, tt.want) {
				t.Errorf("keep = %v, want %v", found.Keep, tt.want)
			}
		})
	}
}

func TestCarryIgnored(t *testing.T) {
	ctx := context.Background()
	_, source := ignoringRepo(t)
	put(t, source, ".env", "SHARED=1\n")
	put(t, source, "app/.env", "APP=1\n")
	put(t, source, "debug.log", "log\n")
	put(t, source, "local.db", "source's\n")
	path := cloneOf(t, source)
	put(t, path, "local.db", "the copy's\n")

	carried, err := gitops.CarryIgnored(ctx, source, path, gitops.IgnoredRules{})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(carried)
	if !slices.Equal(carried, []string{".env", "app/.env"}) {
		t.Errorf("carried %v, want both .env files", carried)
	}
	assertContent(t, path, ".env", "SHARED=1\n")
	assertContent(t, path, "app/.env", "APP=1\n")
	assertContent(t, path, "local.db", "the copy's\n")
	assertGone(t, filepath.Join(path, "debug.log"))

	carried, err = gitops.CarryIgnored(ctx, source, path, gitops.IgnoredRules{Carry: []string{"*.log"}})
	if err != nil || !slices.Equal(carried, []string{"debug.log"}) {
		t.Errorf("carrying again with *.log = %v, %v; want debug.log alone", carried, err)
	}
	status := mustGit(t, path, "status", "--porcelain")
	if status != "" {
		t.Errorf("the copy has changes nobody made:\n%s", status)
	}
}

// The repo's clone is often on an older commit than its copies, with rules
// that don't ignore the file yet.
func TestCarryIgnored_FromAnOlderCheckout(t *testing.T) {
	ctx := context.Background()
	_, source := ignoringRepo(t)
	path := cloneOf(t, source)
	mustGit(t, source, "checkout", "-q", "HEAD~1")
	put(t, source, ".env", "SHARED=1\n")
	carried, err := gitops.CarryIgnored(ctx, source, path, gitops.IgnoredRules{})
	if err != nil || !slices.Equal(carried, []string{".env"}) {
		t.Errorf("carried %v, %v; want .env", carried, err)
	}
	assertContent(t, path, ".env", "SHARED=1\n")
}

// What the copy's own checkout doesn't ignore would show as its agent's work,
// and hold the copy as unfinished.
func TestCarryIgnored_OnlyWhatTheCopyIgnores(t *testing.T) {
	ctx := context.Background()
	_, source := ignoringRepo(t)
	path := cloneOf(t, source)
	writeFile(t, filepath.Join(path, ".gitignore"), []byte("*.log\n"))
	mustGit(t, path, "commit", "-qam", "stop ignoring .env")
	put(t, source, ".env", "SHARED=1\n")
	put(t, source, "draft.txt", "not ignored in source\n")

	carried, err := gitops.CarryIgnored(ctx, source, path, gitops.IgnoredRules{Carry: []string{"draft.txt", "a.txt"}})
	if err != nil || len(carried) != 0 {
		t.Errorf("carried %v, %v; want nothing", carried, err)
	}
	assertGone(t, filepath.Join(path, ".env"))
}

func TestCarryIgnored_Submodules(t *testing.T) {
	ctx := context.Background()
	source, lib := superWithSubmodule(t)
	writeFile(t, filepath.Join(lib, ".gitignore"), []byte(".env\n"))
	writeFile(t, filepath.Join(lib, gitops.IncludeFile), []byte(".env\n"))
	mustGit(t, lib, "add", ".")
	mustGit(t, lib, "commit", "-qm", "ignore")
	mustGit(t, lib, "push", "-q", "origin", "HEAD:main")
	mustGit(t, source, "commit", "-qam", "move lib")
	put(t, lib, ".env", "LIB=1\n")
	path := filepath.Join(t.TempDir(), "copy")
	mustGit(t, t.TempDir(), "-c", "protocol.file.allow=always", "clone", "-q", "--recurse-submodules", source, path)

	carried, err := gitops.CarryIgnored(ctx, source, path, gitops.IgnoredRules{})
	if err != nil || !slices.Equal(carried, []string{"lib/.env"}) {
		t.Fatalf("carried %v, %v; want lib/.env", carried, err)
	}
	assertContent(t, path, "lib/.env", "LIB=1\n")

	// Changed there, it is kept in the submodule's own archive, and restored
	// into the submodule.
	put(t, path, "lib/.env", "LIB=2\n")
	archived, err := gitops.RemoveClone(ctx, path, t.TempDir(), "app", gitops.RemoveOptions{Now: time.Now, Base: source})
	if err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(t.TempDir(), "restored")
	err = gitops.RestoreArchive(ctx, archived, restored, "")
	if err != nil {
		t.Fatal(err)
	}
	assertContent(t, restored, "lib/.env", "LIB=2\n")
	assertContent(t, restored, "lib/lib.txt", "lib\n")
}

// The ignored files worth keeping come back with the archive, whether the
// copy had other work or none, and go when it is deleted.
func TestRemove_KeepsIgnoredFiles(t *testing.T) {
	ctx := context.Background()
	kinds := []struct {
		name   string
		make   func(t *testing.T, source string) string
		remove func(source, path, dir string, opts gitops.RemoveOptions) (string, error)
	}{
		{"clone", cloneOf, func(source, path, dir string, opts gitops.RemoveOptions) (string, error) {
			opts.Base = source
			archived, err := gitops.RemoveClone(ctx, path, dir, "app", opts)
			return archived, err
		}},
		{"worktree", func(t *testing.T, source string) string {
			path := filepath.Join(t.TempDir(), "copy")
			mustGit(t, source, "worktree", "add", "-q", "-b", "agent", path)
			return path
		}, func(source, path, dir string, opts gitops.RemoveOptions) (string, error) {
			archived, err := gitops.RemoveWorktree(ctx, source, path, dir, "app", opts)
			return archived, err
		}},
	}
	for _, kind := range kinds {
		for _, working := range []bool{false, true} {
			name := kind.name + "/with nothing else"
			if working {
				name = kind.name + "/with work"
			}
			t.Run(name, func(t *testing.T) {
				_, source := ignoringRepo(t)
				put(t, source, "local.db", "shared\n")
				path := kind.make(t, source)
				put(t, path, ".env", "MINE=1\n")
				err := os.Chmod(filepath.Join(path, ".env"), 0o600)
				if err != nil {
					t.Fatal(err)
				}
				put(t, path, "local.db", "shared\n")
				put(t, path, "node_modules/a/index.js", "a\n")
				if working {
					put(t, path, "draft.txt", "draft\n")
				}
				head := mustGit(t, path, "rev-parse", "HEAD")

				dir := t.TempDir()
				archived, err := kind.remove(source, path, dir, gitops.RemoveOptions{Now: time.Now})
				if err != nil {
					t.Fatal(err)
				}
				assertGone(t, path)
				meta, _, err := gitops.ReadArchive(archived)
				if err != nil {
					t.Fatalf("reading archive %q: %v", archived, err)
				}
				if !strings.Contains(meta.Work, "1 ignored file") || strings.Contains(meta.Work, "no unique work") {
					t.Errorf("work = %q, want the ignored file named", meta.Work)
				}
				if gitops.ArchiveSize(archived) < int64(len("MINE=1\n")) {
					t.Error("the archive's size leaves the ignored file out")
				}

				restored := filepath.Join(t.TempDir(), "restored")
				err = gitops.RestoreArchive(ctx, archived, restored, "")
				if err != nil {
					t.Fatal(err)
				}
				assertContent(t, restored, ".env", "MINE=1\n")
				info, err := os.Stat(filepath.Join(restored, ".env"))
				if err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf(".env came back with mode %v, %v; want 0600", info.Mode(), err)
				}
				// It was as source has it, so source keeps it.
				assertGone(t, filepath.Join(restored, "local.db"))
				assertGone(t, filepath.Join(restored, "node_modules"))
				if working {
					assertContent(t, restored, "draft.txt", "draft\n")
				}
				got := mustGit(t, restored, "rev-parse", "HEAD")
				if got != head {
					t.Errorf("restored at %s, want %s", got, head)
				}

				err = gitops.DeleteArchive(archived)
				if err != nil {
					t.Fatal(err)
				}
				left, err := os.ReadDir(dir)
				if err != nil || len(left) != 0 {
					t.Errorf("deleting the archive left %v, %v", left, err)
				}
			})
		}
	}
}

func TestRemoveClone_IgnoredFilesNotKept(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		env  string
		opts gitops.RemoveOptions
	}{
		{"as the base has it", "SHARED=1\n", gitops.RemoveOptions{Now: time.Now}},
		{"keep names none", "MINE=1\n", gitops.RemoveOptions{Now: time.Now, Ignored: gitops.IgnoredRules{Keep: &[]string{}}}},
		{"over the limit", "MINE=1\n", gitops.RemoveOptions{Now: time.Now, Ignored: gitops.IgnoredRules{KeepMaxBytes: 3}}},
		{"discarded", "MINE=1\n", gitops.RemoveOptions{Discard: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, source := ignoringRepo(t)
			put(t, source, ".env", "SHARED=1\n")
			path := cloneOf(t, source)
			put(t, path, ".env", tt.env)
			tt.opts.Base = source
			dir := t.TempDir()
			archived, err := gitops.RemoveClone(ctx, path, dir, "app", tt.opts)
			if err != nil || archived != "" {
				t.Errorf("RemoveClone = %q, %v; want nothing archived", archived, err)
			}
			assertGone(t, path)
			left, err := os.ReadDir(dir)
			if err != nil || len(left) != 0 {
				t.Errorf("the archive folder holds %v, %v", left, err)
			}
		})
	}
}

// An ignored file that can't be kept keeps the copy, and leaves nothing half
// kept behind.
func TestRemoveClone_KeepsACopyWhoseFilesCannotBeKept(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	ctx := context.Background()
	_, source := ignoringRepo(t)
	path := cloneOf(t, source)
	put(t, path, ".env", "MINE=1\n")
	err := os.Chmod(filepath.Join(path, ".env"), 0)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	_, err = gitops.RemoveClone(ctx, path, dir, "app", gitops.RemoveOptions{Now: time.Now, Base: source})
	if err == nil {
		t.Error("RemoveClone deleted a file it couldn't keep")
	}
	_, err = os.Lstat(filepath.Join(path, ".env"))
	if err != nil {
		t.Errorf("the copy's .env: %v", err)
	}
	left, err := os.ReadDir(dir)
	if err != nil || len(left) != 0 {
		t.Errorf("the archive folder holds %v, %v", left, err)
	}
}

// An archive of ignored files alone relies on origin for a commit its base
// never fetched.
func TestRestoreArchive_FetchesTheHeadItsBaseLacks(t *testing.T) {
	ctx := context.Background()
	remote, source := ignoringRepo(t)
	path := filepath.Join(t.TempDir(), "copy")
	mustGit(t, t.TempDir(), "clone", "-q", remote, path)
	commitFile(t, path, "pushed.txt", "pushed\n")
	mustGit(t, path, "push", "-q", "origin", "HEAD:refs/heads/agent")
	put(t, path, ".env", "MINE=1\n")
	archived, err := gitops.RemoveClone(ctx, path, t.TempDir(), "app", gitops.RemoveOptions{Now: time.Now, Base: source})
	if err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(t.TempDir(), "restored")
	err = gitops.RestoreArchive(ctx, archived, restored, "")
	if err != nil {
		t.Fatal(err)
	}
	assertContent(t, restored, "pushed.txt", "pushed\n")
	assertContent(t, restored, ".env", "MINE=1\n")
}

func TestStartAfresh_Clean(t *testing.T) {
	ctx := context.Background()
	for _, clean := range []bool{false, true} {
		name := "left as it is"
		if clean {
			name = "cleaned"
		}
		t.Run(name, func(t *testing.T) {
			_, source := ignoringRepo(t)
			path := cloneOf(t, source)
			mustGit(t, path, "switch", "-q", "-c", "agent")
			put(t, path, ".env", "MINE=1\n")
			put(t, path, "debug.log", "log\n")
			put(t, path, "node_modules/a/index.js", "a\n")
			// A repository inside an ignored folder may hold work.
			nested := filepath.Join(path, "node_modules", "nested")
			mustGit(t, path, "init", "-q", nested)
			opts := gitops.FreshStart{Now: time.Now, Branch: "agent", Ref: "origin/main", ArchiveDir: t.TempDir(), ArchiveName: "app", Base: source, Clean: clean}
			archived, err := gitops.StartAfresh(ctx, path, opts)
			if err != nil {
				t.Fatal(err)
			}
			_, err = os.Stat(filepath.Join(nested, ".git"))
			if err != nil {
				t.Errorf("the nested repository: %v", err)
			}
			if !clean {
				if archived != "" {
					t.Errorf("archived %s of a copy that keeps its files", archived)
				}
				assertContent(t, path, ".env", "MINE=1\n")
				assertContent(t, path, "debug.log", "log\n")
				return
			}
			assertGone(t, filepath.Join(path, ".env"))
			assertGone(t, filepath.Join(path, "debug.log"))
			assertGone(t, filepath.Join(path, "node_modules", "a"))
			restored := filepath.Join(t.TempDir(), "restored")
			err = gitops.RestoreArchive(ctx, archived, restored, "")
			if err != nil {
				t.Fatalf("restoring %q: %v", archived, err)
			}
			assertContent(t, restored, ".env", "MINE=1\n")
			assertGone(t, filepath.Join(restored, "debug.log"))
		})
	}
}
