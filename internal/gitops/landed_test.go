package gitops_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/gitops"
)

// numbered is a file of n lines, with the given lines replaced.
func numbered(n int, replaced map[int]string) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		line, ok := replaced[i]
		if !ok {
			line = fmt.Sprintf("line %d", i)
		}
		b.WriteString(line + "\n")
	}
	content := b.String()
	return content
}

func TestLanded(t *testing.T) {
	ctx := context.Background()
	// Each case works in a clone whose main has shared.txt, and whose agent
	// branch is checked out at main. land puts a commit on origin's main as
	// merging a pull request does: from a second clone, so the agent's copy
	// sees it only by fetching.
	type world struct {
		clone string
		land  func(how ...string)
	}
	tests := []struct {
		name    string
		prepare func(t *testing.T, w world)
		want    bool
	}{
		{"nothing unpushed", func(t *testing.T, w world) {}, true},
		{"not merged", func(t *testing.T, w world) {
			commitFile(t, w.clone, "one.txt", "1\n")
		}, false},
		{"squashed", func(t *testing.T, w world) {
			commitFile(t, w.clone, "one.txt", "1\n")
			commitFile(t, w.clone, "shared.txt", numbered(40, map[int]string{20: "agent"}))
			w.land("merge", "--squash")
		}, true},
		{"squashed after main moved in the same file", func(t *testing.T, w world) {
			commitFile(t, w.clone, "shared.txt", numbered(40, map[int]string{20: "agent"}))
			w.land("file", "shared.txt", numbered(40, map[int]string{2: "other"}))
			w.land("merge", "--squash")
		}, true},
		{"squashed, then the same lines changed again", func(t *testing.T, w world) {
			commitFile(t, w.clone, "shared.txt", numbered(40, map[int]string{20: "agent"}))
			w.land("merge", "--squash")
			w.land("file", "shared.txt", numbered(40, map[int]string{20: "later"}))
		}, true},
		{"squashed from a branch main was merged into", func(t *testing.T, w world) {
			commitFile(t, w.clone, "one.txt", "1\n")
			w.land("file", "shared.txt", numbered(40, map[int]string{2: "other"}))
			mustGit(t, w.clone, "fetch", "-q", "origin")
			mustGit(t, w.clone, "merge", "-q", "--no-edit", "origin/main")
			commitFile(t, w.clone, "two.txt", "2\n")
			w.land("merge", "--squash")
		}, true},
		{"rebased", func(t *testing.T, w world) {
			commitFile(t, w.clone, "one.txt", "1\n")
			commitFile(t, w.clone, "two.txt", "2\n")
			w.land("file", "other.txt", "other\n")
			w.land("cherry-pick", "origin/main..FETCH_HEAD")
		}, true},
		{"only its first commit picked", func(t *testing.T, w world) {
			commitFile(t, w.clone, "one.txt", "1\n")
			commitFile(t, w.clone, "two.txt", "2\n")
			w.land("cherry-pick", "FETCH_HEAD~1")
		}, false},
		{"a commit added after the squash", func(t *testing.T, w world) {
			commitFile(t, w.clone, "one.txt", "1\n")
			w.land("merge", "--squash")
			commitFile(t, w.clone, "one.txt", "1\nmore\n")
		}, false},
		{"others changed the same files", func(t *testing.T, w world) {
			commitFile(t, w.clone, "shared.txt", numbered(40, map[int]string{20: "agent"}))
			w.land("file", "shared.txt", numbered(40, map[int]string{2: "other"}))
		}, false},
		{"changes that cancel out", func(t *testing.T, w world) {
			commitFile(t, w.clone, "one.txt", "1\n")
			mustGit(t, w.clone, "rm", "-q", "one.txt")
			mustGit(t, w.clone, "commit", "-qm", "drop it")
			w.land("file", "other.txt", "other\n")
		}, false},
		{"a deleted file", func(t *testing.T, w world) {
			mustGit(t, w.clone, "rm", "-q", "shared.txt")
			mustGit(t, w.clone, "commit", "-qm", "drop it")
			w.land("merge", "--squash")
		}, true},
		{"a file made executable", func(t *testing.T, w world) {
			mustGit(t, w.clone, "update-index", "--chmod=+x", "shared.txt")
			mustGit(t, w.clone, "commit", "-qm", "executable")
			w.land("file", "other.txt", "other\n")
			w.land("merge", "--squash")
		}, true},
		{"an odd file name", func(t *testing.T, w world) {
			writeFile(t, filepath.Join(w.clone, ":(top) ü*.txt"), []byte("1\n"))
			mustGit(t, w.clone, "add", ".")
			mustGit(t, w.clone, "commit", "-qm", "odd name")
			w.land("merge", "--squash")
		}, true},
		{"another branch that isn't merged", func(t *testing.T, w world) {
			commitFile(t, w.clone, "one.txt", "1\n")
			w.land("merge", "--squash")
			mustGit(t, w.clone, "switch", "-q", "-c", "spare", "main")
			commitFile(t, w.clone, "spare.txt", "1\n")
			mustGit(t, w.clone, "switch", "-q", "agent")
		}, false},
		{"another branch on a commit it is built on", func(t *testing.T, w world) {
			commitFile(t, w.clone, "one.txt", "1\n")
			mustGit(t, w.clone, "branch", "first-half")
			commitFile(t, w.clone, "two.txt", "2\n")
			w.land("merge", "--squash")
		}, true},
		{"another branch keeps what it took out again", func(t *testing.T, w world) {
			commitFile(t, w.clone, "experiment.txt", "1\n")
			mustGit(t, w.clone, "branch", "experiment")
			mustGit(t, w.clone, "rm", "-q", "experiment.txt")
			commitFile(t, w.clone, "one.txt", "1\n")
			w.land("merge", "--squash")
		}, false},
		{"a tag keeps lines it changed again", func(t *testing.T, w world) {
			commitFile(t, w.clone, "shared.txt", numbered(40, map[int]string{20: "agent"}))
			mustGit(t, w.clone, "tag", "first-try")
			commitFile(t, w.clone, "shared.txt", numbered(40, map[int]string{20: "agent, better"}))
			w.land("merge", "--squash")
		}, false},
		{"what it took out again, kept by no name", func(t *testing.T, w world) {
			commitFile(t, w.clone, "debug.txt", "1\n")
			mustGit(t, w.clone, "rm", "-q", "debug.txt")
			commitFile(t, w.clone, "one.txt", "1\n")
			w.land("merge", "--squash")
		}, true},
		{"only tagged", func(t *testing.T, w world) {
			commitFile(t, w.clone, "one.txt", "1\n")
			w.land("merge", "--squash")
			mustGit(t, w.clone, "tag", "kept")
			mustGit(t, w.clone, "reset", "-q", "--hard", "main")
		}, true},
		{"only tagged and not merged", func(t *testing.T, w world) {
			commitFile(t, w.clone, "one.txt", "1\n")
			mustGit(t, w.clone, "tag", "kept")
			mustGit(t, w.clone, "reset", "-q", "--hard", "main")
		}, false},
		{"a union merge would hide the change", func(t *testing.T, w world) {
			info := filepath.Join(w.clone, ".git", "info", "attributes")
			writeFile(t, info, []byte("shared.txt merge=union\n"))
			commitFile(t, w.clone, "shared.txt", strings.Replace(numbered(40, nil), "line 14\nline 15\nline 16\n", "", 1))
			w.land("file", "shared.txt", numbered(40, map[int]string{15: "other"}))
		}, false},
		{"a driver keeping base's side would hide the change", func(t *testing.T, w world) {
			commitFile(t, w.clone, ".gitattributes", "shared.txt merge=keep\n")
			w.land("merge", "--squash")
			mustGit(t, w.clone, "config", "merge.keep.driver", "true")
			commitFile(t, w.clone, "shared.txt", numbered(40, map[int]string{20: "agent"}))
			w.land("file", "shared.txt", numbered(40, map[int]string{2: "other"}))
		}, false},
		{"the default driver would hide the change", func(t *testing.T, w world) {
			mustGit(t, w.clone, "config", "merge.keep.driver", "true")
			mustGit(t, w.clone, "config", "merge.default", "keep")
			commitFile(t, w.clone, "shared.txt", numbered(40, map[int]string{20: "agent"}))
			w.land("file", "shared.txt", numbered(40, map[int]string{2: "other"}))
		}, false},
		{"squashed past a file with a merge driver", func(t *testing.T, w world) {
			mustGit(t, w.clone, "config", "merge.keep.driver", "touch "+filepath.Join(w.clone, "ran")+"; false")
			info := filepath.Join(w.clone, ".git", "info", "attributes")
			writeFile(t, info, []byte("shared.txt merge=keep\n"))
			commitFile(t, w.clone, "shared.txt", numbered(40, map[int]string{20: "agent"}))
			w.land("merge", "--squash")
			w.land("file", "shared.txt", numbered(40, map[int]string{20: "later"}))
		}, true},
		{"a file name rev-list can't be given", func(t *testing.T, w world) {
			writeFile(t, filepath.Join(w.clone, "Icon\r"), []byte("1\n"))
			mustGit(t, w.clone, "add", ".")
			mustGit(t, w.clone, "commit", "-qm", "icon")
			w.land("merge", "--squash")
		}, false},
		{"no history in common", func(t *testing.T, w world) {
			mustGit(t, w.clone, "switch", "-q", "--orphan", "unrelated")
			commitFile(t, w.clone, "shared.txt", numbered(40, nil))
			w.land("file", "other.txt", "other\n")
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote, clone := remoteAndClone(t)
			commitFile(t, clone, "shared.txt", numbered(40, nil))
			mustGit(t, clone, "push", "-q", "origin", "HEAD:main")
			mustGit(t, clone, "fetch", "-q", "origin")
			mustGit(t, clone, "switch", "-q", "-c", "agent")
			forge := filepath.Join(t.TempDir(), "forge")
			mustGit(t, t.TempDir(), "clone", "-q", "-b", "main", remote, forge)
			land := func(how ...string) {
				t.Helper()
				mustGit(t, forge, "fetch", "-q", clone, "agent")
				switch how[0] {
				case "file":
					commitFile(t, forge, how[1], how[2])
				case "merge":
					mustGit(t, forge, append(how, "FETCH_HEAD")...)
					mustGit(t, forge, "commit", "-qm", "squashed")
				default:
					mustGit(t, forge, how...)
				}
				mustGit(t, forge, "push", "-q", "origin", "main")
			}
			tt.prepare(t, world{clone: clone, land: land})
			mustGit(t, clone, "fetch", "-q", "origin")

			before := mustGit(t, clone, "count-objects", "-v")
			got, err := gitops.Landed(ctx, clone, "", "origin/main", gitops.LocalWork())
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("Landed = %v, want %v", got, tt.want)
			}
			after := mustGit(t, clone, "count-objects", "-v")
			if after != before {
				t.Errorf("Landed wrote to the repository:\n%s\nbefore:\n%s", after, before)
			}
			_, err = os.Stat(filepath.Join(clone, "ran"))
			if err == nil {
				t.Error("Landed ran the repository's merge driver")
			}
			left, err := filepath.Glob(filepath.Join(os.TempDir(), "gitstead-landed-*"))
			if err != nil || len(left) > 0 {
				t.Errorf("Landed left %v behind (%v)", left, err)
			}
		})
	}
}

// A branch is looked for from when it was written on, so it is found however
// many commits changed the same file before and after, and the search for one
// that isn't there ends.
func TestLandedInABusyFile(t *testing.T) {
	ctx := context.Background()
	const before, after = 150, 150
	for _, landed := range []bool{true, false} {
		t.Run(fmt.Sprintf("landed %v", landed), func(t *testing.T) {
			// A path git has to have quoted in a list of object directories.
			repo := filepath.Join(t.TempDir(), "a\u00a0\"b\":c")
			mustGit(t, t.TempDir(), "init", "-q", "-b", "agent", repo)
			var history strings.Builder
			mark := 0
			commit := func(ref string, from, at int, content string) int {
				mark++
				fmt.Fprintf(&history, "commit %s\nmark :%d\nauthor T <t@t> %d +0000\ncommitter T <t@t> %d +0000\ndata 0\n", ref, mark, at, at)
				if from > 0 {
					fmt.Fprintf(&history, "from :%d\n", from)
				}
				fmt.Fprintf(&history, "M 100644 inline log.txt\ndata %d\n%s\n", len(content), content)
				return mark
			}
			const main = "refs/remotes/origin/main"
			entries, work := numbered(30, nil), numbered(30, map[int]string{20: "agent"})
			at := 1_700_000_000
			fork := commit(main, 0, at, entries)
			tip := fork
			for i := range before + after {
				at += 60
				if i == before {
					commit("refs/heads/agent", fork, at, work)
					at += 60
					if landed {
						entries = strings.Replace(entries, "line 20\n", "agent\n", 1)
					}
				}
				entries = fmt.Sprintf("entry %d\n", i) + entries
				tip = commit(main, tip, at, entries)
			}
			stream := filepath.Join(t.TempDir(), "history")
			writeFile(t, stream, []byte(history.String()))
			in, err := os.Open(stream)
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			load := exec.Command("git", "-C", repo, "fast-import", "--quiet")
			load.Stdin = in
			out, err := load.CombinedOutput()
			if err != nil {
				t.Fatalf("git fast-import: %v\n%s", err, out)
			}

			got, err := gitops.Landed(ctx, repo, "", "origin/main", []string{"refs/heads/agent"})
			if err != nil {
				t.Fatal(err)
			}
			if got != landed {
				t.Errorf("Landed = %v, want %v", got, landed)
			}
		})
	}
}

// A copy can start from a branch of a remote other than origin, as in a fork.
// What is on that branch is no one's unfinished work. A base that is a local
// branch may be the agent's own, so being on it says nothing.
func TestLandedOnItsBase(t *testing.T) {
	ctx := context.Background()
	_, clone := remoteAndClone(t)
	base := mustGit(t, clone, "rev-parse", "HEAD")
	mustGit(t, clone, "switch", "-q", "-c", "agent")
	commitFile(t, clone, "one.txt", "1\n")
	mustGit(t, clone, "update-ref", "refs/remotes/upstream/main", "agent")
	mustGit(t, clone, "branch", "-f", "main", "agent")

	for ref, want := range map[string]bool{"upstream/main": true, "main": false} {
		landed, err := gitops.Landed(ctx, clone, "", ref, []string{"refs/heads/agent"})
		if err != nil || landed != want {
			t.Errorf("Landed on %s = %v, %v; want %v", ref, landed, err, want)
		}
	}

	archives := t.TempDir()
	opts := gitops.FreshStart{Now: time.Now, Branch: "agent", Ref: "upstream/main", ArchiveDir: archives, ArchiveName: "app-agent-1"}
	mustGit(t, clone, "branch", "-f", "main", base)
	archived, err := gitops.StartAfresh(ctx, clone, opts)
	if err != nil || archived != "" {
		t.Errorf("StartAfresh = %q, %v; want nothing archived, the branch still has it all", archived, err)
	}
}
