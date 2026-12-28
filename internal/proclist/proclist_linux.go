package proclist

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// procDir is where the kernel lists processes.
const procDir = "/proc"

// list reads every process's parent, name and working directory from /proc.
// A process that exits meanwhile, or is another user's, is listed without
// what couldn't be read.
func list(ctx context.Context) ([]entry, error) {
	pids, err := pids()
	if err != nil {
		return nil, err
	}
	entries := make([]entry, 0, len(pids))
	for _, pid := range pids {
		err = ctx.Err()
		if err != nil {
			return nil, err
		}
		dir := filepath.Join(procDir, strconv.Itoa(pid))
		e := entry{Process: Process{PID: pid}}
		stat, statErr := os.ReadFile(filepath.Join(dir, "stat"))
		if statErr != nil {
			continue
		}
		e.Command, e.parent = parseStat(string(stat))
		cwd, linkErr := os.Readlink(filepath.Join(dir, "cwd"))
		if linkErr == nil {
			// The kernel marks a working directory that was deleted.
			e.dir = strings.TrimSuffix(cwd, " (deleted)")
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// holders finds the processes with path open by comparing each open file
// with it, which holds whatever name the file was opened by.
func holders(ctx context.Context, path string) ([]Process, error) {
	target, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	pids, err := pids()
	if err != nil {
		return nil, err
	}
	var found []Process
	for _, pid := range pids {
		err = ctx.Err()
		if err != nil {
			return nil, err
		}
		dir := filepath.Join(procDir, strconv.Itoa(pid))
		if !hasOpen(dir, target) {
			continue
		}
		p := Process{PID: pid}
		stat, statErr := os.ReadFile(filepath.Join(dir, "stat"))
		if statErr == nil {
			p.Command, _ = parseStat(string(stat))
		}
		found = append(found, p)
	}
	return found, nil
}

// hasOpen reports whether the process whose /proc folder is dir has target
// open.
func hasOpen(dir string, target os.FileInfo) bool {
	fds, err := os.ReadDir(filepath.Join(dir, "fd"))
	if err != nil {
		return false
	}
	for _, fd := range fds {
		opened, statErr := os.Stat(filepath.Join(dir, "fd", fd.Name()))
		if statErr != nil {
			continue
		}
		if os.SameFile(opened, target) {
			return true
		}
	}
	return false
}

// pids lists the running processes.
func pids() ([]int, error) {
	names, err := os.ReadDir(procDir)
	if err != nil {
		return nil, err
	}
	pids := make([]int, 0, len(names))
	for _, name := range names {
		pid, notPID := strconv.Atoi(name.Name())
		if notPID == nil {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// parseStat reads a process's name and parent from its /proc stat line:
// "pid (name) state parent ...". The name may hold spaces and brackets, so
// it ends at the last ')'.
func parseStat(stat string) (command string, parent int) {
	open := strings.IndexByte(stat, '(')
	end := strings.LastIndexByte(stat, ')')
	if open < 0 || end < open {
		return "", 0
	}
	command = stat[open+1 : end]
	rest := strings.Fields(stat[end+1:])
	if len(rest) < 2 {
		return command, 0
	}
	parent, err := strconv.Atoi(rest[1])
	if err != nil {
		return command, 0
	}
	return command, parent
}
