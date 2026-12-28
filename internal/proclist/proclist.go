// Package proclist finds the processes using a folder or a file, so that
// nothing is deleted from under one and a lock's holders can be named.
//
// The kernel is the only source: /proc on Linux, lsof on macOS, which has
// no other way to read another process's working directory or open files
// short of linking libproc. A listing costs a few milliseconds on Linux and
// a few hundred on macOS, so it belongs before a removal or a stop, not on
// a path that runs for every command.
package proclist

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ashtonian/gitstead/internal/pathutil"
)

// Process is one running process.
type Process struct {
	PID int
	// Command is the name of the program it runs.
	Command string
}

func (p Process) String() string {
	text := fmt.Sprintf("%s (pid %d)", p.Command, p.PID)
	return text
}

// Names lists processes for a message: "zsh (pid 12), node (pid 34)".
func Names(processes []Process) string {
	names := make([]string, 0, len(processes))
	for _, p := range processes {
		names = append(names, p.String())
	}
	joined := strings.Join(names, ", ")
	return joined
}

// entry is a process as the platform lists it.
type entry struct {
	Process
	parent int
	// dir is its working directory; "" when it can't be read, as another
	// user's can't.
	dir string
}

// WorkingIn lists, by pid, the processes whose working directory is dir or
// inside it. This process and its ancestors are left out: the shell a
// command was typed in, standing in the folder, is no reason to refuse the
// command.
func WorkingIn(ctx context.Context, dir string) ([]Process, error) {
	entries, err := list(ctx)
	if err != nil {
		err = fmt.Errorf("listing running processes: %w", err)
		return nil, err
	}
	// The kernel reports working directories with symlinks resolved.
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		resolved = dir
	}
	own := lineage(entries, os.Getpid())
	var found []Process
	for _, e := range entries {
		if e.dir == "" || own[e.PID] {
			continue
		}
		if pathutil.Within(resolved, e.dir) {
			found = append(found, e.Process)
		}
	}
	slices.SortFunc(found, byPID)
	return found, nil
}

// HoldingOpen lists, by pid, the processes other than this one that have
// the file at path open. A file that doesn't exist is open in none.
func HoldingOpen(ctx context.Context, path string) ([]Process, error) {
	_, err := os.Stat(path)
	if err != nil {
		return nil, nil
	}
	found, err := holders(ctx, path)
	if err != nil {
		err = fmt.Errorf("listing the processes holding %s open: %w", path, err)
		return nil, err
	}
	self := os.Getpid()
	isSelf := func(p Process) bool {
		same := p.PID == self
		return same
	}
	found = slices.DeleteFunc(found, isSelf)
	slices.SortFunc(found, byPID)
	return found, nil
}

func byPID(a, b Process) int {
	order := cmp.Compare(a.PID, b.PID)
	return order
}

// lineage is pid and its ancestors among entries.
func lineage(entries []entry, pid int) map[int]bool {
	parents := make(map[int]int, len(entries))
	for _, e := range entries {
		parents[e.PID] = e.parent
	}
	own := map[int]bool{}
	for pid > 0 && !own[pid] {
		own[pid] = true
		pid = parents[pid]
	}
	return own
}
