package gitops

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashtonian/gitstead/internal/proclist"
)

// ErrOccupied reports a folder some process is working in: a shell left
// open there, an agent, a server it started. Deleting the folder would pull
// it from under them, whatever work was archived first.
var ErrOccupied = errors.New("a process is working in it")

// CheckUnoccupied returns an error wrapping ErrOccupied, naming them, when
// processes have their working directory in dir or below it. The process
// asking, and the shell it was typed in, don't count. When the processes
// can't be listed the folder counts as occupied: nothing is deleted on a
// guess.
func CheckUnoccupied(ctx context.Context, dir string) error {
	working, err := proclist.WorkingIn(ctx, dir)
	if err != nil {
		err = fmt.Errorf("%w, for all gitstead can tell: %w", ErrOccupied, err)
		return err
	}
	if len(working) == 0 {
		return nil
	}
	err = fmt.Errorf("%w: %s; end them, or have them leave the folder, first", ErrOccupied, proclist.Names(working))
	return err
}
