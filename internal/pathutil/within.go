package pathutil

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Within reports whether path is dir or inside it. Both are absolute. Two
// spellings of one folder count as the same: on a filesystem that ignores
// case, /Volumes/Data/x and /volumes/data/x are one folder, which only the
// filesystem can say, so names that differ only by case are settled by
// asking it whether they are the same file.
func Within(dir, path string) bool {
	_, inside := Below(dir, path)
	return inside
}

// Below returns where path is below dir -- "." for dir itself -- and
// whether it is dir or inside it, as Within tells it.
func Below(dir, path string) (string, bool) {
	prefix, ok := prefixOf(dir, path)
	if !ok {
		return "", false
	}
	if prefix != filepath.Clean(dir) && !sameFile(dir, prefix) {
		return "", false
	}
	rest := strings.TrimPrefix(filepath.Clean(path), prefix)
	rest = strings.TrimPrefix(rest, string(os.PathSeparator))
	if rest == "" {
		return ".", true
	}
	return rest, true
}

// prefixOf returns the leading part of path that has as many components as
// dir and matches it ignoring case; false when path is too short or differs
// by more than case.
func prefixOf(dir, path string) (string, bool) {
	separator := string(os.PathSeparator)
	if filepath.Clean(dir) == separator {
		return separator, true
	}
	want := strings.Split(filepath.Clean(dir), separator)
	have := strings.Split(filepath.Clean(path), separator)
	if len(have) < len(want) {
		return "", false
	}
	for i, name := range want {
		if !strings.EqualFold(name, have[i]) {
			return "", false
		}
	}
	prefix := strings.Join(have[:len(want)], separator)
	return prefix, true
}

// sameFile reports whether a and b are the same file on disk.
func sameFile(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	if err != nil {
		return false
	}
	same := os.SameFile(first, second)
	return same
}

// Resolved is p with its symlinks resolved, or only cleaned when they can't
// be, as when nothing is there.
func Resolved(p string) string {
	r, err := filepath.EvalSymlinks(p)
	if err == nil {
		return r
	}
	clean := filepath.Clean(p)
	return clean
}

// OnDisk reports whether something is at path. One that can't be read counts
// as there; "" doesn't.
func OnDisk(path string) bool {
	_, err := os.Stat(path)
	present := path != "" && !errors.Is(err, fs.ErrNotExist)
	return present
}
