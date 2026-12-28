package workspace

import (
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/state"
)

// Retirement is what became of a workspace's agents, to be recorded
// (RecordRetired).
type Retirement struct {
	Workspace string
	// Copies are the copies retired, by agent. An agent left with none loses
	// its replica, unless the workspace is a shared folder.
	Copies map[string]Retired
	// Left are the agents retired from a shared folder, which stays: only
	// their replicas are dropped.
	Left []string
	// Forget drops the workspace too, once it has no replica or is a shared
	// folder.
	Forget bool
	// MustExist makes a workspace that is no longer recorded an error;
	// without it there is then nothing to record.
	MustExist bool
}

// RecordRetired returns the change that records r in the state -- the copies
// dropped, their tombstones and archives kept -- and what tidies up once st
// holds it: the folders left empty go, but for keepDirs, and so do the leases
// of the agents that are gone.
func RecordRetired(st *state.State, keepDirs []string, r Retirement) (record func(*state.State) error, tidy func()) {
	record = func(locked *state.State) error {
		ws, err := recorded(locked, r.Workspace)
		if err != nil && r.MustExist {
			return err
		}
		if ws == nil {
			return nil
		}
		for agent, retired := range r.Copies {
			DropCopies(ws, agent, retired.Paths()...)
			locked.Bury(retired.Tombstones, retired.Archives)
		}
		for _, agent := range r.Left {
			ws.DropReplica(agent)
		}
		empty := ws.Isolation == config.IsolationShared || len(ws.Replicas) == 0
		if r.Forget && empty {
			delete(locked.Workspaces, r.Workspace)
		}
		return nil
	}
	tidy = func() {
		for agent, retired := range r.Copies {
			for _, p := range retired.Paths() {
				pathutil.RemoveEmptyParents(p, keepDirs)
			}
			ws := st.Workspaces[r.Workspace]
			gone := ws == nil || ws.Replica(agent) == nil
			if gone {
				ForgetRuns(st.Dir(), r.Workspace, agent)
			}
		}
		ForgetRuns(st.Dir(), r.Workspace, r.Left...)
	}
	return record, tidy
}
