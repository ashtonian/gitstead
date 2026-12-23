package gitops_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/gitops"
)

// statusRepo makes a repository on main with one commit: a.txt, dir/b.txt
// and a .gitignore naming *.log.
func statusRepo(t *testing.T, path string) string {
	t.Helper()
	mustGit(t, filepath.Dir(path), "init", "-q", "-b", "main", path)
	writeFile(t, filepath.Join(path, "a.txt"), []byte("a\n"))
	err := os.Mkdir(filepath.Join(path, "dir"), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(path, "dir", "b.txt"), []byte("b\n"))
	writeFile(t, filepath.Join(path, ".gitignore"), []byte("*.log\n"))
	mustGit(t, path, "add", ".")
	mustGit(t, path, "commit", "-qm", "one")
	return path
}

// statusRepoWithUpstream is statusRepo with main tracking origin/main, a
// bare copy of it.
func statusRepoWithUpstream(t *testing.T, root string) string {
	t.Helper()
	repo := statusRepo(t, filepath.Join(root, "repo"))
	remote := filepath.Join(root, "remote.git")
	mustGit(t, root, "clone", "-q", "--bare", repo, remote)
	mustGit(t, repo, "remote", "add", "origin", remote)
	mustGit(t, repo, "fetch", "-q", "origin")
	mustGit(t, repo, "branch", "-q", "--set-upstream-to=origin/main")
	return repo
}

// statusRepoWithSubmodule is statusRepo with a committed submodule at sub.
func statusRepoWithSubmodule(t *testing.T, root string) string {
	t.Helper()
	source := statusRepo(t, filepath.Join(root, "source"))
	repo := statusRepo(t, filepath.Join(root, "repo"))
	mustGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", source, "sub")
	mustGit(t, repo, "commit", "-qm", "sub")
	return repo
}

func TestGetStatus(t *testing.T) {
	plain := func(t *testing.T, root string) string {
		repo := statusRepo(t, filepath.Join(root, "repo"))
		return repo
	}
	tests := []struct {
		name  string
		build func(t *testing.T, root string) string
		want  gitops.RepoStatus
	}{
		{
			name:  "nothing changed",
			build: plain,
			want:  gitops.RepoStatus{CurrentBranch: "main"},
		},
		{
			name: "a change staged",
			build: func(t *testing.T, root string) string {
				repo := plain(t, root)
				writeFile(t, filepath.Join(repo, "a.txt"), []byte("changed\n"))
				mustGit(t, repo, "add", "a.txt")
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main", HasStaged: true},
		},
		{
			name: "a rename staged",
			build: func(t *testing.T, root string) string {
				repo := plain(t, root)
				mustGit(t, repo, "mv", "a.txt", "z.txt")
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main", HasStaged: true},
		},
		{
			name: "a change not staged",
			build: func(t *testing.T, root string) string {
				repo := plain(t, root)
				writeFile(t, filepath.Join(repo, "a.txt"), []byte("changed\n"))
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main", HasUnstaged: true},
		},
		{
			name: "a tracked file deleted",
			build: func(t *testing.T, root string) string {
				repo := plain(t, root)
				err := os.Remove(filepath.Join(repo, "a.txt"))
				if err != nil {
					t.Fatal(err)
				}
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main", HasUnstaged: true},
		},
		{
			name: "one change staged and another not",
			build: func(t *testing.T, root string) string {
				repo := plain(t, root)
				writeFile(t, filepath.Join(repo, "a.txt"), []byte("changed\n"))
				mustGit(t, repo, "add", "a.txt")
				writeFile(t, filepath.Join(repo, "a.txt"), []byte("again\n"))
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main", HasStaged: true, HasUnstaged: true},
		},
		{
			name: "a file touched but not changed",
			build: func(t *testing.T, root string) string {
				repo := plain(t, root)
				long := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
				err := os.Chtimes(filepath.Join(repo, "a.txt"), long, long)
				if err != nil {
					t.Fatal(err)
				}
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main"},
		},
		{
			name: "a new file git was told it will be added",
			build: func(t *testing.T, root string) string {
				repo := plain(t, root)
				writeFile(t, filepath.Join(repo, "new.txt"), []byte("new\n"))
				mustGit(t, repo, "add", "--intent-to-add", "new.txt")
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main", HasUnstaged: true},
		},
		{
			name: "an untracked file",
			build: func(t *testing.T, root string) string {
				repo := plain(t, root)
				writeFile(t, filepath.Join(repo, "dir", "new.txt"), []byte("new\n"))
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main", HasUntracked: true},
		},
		{
			name: "an untracked file whose name git quotes",
			build: func(t *testing.T, root string) string {
				repo := plain(t, root)
				writeFile(t, filepath.Join(repo, "a b\nc.txt"), []byte("new\n"))
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main", HasUntracked: true},
		},
		{
			name: "an untracked file the user's git status hides",
			build: func(t *testing.T, root string) string {
				repo := plain(t, root)
				writeFile(t, filepath.Join(repo, "new.txt"), []byte("new\n"))
				mustGit(t, repo, "config", "status.showUntrackedFiles", "no")
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main", HasUntracked: true},
		},
		{
			name: "only ignored files and empty folders",
			build: func(t *testing.T, root string) string {
				repo := plain(t, root)
				err := os.MkdirAll(filepath.Join(repo, "empty", "deeper"), 0o755)
				if err != nil {
					t.Fatal(err)
				}
				err = os.Mkdir(filepath.Join(repo, "logs"), 0o755)
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(repo, "logs", "run.log"), []byte("log\n"))
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main"},
		},
		{
			name: "no branch checked out",
			build: func(t *testing.T, root string) string {
				repo := plain(t, root)
				mustGit(t, repo, "checkout", "-q", "--detach")
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "HEAD"},
		},
		{
			name: "a merge stopped on a conflict",
			build: func(t *testing.T, root string) string {
				repo := plain(t, root)
				mustGit(t, repo, "checkout", "-q", "-b", "other")
				writeFile(t, filepath.Join(repo, "a.txt"), []byte("other\n"))
				mustGit(t, repo, "commit", "-qam", "other")
				mustGit(t, repo, "checkout", "-q", "main")
				writeFile(t, filepath.Join(repo, "a.txt"), []byte("main\n"))
				mustGit(t, repo, "commit", "-qam", "main")
				_, err := gitops.Git(context.Background(), repo, "merge", "-q", "other")
				if err == nil {
					t.Fatal("the merge did not conflict")
				}
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main", HasStaged: true, HasUnstaged: true, InMerge: true},
		},
		{
			name:  "level with its upstream",
			build: statusRepoWithUpstream,
			want:  gitops.RepoStatus{CurrentBranch: "main", Upstream: "origin/main"},
		},
		{
			name: "ahead of and behind its upstream",
			build: func(t *testing.T, root string) string {
				repo := statusRepoWithUpstream(t, root)
				mustGit(t, repo, "checkout", "-q", "-b", "theirs")
				writeFile(t, filepath.Join(repo, "dir", "b.txt"), []byte("theirs\n"))
				mustGit(t, repo, "commit", "-qam", "theirs")
				mustGit(t, repo, "push", "-q", "origin", "theirs:main")
				mustGit(t, repo, "checkout", "-q", "main")
				for _, text := range []string{"two\n", "three\n"} {
					writeFile(t, filepath.Join(repo, "a.txt"), []byte(text))
					mustGit(t, repo, "commit", "-qam", "mine")
				}
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main", Upstream: "origin/main", Ahead: 2, Behind: 1},
		},
		{
			name: "an upstream whose ref is gone",
			build: func(t *testing.T, root string) string {
				repo := statusRepoWithUpstream(t, root)
				mustGit(t, repo, "update-ref", "-d", "refs/remotes/origin/main")
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main"},
		},
		{
			name: "a branch of the repo for an upstream",
			build: func(t *testing.T, root string) string {
				repo := plain(t, root)
				mustGit(t, repo, "checkout", "-q", "-b", "agents/app/agent-1")
				mustGit(t, repo, "branch", "-q", "--set-upstream-to=main")
				writeFile(t, filepath.Join(repo, "a.txt"), []byte("more\n"))
				mustGit(t, repo, "commit", "-qam", "more")
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "agents/app/agent-1", Upstream: "main", Ahead: 1},
		},
		{
			name: "a submodule holding a file it doesn't track",
			build: func(t *testing.T, root string) string {
				repo := statusRepoWithSubmodule(t, root)
				writeFile(t, filepath.Join(repo, "sub", "new.txt"), []byte("new\n"))
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main"},
		},
		{
			name: "the same, where git diff is set to count such files",
			build: func(t *testing.T, root string) string {
				repo := statusRepoWithSubmodule(t, root)
				writeFile(t, filepath.Join(repo, "sub", "new.txt"), []byte("new\n"))
				mustGit(t, repo, "config", "diff.ignoreSubmodules", "none")
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main", HasUnstaged: true},
		},
		{
			name: "a submodule with a changed file",
			build: func(t *testing.T, root string) string {
				repo := statusRepoWithSubmodule(t, root)
				writeFile(t, filepath.Join(repo, "sub", "a.txt"), []byte("changed\n"))
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main", HasUnstaged: true},
		},
		{
			name: "the same, where the submodule's changes are set to be ignored",
			build: func(t *testing.T, root string) string {
				repo := statusRepoWithSubmodule(t, root)
				writeFile(t, filepath.Join(repo, "sub", "a.txt"), []byte("changed\n"))
				mustGit(t, repo, "config", "submodule.sub.ignore", "dirty")
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main"},
		},
		{
			name: "a submodule's new commit, staged",
			build: func(t *testing.T, root string) string {
				repo := statusRepoWithSubmodule(t, root)
				sub := filepath.Join(repo, "sub")
				writeFile(t, filepath.Join(sub, "a.txt"), []byte("changed\n"))
				mustGit(t, sub, "commit", "-qam", "changed")
				mustGit(t, repo, "add", "sub")
				return repo
			},
			want: gitops.RepoStatus{CurrentBranch: "main", HasStaged: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			repo := tt.build(t, root)
			rs, err := gitops.GetStatus(context.Background(), repo)
			if err != nil {
				t.Fatal(err)
			}
			if *rs != tt.want {
				t.Errorf("got %+v, want %+v", *rs, tt.want)
			}
		})
	}
}

// A repository nobody has committed to is empty, and dirty once it has files.
func TestGetStatus_NoCommits(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	mustGit(t, filepath.Dir(repo), "init", "-q", "-b", "main", repo)

	rs, err := gitops.GetStatus(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if !rs.Unborn || rs.CurrentBranch != "main" || rs.StatusString() != "empty" {
		t.Errorf("got %+v (%s), want an unborn main that is empty", *rs, rs.StatusString())
	}

	writeFile(t, filepath.Join(repo, "a.txt"), []byte("a\n"))
	rs, err = gitops.GetStatus(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if !rs.Unborn || !rs.HasUntracked || rs.StatusString() != "dirty" {
		t.Errorf("got %+v (%s), want an unborn main that is dirty", *rs, rs.StatusString())
	}
}

// A linked worktree's git directory is under the repository's, which holds
// what the worktrees share.
func TestResolveGitDirs_LinkedWorktree(t *testing.T) {
	ctx := context.Background()
	repo := statusRepo(t, filepath.Join(t.TempDir(), "repo"))
	worktree := filepath.Join(t.TempDir(), "worktree")
	mustGit(t, repo, "worktree", "add", "-q", "-b", "side", worktree)
	resolved, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}

	dirs := gitops.ResolveGitDirs(ctx, worktree)

	wantCommon := filepath.Join(resolved, ".git")
	wantGitDir := filepath.Join(wantCommon, "worktrees", "worktree")
	if dirs.GitDir != wantGitDir || dirs.CommonDir != wantCommon {
		t.Errorf("got %+v, want git dir %s and common dir %s", dirs, wantGitDir, wantCommon)
	}
}
