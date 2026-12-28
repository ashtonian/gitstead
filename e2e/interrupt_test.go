package e2e

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// endsWithin is far longer than an interrupted command takes to end, and far
// shorter than the lock_timeout the tests give it.
const endsWithin = 30 * time.Second

// TestE2E_Interrupt: a command waiting for the state lock another run holds
// ends soon after a Ctrl-C, saying what it waited for, and at once on a second
// one, which kills it whatever it is doing.
func TestE2E_Interrupt(t *testing.T) {
	env, src, _ := adoptedApp(t, "10m")
	lock, err := os.OpenFile(env.stateFile+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}

	// waitingBackup starts a backup and returns once it has saved the work,
	// so that recording it, which takes the lock, is all it has left.
	waitingBackup := func(t *testing.T, work string) (cmd *exec.Cmd, output *bytes.Buffer, done chan error) {
		t.Helper()
		before := gitCmd(t, src, "for-each-ref", "refs/gitstead/backups")
		err := os.WriteFile(filepath.Join(src, "work.txt"), []byte(work), 0o600)
		if err != nil {
			t.Fatal(err)
		}
		output = &bytes.Buffer{}
		cmd = exec.Command(env.bin, "backup")
		cmd.Env = env.binEnv("GITSTEAD_CONFIG="+env.configFile, "GITSTEAD_STATE="+env.stateFile)
		cmd.Stdout, cmd.Stderr = output, output
		err = cmd.Start()
		if err != nil {
			t.Fatal(err)
		}
		done = make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		deadline := time.Now().Add(time.Minute)
		for gitCmd(t, src, "for-each-ref", "refs/gitstead/backups") == before {
			if time.Now().After(deadline) {
				t.Fatal("the backup saved nothing in a minute")
			}
			time.Sleep(20 * time.Millisecond)
		}
		return cmd, output, done
	}

	t.Run("once", func(t *testing.T) {
		cmd, output, done := waitingBackup(t, "one")
		err := cmd.Process.Signal(syscall.SIGINT)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case err = <-done:
		case <-time.After(endsWithin):
			t.Fatalf("still waiting %s after the interrupt", endsWithin)
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			t.Errorf("backup ended with %v, want exit status 1", err)
		}
		printed := output.String()
		if !strings.Contains(printed, "interrupted waiting for "+env.stateFile+".lock") {
			t.Errorf("the error doesn't name the lock it waited for:\n%s", printed)
		}
	})

	t.Run("twice", func(t *testing.T) {
		cmd, output, done := waitingBackup(t, "two")
		again := time.NewTicker(50 * time.Millisecond)
		defer again.Stop()
		late := time.After(endsWithin)
		for {
			select {
			case err := <-done:
				status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
				if !ok || !status.Signaled() || status.Signal() != syscall.SIGINT {
					t.Errorf("backup ended with %v, want the second interrupt to kill it:\n%s", err, output)
				}
				return
			case <-again.C:
				_ = cmd.Process.Signal(syscall.SIGINT)
			case <-late:
				t.Fatalf("still running after %s of interrupts", endsWithin)
			}
		}
	})
}
