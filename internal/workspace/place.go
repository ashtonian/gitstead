package workspace

import (
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/state"
)

// ReplicaAt finds the agent whose folder holds dir: its workspace and name,
// or "" for none. The deepest folder wins, so a shared folder inside
// another's doesn't hide it. dir may spell the folder otherwise than it is
// recorded, as a shell that got there by another spelling does on a
// filesystem that ignores case (pathutil.Within).
func ReplicaAt(st *state.State, dir string) (name, agent string) {
	dir = pathutil.Resolved(dir)
	best := -1
	for _, w := range st.Workspaces {
		for _, r := range w.Replicas {
			p := pathutil.Resolved(r.Path)
			if len(p) > best && pathutil.Within(p, dir) {
				name, agent, best = w.Name, r.Agent, len(p)
			}
		}
	}
	return name, agent
}

// PlaceOf finds dir among recorded workspaces: the workspace whose folder
// it is in, and the agent whose replica it is in (ReplicaAt) -- "" in the
// workspace's own folder, or in a shared one, which is every agent's.
func PlaceOf(st *state.State, dir string) (name, agent string) {
	name, agent = ReplicaAt(st, dir)
	if agent != "" && st.Workspaces[name].Isolation != config.IsolationShared {
		return name, agent
	}
	name, agent = "", ""
	dir = pathutil.Resolved(dir)
	best := -1
	for _, w := range st.Workspaces {
		root := pathutil.Resolved(w.Dir)
		if len(root) > best && pathutil.Within(root, dir) {
			name, best = w.Name, len(root)
		}
	}
	return name, agent
}
