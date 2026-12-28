package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startRun starts a run of agent-1 whose agent writes its pid to the
// results and then waits, and returns the run's process and the agent's
// pid. Both are ended with the test.
func (w *landedWorld) startRun(t *testing.T) (run *exec.Cmd, agent int) {
	t.Helper()
	pidFile := filepath.Join(w.results, "agent.pid")
	script := filepath.Join(w.results, "agent.sh")
	body := "echo $$ > " + strconv.Quote(pidFile) + "\nexec sleep 120\n"
	err := os.WriteFile(script, []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	run = exec.Command(w.env.bin, "ws", "run", "app", "agent-1", "--no-check", "--no-shell", "--command", "sh "+script)
	run.Env = w.env.binEnv("GITSTEAD_CONFIG="+w.env.configFile, "GITSTEAD_STATE="+w.env.stateFile)
	// A file, not a pipe: the agent inherits the run's output, and waiting
	// for a killed run would otherwise wait for the agent to close it.
	outPath := filepath.Join(w.results, "run.out")
	out, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	run.Stdout, run.Stderr = out, out
	err = run.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = run.Process.Kill()
		_ = run.Wait()
	})
	if !waitFor(pidFile, 20*time.Second) {
		said, _ := os.ReadFile(outPath)
		t.Fatalf("the run never started its agent:\n%s", said)
	}
	// The pid is written before the file is seen, but not always all of it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, readErr := os.ReadFile(pidFile)
		if readErr != nil {
			t.Fatal(readErr)
		}
		pid, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
		if convErr == nil {
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			return run, pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("the agent's pid file holds %q", data)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// gone waits for the process pid to exit.
func gone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if err == syscall.ESRCH {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d is still alive", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestE2E_KilledRunLeavesItsAgentHoldingTheReplica: when `ws run` is killed
// outright -- its terminal closed, the machine short of memory -- the agent
// it started works on. The replica stays the agent's: no second run starts
// in it, a retirement keeps it, and `ws stop` says what holds it rather
// than reporting nothing to stop. Once the agent ends the replica is free.
func TestE2E_KilledRunLeavesItsAgentHoldingTheReplica(t *testing.T) {
	w := newLandedWorld(t, "clone")
	replica := filepath.Join(w.root, "agent-1")
	run, agent := w.startRun(t)

	err := run.Process.Kill()
	if err != nil {
		t.Fatal(err)
	}
	_ = run.Wait()

	out, code := w.env.run(t, "ws", "run", "app", "agent-1", "--no-check", "--no-shell", "--command", "true")
	if code == 0 {
		t.Fatalf("a second run started in the replica the first run's agent is still working in:\n%s", out)
	}
	out, code = w.env.run(t, "ws", "retire", "app", "agent-1", "--yes")
	_, statErr := os.Stat(replica)
	if code == 0 || statErr != nil {
		t.Fatalf("retire (exit %d) removed the replica from under the agent (%v):\n%s", code, statErr, out)
	}
	out, code = w.env.run(t, "ws", "stop", "app", "agent-1")
	if code == 0 || !strings.Contains(out, "sleep (pid "+strconv.Itoa(agent)+")") {
		t.Errorf("stop (exit %d) should name the agent holding the replica:\n%s", code, out)
	}
	status := w.run(t, "ws", "status", "app")
	if !strings.Contains(status, "is gone, and what it started still holds the replica") {
		t.Errorf("ws status should say the run is gone and the replica still held:\n%s", status)
	}

	err = syscall.Kill(agent, syscall.SIGKILL)
	if err != nil {
		t.Fatal(err)
	}
	gone(t, agent)
	w.run(t, "ws", "run", "app", "agent-1", "--no-check", "--no-shell", "--command", "true")
}

// TestE2E_ReplicaAProcessWorksInIsKept: a shell left open in a replica, or
// a server an agent started there, holds no lease, but deleting the folder
// would pull it from under them. Retiring and pruning keep such a replica
// and name the process; once it has gone the replica is removed.
func TestE2E_ReplicaAProcessWorksInIsKept(t *testing.T) {
	for _, isolation := range []string{"clone", "worktree"} {
		t.Run(isolation, func(t *testing.T) {
			w := newLandedWorld(t, isolation)
			w.inRun(t, `"$G" ws claim --label work`)
			replica := filepath.Join(w.root, "agent-2")
			left := exec.Command("sleep", "120")
			left.Dir = replica
			err := left.Start()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = left.Process.Kill()
				_ = left.Wait()
			})
			named := "a process is working in it: sleep (pid " + strconv.Itoa(left.Process.Pid) + ")"

			out, code := w.env.run(t, "ws", "retire", "app", "agent-2", "--yes")
			_, statErr := os.Stat(replica)
			if code == 0 || statErr != nil || !strings.Contains(out, named) {
				t.Fatalf("retire (exit %d, replica: %v) should keep the replica and name the process:\n%s", code, statErr, out)
			}
			out, _ = w.env.run(t, "ws", "prune", "app", "--yes")
			_, statErr = os.Stat(replica)
			if statErr != nil || !strings.Contains(out, named) {
				t.Fatalf("prune (replica: %v) should keep the replica and name the process:\n%s", statErr, out)
			}

			_ = left.Process.Kill()
			_ = left.Wait()
			out = w.run(t, "ws", "prune", "app", "--yes")
			_, statErr = os.Stat(replica)
			if !os.IsNotExist(statErr) {
				t.Fatalf("prune left the replica once the process had gone (%v):\n%s", statErr, out)
			}
		})
	}
}

// TestE2E_ClaimLeavesAnIdleReplicaAProcessWorksIn: a replica idle past
// reclaim_after isn't reclaimed from under a process working in it. The
// claim says which process, leaves the replica as it was -- its work in
// place, not marked retiring -- and reclaims the next one instead.
func TestE2E_ClaimLeavesAnIdleReplicaAProcessWorksIn(t *testing.T) {
	w := newReclaimWorld(t, "clone", "")
	now := time.Now()
	w.leaveWork(t, "agent-2", now.Add(-5*24*time.Hour))
	oldest := w.leaveWork(t, "agent-3", now.Add(-10*24*time.Hour))
	occupied := filepath.Join(w.root, "agent-3")
	left := exec.Command("sleep", "120")
	left.Dir = occupied
	err := left.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = left.Process.Kill()
		_ = left.Wait()
	})

	path, said, code := w.claimNext(t)

	if code != "0" || filepath.Base(path) != "agent-2" {
		t.Fatalf("the claim took %q (exit %s), want agent-2, the idle replica no process is in:\n%s", path, code, said)
	}
	named := "leaving app/agent-3 as it is: a process is working in it: sleep (pid " + strconv.Itoa(left.Process.Pid) + ")"
	if !strings.Contains(said, named) {
		t.Errorf("the claim didn't say why it left agent-3:\n%s", said)
	}
	head := gitCmd(t, occupied, "rev-parse", "HEAD")
	if head != oldest {
		t.Errorf("agent-3 is at %s; want its work, %s, in place", head, oldest)
	}
	status := w.run(t, "ws", "status", "app")
	if strings.Contains(status, "retiring") {
		t.Errorf("agent-3 was marked retiring by a claim that left it:\n%s", status)
	}
}
