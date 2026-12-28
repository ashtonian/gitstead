package workspace

import (
	"slices"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/state"
)

// AgentRun is an agent's lifecycle state and its runs.
type AgentRun struct {
	State string
	// Runs are its latest run of each profile, the latest last.
	Runs []RunView
	// Claim is the subagent's claim holding the replica, when one does.
	Claim *agents.Holder
}

// RunView is an agent's latest run of a profile, whether it is running,
// and what the profile's status probe says while it runs.
type RunView struct {
	state.RunState
	Running bool `json:"running"`
	// Gone reports a run whose own process has exited while what it
	// started still holds the replica (agents.Holder.RunGone).
	Gone   bool   `json:"run_gone,omitempty"`
	Status string `json:"agent_status,omitempty"`
}

// AgentRuns returns the run of each agent of the workspace st records under
// name, by the agent's name.
func AgentRuns(st *state.State, name string) map[string]AgentRun {
	out := map[string]AgentRun{}
	ws := st.Workspaces[name]
	if ws == nil {
		return out
	}
	for i := range ws.Replicas {
		r := &ws.Replicas[i]
		ar := AgentRun{State: AgentState(st.Dir(), name, r)}
		if ar.State == AgentClaimed {
			path := agents.LeasePath(st.Dir(), name, r.Agent)
			h, held := agents.Read(path)
			if held && h.Claim() {
				ar.Claim = &h
			}
		}
		running := RunningRuns(st.Dir(), name, r)
		for _, run := range r.Runs {
			v := RunView{RunState: run}
			at := slices.IndexFunc(running, func(rr Running) bool {
				same := rr.Run != nil && rr.Run.PID == run.PID && rr.Run.Started.Equal(run.Started)
				return same
			})
			if at >= 0 {
				v.Running = true
				v.Gone = running[at].Holder.RunGone()
			}
			ar.Runs = append(ar.Runs, v)
		}
		out[r.Agent] = ar
	}
	return out
}

// Shown are the runs to list: each running one, else the latest.
func (ar AgentRun) Shown() []RunView {
	running := slices.DeleteFunc(slices.Clone(ar.Runs), func(v RunView) bool {
		idle := !v.Running
		return idle
	})
	if len(running) > 0 || len(ar.Runs) == 0 {
		return running
	}
	latest := ar.Runs[len(ar.Runs)-1:]
	return latest
}

// StateOf is the state of v, one of the agent's runs: a stop asked of one run
// of several is that run's alone.
func (ar AgentRun) StateOf(v RunView) string {
	if v.Running && v.StopRequested.After(v.Started) {
		return AgentStopping
	}
	if v.Running && ar.State == AgentStopping {
		return AgentRunning
	}
	return ar.State
}

// InUse reports whether an agent in agentState has a run or a claim in its
// replica.
func InUse(agentState string) bool {
	switch agentState {
	case AgentRunning, AgentStopping, AgentClaimed:
		return true
	}
	return false
}
