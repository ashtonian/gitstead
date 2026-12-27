// Package filelock takes the locks that keep two gitstead runs from writing
// the same file at once.
package filelock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ashtonian/pkg/state"
)

// ErrLocked reports that another gitstead run holds the lock.
var ErrLocked = errors.New("another gitstead instance is running")

// interruptedWait is how long an interrupted command still waits. It may have
// work to record, such as a clone it has deleted, and most of these locks are
// held only for a write, which takes milliseconds.
const interruptedWait = time.Second

// Take takes the exclusive lock on the file at path, making the file and its
// directory if need be. While another run holds it, Take waits up to wait (0
// tries once); past that its error matches ErrLocked. Once ctx ends it waits
// interruptedWait more at most, and its error matches ctx's.
func Take(ctx context.Context, path string, wait time.Duration) (release func(), err error) {
	dir, name := filepath.Dir(path), filepath.Base(path)
	err = os.MkdirAll(dir, 0o700)
	if err != nil {
		err = fmt.Errorf("creating lock dir: %w", err)
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		err = fmt.Errorf("opening lock dir: %w", err)
		return nil, err
	}
	defer func() { _ = root.Close() }()

	lock, err := acquire(ctx, root, name, wait)
	switch {
	case err == nil:
		release = func() { _ = lock.Close() }
		return release, nil
	case errors.Is(err, state.ErrLocked):
		err = fmt.Errorf("%w (%s is held)", ErrLocked, path)
	case errors.Is(err, context.DeadlineExceeded):
		err = fmt.Errorf("%w (%s still held after %s)", ErrLocked, path, wait)
	case errors.Is(err, context.Canceled):
		err = fmt.Errorf("interrupted waiting for %s, which another gitstead instance holds: %w", path, context.Cause(ctx))
	default:
		err = fmt.Errorf("locking %s: %w", path, err)
	}
	return nil, err
}

// acquire locks name in root, trying once when wait is 0. Its error is
// state.ErrLocked for a lock held then, context.DeadlineExceeded for one still
// held after wait, and context.Canceled for one held as ctx ended.
func acquire(ctx context.Context, root *os.Root, name string, wait time.Duration) (*state.Lock, error) {
	uninterrupted := context.WithoutCancel(ctx)
	if wait <= 0 {
		lock, err := state.LockFile(uninterrupted, root, name)
		return lock, err
	}
	waiting, giveUp := context.WithTimeout(uninterrupted, wait)
	defer giveUp()
	unhook := context.AfterFunc(ctx, func() {
		time.AfterFunc(interruptedWait, giveUp)
	})
	defer unhook()
	lock, err := state.LockFileWait(waiting, root, name)
	return lock, err
}
