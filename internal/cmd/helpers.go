package cmd

import (
	"context"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/state"
)

// stateUpdater returns a func that applies a change to st under the state
// lock: it waits up to lock_timeout for the lock, re-reads the file, applies
// change and saves. Commands that do slow work (clones, fetches, archives)
// do it unlocked and record the outcome through this, so they never hold
// up another command for longer than a write.
func stateUpdater(cfg *config.Config, st *state.State) func(ctx context.Context, change func(*state.State) error) error {
	update := func(ctx context.Context, change func(*state.State) error) error {
		err := st.Update(ctx, cfg.LockTimeout, change)
		return err
	}
	return update
}

// deletionGuard refuses the deletion of a folder that is, or holds, a
// configured one (config.Config.KeepDirs) or one st records, as st is now.
func deletionGuard(cfg *config.Config, st *state.State) pathutil.Guard {
	keep := cfg.KeepDirs(st.Dir())
	recorded := st.Paths()
	guard := pathutil.NewGuard(keep, recorded)
	return guard
}
