package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// newReclaimWorld is a landed world whose workspace declares agent-2 and
// agent-3 beside agent-1, made but never run, with reclaim_after as given:
// "" leaves the default.
func newReclaimWorld(t *testing.T, isolation, reclaimAfter string) *landedWorld {
	t.Helper()
	w := newLandedWorld(t, isolation)
	data, err := os.ReadFile(w.env.configFile)
	if err != nil {
		t.Fatal(err)
	}
	declared := "    agents: 1\n    max_agents: 3\n"
	setting := "    agents: 3\n    max_agents: 3\n"
	if reclaimAfter != "" {
		setting += "    reclaim_after: " + reclaimAfter + "\n"
	}
	cfg := strings.Replace(string(data), declared, setting, 1)
	err = os.WriteFile(w.env.configFile, []byte(cfg), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	w.run(t, "ws", "ensure")
	return w
}

// leaveWork leaves agent's replica as an agent that stopped at at would: a
// commit and an untracked file of that time, and nothing newer in its
// reflogs. It returns the commit.
func (w *landedWorld) leaveWork(t *testing.T, agent string, at time.Time) string {
	t.Helper()
	replica := filepath.Join(w.root, agent)
	gitCmd(t, replica, "reflog", "expire", "--expire=all", "--all")
	work := filepath.Join(replica, "work-"+agent+".txt")
	err := os.WriteFile(work, []byte(agent), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	gitCmd(t, replica, "add", ".")
	w.commitAt(t, replica, at, "work of "+agent)
	notes := filepath.Join(replica, "notes-"+agent+".txt")
	err = os.WriteFile(notes, []byte("notes"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Chtimes(notes, at, at)
	if err != nil {
		t.Fatal(err)
	}
	head := gitCmd(t, replica, "rev-parse", "HEAD")
	return head
}

// commitAt commits what is staged in dir, dated at.
func (w *landedWorld) commitAt(t *testing.T, dir string, at time.Time, message string) {
	t.Helper()
	date := fmt.Sprintf("@%d +0000", at.Unix())
	cmd := exec.Command("git", "-C", dir, "-c", "user.name=e2e", "-c", "user.email=e2e@test.local", "commit", "-q", "--allow-empty", "-m", message)
	cmd.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+date, "GIT_AUTHOR_DATE="+date)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git commit in %s: %v\n%s", dir, err, out)
	}
}

// claimNext claims a replica inside agent-1's run and returns its path,
// what the claim said, and its exit status.
func (w *landedWorld) claimNext(t *testing.T) (path, said, code string) {
	t.Helper()
	w.inRun(t, `"$G" ws claim --label next > "$R/next" 2> "$R/next.err"; echo $? > "$R/next.code"`)
	path = w.result(t, "next")
	said = w.result(t, "next.err")
	code = w.result(t, "next.code")
	return path, said, code
}

var restoreCommand = regexp.MustCompile(`gitstead archives restore (\S+) --to`)

// TestE2E_ClaimReclaimsIdleReplica: with every replica busy or holding work
// and no room for another, a claim reclaims the replica idle longest past
// reclaim_after: its work archived where gitstead archives restore brings it
// back, and the replica made afresh at its base. The other held replica
// stays as it is.
func TestE2E_ClaimReclaimsIdleReplica(t *testing.T) {
	for _, isolation := range []string{"clone", "worktree"} {
		t.Run(isolation, func(t *testing.T) {
			w := newReclaimWorld(t, isolation, "")
			now := time.Now()
			w.leaveWork(t, "agent-2", now.Add(-5*24*time.Hour))
			oldest := w.leaveWork(t, "agent-3", now.Add(-10*24*time.Hour))

			path, said, code := w.claimNext(t)
			if code != "0" || filepath.Base(path) != "agent-3" {
				t.Fatalf("the claim took %q (exit %s), want agent-3, idle longest:\n%s", path, code, said)
			}
			if !strings.Contains(said, "reclaimed app/agent-3, last active 10d ago (reclaim_after 72h)") {
				t.Errorf("the claim didn't say it reclaimed agent-3:\n%s", said)
			}

			replica := filepath.Join(w.root, "agent-3")
			head := gitCmd(t, replica, "rev-parse", "HEAD")
			base := gitCmd(t, w.forge, "rev-parse", "HEAD")
			if head != base {
				t.Errorf("agent-3, reclaimed, is at %s; want its base %s", head, base)
			}
			branch := gitCmd(t, replica, "branch", "--show-current")
			if branch != "agents/app/agent-3" {
				t.Errorf("agent-3, reclaimed, is on %q; want its agent branch", branch)
			}
			status := gitCmd(t, replica, "status", "--porcelain")
			if status != "" {
				t.Errorf("agent-3, reclaimed, isn't clean:\n%s", status)
			}

			// Every archive the reclaim made is named with its restore command,
			// and one of them brings the commit back.
			matches := restoreCommand.FindAllStringSubmatch(said, -1)
			if len(matches) == 0 {
				t.Fatalf("the claim named no archive to restore:\n%s", said)
			}
			restoredCommit := false
			for i, m := range matches {
				to := filepath.Join(t.TempDir(), fmt.Sprintf("restored-%d", i))
				w.run(t, "archives", "restore", m[1], "--to", to)
				err := exec.Command("git", "-C", to, "cat-file", "-e", oldest+"^{commit}").Run()
				if err == nil {
					restoredCommit = true
				}
			}
			if !restoredCommit {
				t.Errorf("no archive the claim named restores agent-3's commit %s:\n%s", oldest, said)
			}

			// agent-2, idle less long, keeps its work.
			kept := filepath.Join(w.root, "agent-2", "notes-agent-2.txt")
			_, err := os.Stat(kept)
			if err != nil {
				t.Errorf("agent-2 lost its untracked file: %v", err)
			}
		})
	}
}

// TestE2E_ClaimRefusesRecentlyActiveReplicas: any work in a held replica
// starts its idle time over -- a commit in one, a file edited in the other
// -- so a claim reclaims neither, and refuses saying of each how long it has
// been idle, what holds it, and how to free it.
func TestE2E_ClaimRefusesRecentlyActiveReplicas(t *testing.T) {
	for _, isolation := range []string{"clone", "worktree"} {
		t.Run(isolation, func(t *testing.T) {
			w := newReclaimWorld(t, isolation, "")
			old := time.Now().Add(-10 * 24 * time.Hour)
			w.leaveWork(t, "agent-2", old)
			w.leaveWork(t, "agent-3", old)
			w.commitAt(t, filepath.Join(w.root, "agent-2"), time.Now(), "more work")
			edited := filepath.Join(w.root, "agent-3", "notes-agent-3.txt")
			err := os.WriteFile(edited, []byte("more notes"), 0o644)
			if err != nil {
				t.Fatal(err)
			}

			path, said, code := w.claimNext(t)
			if code == "0" {
				t.Fatalf("the claim took %q over work done just now:\n%s", path, said)
			}
			for _, want := range []string{
				"holding unfinished work (agent-2, agent-3)",
				"agent-2, last active ",
				"agent-3, last active ",
				"untracked",
				"gitstead ws run app <agent>",
				"gitstead ws retire app <agent>",
				"reclaim_after (72h)",
			} {
				if !strings.Contains(said, want) {
					t.Errorf("the refusal doesn't say %q:\n%s", want, said)
				}
			}
			if strings.Contains(said, "last active 10d ago") {
				t.Errorf("the refusal dates a replica by its old work, not the new:\n%s", said)
			}
		})
	}
}

// TestE2E_ClaimNeverReclaimsWithReclaimAfterZero: reclaim_after 0 keeps a
// held replica its last agent's however long it has been idle.
func TestE2E_ClaimNeverReclaimsWithReclaimAfterZero(t *testing.T) {
	w := newReclaimWorld(t, "clone", "0s")
	old := time.Now().Add(-30 * 24 * time.Hour)
	w.leaveWork(t, "agent-2", old)
	w.leaveWork(t, "agent-3", old)

	path, said, code := w.claimNext(t)
	if code == "0" {
		t.Fatalf("the claim took %q with reclaim_after 0:\n%s", path, said)
	}
	if !strings.Contains(said, "agent-3, last active 30d ago") || !strings.Contains(said, "reclaim_after is 0") {
		t.Errorf("the refusal doesn't say how long agent-3 has been idle and that claims don't reclaim:\n%s", said)
	}
	_, err := os.Stat(filepath.Join(w.root, "agent-3", "notes-agent-3.txt"))
	if err != nil {
		t.Errorf("agent-3 lost its untracked file: %v", err)
	}
}
