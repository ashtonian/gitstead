// Package hook runs the commands config gives for an event in a checkout
// gitstead has just made: post_clone in a repo's new clone, post_create in a
// new workspace copy. Commands come only from config, never from a
// repository.
package hook

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/procutil"
)

// Events.
const (
	PostClone  = "post_clone"
	PostCreate = "post_create"
)

// events are the events a checkout has a log of.
var events = []string{PostClone, PostCreate}

// OrphanRetention is how long Prune's callers keep the log of a checkout
// nothing records: long enough to read why a hook failed in a checkout that
// was then removed, or never recorded. With it LogDir holds two logs per
// recorded checkout and a week's worth of others.
const OrphanRetention = 7 * 24 * time.Hour

// tailLines is how much of a failed command's output its error carries,
// from at most tailBytes of it.
const (
	tailLines = 10
	tailBytes = 8 << 10
)

// killGrace bounds how long a killed command's output is waited for.
const killGrace = 5 * time.Second

// Hook is one event's commands for one checkout.
type Hook struct {
	Event    string
	Commands []string
	// Dir is the checkout, where the commands run.
	Dir string
	// Name names the checkout in its log's file name: a repo key, or a
	// workspace/agent label.
	Name string
	Env  Env
	// Vars are more of the environment, NAME=value, such as an agent's.
	Vars []string
}

// Env is what a hook is told of its checkout, as GITSTEAD_* variables; empty
// fields are left out.
type Env struct {
	Repo      string // GITSTEAD_REPO: the tracked repo's key
	Source    string // GITSTEAD_SOURCE: the repo's clone, a copy is made from
	Workspace string // GITSTEAD_WORKSPACE
	Agent     string // GITSTEAD_AGENT
	Branch    string // GITSTEAD_BRANCH: the copy's branch
}

// Runner runs hooks.
type Runner struct {
	// LogDir holds each checkout's log of its last run of each event.
	LogDir string
	// Timeout bounds each command; 0 means none.
	Timeout time.Duration
	// Echo also gets the output, as it comes; nil for none.
	Echo io.Writer
	// Now is the clock a log says its run started by.
	Now func() time.Time
}

// Result is how running a checkout's hooks again went.
type Result struct {
	// Target names the checkout, as people know it: a repo key, or a
	// workspace copy's label.
	Target string
	Path   string
	Err    error
}

// Error reports a hook command that failed.
type Error struct {
	Event, Command string
	// Log holds the run's output; Tail is its last lines.
	Log, Tail string
	Err       error
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("%s `%s` failed: %v; its output is in %s", e.Event, e.Command, e.Err, e.Log)
	if e.Tail != "" {
		msg += ":\n" + e.Tail
	}
	return msg
}

func (e *Error) Unwrap() error { return e.Err }

// Run runs h's commands in order and stops at the first that fails,
// returning an *Error. Each runs with /bin/sh -c in h.Dir, with no input and
// no terminal, in a process group of its own that is stopped when Timeout
// passes or ctx ends. The output of the run replaces h's log.
func (r Runner) Run(ctx context.Context, h Hook) error {
	if len(h.Commands) == 0 {
		return nil
	}
	err := os.MkdirAll(r.LogDir, 0o700)
	if err != nil {
		err = fmt.Errorf("%s: creating the hook log dir: %w", h.Event, err)
		return err
	}
	logFile := logName(h.Name, h.Event)
	logPath := filepath.Join(r.LogDir, logFile)
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		err = fmt.Errorf("%s: opening its log: %w", h.Event, err)
		return err
	}
	defer log.Close()
	started := r.Now().Format(time.RFC3339)
	fmt.Fprintf(log, "# %s in %s, %s\n", h.Event, h.Dir, started)

	for _, command := range h.Commands {
		fmt.Fprintf(log, "$ %s\n", command)
		tail := &tailBuffer{max: tailBytes}
		out := io.MultiWriter(log, tail)
		if r.Echo != nil {
			out = io.MultiWriter(out, r.Echo)
		}
		err = r.run(ctx, h, command, out)
		if err != nil {
			fmt.Fprintf(log, "# failed: %v\n", err)
			output := string(tail.buf)
			failed := &Error{Event: h.Event, Command: command, Log: logPath, Tail: lastLines(output, tailLines), Err: err}
			return failed
		}
	}
	return nil
}

// logName is the file in LogDir holding the last run of event in the
// checkout named name.
func logName(name, event string) string {
	file := pathutil.FileName(name) + "." + event + ".log"
	return file
}

// Prune removes the logs last written before the time before of every
// checkout but those named: checkouts that were removed, renamed or never
// recorded. It returns how many it removed. Run writes a log only on a
// checkout's hook run and nothing else removes one, so without Prune LogDir
// grows with every checkout ever made.
func (r Runner) Prune(names []string, before time.Time) (int, error) {
	kept := make(map[string]bool, len(names)*len(events))
	for _, name := range names {
		for _, event := range events {
			file := logName(name, event)
			kept[file] = true
		}
	}
	entries, err := os.ReadDir(r.LogDir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		err = fmt.Errorf("listing the hook logs: %w", err)
		return 0, err
	}
	removed := 0
	var failures []error
	for _, entry := range entries {
		file := entry.Name()
		if kept[file] || !isLog(file) || !entry.Type().IsRegular() {
			continue
		}
		info, statErr := entry.Info()
		if statErr != nil {
			continue // removed since it was listed
		}
		if !info.ModTime().Before(before) {
			continue
		}
		path := filepath.Join(r.LogDir, file)
		removeErr := os.Remove(path)
		if removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
			failures = append(failures, removeErr)
			continue
		}
		removed++
	}
	err = errors.Join(failures...)
	if err != nil {
		err = fmt.Errorf("removing hook logs: %w", err)
	}
	return removed, err
}

// isLog reports whether file is named as Run names a log, so Prune leaves
// alone anything else that is put in LogDir.
func isLog(file string) bool {
	for _, event := range events {
		if strings.HasSuffix(file, "."+event+".log") {
			return true
		}
	}
	return false
}

func (r Runner) run(ctx context.Context, h Hook, command string, out io.Writer) error {
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = h.Dir
	env := config.Environ()
	env = append(env, gitops.BatchEnv()...)
	env = append(env, h.environ()...)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = out, out
	procutil.Detach(cmd, killGrace)
	err := cmd.Run()
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	if err != nil && timedOut && r.Timeout > 0 {
		err = fmt.Errorf("timed out after %s (hooks.timeout): %w", r.Timeout, err)
	}
	return err
}

func (h Hook) environ() []string {
	env := slices.Clone(h.Vars)
	env = append(env, "GITSTEAD_EVENT="+h.Event, "GITSTEAD_PATH="+h.Dir)
	for k, v := range map[string]string{
		"GITSTEAD_REPO":      h.Env.Repo,
		"GITSTEAD_SOURCE":    h.Env.Source,
		"GITSTEAD_WORKSPACE": h.Env.Workspace,
		"GITSTEAD_AGENT":     h.Env.Agent,
		"GITSTEAD_BRANCH":    h.Env.Branch,
	} {
		if v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2*t.max {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	written := len(p)
	return written, nil
}

// lastLines is the last n lines of s.
func lastLines(s string, n int) string {
	body := strings.TrimRight(s, "\n")
	lines := strings.Split(body, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	last := strings.Join(lines, "\n")
	return last
}
