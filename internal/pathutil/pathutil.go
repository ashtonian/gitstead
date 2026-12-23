// Package pathutil holds the filesystem primitives the rest of gitstead
// relies on not to lose data: guarded deletion (SafeRemoveAll), safe file
// names, renames that never replace (RenameNoReplace), whole-tree moves that
// fall back to copy-then-delete across filesystems (Move), and durable
// writes -- atomic file replacement and fsync of files, trees and the
// directories holding them (WriteFileAtomic, SyncTree, MkdirAll).
package pathutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// FileName turns a name -- a repo key, a workspace/agent label -- into a
// single path component: anything but letters, digits, '-', '_' and '.'
// becomes '_'.
func FileName(name string) string {
	safe := func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		}
		return '_'
	}
	file := strings.Map(safe, name)
	return file
}

// SafeRemoveAll removes path (via os.RemoveAll) after refusing obviously
// dangerous targets: the filesystem root, $HOME, or any path with fewer than
// three components. It is the single guard shared by the repo-removal and
// workspace-teardown commands. A read-only directory in the tree, which
// os.RemoveAll can't empty, is made writable first, so the tree never ends
// up half deleted for want of a permission bit.
func SafeRemoveAll(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		err = fmt.Errorf("resolving path: %w", err)
		return err
	}
	if abs == "/" || abs == os.Getenv("HOME") || strings.Count(abs, string(os.PathSeparator)) < 3 {
		err = fmt.Errorf("refusing to delete unsafe path: %s", abs)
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
