package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/proclist"
	"github.com/ashtonian/gitstead/internal/procutil"
)

// RunOptions is one agent run.
type RunOptions struct {
	// Dir is the replica the agent works in.
	Dir string
	// Command is typed into an interactive shell, so shell functions and
	// aliases resolve.
	Command string
	// Env is added to the environment.
	Env []string
	// Shell is the shell to run Command in; "" for $SHELL, else /bin/sh.
	Shell string
	// Stdin, Stdout and Stderr are the terminal the agent takes over.
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// Lease is the run's lease on the replica. The agent inherits its open
	// files, so the lease outlives this process for as long as the agent
	// does; nil for a command that holds no replica.
	Lease *Lease
}

// Shell is the user's shell: $SHELL, else /bin/sh.
func Shell() string {
	sh := os.Getenv("SHELL")
	if sh != "" {
		return sh
	}
	return "/bin/sh"
}

// Run runs opts.Command in an interactive shell in opts.Dir, on this
// process's terminal, and returns its exit status (128+n when signal n ended
// it). The agent has the terminal, so Ctrl-C and Ctrl-\ are its own; this
// process catches them only so they don't end it first, and takes no
// context, which a Ctrl-C would cancel. SIGTERM and SIGHUP hang the agent up
// as closing its terminal would: SIGHUP to the terminal's foreground job and
// to the shell.
func Run(opts RunOptions) (int, error) {
	shell := opts.Shell
	if shell == "" {
		shell = Shell()
	}
	cmd := exec.Command(shell, "-i", "-c", opts.Command)
	cmd.Dir = opts.Dir
	cmd.Env = append(config.Environ(), opts.Env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = opts.Stdin, opts.Stdout, opts.Stderr
	cmd.ExtraFiles = opts.Lease.Files()

	// Caught, not ignored: an ignored signal would stay ignored in the agent.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)

	err := cmd.Start()
	if err != nil {
		err = fmt.Errorf("starting %s: %w", shell, err)
		return 0, err
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case sig := <-sigs:
				if sig == syscall.SIGTERM || sig == syscall.SIGHUP {
					hangUp(opts.Stdin, cmd.Process)
				}
			case <-done:
				return
			}
		}
	}()

	err = cmd.Wait()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exit):
		status, ok := exit.Sys().(syscall.WaitStatus)
		if ok && status.Signaled() {
			code := 128 + int(status.Signal())
			return code, nil
		}
		code := exit.ExitCode()
		return code, nil
	default:
		return 0, err
	}
}

// hangUp does what a terminal hanging up does: SIGHUP to its foreground job
// -- the agent, which an interactive shell runs in a process group of its
// own and doesn't pass the signal to -- and to the shell. stdin says which
// job that is, when it is the terminal.
func hangUp(stdin io.Reader, shell *os.Process) {
	terminal, ok := stdin.(interface{ Fd() uintptr })
	if ok {
		fg, err := unix.IoctlGetInt(int(terminal.Fd()), unix.TIOCGPGRP)
		own := syscall.Getpgrp()
		if err == nil && fg > 0 && fg != own {
			_ = syscall.Kill(-fg, syscall.SIGHUP)
		}
	}
	_ = shell.Signal(syscall.SIGHUP)
}

// ErrRunGone reports a lease still held though the process that took it
// has exited: the run was killed outright, and the agent it started, or
// something that agent left running, holds the lease it inherited.
var ErrRunGone = errors.New("the run's own process is gone, and what it started still holds the replica")

// Stop ends the run holding the lease at path: SIGTERM to it, which the run
// passes on as SIGHUP, then up to timeout for the lease to be released. With
// kill, a run still holding it then is killed with everything it started.
// It reports whether the run ended; a lease no one holds counts as ended.
//
// A run whose own process is gone can't be told to stop, and nothing says
// which of the processes with the lease open may be signalled safely, so
// Stop returns ErrRunGone naming them and leaves ending them to a person.
func Stop(ctx context.Context, path string, timeout time.Duration, kill bool) (bool, error) {
	h, held := Read(path)
	if !held {
		return true, nil
	}
	// A subagent runs inside its parent's process: stopping it is the
	// parent's to do, and ending the claim is a release.
	if h.Claim() {
		err := fmt.Errorf("%w of %s; 'gitstead ws release' ends the claim", ErrClaimed, h.Parent.Agent)
		return false, err
	}
	if h.PID <= 0 {
		err := fmt.Errorf("the lease at %s doesn't say which process holds it", path)
		return false, err
	}
	// The pid alone doesn't say the run is alive: once the run is gone its
	// pid may be another process's. The process holding the lease open is
	// the run.
	holding, err := proclist.HoldingOpen(ctx, path)
	if err != nil {
		return false, err
	}
	isRun := func(p proclist.Process) bool {
		same := p.PID == h.PID
		return same
	}
	if !slices.ContainsFunc(holding, isRun) {
		// Read again: the run may have ended, and released the lease, since.
		_, held = Read(path)
		if !held {
			return true, nil
		}
		err = fmt.Errorf("%w: %s; end them to free it", ErrRunGone, proclist.Names(holding))
		return false, err
	}
	err = syscall.Kill(h.PID, syscall.SIGTERM)
	if err != nil && !errors.Is(err, syscall.ESRCH) {
		err = fmt.Errorf("signalling pid %d: %w", h.PID, err)
		return false, err
	}
	const poll = 100 * time.Millisecond
	if Wait(path, timeout, poll) {
		return true, nil
	}
	if !kill {
		return false, nil
	}
	for _, pid := range append(Descendants(h.PID), h.PID) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	ended := Wait(path, 5*time.Second, poll)
	return ended, nil
}

// StopAll ends every run holding the replica whose lease is at path -- the
// one holding it whole, or each profile's run sharing it -- at once, as
// Stop ends one. It reports whether they all ended.
func StopAll(ctx context.Context, path string, timeout time.Duration, kill bool) (bool, error) {
	held := Holders(path)
	ended := make([]bool, len(held))
	errs := make([]error, len(held))
	var wg sync.WaitGroup
	for i, h := range held {
		wg.Go(func() {
			ended[i], errs[i] = Stop(ctx, LeaseOf(path, h), timeout, kill)
		})
	}
	wg.Wait()
	err := errors.Join(errs...)
	if err != nil {
		return false, err
	}
	all := !slices.Contains(ended, false)
	return all, nil
}

// Descendants lists the processes descended from pid, deepest first, from
// ps; nil when ps can't be read.
func Descendants(pid int) []int {
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=").Output()
	if err != nil {
		return nil
	}
	children := map[int][]int{}
	for _, line := range bytes.Split(out, []byte("\n")) {
		f := strings.Fields(string(line))
		if len(f) != 2 {
			continue
		}
		p, err1 := strconv.Atoi(f[0])
		pp, err2 := strconv.Atoi(f[1])
		if err1 == nil && err2 == nil {
			children[pp] = append(children[pp], p)
		}
	}
	var walk func(int) []int
	walk = func(p int) []int {
		var out []int
		for _, c := range children[p] {
			out = append(out, walk(c)...)
			out = append(out, c)
		}
		return out
	}
	descendants := walk(pid)
	return descendants
}

// Probe runs command, a profile's status probe, with /bin/sh -c in dir with
// env and returns the first line it prints, or why it printed none. ctx
// bounds it, and ending it kills whatever the probe started.
func Probe(ctx context.Context, dir, command string, env []string) string {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = append(config.Environ(), env...)
	procutil.Detach(cmd, time.Second)
	out, err := cmd.Output()
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if line == "" && err != nil {
		failure := "status probe failed: " + err.Error()
		return failure
	}
	return line
}
