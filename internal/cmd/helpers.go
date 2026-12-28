package cmd

import (
	"context"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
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

// agentEnv is the environment of agent's commands in workspace ws, giving
// the agent its ports first if it has none (see workspace.AgentEnv).
func agentEnv(ctx context.Context, cfg *config.Config, st *state.State, ws, agent string) ([]string, error) {
	update := stateUpdater(cfg, st)
	settings := workspace.SettingsFor(cfg, ws)
	env, err := workspace.AgentEnv(ctx, st, update, settings, ws, agent)
	return env, err
}
