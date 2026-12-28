package pathutil

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// cloneFile makes name below dst a copy-on-write clone of in, with its mode,
// and reports whether it did: not when in is on another filesystem, or one
// that can't clone.
func cloneFile(dst *os.Root, in *os.File, name string) (bool, error) {
	dir, err := dst.Open(filepath.Dir(name))
	if err != nil {
		return false, err
	}
	defer dir.Close()
	err = unix.Fclonefileat(int(in.Fd()), int(dir.Fd()), filepath.Base(name), 0)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) {
		return false, nil
	}
	if err != nil {
		err = &os.PathError{Op: "clonefile", Path: name, Err: err}
		return false, err
	}
	return true, nil
}
