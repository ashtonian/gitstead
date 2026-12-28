package gitops_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/gitops"
)

// remoteAndClone returns a bare remote with one pushed commit and a clone of it.
func remoteAndClone(t *testing.T) (remote, clone string) {
	t.Helper()
	root := t.TempDir()
	remote = filepath.Join(root, "remote.git")
	mustGit(t, root, "init", "-q", "--bare", "-b", "main", remote)
	clone = filepath.Join(root, "clone")
	mustGit(t, root, "clone", "-q", remote, clone)
	mustGit(t, clone, "config", "user.email", "test@test.com")
	mustGit(t, clone, "config", "user.name", "Test")
	writeFile(t, filepath.Join(clone, "a.txt"), []byte("a\n"))
	mustGit(t, clone, "add", ".")
	mustGit(t, clone, "commit", "-qm", "initial")
	mustGit(t, clone, "push", "-q", "origin", "HEAD:main")
	mustGit(t, clone, "remote", "set-head", "origin", "main")
	return remote, clone
}

func commitFile(t *testing.T, dir, name, content string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, name), []byte(content))
	mustGit(t, dir, "add", name)
	mustGit(t, dir, "commit", "-qm", "add "+name)
}

// A branch of the repo a clone was made from keeps the clone's commits only
// while that repo is there and is another one than the clone, which has no
// more than a copy of its own branches otherwise.
func TestInspectUniqueWork_Keeper(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		keeper func(t *testing.T, root, clone string) string
		// archive is what Keeper makes of keeper: whether an archive can lean
		// on it.
		archive  bool
		unpushed int
	}{
		{"another repository", func(t *testing.T, root, _ string) string {
			source := filepath.Join(root, "source")
			mustGit(t, root, "init", "-q", source)
			return source
		}, true, 0},
		{"none", func(*testing.T, string, string) string { return "" }, false, 1},
		{"one that is gone", func(_ *testing.T, root, _ string) string {
			gone := filepath.Join(root, "gone")
			return gone
		}, false, 1},
		{"the clone itself", func(_ *testing.T, _, clone string) string { return clone }, false, 1},
		{"the clone itself, through a symlink", func(t *testing.T, root, clone string) string {
			link := filepath.Join(root, "link")
			err := os.Symlink(clone, link)
			if err != nil {
				t.Fatal(err)
			}
			return link
		}, false, 1},
		{"one that borrows the clone's objects", func(t *testing.T, root, clone string) string {
			borrower := filepath.Join(root, "borrower")
			mustGit(t, root, "clone", "-q", "--reference", clone, filepath.Join(root, "remote.git"), borrower)
			return borrower
		}, false, 1},
		{"one that borrows them through another", func(t *testing.T, root, clone string) string {
			between := filepath.Join(root, "between")
			mustGit(t, root, "clone", "-q", "--shared", clone, between)
			borrower := filepath.Join(root, "borrower")
			mustGit(t, root, "clone", "-q", "--shared", between, borrower)
			return borrower
		}, false, 1},
		{"one that borrows another repository's", func(t *testing.T, root, _ string) string {
			borrower := filepath.Join(root, "borrower")
			mustGit(t, root, "clone", "-q", "--shared", filepath.Join(root, "remote.git"), borrower)
			return borrower
		}, true, 0},
		{"one whose objects are the clone's, linked", func(t *testing.T, root, clone string) string {
			source := filepath.Join(root, "source")
			mustGit(t, root, "init", "-q", source)
			objects := filepath.Join(source, ".git", "objects")
			err := os.RemoveAll(objects)
			if err != nil {
				t.Fatal(err)
			}
			err = os.Symlink(filepath.Join(clone, ".git", "objects"), objects)
			if err != nil {
				t.Fatal(err)
			}
			return source
		}, false, 1},
		{"one inside the clone", func(t *testing.T, _, clone string) string {
			source := filepath.Join(clone, ".cache", "source")
			mustGit(t, clone, "init", "-q", source)
			return source
		}, false, 1},
		{"a worktree of the clone", func(t *testing.T, root, clone string) string {
			linked := filepath.Join(root, "linked")
			mustGit(t, clone, "worktree", "add", "-q", "--detach", linked)
			return linked
		}, false, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, clone := remoteAndClone(t)
			commitFile(t, clone, "s.txt", "s\n")
			mustGit(t, clone, "update-ref", "refs/remotes/"+gitops.SourceRemote+"/main", "HEAD")
			keeper := tt.keeper(t, filepath.Dir(clone), clone)
			if gitops.HasGitDir(keeper) {
				mustGit(t, keeper, "fetch", "-q", clone, "HEAD:refs/heads/kept")
			}

			u, err := gitops.InspectUniqueWork(ctx, clone, keeper)
			if err != nil {
				t.Fatal(err)
			}
			if u.UnpushedCommits != tt.unpushed {
				t.Errorf("UnpushedCommits = %d, want %d", u.UnpushedCommits, tt.unpushed)
			}
			want := ""
			if tt.archive {
				want = keeper
			}
			got := gitops.Keeper(ctx, clone, keeper)
			if got != want {
				t.Errorf("Keeper = %q, want %q", got, want)
			}
		})
	}
}

// The repo of a linked worktree keeps its history when the worktree goes, but
// what that repo has of its own branches as a remote's keeps nothing more.
func TestInspectUniqueWork_KeeperOfAWorktree(t *testing.T) {
	ctx := context.Background()
	_, clone := remoteAndClone(t)
	linked := filepath.Join(filepath.Dir(clone), "linked")
	mustGit(t, clone, "worktree", "add", "-q", "--detach", linked)
	commitFile(t, linked, "s.txt", "s\n")
	mustGit(t, linked, "update-ref", "refs/remotes/"+gitops.SourceRemote+"/agent", "HEAD")

	got := gitops.Keeper(ctx, linked, clone)
	if got != clone {
		t.Errorf("Keeper = %q, want %q", got, clone)
	}
	got = gitops.Keeper(ctx, linked, linked)
	if got != "" {
		t.Errorf("Keeper of a worktree that is its own source = %q, want none", got)
	}
	u, err := gitops.InspectUniqueWork(ctx, linked, clone)
	if err != nil {
		t.Fatal(err)
	}
	if u.DetachedCommits != 1 {
		t.Errorf("DetachedCommits = %d, want 1", u.DetachedCommits)
	}
}

// A commit on a branch of the repo a clone was made from isn't the clone's own
// work while that repo has it. One the repo took from the clone still is: it
// can have come without its LFS objects, its history or its files.
func TestInspectUniqueWork_BranchesOfTheRepoItWasMadeFrom(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name     string
		change   func(t *testing.T, source, clone string)
		unpushed int
	}{
		{"one it started with", func(*testing.T, string, string) {}, 0},
		{"one that moved on since", func(t *testing.T, source, _ string) {
			commitFile(t, source, "next.txt", "next\n")
		}, 0},
		{"one merged and deleted since", func(t *testing.T, source, _ string) {
			mustGit(t, source, "switch", "-q", "main")
			mustGit(t, source, "merge", "-q", "--no-ff", "-m", "merge", "local")
			mustGit(t, source, "branch", "-q", "-D", "local")
		}, 0},
		{"one deleted since", func(t *testing.T, source, _ string) {
			mustGit(t, source, "switch", "-q", "main")
			mustGit(t, source, "branch", "-q", "-D", "local")
		}, 1},
		{"one deleted and collected since", func(t *testing.T, source, _ string) {
			mustGit(t, source, "switch", "-q", "main")
			mustGit(t, source, "branch", "-q", "-D", "local")
			mustGit(t, source, "reflog", "expire", "--expire=now", "--all")
			mustGit(t, source, "gc", "-q", "--prune=now")
		}, 1},
		{"one rewritten since", func(t *testing.T, source, _ string) {
			mustGit(t, source, "commit", "-q", "--amend", "-m", "rewritten")
		}, 1},
		{"one pushed to it", func(t *testing.T, _, clone string) {
			commitFile(t, clone, "mine.txt", "mine\n")
			mustGit(t, clone, "push", "-q", gitops.SourceRemote, "HEAD:refs/heads/mine")
		}, 0},
		{"one it fetched from the clone", func(t *testing.T, source, clone string) {
			commitFile(t, clone, "mine.txt", "mine\n")
			mustGit(t, source, "fetch", "-q", clone, "HEAD:refs/heads/mine")
		}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote, source := remoteAndClone(t)
			mustGit(t, source, "switch", "-qc", "local")
			commitFile(t, source, "local.txt", "local\n")
			clone := filepath.Join(t.TempDir(), "copy")
			err := gitops.CloneFromSource(ctx, source, clone, remote, "agent", "local", false, gitops.CloneOptions{})
			if err != nil {
				t.Fatal(err)
			}
			mustGit(t, clone, "config", "user.email", "test@test.com")
			mustGit(t, clone, "config", "user.name", "Test")
			tt.change(t, source, clone)

			u, err := gitops.InspectUniqueWork(ctx, clone, source)
			if err != nil {
				t.Fatal(err)
			}
			if u.UnpushedCommits != tt.unpushed {
				t.Errorf("UnpushedCommits = %d, want %d", u.UnpushedCommits, tt.unpushed)
			}
		})
	}
}

// A repo can have more branches than a command line holds commits.
func TestInspectUniqueWork_ManyBranchesInTheRepoItWasMadeFrom(t *testing.T) {
	ctx := context.Background()
	_, source := remoteAndClone(t)
	const branches = 30000
	var history strings.Builder
	for i := range branches {
		fmt.Fprintf(&history, "commit refs/heads/b%d\ncommitter t <t@example.com> %d +0000\ndata 0\nfrom refs/remotes/origin/main\n\n", i, i+1)
	}
	load := exec.Command("git", "-C", source, "fast-import", "--quiet")
	load.Stdin = strings.NewReader(history.String())
	out, err := load.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	mustGit(t, source, "pack-refs", "--all")
	clone := filepath.Join(t.TempDir(), "copy")
	err = gitops.CloneFromSource(ctx, source, clone, source, "agent", "b7", false, gitops.CloneOptions{})
	if err != nil {
		t.Fatal(err)
	}
	u, err := gitops.InspectUniqueWork(ctx, clone, source)
	if err != nil {
		t.Fatal(err)
	}
	if u.LostWithClone() {
		t.Errorf("unique work = %s, want none", u)
	}
	_, err = gitops.Landed(ctx, clone, source, "gitstead/b7", gitops.LocalWork())
	if err != nil {
		t.Fatal(err)
	}
}

func TestInspectUniqueWork(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name      string
		setup     func(t *testing.T, clone string)
		want      func(u gitops.UniqueWork) bool
		lostClone bool
	}{
		{"pushed and clean", func(t *testing.T, c string) {}, func(u gitops.UniqueWork) bool {
			deepEqual := reflect.DeepEqual(u, gitops.UniqueWork{})
			return deepEqual
		}, false},
		{"changed file", func(t *testing.T, c string) { writeFile(t, filepath.Join(c, "a.txt"), []byte("b\n")) },
			func(u gitops.UniqueWork) bool {
				ok := u.Changed == 1
				return ok
			}, true},
		{"untracked file", func(t *testing.T, c string) { writeFile(t, filepath.Join(c, "u.txt"), []byte("u\n")) },
			func(u gitops.UniqueWork) bool {
				ok := u.Untracked == 1 && u.Changed == 0
				return ok
			}, true},
		{"rename counts once", func(t *testing.T, c string) { mustGit(t, c, "mv", "a.txt", "b.txt") },
			func(u gitops.UniqueWork) bool {
				ok := u.Changed == 1
				return ok
			}, true},
		{"unpushed commit on another branch", func(t *testing.T, c string) {
			mustGit(t, c, "switch", "-qc", "feature")
			commitFile(t, c, "f.txt", "f\n")
			mustGit(t, c, "switch", "-q", "main")
		}, func(u gitops.UniqueWork) bool {
			ok := u.UnpushedCommits == 1
			return ok
		}, true},
		{"stash", func(t *testing.T, c string) {
			writeFile(t, filepath.Join(c, "a.txt"), []byte("stashed\n"))
			mustGit(t, c, "stash", "-q")
		}, func(u gitops.UniqueWork) bool {
			ok := u.Stashes == 1 && u.Changed == 0
			return ok
		}, true},
		{"stash whose log is expired", func(t *testing.T, c string) {
			writeFile(t, filepath.Join(c, "a.txt"), []byte("stashed\n"))
			mustGit(t, c, "stash", "-q")
			mustGit(t, c, "reflog", "expire", "--expire=now", "--all")
		}, func(u gitops.UniqueWork) bool {
			ok := u.Stashes == 1
			return ok
		}, true},
		{"commit pushed to a remote that is the clone itself", func(t *testing.T, c string) {
			commitFile(t, c, "s.txt", "s\n")
			mustGit(t, c, "remote", "add", "self", ".")
			mustGit(t, c, "fetch", "-q", "self")
		}, func(u gitops.UniqueWork) bool {
			ok := u.UnpushedCommits == 1
			return ok
		}, true},
		{"commit only a tag reaches", func(t *testing.T, c string) {
			commitFile(t, c, "t.txt", "t\n")
			mustGit(t, c, "tag", "kept")
			mustGit(t, c, "reset", "-q", "--hard", "origin/main")
		}, func(u gitops.UniqueWork) bool {
			ok := u.OtherRefCommits == 1 && u.UnpushedCommits == 0 && !u.LostWithWorktree()
			return ok
		}, true},
		{"gitstead's own backup refs aren't work", func(t *testing.T, c string) {
			mustGit(t, c, "update-ref", "refs/gitstead/backups/x", mustGit(t, c, "commit-tree", "-m", "wip", "HEAD^{tree}"))
		}, func(u gitops.UniqueWork) bool {
			deepEqual := reflect.DeepEqual(u, gitops.UniqueWork{})
			return deepEqual
		}, false},
		{"detached HEAD commit", func(t *testing.T, c string) {
			mustGit(t, c, "switch", "-q", "--detach")
			commitFile(t, c, "d.txt", "d\n")
		}, func(u gitops.UniqueWork) bool {
			ok := u.DetachedCommits == 1 && u.UnpushedCommits == 1
			return ok
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, clone := remoteAndClone(t)
			tt.setup(t, clone)
			u, err := gitops.InspectUniqueWork(ctx, clone, "")
			if err != nil {
				t.Fatal(err)
			}
			if !tt.want(u) {
				t.Errorf("unexpected unique work: %+v", u)
			}
			if u.LostWithClone() != tt.lostClone {
				t.Errorf("LostWithClone = %v, want %v (%s)", u.LostWithClone(), tt.lostClone, u)
			}
		})
	}
}

// A clone starts with the tags of the repository it was made from, such as a
// release's on no branch. Those stay when the clone goes, so only a tag made
// in the clone is work of its own.
func TestInspectUniqueWork_TagsOfTheRepoItWasMadeFrom(t *testing.T) {
	ctx := context.Background()
	release := func(t *testing.T, repo, tag string) {
		t.Helper()
		mustGit(t, repo, "switch", "-q", "--detach", "origin/main")
		commitFile(t, repo, tag+".txt", tag+"\n")
		mustGit(t, repo, "tag", "-a", "-m", tag, tag)
		mustGit(t, repo, "switch", "-q", "main")
	}
	tests := []struct {
		name  string
		setup func(t *testing.T, source, clone string)
		work  int // commits left as the clone's own
	}{
		{"only the repo's tags", func(t *testing.T, source, clone string) {}, 0},
		{"a tag the clone hasn't fetched", func(t *testing.T, source, clone string) {
			release(t, source, "v2")
		}, 0},
		{"a tag made in the clone", func(t *testing.T, source, clone string) {
			release(t, clone, "mine")
		}, 1},
		{"a tag made on the repo's", func(t *testing.T, source, clone string) {
			mustGit(t, clone, "switch", "-q", "--detach", "v1")
			commitFile(t, clone, "patch.txt", "patch\n")
			mustGit(t, clone, "tag", "v1-patched")
			mustGit(t, clone, "switch", "-q", "main")
		}, 1},
		{"a message of its own on a pushed commit", func(t *testing.T, source, clone string) {
			mustGit(t, clone, "tag", "-a", "-m", "a message", "noted", "origin/main")
		}, 1},
		{"a message a tag of the repo has too", func(t *testing.T, source, clone string) {
			mustGit(t, source, "tag", "-a", "-m", "a message", "noted", "main")
			mustGit(t, clone, "fetch", "-q", source, "refs/tags/noted:refs/tags/noted")
		}, 0},
		{"a message whose tag the repo has deleted", func(t *testing.T, source, clone string) {
			mustGit(t, source, "tag", "-a", "-m", "a message", "noted", "main")
			mustGit(t, clone, "fetch", "-q", source, "refs/tags/noted:refs/tags/noted")
			mustGit(t, source, "tag", "-d", "noted")
		}, 1},
		{"a tag the repo has deleted", func(t *testing.T, source, clone string) {
			mustGit(t, source, "tag", "-d", "v1")
		}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote, source := remoteAndClone(t)
			release(t, source, "v1")
			clone := filepath.Join(t.TempDir(), "copy")
			err := gitops.CloneFromSource(ctx, source, clone, remote, "agent", "main", false, gitops.CloneOptions{})
			if err != nil {
				t.Fatal(err)
			}
			mustGit(t, clone, "config", "user.email", "test@test.com")
			mustGit(t, clone, "config", "user.name", "Test")
			mustGit(t, clone, "branch", "-q", "main", "origin/main")
			tt.setup(t, source, clone)
			mustGit(t, clone, "switch", "-q", "agent")

			u, err := gitops.InspectUniqueWork(ctx, clone, source)
			if err != nil {
				t.Fatal(err)
			}
			if u.OtherRefCommits != tt.work || u.LostWithClone() != (tt.work > 0) {
				t.Errorf("unique work = %s, want %d commits of its own", u, tt.work)
			}
			// Not merged anywhere, so only the repo's own tags leave it landed.
			landed, err := gitops.Landed(ctx, clone, source, "origin/main", gitops.LocalWork())
			if err != nil {
				t.Fatal(err)
			}
			if landed != (tt.work == 0) {
				t.Errorf("Landed = %v with %d commits of its own", landed, tt.work)
			}
			archived, err := gitops.RemoveClone(ctx, clone, t.TempDir(), "copy", gitops.RemoveOptions{Now: time.Now, Base: source})
			if err != nil {
				t.Fatal(err)
			}
			if (archived != "") != (tt.work > 0) {
				t.Errorf("archived %q with %d commits of its own", archived, tt.work)
			}
		})
	}
}

// A tag of the repo a clone was made from keeps the clone's commits only where
// that repo is another than the clone and has all of them.
func TestInspectUniqueWork_TagsThatKeepNothing(t *testing.T) {
	ctx := context.Background()
	const id = "4d7a214614ab2935c943f9e0ff69d22eadbb8f32b1258daaa5e2ca24d17e2393"
	object := filepath.Join("lfs", "objects", id[:2], id[2:4], id)
	addObject := func(t *testing.T, repo string) {
		t.Helper()
		path := filepath.Join(repo, ".git", object)
		err := os.MkdirAll(filepath.Dir(path), 0o755)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, []byte("big\n"))
	}
	newRepo := func(t *testing.T) string {
		_, source := remoteAndClone(t)
		return source
	}
	cloned := func(args ...string) func(t *testing.T, clone string) string {
		setup := func(t *testing.T, clone string) string {
			mustGit(t, clone, "config", "uploadpack.allowFilter", "true")
			source := filepath.Join(t.TempDir(), "source")
			args := append([]string{"clone", "-q", "--branch", "mine"}, args...)
			mustGit(t, clone, append(args, "file://"+clone, source)...)
			return source
		}
		return setup
	}
	tests := []struct {
		name   string
		keeper func(t *testing.T, clone string) string
		work   int // commits left as the clone's own
	}{
		{"none", func(*testing.T, string) string { return "" }, 2},
		{"the clone itself", func(_ *testing.T, clone string) string { return clone }, 2},
		{"a repository without the tag", func(t *testing.T, _ string) string {
			source := newRepo(t)
			return source
		}, 2},
		{"one with all of it", func(t *testing.T, clone string) string {
			source := newRepo(t)
			mustGit(t, source, "fetch", "-q", clone, "tag", "mine")
			addObject(t, source)
			return source
		}, 0},
		{"one without its LFS object", func(t *testing.T, clone string) string {
			source := newRepo(t)
			mustGit(t, source, "fetch", "-q", clone, "tag", "mine")
			return source
		}, 2},
		{"one whose git prunes tags", func(t *testing.T, clone string) string {
			source := cloned()(t, clone)
			addObject(t, source)
			mustGit(t, source, "config", "fetch.pruneTags", "true")
			return source
		}, 2},
		{"one that fetches its remote's tags as its own", func(t *testing.T, clone string) string {
			source := cloned()(t, clone)
			addObject(t, source)
			mustGit(t, source, "config", "--add", "remote.origin.fetch", "+refs/tags/*:refs/tags/*")
			return source
		}, 2},
		{"one that says it doesn't prune tags", func(t *testing.T, clone string) string {
			source := cloned()(t, clone)
			addObject(t, source)
			mustGit(t, source, "config", "--add", "fetch.pruneTags", "true")
			mustGit(t, source, "config", "--add", "fetch.pruneTags", "false")
			mustGit(t, source, "config", "remote.origin.pruneTags", "false")
			return source
		}, 0},
		{"a shallow one", cloned("--depth", "1"), 2},
		{"a partial one", cloned("--filter=blob:none", "--no-checkout"), 2},
		{"a partial one no longer marked so", func(t *testing.T, clone string) string {
			source := cloned("--filter=blob:none", "--no-checkout")(t, clone)
			mustGit(t, source, "remote", "remove", "origin")
			return source
		}, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, clone := remoteAndClone(t)
			mustGit(t, clone, "switch", "-q", "--detach")
			commitFile(t, clone, "mine.txt", "mine\n")
			commitFile(t, clone, "big.bin", "version https://git-lfs.github.com/spec/v1\noid sha256:"+id+"\nsize 4\n")
			mustGit(t, clone, "tag", "mine")
			mustGit(t, clone, "switch", "-q", "main")
			keeper := tt.keeper(t, clone)
			addObject(t, clone)

			u, err := gitops.InspectUniqueWork(ctx, clone, keeper)
			if err != nil {
				t.Fatal(err)
			}
			if u.OtherRefCommits != tt.work {
				t.Errorf("%s, want %d commits only its tag reaches", u, tt.work)
			}
		})
	}
}

// A repo whose tag names a commit it lost can't say what its tags keep.
func TestInspectUniqueWork_ADamagedTagIsAnError(t *testing.T) {
	_, clone := remoteAndClone(t)
	mustGit(t, clone, "switch", "-q", "--detach")
	commitFile(t, clone, "mine.txt", "mine\n")
	mustGit(t, clone, "tag", "mine")
	tagged := mustGit(t, clone, "rev-parse", "HEAD")
	_, damaged := remoteAndClone(t)
	writeFile(t, filepath.Join(damaged, ".git", "refs", "tags", "mine"), []byte(tagged+"\n"))
	u, err := gitops.InspectUniqueWork(context.Background(), clone, damaged)
	if err == nil && !u.LostWithClone() {
		t.Error("a repository that lost the commit keeps it")
	}
}

// A clone missing a commit one of its own refs names is damaged: that is an
// error, not a commit to pass over as a tag it hasn't fetched is.
func TestInspectUniqueWork_AMissingCommitIsAnError(t *testing.T) {
	_, clone := remoteAndClone(t)
	_, source := remoteAndClone(t)
	ref := filepath.Join(clone, ".git", "refs", "heads", "broken")
	writeFile(t, ref, []byte("1111111111111111111111111111111111111111\n"))
	u, err := gitops.InspectUniqueWork(context.Background(), clone, source)
	if err == nil {
		t.Errorf("inspected a damaged clone as %s", u)
	}
}

func TestInspectUniqueWork_NoRemoteMeansEverythingIsUnique(t *testing.T) {
	u, err := gitops.InspectUniqueWork(context.Background(), setupTestRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	if u.UnpushedCommits != 1 || !u.LostWithClone() {
		t.Fatalf("a repo with no remote holds only unique commits, got %+v", u)
	}
}

// A crash can leave refs/stash empty with the stashes still in its log. That
// is an error, never "no stashes"; a stash popped leaves nothing behind.
func TestInspectUniqueWork_DamagedStashIsAnError(t *testing.T) {
	ctx := context.Background()
	_, clone := remoteAndClone(t)
	stash := func() {
		writeFile(t, filepath.Join(clone, "a.txt"), []byte("stashed\n"))
		mustGit(t, clone, "stash", "-q")
	}
	stash()
	mustGit(t, clone, "stash", "drop", "-q")
	u, err := gitops.InspectUniqueWork(ctx, clone, "")
	if err != nil || u.LostWithClone() {
		t.Errorf("with its one stash dropped: %s, %v; want no work", u, err)
	}
	stash()
	writeFile(t, filepath.Join(clone, ".git", "refs", "stash"), nil)
	u, err = gitops.InspectUniqueWork(ctx, clone, "")
	if err == nil {
		t.Errorf("inspected a clone with a damaged stash as %s", u)
	}
}

func TestInspectUniqueWork_NotARepoIsAnError(t *testing.T) {
	_, err := gitops.InspectUniqueWork(context.Background(), t.TempDir(), "")
	if err == nil {
		t.Fatal("a directory that is not a repo must be an error, never \"no unique work\"")
	}
}

// Everything deleting a clone would lose comes back from its archive alone:
// the upstream is gone too, as it is when stale cleanup deletes a clone.
func TestRemoveClone_ArchiveRestoresWithoutTheUpstream(t *testing.T) {
	ctx := context.Background()
	remote, clone := remoteAndClone(t)
	mustGit(t, clone, "switch", "-qc", "feature")
	commitFile(t, clone, "feature.txt", "unpushed\n")
	writeFile(t, filepath.Join(clone, "a.txt"), []byte("stashed\n"))
	mustGit(t, clone, "stash", "-q")
	writeFile(t, filepath.Join(clone, "a.txt"), []byte("dirty\n"))
	writeFile(t, filepath.Join(clone, "notes.txt"), []byte("untracked\n"))
	featureTip := mustGit(t, clone, "rev-parse", "feature")

	archiveDir := t.TempDir()
	bundle, err := gitops.RemoveClone(ctx, clone, archiveDir, "github.com/acme/app", gitops.RemoveOptions{Now: time.Now})
	if err != nil {
		t.Fatalf("RemoveClone: %v", err)
	}
	if bundle == "" {
		t.Fatal("unique work must produce an archive")
	}
	_, err = os.Stat(clone)
	if !os.IsNotExist(err) {
		t.Fatalf("clone should be deleted, stat err = %v", err)
	}
	err = os.RemoveAll(remote)
	if err != nil {
		t.Fatal(err)
	}

	restored := filepath.Join(t.TempDir(), "restored")
	err = gitops.RestoreArchive(ctx, bundle, restored, "")
	if err != nil {
		t.Fatalf("RestoreArchive: %v", err)
	}
	got := mustGit(t, restored, "symbolic-ref", "--short", "HEAD")
	if got != "feature" {
		t.Errorf("HEAD = %s, want feature", got)
	}
	got = mustGit(t, restored, "rev-parse", "HEAD")
	if got != featureTip {
		t.Errorf("feature = %s, want %s", got, featureTip)
	}
	for name, want := range map[string]string{"a.txt": "dirty\n", "notes.txt": "untracked\n", "feature.txt": "unpushed\n"} {
		content, _ := os.ReadFile(filepath.Join(restored, name))
		if string(content) != want {
			t.Errorf("restored %s = %q, want %q", name, content, want)
		}
	}
	got = mustGit(t, restored, "show", "stash@{0}:a.txt")
	if got != "stashed" {
		t.Errorf("restored stash = %q", got)
	}
	got = mustGit(t, restored, "remote", "get-url", "origin")
	if got != remote {
		t.Errorf("origin = %s, want %s", got, remote)
	}
	refs := mustGit(t, restored, "for-each-ref", "refs/gitstead/archive/")
	if refs != "" {
		t.Errorf("the archive's own refs are left in the restore:\n%s", refs)
	}
}

// The history of a shallow clone stops short, so its bundle holds commits
// whose parents it doesn't. Its archive restores all the same, with gitstead
// and by hand, and the history can be completed from the remote then.
func TestRemoveClone_ArchiveOfAShallowClone(t *testing.T) {
	ctx := context.Background()
	remote, seed := remoteAndClone(t)
	commitFile(t, seed, "b.txt", "b\n")
	mustGit(t, seed, "push", "-q", "origin", "HEAD:main")
	root := t.TempDir()
	clone := filepath.Join(root, "shallow")
	mustGit(t, root, "clone", "-q", "--depth", "1", "file://"+remote, clone)
	mustGit(t, clone, "config", "user.email", "test@test.com")
	mustGit(t, clone, "config", "user.name", "Test")
	commitFile(t, clone, "mine.txt", "mine\n")
	writeFile(t, filepath.Join(clone, "draft.txt"), []byte("draft\n"))
	head := mustGit(t, clone, "rev-parse", "HEAD")

	bundle, err := gitops.RemoveClone(ctx, clone, filepath.Join(root, "archive"), "shallow", gitops.RemoveOptions{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	meta, _, err := gitops.ReadArchive(bundle)
	if err != nil {
		t.Fatal(err)
	}
	byHand := exec.Command("sh", "-c", meta.Restore)
	byHand.Dir = root
	out, err := byHand.CombinedOutput()
	if err != nil {
		t.Errorf("%s: %v\n%s", meta.Restore, err, out)
	} else {
		mustGit(t, filepath.Join(root, "restored"), "cat-file", "-e", head+"^{tree}")
	}

	dest := filepath.Join(root, "again")
	err = gitops.RestoreArchive(ctx, bundle, dest, "")
	if err != nil {
		t.Fatal(err)
	}
	got := mustGit(t, dest, "rev-parse", "HEAD")
	if got != head {
		t.Errorf("restored HEAD = %s, want %s", got, head)
	}
	mustGit(t, dest, "fsck", "--full")
	_, err = os.Stat(filepath.Join(dest, "draft.txt"))
	if err != nil {
		t.Errorf("the untracked file isn't restored: %v", err)
	}
	mustGit(t, dest, "fetch", "-q", "--unshallow", "origin")
	commits := mustGit(t, dest, "rev-list", "--count", "HEAD")
	if commits != "3" {
		t.Errorf("after completing the history HEAD has %s commits, want 3", commits)
	}
}

// A stash outlives its entry in the log, which reflog commands drop without
// it. Those the log still lists are archived with it.
func TestRemoveClone_ArchivesAStashItsLogLacks(t *testing.T) {
	tests := []struct {
		name string
		drop []string
		want []string // the stashes' content, latest first
	}{
		{"the whole log expired", []string{"reflog", "expire", "--expire=now", "--all"}, []string{"third"}},
		{"its entry deleted", []string{"reflog", "delete", "stash@{0}"}, []string{"third", "second", "first"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			_, clone := remoteAndClone(t)
			for _, content := range []string{"first", "second", "third"} {
				writeFile(t, filepath.Join(clone, "a.txt"), []byte(content+"\n"))
				mustGit(t, clone, "stash", "-q")
			}
			mustGit(t, clone, tt.drop...)

			bundle, err := gitops.RemoveClone(ctx, clone, t.TempDir(), "app", gitops.RemoveOptions{Now: time.Now})
			if err != nil {
				t.Fatal(err)
			}
			restored := filepath.Join(t.TempDir(), "restored")
			err = gitops.RestoreArchive(ctx, bundle, restored, "")
			if err != nil {
				t.Fatal(err)
			}
			listed := strings.Fields(mustGit(t, restored, "rev-list", "--walk-reflogs", "refs/stash"))
			var got []string
			for _, stash := range listed {
				got = append(got, mustGit(t, restored, "show", stash+":a.txt"))
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("restored stashes hold %q, want %q", got, tt.want)
			}
		})
	}
}

// Git names a submodule's remote, as clone.defaultRemoteName has it: what any
// remote of it has is pushed.
func TestInspectUniqueWork_SubmoduleRemoteOfAnyName(t *testing.T) {
	ctx := context.Background()
	remote, clone := remoteAndClone(t)
	mustGit(t, clone, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", remote, "sub")
	mustGit(t, clone, "commit", "-qm", "add sub")
	mustGit(t, clone, "push", "-q", "origin", "HEAD:main")
	sub := filepath.Join(clone, "sub")
	mustGit(t, sub, "remote", "rename", "origin", "upstream")

	u, err := gitops.InspectUniqueWork(ctx, clone, "")
	if err != nil || u.LostWithClone() {
		t.Errorf("a submodule as it was checked out: %s, %v; want no work", u, err)
	}
	mustGit(t, sub, "config", "user.email", "test@test.com")
	mustGit(t, sub, "config", "user.name", "Test")
	commitFile(t, sub, "one.txt", "1\n")
	u, err = gitops.InspectUniqueWork(ctx, clone, "")
	if err != nil || u.Submodules["sub"].UnpushedCommits != 1 {
		t.Errorf("a submodule with a commit of its own: %s, %v; want it to count", u, err)
	}
}

// A commit only a tag reaches is unique work: deleting the clone would lose it.
func TestRemoveClone_ArchivesTagOnlyCommits(t *testing.T) {
	ctx := context.Background()
	remote, clone := remoteAndClone(t)
	commitFile(t, clone, "treasure.txt", "unique\n")
	tip := mustGit(t, clone, "rev-parse", "HEAD")
	mustGit(t, clone, "tag", "saved-work")
	mustGit(t, clone, "reset", "-q", "--hard", "origin/main")

	bundle, err := gitops.RemoveClone(ctx, clone, t.TempDir(), "app", gitops.RemoveOptions{Now: time.Now})
	if err != nil || bundle == "" {
		t.Fatalf("RemoveClone = %q, %v; want an archive of the tagged commit", bundle, err)
	}
	err = os.RemoveAll(remote)
	if err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(t.TempDir(), "restored")
	err = gitops.RestoreArchive(ctx, bundle, restored, "")
	if err != nil {
		t.Fatal(err)
	}
	got := mustGit(t, restored, "rev-parse", "saved-work^{commit}")
	if got != tip {
		t.Errorf("saved-work = %s, want %s", got, tip)
	}
}

// Deleting a clone git is busy in could catch it half-changed, so it is kept,
// whether its work is saved or discarded.
func TestRemoveClone_KeepsAcloneGitIsBusyIn(t *testing.T) {
	tests := []struct {
		name string
		busy func(t *testing.T, gitDir string)
	}{
		{"index.lock", func(t *testing.T, g string) { writeFile(t, filepath.Join(g, "index.lock"), nil) }},
		{"a ref's lock", func(t *testing.T, g string) { writeFile(t, filepath.Join(g, "refs", "heads", "main.lock"), nil) }},
		{"gc running", func(t *testing.T, g string) { writeFile(t, filepath.Join(g, "gc.pid"), []byte("1 host")) }},
		{"rebase in progress", func(t *testing.T, g string) {
			err := os.Mkdir(filepath.Join(g, "rebase-merge"), 0o755)
			if err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tt := range tests {
		for _, discard := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/discard=%v", tt.name, discard), func(t *testing.T) {
				_, clone := remoteAndClone(t)
				tt.busy(t, filepath.Join(clone, ".git"))
				_, err := gitops.RemoveClone(context.Background(), clone, t.TempDir(), "app", gitops.RemoveOptions{Now: time.Now, Discard: discard})
				if !errors.Is(err, gitops.ErrBusy) {
					t.Fatalf("RemoveClone = %v, want ErrBusy", err)
				}
				if !gitops.HasGitDir(clone) {
					t.Fatal("the clone was deleted")
				}
			})
		}
	}
}

// A workspace copy's bundle leans on the default branch of the repo it was
// made from, and holds what that lacks; when the repo names no default
// branch, it holds everything.
func TestRemoveClone_BundleLeansOnItsBase(t *testing.T) {
	ctx := context.Background()
	remote, base := remoteAndClone(t)
	newCopy := func(t *testing.T) string {
		copyPath := filepath.Join(t.TempDir(), "copy")
		mustGit(t, base, "clone", "-q", remote, copyPath)
		mustGit(t, copyPath, "config", "user.email", "test@test.com")
		mustGit(t, copyPath, "config", "user.name", "Test")
		return copyPath
	}
	readMeta := func(t *testing.T, bundle string) gitops.ArchiveMeta {
		meta, _, err := gitops.ReadArchive(bundle)
		if err != nil {
			t.Fatal(err)
		}
		return meta
	}

	t.Run("base holds the history", func(t *testing.T) {
		copyPath := newCopy(t)
		commitFile(t, copyPath, "agent.txt", "work\n")
		tip := mustGit(t, copyPath, "rev-parse", "HEAD")
		bundle, err := gitops.RemoveClone(ctx, copyPath, t.TempDir(), "copy", gitops.RemoveOptions{Now: time.Now, Base: base, Repo: "example.com/o/app"})
		if err != nil {
			t.Fatal(err)
		}
		meta := readMeta(t, bundle)
		if meta.Complete || meta.Base != base || meta.Repo != "example.com/o/app" {
			t.Fatalf("meta = %+v, want a bundle leaning on example.com/o/app at %s", meta, base)
		}
		restored := filepath.Join(t.TempDir(), "restored")
		err = gitops.RestoreArchive(ctx, bundle, restored, "")
		if err != nil {
			t.Fatal(err)
		}
		got := mustGit(t, restored, "rev-parse", "HEAD")
		if got != tip {
			t.Errorf("HEAD = %s, want %s", got, tip)
		}
	})

	t.Run("base is behind the copy", func(t *testing.T) {
		copyPath := newCopy(t)
		other := filepath.Join(t.TempDir(), "other")
		mustGit(t, base, "clone", "-q", remote, other)
		mustGit(t, other, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "upstream moved")
		mustGit(t, other, "push", "-q", "origin", "HEAD:main")
		mustGit(t, copyPath, "pull", "-q", "--ff-only")
		commitFile(t, copyPath, "agent.txt", "work\n")
		tip := mustGit(t, copyPath, "rev-parse", "HEAD")

		bundle, err := gitops.RemoveClone(ctx, copyPath, t.TempDir(), "copy", gitops.RemoveOptions{Now: time.Now, Base: base})
		if err != nil {
			t.Fatal(err)
		}
		meta := readMeta(t, bundle)
		if meta.Complete {
			t.Error("the bundle holds history its base has")
		}
		restored := filepath.Join(t.TempDir(), "restored")
		err = gitops.RestoreArchive(ctx, bundle, restored, "")
		if err != nil {
			t.Fatal(err)
		}
		head := mustGit(t, restored, "rev-parse", "HEAD")
		if head != tip {
			t.Errorf("HEAD = %s, want %s", head, tip)
		}
	})

	// The branch base has checked out tracks a branch of its own, which the
	// copy has one of by the same name.
	t.Run("base names no default branch", func(t *testing.T) {
		copyPath := newCopy(t)
		commitFile(t, copyPath, "agent.txt", "work on main\n")
		onMain := mustGit(t, copyPath, "rev-parse", "HEAD")
		mustGit(t, copyPath, "switch", "-q", "-c", "feature", "origin/main")
		commitFile(t, copyPath, "feature.txt", "work\n")
		_, unnamed := remoteAndClone(t)
		mustGit(t, unnamed, "remote", "set-url", "origin", remote)
		mustGit(t, unnamed, "fetch", "-q", "origin")
		mustGit(t, unnamed, "reset", "-q", "--hard", "origin/main")
		mustGit(t, unnamed, "remote", "set-head", "origin", "--delete")
		mustGit(t, unnamed, "switch", "-q", "-c", "topic", "--track", "main")

		bundle, err := gitops.RemoveClone(ctx, copyPath, t.TempDir(), "copy", gitops.RemoveOptions{Now: time.Now, Base: unnamed})
		if err != nil {
			t.Fatal(err)
		}
		meta := readMeta(t, bundle)
		if !meta.Complete {
			t.Errorf("meta = %+v, want a complete bundle", meta)
		}
		restored := filepath.Join(t.TempDir(), "restored")
		err = gitops.RestoreArchive(ctx, bundle, restored, "")
		if err != nil {
			t.Fatal(err)
		}
		got := mustGit(t, restored, "rev-parse", "main")
		if got != onMain {
			t.Errorf("main = %s, want its unpushed commit %s", got, onMain)
		}
	})
}

// A repo other archives lean on is archived whole, unique work or not.
func TestRemoveClone_KeepHistoryArchivesAcleanClone(t *testing.T) {
	ctx := context.Background()
	remote, clone := remoteAndClone(t)
	tip := mustGit(t, clone, "rev-parse", "HEAD")
	bundle, err := gitops.RemoveClone(ctx, clone, t.TempDir(), "app", gitops.RemoveOptions{Now: time.Now, KeepHistory: true})
	if err != nil || bundle == "" {
		t.Fatalf("RemoveClone = %q, %v; want an archive", bundle, err)
	}
	err = os.RemoveAll(remote)
	if err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(t.TempDir(), "restored")
	err = gitops.RestoreArchive(ctx, bundle, restored, "")
	if err != nil {
		t.Fatal(err)
	}
	got := mustGit(t, restored, "rev-parse", "origin/main")
	if got != tip {
		t.Errorf("origin/main = %s, want %s", got, tip)
	}
}

func TestRemoveClone_NothingUniqueNeedsNoArchive(t *testing.T) {
	_, clone := remoteAndClone(t)
	bundle, err := gitops.RemoveClone(context.Background(), clone, t.TempDir(), "x", gitops.RemoveOptions{Now: time.Now})
	if err != nil || bundle != "" {
		t.Fatalf("clean pushed clone: bundle=%q err=%v", bundle, err)
	}
	_, err = os.Stat(clone)
	if !os.IsNotExist(err) {
		t.Fatal("clone should be deleted")
	}
}

func TestRemoveClone_UninspectableIsKept(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b", "not-a-repo")
	err := os.MkdirAll(dir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "precious.txt"), []byte("keep\n"))
	_, err = gitops.RemoveClone(context.Background(), dir, t.TempDir(), "x", gitops.RemoveOptions{Now: time.Now})
	if err == nil {
		t.Fatal("RemoveClone must fail when it cannot inspect the directory")
	}
	_, err = os.Stat(filepath.Join(dir, "precious.txt"))
	if err != nil {
		t.Fatalf("an uninspectable directory must be kept: %v", err)
	}
}

// Removing a worktree keeps its branch in the source repo and archives only
// the working tree.
// A nested repository can't go into the archive, so the clone is kept.
func TestRemoveClone_NestedRepoIsKept(t *testing.T) {
	_, clone := remoteAndClone(t)
	nested := filepath.Join(clone, "vendor-repo")
	mustGit(t, clone, "init", "-q", nested)
	writeFile(t, filepath.Join(nested, "only-copy.txt"), []byte("x"))

	_, err := gitops.RemoveClone(context.Background(), clone, t.TempDir(), "x", gitops.RemoveOptions{Now: time.Now})
	if err == nil {
		t.Fatal("RemoveClone must refuse a clone holding a nested repository")
	}
	_, err = os.Stat(filepath.Join(nested, "only-copy.txt"))
	if err != nil {
		t.Fatalf("nested repository was deleted: %v", err)
	}
}

func TestRemoveClone_AlreadyGoneIsRemoved(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "a", "b", "gone")
	bundle, err := gitops.RemoveClone(context.Background(), gone, t.TempDir(), "x", gitops.RemoveOptions{Now: time.Now})
	if err != nil || bundle != "" {
		t.Fatalf("a clone already gone counts as removed: bundle=%q err=%v", bundle, err)
	}
}

func TestRemoveClone_RefusesRelativePath(t *testing.T) {
	_, err := gitops.RemoveClone(context.Background(), "repo", t.TempDir(), "x", gitops.RemoveOptions{Now: time.Now})
	if err == nil {
		t.Fatal("RemoveClone must refuse a relative path")
	}
}

func TestRemoveWorktree_KeepsBranchAndArchivesWorkingTree(t *testing.T) {
	ctx := context.Background()
	_, source := remoteAndClone(t)
	wt := filepath.Join(t.TempDir(), "agent-1")
	mustGit(t, source, "worktree", "add", "-q", "-b", "agents/app/agent-1", wt)
	commitFile(t, wt, "agent.txt", "committed\n")
	writeFile(t, filepath.Join(wt, "agent.txt"), []byte("uncommitted\n"))
	tip := mustGit(t, wt, "rev-parse", "HEAD")

	_, err := gitops.Backup(ctx, wt, gitops.NewBackupConfig(gitops.WithStrategy("stash-ref")))
	if err != nil {
		t.Fatal(err)
	}

	bundle, err := gitops.RemoveWorktree(ctx, source, wt, t.TempDir(), "app-agent-1", gitops.RemoveOptions{Now: time.Now})
	if err != nil {
		t.Fatalf("RemoveWorktree: %v", err)
	}
	backups := mustGit(t, source, "for-each-ref", "refs/gitstead/backups/")
	if backups != "" {
		t.Errorf("a removed worktree's backup refs must go with it:\n%s", backups)
	}
	_, err = os.Stat(wt)
	if !os.IsNotExist(err) {
		t.Fatal("worktree directory should be removed")
	}
	got := mustGit(t, source, "rev-parse", "agents/app/agent-1")
	if got != tip {
		t.Errorf("branch must survive in the source repo: got %s want %s", got, tip)
	}
	if bundle == "" {
		t.Fatal("uncommitted worktree changes must be archived")
	}
	mustGit(t, source, "fetch", "-q", bundle, "+refs/gitstead/archive/*:refs/restored/*")
	refs := mustGit(t, source, "for-each-ref", "--format=%(refname)", "refs/restored/")
	var worktreeRef string
	for _, r := range strings.Split(refs, "\n") {
		if strings.HasSuffix(r, "/worktree") {
			worktreeRef = r
		}
	}
	if worktreeRef == "" {
		t.Fatalf("missing worktree snapshot ref in:\n%s", refs)
	}
	got = mustGit(t, source, "show", worktreeRef+":agent.txt")
	if got != "uncommitted" {
		t.Errorf("restored worktree file = %q", got)
	}

	// Its branch commit is in no remote, and in the repository it was a
	// worktree of, the archive's base, only until the branch goes.
	for _, ref := range append(strings.Split(refs, "\n"), "refs/heads/agents/app/agent-1") {
		mustGit(t, source, "update-ref", "-d", ref)
	}
	mustGit(t, source, "reflog", "expire", "--expire=now", "--all")
	mustGit(t, source, "gc", "-q", "--prune=now")
	restored := filepath.Join(t.TempDir(), "restored")
	err = gitops.RestoreArchive(ctx, bundle, restored, "")
	if err != nil {
		t.Fatalf("restoring the worktree's archive: %v", err)
	}
	agentWork, _ := os.ReadFile(filepath.Join(restored, "agent.txt"))
	if string(agentWork) != "uncommitted\n" {
		t.Errorf("restored agent.txt = %q", agentWork)
	}
}

// A submodule comes with the tags of its remote too. Those the same submodule
// has in the repo a copy was made from aren't the copy's work; one made in the
// copy is, and so are all of them when that repo is the copy.
func TestInspectUniqueWork_TagsOfASubmodule(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	subRemote, seed := remoteAndClone(t)
	mustGit(t, seed, "switch", "-q", "--detach")
	commitFile(t, seed, "release.txt", "v1\n")
	mustGit(t, seed, "tag", "v1")
	mustGit(t, seed, "push", "-q", "origin", "v1")
	remote, source := remoteAndClone(t)
	mustGit(t, source, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subRemote, "lib")
	mustGit(t, source, "commit", "-qm", "add lib")
	mustGit(t, source, "push", "-q", "origin", "HEAD:main")
	clone := filepath.Join(root, "copy")
	mustGit(t, root, "-c", "protocol.file.allow=always", "clone", "-q", "--recurse-submodules", remote, clone)
	worktree := filepath.Join(root, "worktree")
	mustGit(t, source, "worktree", "add", "-q", "--detach", worktree)
	mustGit(t, worktree, "-c", "protocol.file.allow=always", "submodule", "update", "-q", "--init")

	held := func(repo, keeper string) bool {
		t.Helper()
		u, err := gitops.InspectUniqueWork(ctx, repo, keeper)
		if err != nil {
			t.Fatal(err)
		}
		_, found := u.Submodules["lib"]
		return found
	}
	if held(clone, source) {
		t.Error("a clone is held by a tag its repo's submodule has")
	}
	if held(worktree, source) {
		t.Error("a worktree is held by a tag its repo's submodule has")
	}
	if !held(clone, "") || !held(clone, clone) {
		t.Error("a tag nothing else is known to have doesn't hold the clone")
	}
	lib := filepath.Join(clone, "lib")
	mustGit(t, lib, "config", "user.email", "test@test.com")
	mustGit(t, lib, "config", "user.name", "Test")
	mustGit(t, lib, "switch", "-q", "--detach")
	commitFile(t, lib, "mine.txt", "mine\n")
	mustGit(t, lib, "tag", "mine")
	mustGit(t, lib, "switch", "-q", "--detach", "origin/main")
	if !held(clone, source) {
		t.Error("a tag made in the clone's submodule doesn't hold it")
	}
}

// A submodule's own unpushed commits and changes are unique work of the copy
// that checked it out, and are archived before the copy is deleted.
func TestRemoveClone_ArchivesSubmoduleWork(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	subRemote := filepath.Join(root, "sub.git")
	mustGit(t, root, "init", "-q", "--bare", "-b", "main", subRemote)
	seed := filepath.Join(root, "seed")
	mustGit(t, root, "clone", "-q", subRemote, seed)
	mustGit(t, seed, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "s")
	mustGit(t, seed, "push", "-q", "origin", "HEAD:main")

	superRemote := filepath.Join(root, "super.git")
	mustGit(t, root, "init", "-q", "--bare", "-b", "main", superRemote)
	clone := filepath.Join(root, "clone")
	mustGit(t, root, "clone", "-q", superRemote, clone)
	mustGit(t, clone, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subRemote, "lib")
	mustGit(t, clone, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "add lib")
	mustGit(t, clone, "push", "-q", "origin", "HEAD:main")

	sub := filepath.Join(clone, "lib")
	mustGit(t, sub, "checkout", "-q", "-b", "work")
	mustGit(t, sub, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "unpushed")
	writeFile(t, filepath.Join(sub, "wip.txt"), []byte("wip\n"))

	work, err := gitops.InspectUniqueWork(ctx, clone, "")
	if err != nil {
		t.Fatal(err)
	}
	w, ok := work.Submodules["lib"]
	if !ok || w.UnpushedCommits != 1 || w.Untracked != 1 || !work.LostWithClone() || !work.LostWithWorktree() {
		t.Fatalf("work = %+v", work)
	}
	archive := filepath.Join(root, "archive")
	path, err := gitops.RemoveClone(ctx, clone, archive, "super", gitops.RemoveOptions{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	_, err = os.Stat(clone)
	if !os.IsNotExist(err) {
		t.Fatal("the clone wasn't removed")
	}
	var meta gitops.ArchiveMeta
	data, err := os.ReadFile(strings.TrimSuffix(path, ".bundle") + ".json")
	if err != nil || json.Unmarshal(data, &meta) != nil {
		t.Fatalf("meta: %s, %v", data, err)
	}
	subBundle := meta.Submodules["lib"]
	if subBundle == "" {
		t.Fatalf("no submodule archive in %+v", meta)
	}
	heads := mustGit(t, root, "bundle", "list-heads", subBundle)
	if !strings.Contains(heads, "refs/heads/work") || !strings.Contains(heads, "worktree") {
		t.Errorf("the submodule's bundle lacks its branch or working tree:\n%s", heads)
	}

	restored := filepath.Join(root, "restored")
	err = gitops.RestoreArchive(ctx, path, restored, "")
	if err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(restored, "lib")
	got := mustGit(t, lib, "symbolic-ref", "--short", "HEAD")
	if got != "work" {
		t.Errorf("restored submodule is on %s, want work", got)
	}
	wip, _ := os.ReadFile(filepath.Join(lib, "wip.txt"))
	if string(wip) != "wip\n" {
		t.Errorf("restored submodule's wip.txt = %q", wip)
	}
}

// A clone's Git LFS objects aren't in a bundle, which holds pointers to
// them: they are kept beside it, hardlinked.
func TestRemoveClone_KeepsLFSObjects(t *testing.T) {
	ctx := context.Background()
	_, clone := remoteAndClone(t)
	objects := filepath.Join(clone, ".git", "lfs", "objects", "ab", "cd")
	err := os.MkdirAll(objects, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(objects, "abcd1234"), []byte("big file\n"))
	writeFile(t, filepath.Join(clone, "wip.txt"), []byte("wip\n"))

	path, err := gitops.RemoveClone(ctx, clone, filepath.Join(t.TempDir(), "archive"), "app", gitops.RemoveOptions{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	var meta gitops.ArchiveMeta
	data, _ := os.ReadFile(strings.TrimSuffix(path, ".bundle") + ".json")
	err = json.Unmarshal(data, &meta)
	if err != nil || meta.LFS == "" {
		t.Fatalf("meta: %s, %v", data, err)
	}
	got, err := os.ReadFile(filepath.Join(meta.LFS, "ab", "cd", "abcd1234"))
	if err != nil || string(got) != "big file\n" {
		t.Errorf("the LFS object wasn't kept: %q, %v", got, err)
	}
}

// A token someone put in a remote's URL never reaches an archive's
// description, which gitstead prints and serves as JSON.
func TestRemoveClone_ArchiveKeepsNoCredentials(t *testing.T) {
	ctx := context.Background()
	_, clone := remoteAndClone(t)
	writeFile(t, filepath.Join(clone, "wip.txt"), []byte("wip\n"))
	mustGit(t, clone, "remote", "add", "backup", "https://alice:not-a-real-token@example.invalid/o/r.git")
	bundle, err := gitops.RemoveClone(ctx, clone, t.TempDir(), "app", gitops.RemoveOptions{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(strings.TrimSuffix(bundle, ".bundle") + ".json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "not-a-real-token") || !strings.Contains(string(data), "https://example.invalid/o/r.git") {
		t.Errorf("archive description:\n%s", data)
	}
}

// A restore that fails leaves nothing at its destination, nor beside it.
func TestRestoreArchive_FailureLeavesNothing(t *testing.T) {
	ctx := context.Background()
	remote, base := remoteAndClone(t)
	copyPath := filepath.Join(t.TempDir(), "copy")
	mustGit(t, base, "clone", "-q", remote, copyPath)
	mustGit(t, copyPath, "config", "user.email", "t@t")
	mustGit(t, copyPath, "config", "user.name", "t")
	commitFile(t, copyPath, "agent.txt", "work\n")
	mustGit(t, copyPath, "remote", "remove", "origin")
	mustGit(t, copyPath, "remote", "add", "origin", filepath.Join(t.TempDir(), "gone.git"))
	bundle, err := gitops.RemoveClone(ctx, copyPath, t.TempDir(), "copy", gitops.RemoveOptions{Now: time.Now, Base: base})
	if err != nil {
		t.Fatal(err)
	}
	err = os.RemoveAll(base)
	if err != nil { // the base it leans on, gone; origin never existed
		t.Fatal(err)
	}
	parent := t.TempDir()
	dest := filepath.Join(parent, "restored")
	err = gitops.RestoreArchive(ctx, bundle, dest, "")
	if err == nil {
		t.Fatal("restoring without the history it leans on succeeded")
	}
	entries, _ := os.ReadDir(parent)
	if len(entries) != 0 {
		t.Errorf("left behind: %v", entries)
	}

	// Something already at the destination is never touched.
	write := filepath.Join(dest, "valuable")
	err = os.MkdirAll(dest, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, write, []byte("mine\n"))
	err = gitops.RestoreArchive(ctx, bundle, dest, "")
	if err == nil {
		t.Fatal("restored over an occupied destination")
	}
	got, _ := os.ReadFile(write)
	if string(got) != "mine\n" {
		t.Errorf("the occupant now holds %q", got)
	}
}

// A clone on an unborn branch -- staged and untracked files, no commit --
// comes back from its archive as it was.
func TestRestoreArchive_UnbornBranch(t *testing.T) {
	ctx := context.Background()
	_, clone := remoteAndClone(t)
	mustGit(t, clone, "checkout", "-q", "--orphan", "newborn")
	mustGit(t, clone, "rm", "-q", "-rf", ".")
	writeFile(t, filepath.Join(clone, "staged.txt"), []byte("staged\n"))
	mustGit(t, clone, "add", "staged.txt")
	writeFile(t, filepath.Join(clone, "untracked.txt"), []byte("untracked\n"))
	bundle, err := gitops.RemoveClone(ctx, clone, t.TempDir(), "app", gitops.RemoveOptions{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(t.TempDir(), "restored")
	err = gitops.RestoreArchive(ctx, bundle, restored, "")
	if err != nil {
		t.Fatal(err)
	}
	got := mustGit(t, restored, "symbolic-ref", "--short", "HEAD")
	if got != "newborn" {
		t.Errorf("HEAD = %s", got)
	}
	got = mustGit(t, restored, "diff", "--cached", "--name-only")
	if got != "staged.txt" {
		t.Errorf("staged = %q", got)
	}
	untracked, _ := os.ReadFile(filepath.Join(restored, "untracked.txt"))
	if string(untracked) != "untracked\n" {
		t.Errorf("untracked.txt = %q", untracked)
	}
}

// Work in a nested submodule is archived once, within its parent
// submodule's archive, and restored once.
func TestRestoreArchive_NestedSubmodules(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	bare := func(name string) string {
		remote := filepath.Join(root, name+".git")
		mustGit(t, root, "init", "-q", "--bare", "-b", "main", remote)
		seed := filepath.Join(root, "seed-"+name)
		mustGit(t, root, "clone", "-q", remote, seed)
		writeFile(t, filepath.Join(seed, name+".txt"), []byte(name+"\n"))
		mustGit(t, seed, "add", ".")
		mustGit(t, seed, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", name)
		return seed
	}
	leaf := bare("leaf")
	mustGit(t, leaf, "push", "-q", "origin", "HEAD:main")
	mid := bare("mid")
	mustGit(t, mid, "-c", "protocol.file.allow=always", "submodule", "add", "-q", filepath.Join(root, "leaf.git"), "leaf")
	mustGit(t, mid, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "leaf")
	mustGit(t, mid, "push", "-q", "origin", "HEAD:main")
	top := bare("top")
	mustGit(t, top, "-c", "protocol.file.allow=always", "submodule", "add", "-q", filepath.Join(root, "mid.git"), "mid")
	mustGit(t, top, "-c", "protocol.file.allow=always", "submodule", "update", "-q", "--init", "--recursive")
	mustGit(t, top, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "mid")
	mustGit(t, top, "push", "-q", "origin", "HEAD:main")
	writeFile(t, filepath.Join(top, "mid", "leaf", "leaf.txt"), []byte("edited deep down\n"))

	path, err := gitops.RemoveClone(ctx, top, filepath.Join(root, "archive"), "top", gitops.RemoveOptions{Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	meta, _, err := gitops.ReadArchive(path)
	if err != nil {
		t.Fatal(err)
	}
	_, ok := meta.Submodules["mid/leaf"]
	if ok || meta.Submodules["mid"] == "" {
		t.Fatalf("the top archive should name mid only: %v", meta.Submodules)
	}
	restored := filepath.Join(root, "restored")
	err = gitops.RestoreArchive(ctx, path, restored, "")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(restored, "mid", "leaf", "leaf.txt"))
	if string(got) != "edited deep down\n" {
		t.Errorf("mid/leaf/leaf.txt = %q", got)
	}
}
