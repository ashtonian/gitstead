package proclist

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

// lsofPath is where macOS keeps lsof; a scheduled job's PATH may not have
// /usr/sbin.
const lsofPath = "/usr/sbin/lsof"

// list reads every process's working directory from lsof.
func list(ctx context.Context) ([]entry, error) {
	out, lister, err := lsof(ctx, "-a", "-d", "cwd", "-F", "pRcn")
	if err != nil {
		return nil, err
	}
	entries := parse(out)
	// lsof lists itself, standing where this process does.
	isLister := func(e entry) bool {
		same := e.PID == lister
		return same
	}
	entries = slices.DeleteFunc(entries, isLister)
	if len(entries) == 0 {
		err = errors.New("lsof listed no processes")
		return nil, err
	}
	return entries, nil
}

// holders reads from lsof the processes that have path open.
func holders(ctx context.Context, path string) ([]Process, error) {
	out, _, err := lsof(ctx, "-F", "pc", "--", path)
	if err != nil {
		return nil, err
	}
	entries := parse(out)
	found := make([]Process, 0, len(entries))
	for _, e := range entries {
		found = append(found, e.Process)
	}
	return found, nil
}

// lsof runs lsof and returns what it printed and its pid. It exits 1 both
// when it has nothing to list and when it failed; only a failure says why
// on stderr.
func lsof(ctx context.Context, args ...string) (string, int, error) {
	// -w: no warnings about files it couldn't stat, which aren't failures.
	cmd := exec.CommandContext(ctx, lsofPath, append([]string{"-w"}, args...)...)
	out, err := cmd.Output()
	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	if err == nil || len(out) > 0 {
		return string(out), pid, nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return "", pid, err
	}
	said := strings.TrimSpace(string(exit.Stderr))
	if said == "" {
		return "", pid, nil
	}
	first, _, _ := strings.Cut(said, "\n")
	err = fmt.Errorf("lsof: %s", first)
	return "", pid, err
}

// parse reads lsof's field output (-F): a line per field, the first
// character naming it, each process starting with its pid.
func parse(out string) []entry {
	var entries []entry
	for line := range strings.SplitSeq(out, "\n") {
		if line == "" {
			continue
		}
		field, value := line[0], line[1:]
		if field == 'p' {
			pid, err := strconv.Atoi(value)
			if err != nil {
				continue
			}
			started := entry{Process: Process{PID: pid}}
			entries = append(entries, started)
			continue
		}
		if len(entries) == 0 {
			continue
		}
		current := &entries[len(entries)-1]
		switch field {
		case 'R':
			parent, err := strconv.Atoi(value)
			if err == nil {
				current.parent = parent
			}
		case 'c':
			current.Command = value
		case 'n':
			current.dir = value
		}
	}
	return entries
}
