package cmd

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// shrinkWorkspaces retires the replicas workspaces made past the agents
// they always have, once no run or claim is in one, it has shown no work
// for the workspace's shrink_after (workspace.Spec.Shrinkable) and, freshly
// fetched, holds nothing an agent has still to finish: what ws release
// does of such a replica at once, for those that were not vacant then, or
// whose claim ended with its run. It returns the replicas it retired, as
// workspace/agent, and those due that it couldn't.
func shrinkWorkspaces(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, now time.Time) ([]string, []keptReplica) {
	var retired []string
	var kept []keptReplica
	for _, name := range slices.Sorted(maps.Keys(st.Workspaces)) {
		ws := st.Workspaces[name]
		spec := workspace.FromState(cfg, st, ws)
		var idle []string
		for i := range ws.Replicas {
			r := &ws.Replicas[i]
			agentState := workspace.AgentState(st.Dir(), name, r)
			if !workspace.InUse(agentState) {
				idle = append(idle, r.Agent)
			}
		}
		for _, agent := range spec.Shrinkable(ctx, ws, idle, now) {
			label := name + "/" + agent
			removed, err := reapOnDemand(ctx, rt, cfg, st, name, agent)
			if err != nil {
				kept = append(kept, keptReplica{label: label, err: err})
				continue
			}
			if removed {
				retired = append(retired, label)
			}
		}
	}
	return retired, kept
}

// keptReplica is a replica due to be retired that wasn't, and why.
type keptReplica struct {
	label string
	err   error
}
