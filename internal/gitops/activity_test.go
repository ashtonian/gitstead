package gitops_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/gitops"
)

// gitAt runs git in dir as if at at: the commits and reflog entries it
// writes carry that time.
func gitAt(t *testing.T, dir string, at time.Time, args ...string) {
	t.Helper()
	date := fmt.Sprintf("@%d +0000", at.Unix())
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+date, "GIT_AUTHOR_DATE="+date)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// datedRepo is a repository whose one commit, and every reflog entry so
// far, is dated at.
func datedRepo(t *testing.T, at time.Time) string {
	t.Helper()
	repo := t.TempDir()
	gitAt(t, repo, at, "init", "-q", "-b", "main")
	gitAt(t, repo, at, "config", "user.email", "test@example.com")
	gitAt(t, repo, at, "config", "user.name", "Test")
	writeFile(t, filepath.Join(repo, "README.md"), []byte("# test"))
	gitAt(t, repo, at, "add", ".")
	gitAt(t, repo, at, "commit", "-q", "-m", "init")
	return repo
}

func touch(t *testing.T, path string, at time.Time) {
	t.Helper()
	err := os.Chtimes(path, at, at)
	if err != nil {
		t.Fatal(err)
	}
}

// The newest reflog entry is the latest of every entry of the refs named,
// whatever order they were written in; a ref that doesn't exist, or a
// repository keeping no reflogs, gives none.
func TestNewestReflogEntry(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	tests := []struct {
		name  string
		setup func(t *testing.T, repo string)
		refs  []string
		want  time.Time
	}{
		{
			name: "the latest commit",
			setup: func(t *testing.T, repo string) {
				gitAt(t, repo, base.Add(day), "commit", "-q", "--allow-empty", "-m", "one")
				gitAt(t, repo, base.Add(3*day), "commit", "-q", "--allow-empty", "-m", "two")
			},
			refs: []string{"HEAD"},
			want: base.Add(3 * day),
		},
		{
			name: "written out of time order",
			setup: func(t *testing.T, repo string) {
				gitAt(t, repo, base.Add(5*day), "commit", "-q", "--allow-empty", "-m", "later")
				gitAt(t, repo, base.Add(2*day), "commit", "-q", "--allow-empty", "-m", "dated earlier")
			},
			refs: []string{"HEAD"},
			want: base.Add(5 * day),
		},
		{
			name: "the stash",
			setup: func(t *testing.T, repo string) {
				writeFile(t, filepath.Join(repo, "README.md"), []byte("changed"))
				gitAt(t, repo, base.Add(4*day), "stash", "-q")
			},
			refs: []string{"refs/stash"},
			want: base.Add(4 * day),
		},
		{
			name: "a branch among several",
			setup: func(t *testing.T, repo string) {
				gitAt(t, repo, base.Add(day), "branch", "side")
				gitAt(t, repo, base.Add(6*day), "commit", "-q", "--allow-empty", "-m", "on main")
			},
			refs: []string{"refs/heads/side", "refs/heads/nope"},
			want: base.Add(day),
		},
		{
			name:  "only the first commit",
			setup: func(t *testing.T, repo string) {},
			refs:  []string{"HEAD", "--branches"},
			want:  base,
		},
		{
			name:  "a ref that doesn't exist",
			setup: func(t *testing.T, repo string) {},
			refs:  []string{"refs/stash"},
		},
		{
			name: "no reflogs kept",
			setup: func(t *testing.T, repo string) {
				err := os.RemoveAll(filepath.Join(repo, ".git", "logs"))
				if err != nil {
					t.Fatal(err)
				}
			},
			refs: []string{"HEAD", "--branches", "refs/stash"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := datedRepo(t, base)
			tt.setup(t, repo)
			got, err := gitops.NewestReflogEntry(context.Background(), repo, tt.refs...)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Equal(tt.want) {
				t.Errorf("NewestReflogEntry(%v) = %v, want %v", tt.refs, got, tt.want)
			}
		})
	}
}

// The newest commit is the latest committer date among what the refs named
// point at, reflogs or not; a ref that doesn't exist gives none.
func TestNewestCommit(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	tests := []struct {
		name  string
		setup func(t *testing.T, repo string)
		refs  []string
		want  time.Time
	}{
		{
			name: "the latest branch tip",
			setup: func(t *testing.T, repo string) {
				gitAt(t, repo, base.Add(day), "checkout", "-q", "-b", "side")
				gitAt(t, repo, base.Add(4*day), "commit", "-q", "--allow-empty", "-m", "on side")
				gitAt(t, repo, base.Add(5*day), "checkout", "-q", "main")
				gitAt(t, repo, base.Add(2*day), "commit", "-q", "--allow-empty", "-m", "on main")
			},
			refs: []string{"HEAD", "--branches"},
			want: base.Add(4 * day),
		},
		{
			name: "a detached HEAD",
			setup: func(t *testing.T, repo string) {
				gitAt(t, repo, base, "checkout", "-q", "--detach")
				gitAt(t, repo, base.Add(3*day), "commit", "-q", "--allow-empty", "-m", "detached")
			},
			refs: []string{"HEAD"},
			want: base.Add(3 * day),
		},
		{
			name: "reflogs gone",
			setup: func(t *testing.T, repo string) {
				gitAt(t, repo, base.Add(2*day), "commit", "-q", "--allow-empty", "-m", "work")
				err := os.RemoveAll(filepath.Join(repo, ".git", "logs"))
				if err != nil {
					t.Fatal(err)
				}
			},
			refs: []string{"HEAD", "--branches", "refs/stash"},
			want: base.Add(2 * day),
		},
		{
			name:  "a ref that doesn't exist",
			setup: func(t *testing.T, repo string) {},
			refs:  []string{"refs/stash"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := datedRepo(t, base)
			tt.setup(t, repo)
			got, err := gitops.NewestCommit(context.Background(), repo, tt.refs...)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Equal(tt.want) {
				t.Errorf("NewestCommit(%v) = %v, want %v", tt.refs, got, tt.want)
			}
		})
	}
}

// The newest change is the latest modification time of what git status
// reports: changed, staged, renamed or untracked, in any folder. Ignored
// and deleted files, and a clean tree, tell nothing.
func TestNewestChange(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		setup func(t *testing.T, repo string)
		want  time.Time
	}{
		{
			name:  "a clean tree",
			setup: func(t *testing.T, repo string) {},
		},
		{
			name: "changed and untracked files",
			setup: func(t *testing.T, repo string) {
				readme := filepath.Join(repo, "README.md")
				writeFile(t, readme, []byte("changed"))
				touch(t, readme, base.Add(time.Hour))
				nested := filepath.Join(repo, "sub", "dir")
				err := os.MkdirAll(nested, 0o755)
				if err != nil {
					t.Fatal(err)
				}
				notes := filepath.Join(nested, "notes.txt")
				writeFile(t, notes, []byte("new"))
				touch(t, notes, base.Add(2*time.Hour))
			},
			want: base.Add(2 * time.Hour),
		},
		{
			name: "a staged rename",
			setup: func(t *testing.T, repo string) {
				mustGit(t, repo, "mv", "README.md", "RENAMED.md")
				touch(t, filepath.Join(repo, "RENAMED.md"), base.Add(3*time.Hour))
			},
			want: base.Add(3 * time.Hour),
		},
		{
			name: "ignored and deleted files",
			setup: func(t *testing.T, repo string) {
				writeFile(t, filepath.Join(repo, ".git", "info", "exclude"), []byte("*.log\n"))
				writeFile(t, filepath.Join(repo, "build.log"), []byte("noise"))
				err := os.Remove(filepath.Join(repo, "README.md"))
				if err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := datedRepo(t, base)
			tt.setup(t, repo)
			got, err := gitops.NewestChange(context.Background(), repo)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Equal(tt.want) {
				t.Errorf("NewestChange = %v, want %v", got, tt.want)
			}
		})
	}
}
