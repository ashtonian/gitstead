package pathutil

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// CopyInto copies the regular file or symlink at name below the directory
// src to the same name below dst, making the directories above it. It shares
// the file's blocks with the original where the filesystem can. Nothing is
// written outside dst, whatever symlinks it holds, and a file already there
// is left, with an error wrapping fs.ErrExist. A relative symlink that leaves
// src is copied as an absolute one, so that it still leads where it did.
func CopyInto(dst *os.Root, src, name string) error {
	path := filepath.Join(src, name)
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	dir := filepath.Dir(name)
	if dir != "." {
		err = dst.MkdirAll(dir, 0o755)
		if err != nil {
			return err
		}
	}
	mode := info.Mode()
	switch {
	case mode&fs.ModeSymlink != 0:
		err = copyLink(dst, src, name)
	case mode.IsRegular():
		err = copyRegular(dst, path, name, mode.Perm())
	default:
		err = fmt.Errorf("%s: can't copy a %s", path, mode.Type())
	}
	return err
}

func copyLink(dst *os.Root, src, name string) error {
	path := filepath.Join(src, name)
	target, err := os.Readlink(path)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(target) {
		led := filepath.Join(filepath.Dir(name), target)
		if led == ".." || strings.HasPrefix(led, ".."+string(filepath.Separator)) {
			target = filepath.Join(src, led)
		}
	}
	err = dst.Symlink(target, name)
	return err
}

func copyRegular(dst *os.Root, path, name string, perm fs.FileMode) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	cloned, err := cloneFile(dst, in, name)
	if cloned || err != nil {
		return err
	}
	out, err := dst.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	modeErr := out.Chmod(perm)
	closeErr := out.Close()
	err = errors.Join(copyErr, modeErr, closeErr)
	if err != nil {
		_ = dst.Remove(name)
		return err
	}
	return nil
}
