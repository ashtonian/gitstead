package gitops_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/gitops"
)

// A clone is fast-forwarded only when that loses nothing; otherwise it is
// left as it was, with the reason.
func TestFastForward(t *testing.T) {
	ctx := context.Background()
	behindClone := func(t *testing.T) (clone string) {
		t.Helper()
		remote, clone := remoteAndClone(t)
		other := filepath.Join(t.TempDir(), "other")
		mustGit(t, filepath.Dir(other), "clone", "-q", remote, other)
		commitFile(t, other, "upstream.txt", "new\n")
		mustGit(t, other, "push", "-q", "origin", "HEAD:main")
		mustGit(t, clone, "fetch", "-q")
		return clone
	}
	tests := []struct {
		name    string
		prepare func(t *testing.T, clone string)
		updated bool
		skipped string
	}{
		{"behind and clean", func(t *testing.T, c string) {}, true, ""},
		{"untracked files stay", func(t *testing.T, c string) { writeFile(t, filepath.Join(c, "scratch.txt"), []byte("mine\n")) }, true, ""},
		{"uncommitted changes", func(t *testing.T, c string) { writeFile(t, filepath.Join(c, "a.txt"), []byte("edited\n")) }, false, "uncommitted changes"},
		{"diverged", func(t *testing.T, c string) { commitFile(t, c, "local.txt", "local\n") }, false, "diverged"},
		{"git busy", func(t *testing.T, c string) { writeFile(t, filepath.Join(c, ".git", "index.lock"), nil) }, false, "index.lock"},
		{"an untracked file in the way", func(t *testing.T, c string) {
			writeFile(t, filepath.Join(c, "upstream.txt"), []byte("mine\n"))
		}, false, "git left it as it was"},
		{"an ignored file in the way", func(t *testing.T, c string) {
			writeFile(t, filepath.Join(c, ".git", "info", "exclude"), []byte("upstream.txt\n"))
			writeFile(t, filepath.Join(c, "upstream.txt"), []byte("mine\n"))
		}, false, "git left it as it was"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clone := behindClone(t)
			tt.prepare(t, clone)
			before := mustGit(t, clone, "rev-parse", "HEAD")
			updated, skipped, err := gitops.FastForward(ctx, clone)
			if err != nil {
				t.Fatal(err)
			}
			if updated != tt.updated || !strings.Contains(skipped, tt.skipped) || (tt.skipped == "") != (skipped == "") {
				t.Fatalf("FastForward = %v, %q", updated, skipped)
			}
			after := mustGit(t, clone, "rev-parse", "HEAD")
			if updated {
				if after != mustGit(t, clone, "rev-parse", "origin/main") {
					t.Error("not at its upstream")
				}
				got, _ := os.ReadFile(filepath.Join(clone, "upstream.txt"))
				if string(got) != "new\n" {
					t.Error("working tree not updated")
				}
			} else if after != before {
				t.Error("HEAD moved")
			}
			got, err := os.ReadFile(filepath.Join(clone, "upstream.txt"))
			if err == nil && strings.Contains(tt.name, "in the way") && string(got) != "mine\n" {
				t.Errorf("the file in the way now holds %q", got)
			}
		})
	}
	t.Run("up to date has nothing to say", func(t *testing.T) {
		_, clone := remoteAndClone(t)
		updated, skipped, err := gitops.FastForward(ctx, clone)
		if updated || skipped != "" || err != nil {
			t.Errorf("FastForward = %v, %q, %v", updated, skipped, err)
		}
	})
}

// behindBranch returns a clone on agents/x, a branch without an upstream one
// commit behind origin/main: that commit changes a.txt and adds upstream.txt,
// and leaves b.txt alone.
func behindBranch(t *testing.T) (clone string) {
	t.Helper()
	remote, clone := remoteAndClone(t)
	commitFile(t, clone, "b.txt", "b\n")
	mustGit(t, clone, "push", "-q", "origin", "HEAD:main")
	mustGit(t, clone, "checkout", "-q", "--no-track", "-b", "agents/x")
	other := filepath.Join(t.TempDir(), "other")
	mustGit(t, filepath.Dir(other), "clone", "-q", remote, other)
	mustGit(t, other, "config", "user.email", "test@test.com")
	mustGit(t, other, "config", "user.name", "Test")
	writeFile(t, filepath.Join(other, "a.txt"), []byte("upstream\n"))
	writeFile(t, filepath.Join(other, "upstream.txt"), []byte("new\n"))
	mustGit(t, other, "add", ".")
	mustGit(t, other, "commit", "-qm", "upstream")
	mustGit(t, other, "push", "-q", "origin", "HEAD:main")
	mustGit(t, clone, "fetch", "-q")
	return clone
}

// A branch without an upstream is fast-forwarded to a ref of the caller's
// choosing, carrying uncommitted changes across as git pull --ff-only does;
// whatever can't be is left as it was, with the reason.
func TestFastForwardTo(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		prepare func(t *testing.T, clone string)
		updated bool
		skipped string
	}{
		{"behind and clean", func(t *testing.T, c string) {}, true, ""},
		{"uncommitted changes carry across", func(t *testing.T, c string) { writeFile(t, filepath.Join(c, "b.txt"), []byte("mine\n")) }, true, ""},
		{"a change in the way", func(t *testing.T, c string) { writeFile(t, filepath.Join(c, "a.txt"), []byte("mine\n")) }, false, "git left it as it was"},
		{"an untracked file in the way", func(t *testing.T, c string) { writeFile(t, filepath.Join(c, "upstream.txt"), []byte("mine\n")) }, false, "git left it as it was"},
		{"diverged", func(t *testing.T, c string) { commitFile(t, c, "local.txt", "local\n") }, false, "diverged from origin/main: 1 ahead, 1 behind"},
		{"git busy", func(t *testing.T, c string) { writeFile(t, filepath.Join(c, ".git", "index.lock"), nil) }, false, "index.lock"},
		{"detached", func(t *testing.T, c string) { mustGit(t, c, "checkout", "-q", "--detach") }, false, "not on a branch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clone := behindBranch(t)
			tt.prepare(t, clone)
			before := mustGit(t, clone, "rev-parse", "HEAD")
			b, _ := os.ReadFile(filepath.Join(clone, "b.txt"))
			updated, skipped, err := gitops.FastForwardTo(ctx, clone, "origin/main")
			if err != nil {
				t.Fatal(err)
			}
			if updated != tt.updated || !strings.Contains(skipped, tt.skipped) || (tt.skipped == "") != (skipped == "") {
				t.Fatalf("FastForwardTo = %v, %q", updated, skipped)
			}
			after := mustGit(t, clone, "rev-parse", "HEAD")
			switch {
			case updated && after != mustGit(t, clone, "rev-parse", "origin/main"):
				t.Error("not at origin/main")
			case updated && mustGit(t, clone, "rev-parse", "--abbrev-ref", "HEAD") != "agents/x":
				t.Error("no longer on its branch")
			case !updated && after != before:
				t.Error("HEAD moved")
			}
			got, _ := os.ReadFile(filepath.Join(clone, "b.txt"))
			if string(got) != string(b) {
				t.Errorf("b.txt was %q, now %q", b, got)
			}
			got, _ = os.ReadFile(filepath.Join(clone, "upstream.txt"))
			if strings.Contains(tt.name, "untracked") && string(got) != "mine\n" {
				t.Errorf("the file in the way now holds %q", got)
			}
		})
	}
	t.Run("up to date has nothing to say", func(t *testing.T) {
		clone := behindBranch(t)
		mustGit(t, clone, "reset", "-q", "--hard", "origin/main")
		updated, skipped, err := gitops.FastForwardTo(ctx, clone, "origin/main")
		if updated || skipped != "" || err != nil {
			t.Errorf("FastForwardTo = %v, %q, %v", updated, skipped, err)
		}
	})
	t.Run("a ref that doesn't resolve is an error", func(t *testing.T) {
		_, _, err := gitops.FastForwardTo(ctx, behindBranch(t), "origin/nowhere")
		if err == nil {
			t.Error("no error")
		}
	})
}

// A branch is rebased onto a ref when that loses nothing: a rebase git
// refuses or that stops on a conflict leaves the branch, its working tree
// and any operation already under way as they were.
func TestRebase(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		prepare func(t *testing.T, clone string)
		updated bool
		skipped string
		ahead   int // of origin/main afterwards, when updated
	}{
		{"behind", func(t *testing.T, c string) {}, true, "", 0},
		{"diverged", func(t *testing.T, c string) { commitFile(t, c, "local.txt", "local\n") }, true, "", 1},
		{"a conflict is aborted", func(t *testing.T, c string) { commitFile(t, c, "a.txt", "mine\n") }, false, "stopped, so it was aborted", 0},
		{"uncommitted changes", func(t *testing.T, c string) {
			commitFile(t, c, "local.txt", "local\n")
			writeFile(t, filepath.Join(c, "b.txt"), []byte("mine\n"))
		}, false, "git left it as it was", 0},
		{"a merge under way is left alone", func(t *testing.T, c string) {
			commitFile(t, c, "a.txt", "mine\n")
			_, err := gitops.Git(ctx, c, "merge", "-q", "origin/main")
			if err == nil {
				t.Fatal("the merge didn't stop")
			}
		}, false, "merge is in progress", 0},
		{"detached", func(t *testing.T, c string) { mustGit(t, c, "checkout", "-q", "--detach") }, false, "not on a branch", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clone := behindBranch(t)
			tt.prepare(t, clone)
			before := mustGit(t, clone, "rev-parse", "HEAD")
			status := mustGit(t, clone, "status", "--porcelain")
			updated, skipped, err := gitops.Rebase(ctx, clone, "origin/main")
			if err != nil {
				t.Fatal(err)
			}
			if updated != tt.updated || !strings.Contains(skipped, tt.skipped) || (tt.skipped == "") != (skipped == "") {
				t.Fatalf("Rebase = %v, %q", updated, skipped)
			}
			if !updated {
				after := mustGit(t, clone, "rev-parse", "HEAD")
				if after != before {
					t.Error("HEAD moved")
				}
				after = mustGit(t, clone, "status", "--porcelain")
				if after != status {
					t.Errorf("status was\n%s\nnow\n%s", status, after)
				}
				return
			}
			ahead, behind, err := gitops.AheadBehind(ctx, clone, "origin/main")
			if err != nil || ahead != tt.ahead || behind != 0 {
				t.Errorf("after the rebase: %d ahead, %d behind (%v)", ahead, behind, err)
			}
			got := mustGit(t, clone, "rev-parse", "--abbrev-ref", "HEAD")
			if got != "agents/x" {
				t.Errorf("on %q", got)
			}
		})
	}
	t.Run("up to date has nothing to say", func(t *testing.T) {
		clone := behindBranch(t)
		mustGit(t, clone, "reset", "-q", "--hard", "origin/main")
		commitFile(t, clone, "local.txt", "local\n")
		updated, skipped, err := gitops.Rebase(ctx, clone, "origin/main")
		if updated || skipped != "" || err != nil {
			t.Errorf("Rebase = %v, %q, %v", updated, skipped, err)
		}
	})
}

// CommitsOnlyOn counts what moving a branch would orphan: commits no other
// branch, remote-tracking branch or tag reaches.
func TestCommitsOnlyOn(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		prepare func(t *testing.T, clone string)
		want    int
	}{
		{"no such branch", func(t *testing.T, c string) {}, 0},
		{"at the base", func(t *testing.T, c string) { mustGit(t, c, "branch", "agent") }, 0},
		{"unpushed commits", func(t *testing.T, c string) {
			mustGit(t, c, "switch", "-q", "-c", "agent")
			commitFile(t, c, "one.txt", "1\n")
			commitFile(t, c, "two.txt", "2\n")
		}, 2},
		{"pushed", func(t *testing.T, c string) {
			mustGit(t, c, "switch", "-q", "-c", "agent")
			commitFile(t, c, "one.txt", "1\n")
			mustGit(t, c, "push", "-q", "origin", "agent")
		}, 0},
		{"also on another branch", func(t *testing.T, c string) {
			mustGit(t, c, "switch", "-q", "-c", "agent")
			commitFile(t, c, "one.txt", "1\n")
			mustGit(t, c, "branch", "feature")
		}, 0},
		{"tagged", func(t *testing.T, c string) {
			mustGit(t, c, "switch", "-q", "-c", "agent")
			commitFile(t, c, "one.txt", "1\n")
			mustGit(t, c, "tag", "kept")
		}, 0},
		{"a stash on top, which popping lets go", func(t *testing.T, c string) {
			mustGit(t, c, "switch", "-q", "-c", "agent")
			commitFile(t, c, "one.txt", "1\n")
			writeFile(t, filepath.Join(c, "one.txt"), []byte("2\n"))
			mustGit(t, c, "stash", "push", "-q")
		}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, clone := remoteAndClone(t)
			tt.prepare(t, clone)
			got, err := gitops.CommitsOnlyOn(ctx, clone, "", "agent")
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("CommitsOnlyOn = %d, want %d", got, tt.want)
			}
		})
	}
}

// A branch started afresh is at the ref, with no upstream: the last
// agent's published branch is no longer what it follows.
func TestStartAfreshDropsUpstream(t *testing.T) {
	ctx := context.Background()
	_, clone := remoteAndClone(t)
	base := mustGit(t, clone, "rev-parse", "HEAD")
	mustGit(t, clone, "switch", "-q", "-c", "agent")
	commitFile(t, clone, "published.txt", "pr\n")
	mustGit(t, clone, "push", "-q", "-u", "origin", "agent")
	archives := t.TempDir()
	opts := gitops.FreshStart{Now: time.Now, Branch: "agent", Ref: base, ArchiveDir: archives, ArchiveName: "app-agent-1"}

	// Twice: the second time there is no upstream to drop.
	for range 2 {
		archived, err := gitops.StartAfresh(ctx, clone, opts)
		if err != nil {
			t.Fatal(err)
		}
		if archived != "" {
			t.Errorf("archived pushed commits to %s", archived)
		}
		got := mustGit(t, clone, "rev-parse", "HEAD")
		if got != base {
			t.Errorf("HEAD = %s, want the base %s", got, base)
		}
		upstream := gitops.Upstream(ctx, clone)
		if upstream != "" {
			t.Errorf("the branch still follows %s", upstream)
		}
	}
}

// What starting a copy afresh leaves on no branch is archived first, once,
// and restores: in a clone, in a worktree, and with HEAD detached past the
// branch.
func TestStartAfreshArchivesWhatItDrops(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		prepare func(t *testing.T, source, remote string) (copyPath string)
	}{
		{"clone", func(t *testing.T, source, remote string) string {
			path := filepath.Join(t.TempDir(), "copy")
			mustGit(t, t.TempDir(), "clone", "-q", remote, path)
			mustGit(t, path, "switch", "-q", "-c", "agent")
			return path
		}},
		{"worktree", func(t *testing.T, source, remote string) string {
			path := filepath.Join(t.TempDir(), "copy")
			mustGit(t, source, "worktree", "add", "-q", "-b", "agent", path)
			return path
		}},
		{"detached", func(t *testing.T, source, remote string) string {
			path := filepath.Join(t.TempDir(), "copy")
			mustGit(t, t.TempDir(), "clone", "-q", remote, path)
			mustGit(t, path, "switch", "-q", "--detach")
			return path
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote, source := remoteAndClone(t)
			path := tt.prepare(t, source, remote)
			base := mustGit(t, path, "rev-parse", "HEAD")
			commitFile(t, path, "one.txt", "1\n")
			commitFile(t, path, "two.txt", "2\n")
			work := mustGit(t, path, "rev-parse", "HEAD")

			// An archive that can't be written leaves the copy as it is.
			blocked := filepath.Join(t.TempDir(), "a-file")
			writeFile(t, blocked, nil)
			opts := gitops.FreshStart{Now: time.Now, Branch: "agent", Ref: base, ArchiveDir: blocked, ArchiveName: "app-agent-1", Base: source}
			_, err := gitops.StartAfresh(ctx, path, opts)
			if err == nil {
				t.Error("StartAfresh dropped commits it couldn't archive")
			}
			head := mustGit(t, path, "rev-parse", "HEAD")
			if head != work {
				t.Fatalf("HEAD = %s after the archive failed, want the work at %s", head, work)
			}

			opts.ArchiveDir = t.TempDir()
			archived, err := gitops.StartAfresh(ctx, path, opts)
			if err != nil {
				t.Fatal(err)
			}
			head = mustGit(t, path, "rev-parse", "HEAD")
			if head != base {
				t.Errorf("HEAD = %s, want the base %s", head, base)
			}
			refs := mustGit(t, path, "for-each-ref", "refs/gitstead")
			if refs != "" {
				t.Errorf("archiving left refs behind:\n%s", refs)
			}
			restored := filepath.Join(t.TempDir(), "restored")
			err = gitops.RestoreArchive(ctx, archived, restored, "")
			if err != nil {
				t.Fatalf("restoring %q: %v", archived, err)
			}
			head = mustGit(t, restored, "rev-parse", "HEAD")
			if head != work {
				t.Errorf("the archive restores %s, want the work at %s", head, work)
			}

			again, err := gitops.StartAfresh(ctx, path, opts)
			if err != nil || again != "" {
				t.Errorf("starting afresh again = %q, %v; want nothing left to archive", again, err)
			}
		})
	}
}

// A copy git is busy in is left alone, with nothing archived: each try would
// write the same archive again. What git does elsewhere in a repository
// other agents' worktrees share is no reason to.
func TestStartAfreshLeavesABusyCopy(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name, file string // file is below the git dir, the shared one for refs/ and gc.pid
		busy       bool
	}{
		{"index", "index.lock", true},
		{"HEAD", "HEAD.lock", true},
		{"its branch", "refs/heads/agent.lock", true},
		{"a rebase", "rebase-merge/onto", true},
		{"another agent's branch", "refs/heads/other.lock", false},
		{"garbage collection, or one that crashed", "gc.pid", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, source := remoteAndClone(t)
			base := mustGit(t, source, "rev-parse", "HEAD")
			worktree := filepath.Join(t.TempDir(), "agent-1")
			mustGit(t, source, "worktree", "add", "-q", "-b", "agent", worktree)
			commitFile(t, worktree, "one.txt", "1\n")
			work := mustGit(t, worktree, "rev-parse", "HEAD")
			dirs := gitops.ResolveGitDirs(ctx, worktree)
			held := filepath.Join(dirs.GitDir, tt.file)
			if strings.HasPrefix(tt.file, "refs/") || tt.file == "gc.pid" {
				held = filepath.Join(dirs.CommonDir, tt.file)
			}
			err := os.MkdirAll(filepath.Dir(held), 0o755)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, held, []byte("1 host"))
			archives := t.TempDir()

			opts := gitops.FreshStart{Now: time.Now, Branch: "agent", Ref: base, ArchiveDir: archives, ArchiveName: "app-agent-1", Base: source}
			_, err = gitops.StartAfresh(ctx, worktree, opts)
			want, wantArchives := base, 2 // a bundle and its description
			if tt.busy {
				want, wantArchives = work, 0
				if !errors.Is(err, gitops.ErrBusy) {
					t.Errorf("StartAfresh = %v, want ErrBusy", err)
				}
			} else if err != nil {
				t.Errorf("StartAfresh: %v", err)
			}
			head := mustGit(t, worktree, "rev-parse", "HEAD")
			if head != want {
				t.Errorf("HEAD = %s, want %s", head, want)
			}
			written, err := os.ReadDir(archives)
			if err != nil || len(written) != wantArchives {
				t.Errorf("archived %v (%v), want %d files", written, err, wantArchives)
			}
		})
	}
}

// Git refuses to switch to a branch another worktree has checked out, so the
// copy is left alone before its commits are archived, not after.
func TestStartAfreshLeavesABranchCheckedOutElsewhere(t *testing.T) {
	ctx := context.Background()
	_, source := remoteAndClone(t)
	base := mustGit(t, source, "rev-parse", "HEAD")
	worktree := filepath.Join(t.TempDir(), "agent-1")
	mustGit(t, source, "worktree", "add", "-q", "--detach", worktree)
	commitFile(t, worktree, "one.txt", "1\n")
	mustGit(t, source, "worktree", "add", "-q", "-b", "agent", filepath.Join(t.TempDir(), "elsewhere"))
	archives := t.TempDir()

	opts := gitops.FreshStart{Now: time.Now, Branch: "agent", Ref: base, ArchiveDir: archives, ArchiveName: "app-agent-1", Base: source}
	_, err := gitops.StartAfresh(ctx, worktree, opts)
	if !errors.Is(err, gitops.ErrBusy) {
		t.Errorf("StartAfresh = %v, want ErrBusy", err)
	}
	written, err := os.ReadDir(archives)
	if err != nil || len(written) != 0 {
		t.Errorf("archived %v (%v) from a copy it left alone", written, err)
	}
}

// What decides whether commits are pushed depends on origin and the base's
// remote alone, so nothing an agent did to the repo's other remotes fails it
// or is carried out by it.
func TestFetchPushed(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, remote, clone string)
	}{
		{"no other remote", func(t *testing.T, remote, clone string) {}},
		{"another remote is gone", func(t *testing.T, remote, clone string) {
			mustGit(t, clone, "remote", "add", "fork", filepath.Join(t.TempDir(), "gone.git"))
		}},
		{"another remote mirrors over the clone's branches", func(t *testing.T, remote, clone string) {
			empty := filepath.Join(t.TempDir(), "empty.git")
			mustGit(t, clone, "init", "-q", "--bare", empty)
			mustGit(t, clone, "remote", "add", "--mirror=fetch", "backup", empty)
		}},
		{"a tag moved on origin", func(t *testing.T, remote, clone string) {
			mustGit(t, clone, "tag", "latest", "agent")
			mustGit(t, remote, "tag", "latest", "main")
		}},
		{"the user's git prunes tags", func(t *testing.T, remote, clone string) {
			mustGit(t, clone, "config", "fetch.pruneTags", "true")
			mustGit(t, clone, "tag", "only-here", "agent")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote, clone := remoteAndClone(t)
			mustGit(t, clone, "switch", "-q", "-c", "agent")
			commitFile(t, clone, "one.txt", "1\n")
			mustGit(t, clone, "push", "-q", "origin", "agent")
			mustGit(t, remote, "update-ref", "-d", "refs/heads/agent")
			tt.setup(t, remote, clone)
			before := mustGit(t, clone, "for-each-ref", "refs/heads", "refs/tags")

			err := gitops.FetchPushed(context.Background(), clone, "", "main")
			if err != nil {
				t.Fatal(err)
			}
			after := mustGit(t, clone, "for-each-ref", "refs/heads", "refs/tags")
			if after != before {
				t.Errorf("the clone's branches and tags were\n%s\nand are now\n%s", before, after)
			}
			deleted := mustGit(t, clone, "for-each-ref", "refs/remotes/origin/agent")
			if deleted != "" {
				t.Errorf("a branch deleted on origin still looks pushed: %s", deleted)
			}
		})
	}
}

// A tag made in a repo may be all that has its commits, so a fetch leaves it
// though the user's git prunes tags.
func TestFetch_KeepsTags(t *testing.T) {
	_, clone := remoteAndClone(t)
	mustGit(t, clone, "config", "fetch.pruneTags", "true")
	mustGit(t, clone, "tag", "only-here")
	err := gitops.Fetch(context.Background(), clone, "")
	if err != nil {
		t.Fatal(err)
	}
	tags := mustGit(t, clone, "tag")
	if tags != "only-here" {
		t.Errorf("tags after a fetch = %q, want only-here", tags)
	}
}

// A fetch that runs out of time while it holds a ref's lock takes the lock with
// it: one left behind would fail every later fetch. The hook runs while git
// holds it.
func TestFetch_StoppedLeavesNoLock(t *testing.T) {
	remote, clone := remoteAndClone(t)
	other := filepath.Join(t.TempDir(), "other")
	mustGit(t, t.TempDir(), "clone", "-q", remote, other)
	mustGit(t, other, "push", "-q", "origin", "HEAD:refs/heads/new")
	held := filepath.Join(t.TempDir(), "held")
	hook := filepath.Join(clone, ".git", "hooks", "reference-transaction")
	script := "#!/bin/sh\n[ \"$1\" = prepared ] || exit 0\n: > '" + held + "'\nexec sleep 600\n"
	err := os.WriteFile(hook, []byte(script), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		err := gitops.Fetch(ctx, clone, "")
		done <- err
	}()
	for ctx.Err() == nil {
		_, statErr := os.Stat(held)
		if statErr == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	err = <-done
	if err == nil {
		t.Fatal("a fetch that was stopped reported success")
	}
	err = os.Remove(hook)
	if err != nil {
		t.Fatal(err)
	}
	err = gitops.Fetch(context.Background(), clone, "")
	if err != nil {
		t.Errorf("the next fetch: %v", err)
	}
}

// A base on another remote, such as the upstream of a fork, is brought up to
// date too.
func TestFetchPushed_BaseOnAnotherRemote(t *testing.T) {
	remote, clone := remoteAndClone(t)
	upstream := filepath.Join(t.TempDir(), "upstream.git")
	mustGit(t, clone, "clone", "-q", "--bare", remote, upstream)
	mustGit(t, clone, "remote", "add", "upstream", upstream)
	mustGit(t, clone, "fetch", "-q", "upstream")
	commitFile(t, clone, "one.txt", "1\n")
	mustGit(t, clone, "push", "-q", upstream, "HEAD:main")
	head := mustGit(t, clone, "rev-parse", "HEAD")

	err := gitops.FetchPushed(context.Background(), clone, "", "upstream/main")
	if err != nil {
		t.Fatal(err)
	}
	base := mustGit(t, clone, "rev-parse", "upstream/main")
	if base != head {
		t.Errorf("upstream/main = %s, want its new commit %s", base, head)
	}
}

func TestFetchPushed_NoOriginToFetch(t *testing.T) {
	ctx := context.Background()
	err := gitops.FetchPushed(ctx, setupTestRepo(t), "", "")
	if err != nil {
		t.Errorf("FetchPushed = %v for a local repo, want nothing to do", err)
	}
	_, clone := remoteAndClone(t)
	mustGit(t, clone, "config", "--unset", "remote.origin.url")
	err = gitops.FetchPushed(ctx, clone, "", "")
	if err == nil {
		t.Error("FetchPushed vouched for branches of an origin it can't fetch")
	}
}

// Git failing is not an answer: no commits, or no branch, would let the copy
// be started afresh over them.
func TestCommitsOnlyOnReportsAFailure(t *testing.T) {
	_, clone := remoteAndClone(t)
	commitFile(t, clone, "one.txt", "1\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	n, err := gitops.CommitsOnlyOn(ctx, clone, "", "main")
	if err == nil {
		t.Errorf("CommitsOnlyOn = %d with git unable to run", n)
	}
}

// An unborn branch, as 'git switch --orphan' leaves, has no commit to save
// and doesn't stop the copy from starting afresh.
func TestStartAfreshFromAnUnbornBranch(t *testing.T) {
	ctx := context.Background()
	_, clone := remoteAndClone(t)
	base := mustGit(t, clone, "rev-parse", "HEAD")
	mustGit(t, clone, "switch", "-q", "--orphan", "blank")

	opts := gitops.FreshStart{Now: time.Now, Branch: "agent", Ref: base, ArchiveDir: t.TempDir(), ArchiveName: "app-agent-1"}
	archived, err := gitops.StartAfresh(ctx, clone, opts)
	if err != nil || archived != "" {
		t.Fatalf("StartAfresh = %q, %v; want nothing archived", archived, err)
	}
	head := mustGit(t, clone, "rev-parse", "HEAD")
	if head != base {
		t.Errorf("HEAD = %s, want the base %s", head, base)
	}
}

// An archive leans on the base repository's default branch alone: one of a
// branch stacked on another, whose remote branch is deleted afterwards and
// its commits collected, still restores.
func TestStartAfreshArchiveOutlivesRemoteBranches(t *testing.T) {
	ctx := context.Background()
	remote, source := remoteAndClone(t)
	copyPath := filepath.Join(t.TempDir(), "copy")
	mustGit(t, t.TempDir(), "clone", "-q", remote, copyPath)
	base := mustGit(t, copyPath, "rev-parse", "HEAD")
	mustGit(t, copyPath, "switch", "-q", "-c", "agent")
	commitFile(t, copyPath, "parent.txt", "1\n")
	mustGit(t, copyPath, "push", "-q", "origin", "HEAD:refs/heads/parent")
	commitFile(t, copyPath, "child.txt", "2\n")
	work := mustGit(t, copyPath, "rev-parse", "HEAD")
	mustGit(t, source, "fetch", "-q")

	opts := gitops.FreshStart{Now: time.Now, Branch: "agent", Ref: base, ArchiveDir: t.TempDir(), ArchiveName: "app-agent-1", Base: source}
	archived, err := gitops.StartAfresh(ctx, copyPath, opts)
	if err != nil {
		t.Fatal(err)
	}
	meta, _, err := gitops.ReadArchive(archived)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Complete {
		t.Error("the archive holds all of the history, though its base keeps the default branch's")
	}

	mustGit(t, source, "push", "-q", "origin", ":refs/heads/parent")
	mustGit(t, source, "fetch", "-q", "--prune")
	mustGit(t, source, "reflog", "expire", "--expire=now", "--all")
	mustGit(t, source, "gc", "-q", "--prune=now")
	restored := filepath.Join(t.TempDir(), "restored")
	err = gitops.RestoreArchive(ctx, archived, restored, "")
	if err != nil {
		t.Fatal(err)
	}
	head := mustGit(t, restored, "rev-parse", "HEAD")
	if head != work {
		t.Errorf("the archive restores %s, want the work at %s", head, work)
	}
}
