package pathutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ErrProtected reports a folder a Guard won't delete.
var ErrProtected = errors.New("not deleted")

// Guard decides whether a folder may be deleted. Its zero value refuses
// what is never a folder gitstead made: the filesystem root, the home
// folder, and any path of fewer than three components.
type Guard struct {
	roots []string
	kept  []string
}

// NewGuard returns a guard that also refuses a folder that is one of roots
// or holds one -- the folders gitstead is configured to work in, such as
// base_dir, which hold everything else -- and a folder that holds one of
// kept that is on disk: another repo or copy gitstead records, whose work
// deleting the folder would take with it, unarchived. Empty names are
// passed over.
func NewGuard(roots, kept []string) Guard {
	guard := Guard{roots: absolute(roots), kept: absolute(kept)}
	return guard
}

// absolute returns paths made absolute, without the empty ones and those
// that can't be.
func absolute(paths []string) []string {
	var out []string
	for _, p := range paths {
		if p == "" {
			continue
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		out = append(out, abs)
	}
	return out
}

// Check returns an error wrapping ErrProtected when path must not be
// deleted, saying why.
func (g Guard) Check(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		err = fmt.Errorf("resolving %s: %w", path, err)
		return err
	}
	if abs == "/" || abs == os.Getenv("HOME") || strings.Count(abs, string(os.PathSeparator)) < 3 {
		err = fmt.Errorf("%s: %w: the filesystem root, the home folder and what is right below the root are never gitstead's to delete", abs, ErrProtected)
		return err
	}
	for _, root := range g.roots {
		if Within(abs, root) {
			err = fmt.Errorf("%s: %w: it is, or holds, %s, a folder gitstead is configured to work in", abs, ErrProtected, root)
			return err
		}
	}
	for _, kept := range g.kept {
		below, inside := Below(abs, kept)
		if !inside || below == "." {
			continue
		}
		// One already gone from disk has nothing left to lose; one that
		// can't be looked at might.
		_, statErr := os.Lstat(kept)
		if errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		err = fmt.Errorf("%s: %w: it holds %s, which gitstead keeps too; remove that first", abs, ErrProtected, kept)
		return err
	}
	return nil
}

// RemoveAll removes path (via os.RemoveAll) once Check allows it. A
// read-only directory in the tree, which os.RemoveAll can't empty, is made
// writable first, so the tree never ends up half deleted for want of a
// permission bit.
func (g Guard) RemoveAll(path string) error {
	err := g.Check(path)
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		err = fmt.Errorf("resolving %s: %w", path, err)
		return err
	}
	err = os.RemoveAll(abs)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	// WalkDir doesn't follow symlinks, so nothing outside the tree changes.
	makeWritable := func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700) // what still can't go, RemoveAll reports
		}
		return nil
	}
	_ = filepath.WalkDir(abs, makeWritable)
	err = os.RemoveAll(abs)
	return err
}

// RemoveEmptyParents removes the now-empty directories above path, stopping
// at the first that isn't empty, is one of keep or is the home directory.
func RemoveEmptyParents(path string, keep []string) {
	stop := map[string]bool{"/": true}
	for _, d := range keep {
		kept := filepath.Clean(d)
		stop[kept] = true
	}
	home, err := os.UserHomeDir()
	if err == nil {
		kept := filepath.Clean(home)
		stop[kept] = true
	}
	for dir := filepath.Dir(path); !stop[dir] && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		err = os.Remove(dir)
		if err != nil {
			return
		}
	}
}
