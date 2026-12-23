// Package pathutil holds the filesystem primitives the rest of gitstead
// relies on not to lose data: guarded deletion (SafeRemoveAll), safe file
// names, renames that never replace (RenameNoReplace), whole-tree moves that
// fall back to copy-then-delete across filesystems (Move), and durable
// writes -- atomic file replacement and fsync of files, trees and the
// directories holding them (WriteFileAtomic, SyncTree, MkdirAll).
package pathutil

import "strings"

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

// SafeRemoveAll removes path under the zero Guard: the rules that need to
// know nothing of what gitstead keeps. Folders named by state -- repos,
// copies, caches -- are deleted through a Guard that knows (NewGuard).
func SafeRemoveAll(path string) error {
	var guard Guard
	err := guard.RemoveAll(path)
	return err
}
