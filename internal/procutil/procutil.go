// Package procutil runs commands that must neither prompt nor outlive the
// context they were started with.
package procutil

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// stopGrace bounds how long a process group has to end itself when asked to.
const stopGrace = 2 * time.Second

// Detach makes cmd, made with exec.CommandContext, run in a session of its
// own, with no controlling terminal to prompt on -- so ssh fails instead of
// asking for a passphrase -- and makes its context ending stop its process
// group (see stopGroup), whatever it started included unless that left the
// group (with a session or group of its own). Wait then gives their output at
// most grace to close.
func Detach(cmd *exec.Cmd, grace time.Duration) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		err := stopGroup(cmd.Process.Pid)
		return err
	}
	cmd.WaitDelay = grace
}

// stopGroup asks process group pgid to end and kills what is left of it after
// stopGrace. Killed outright, git leaves its lock files behind, and they block
// every later command until someone deletes them.
func stopGroup(pgid int) error {
	err := syscall.Kill(-pgid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	if err != nil {
		return err
	}
	expired := time.After(stopGrace)
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-poll.C:
			err = syscall.Kill(-pgid, 0)
			if err != nil {
				return nil // no process is left to signal
			}
		case <-expired:
			err = syscall.Kill(-pgid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			return err
		}
	}
}
