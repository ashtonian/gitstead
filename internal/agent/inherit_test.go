package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/proclist"
)

// agentOf waits for the process the helper run started to have the lease at
// path open, and returns its pid. It is killed when the test ends.
func agentOf(t *testing.T, path string, run int) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		holding, err := proclist.HoldingOpen(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range holding {
			if p.PID != run {
				t.Cleanup(func() { _ = syscall.Kill(p.PID, syscall.SIGKILL) })
				return p.PID
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run's agent never had the lease open: %v", holding)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A run that is killed outright leaves the agent it started holding the
// lease: the replica isn't free while the agent lives, Stop names what
// holds it instead of signalling a pid that is no longer the run's, and the
// lease is free once the agent is gone.
func TestLeaseOutlivesAKilledRun(t *testing.T) {
	ctx := context.Background()
	path := LeasePath(t.TempDir(), "app", "agent-1")
	run := startHelper(t, path, false)
	agent := agentOf(t, path, run.Process.Pid)
	err := run.Process.Kill()
	if err != nil {
		t.Fatal(err)
	}
	_ = run.Wait()

	h, held := Read(path)
	if !held {
		t.Fatal("killing the run freed a replica its agent is still working in")
	}
	if !h.RunGone() {
		t.Errorf("RunGone = false for a lease whose run, pid %d, was killed", h.PID)
	}
	_, err = Acquire(path, Holder{PID: os.Getpid(), Started: time.Now()})
	if !errors.Is(err, ErrRunning) {
		t.Errorf("Acquire beside the surviving agent = %v, want ErrRunning", err)
	}
	ended, err := Stop(ctx, path, 300*time.Millisecond, true)
	if ended || !errors.Is(err, ErrRunGone) || !strings.Contains(err.Error(), "sleep") {
		t.Errorf("Stop = %v, %v; want ErrRunGone naming the agent", ended, err)
	}

	err = syscall.Kill(agent, syscall.SIGKILL)
	if err != nil {
		t.Fatal(err)
	}
	if !Wait(path, 5*time.Second, 20*time.Millisecond) {
		t.Error("the lease is still held after the agent ended")
	}
}

// A release frees the lease at once, though something the agent started
// still has the lease's files open: for a run holding the replica whole, and
// for one sharing it with other profiles' runs.
func TestReleaseFreesALeaseStillOpenElsewhere(t *testing.T) {
	tests := []struct {
		name    string
		acquire func(path string, holder Holder) (*Lease, error)
	}{
		{"whole", Acquire},
		{"shared", AcquireShared},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := LeasePath(t.TempDir(), "app", "agent-1")
			lease, err := tt.acquire(path, Holder{PID: os.Getpid(), Profile: "claude", Started: time.Now()})
			if err != nil {
				t.Fatal(err)
			}
			left := exec.Command("sleep", "60")
			left.ExtraFiles = lease.Files()
			err = left.Start()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = left.Process.Kill()
				_ = left.Wait()
			})

			lease.Release()

			next, err := Acquire(path, Holder{PID: os.Getpid(), Started: time.Now()})
			if err != nil {
				t.Fatalf("Acquire after the release = %v, want the replica whole", err)
			}
			next.Release()
		})
	}
}
