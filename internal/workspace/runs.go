package workspace

import (
	"fmt"
	"strings"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/state"
)

// Agent lifecycle states, as AgentState reports them.
const (
	AgentReady    = "ready"    // its copies are made; it hasn't run, or ran and ended
	AgentRunning  = "running"  // its run holds the lease
	AgentClaimed  = "claimed"  // a running agent claimed it for a subagent
	AgentStopping = "stopping" // `ws stop` asked its run to end
	AgentStopped  = "stopped"  // its last run ended
	AgentMissing  = "missing"  // a copy of its is gone from disk
	AgentRetiring = "retiring" // retiring it began and didn't finish
)

// WaitingFor reports whether run, running, is waiting for you: since when,
// and for what if it said.
func WaitingFor(run *state.RunState) (since time.Time, what string, ok bool) {
	if run == nil || !run.Ended.IsZero() || run.Waiting.IsZero() || run.Waiting.Before(run.Started) {
		return time.Time{}, "", false
	}
	return run.Waiting, run.WaitingFor, true
}

// AgentState is where an agent is in its lifecycle, from its leases and its
// replica's record: running while any run holds its replica, whole or
// beside other profiles' runs. stateDir is the state file's directory.
func AgentState(stateDir, workspace string, r *state.ReplicaState) string {
	current := agentState(stateDir, workspace, r, nil)
	return current
}

// ProfileState is AgentState for profile's run alone, in a replica its
// profiles share: another profile's run there doesn't make it running, but
// a run holding the replica whole does, since profile can't start beside
// it.
func ProfileState(stateDir, workspace string, r *state.ReplicaState, profile string) string {
	current := agentState(stateDir, workspace, r, &profile)
	return current
}

// agentState is AgentState, or with profile, ProfileState.
func agentState(stateDir, workspace string, r *state.ReplicaState, profile *string) string {
	if !r.Retiring.IsZero() {
		return AgentRetiring
	}
	running, stopping := 0, 0
	for _, h := range agents.Holders(agents.LeasePath(stateDir, workspace, r.Agent)) {
		if h.Claim() {
			return AgentClaimed
		}
		if profile != nil && h.ProfileLease != "" && h.Profile != *profile {
			continue
		}
		running++
		run := r.RunAt(h.PID, h.Started)
		if run != nil && run.StopRequested.After(run.Started) {
			stopping++
		}
	}
	switch {
	case running > 0 && stopping == running:
		return AgentStopping
	case running > 0:
		return AgentRunning
	}
	for _, c := range r.Copies {
		if !gitops.HasGitDir(c.Path) {
			return AgentMissing
		}
	}
	ran := len(r.Runs) > 0
	if profile != nil {
		ran = r.RunOf(*profile) != nil
	}
	if ran {
		return AgentStopped
	}
	return AgentReady
}

// RunningRuns pairs each run holding agent's replica, of workspace, with
// its record: whole, or each profile's sharing it. A claim isn't a run.
func RunningRuns(stateDir, workspace string, r *state.ReplicaState) []Running {
	var out []Running
	for _, h := range agents.Holders(agents.LeasePath(stateDir, workspace, r.Agent)) {
		if h.Claim() {
			continue
		}
		out = append(out, Running{Holder: h, Run: r.RunAt(h.PID, h.Started)})
	}
	return out
}

// Running is a run holding a replica: what its lease says, and its record,
// nil while the run hasn't recorded itself yet.
type Running struct {
	Holder agents.Holder
	Run    *state.RunState
}

// TakeRun takes the lease of holder's run of agent in spec's workspace,
// without waiting: the replica whole, or in a workspace whose profiles
// share replicas, its profile's place beside theirs.
func TakeRun(stateDir string, spec *Spec, agent string, holder agents.Holder) (*agents.Lease, error) {
	path := agents.LeasePath(stateDir, spec.Name, agent)
	if spec.ProfilesShare {
		lease, err := agents.AcquireShared(path, holder)
		return lease, err
	}
	lease, err := agents.Acquire(path, holder)
	return lease, err
}

// ForgetRuns removes the lease files of agents that aren't running, once
// their replicas are gone.
func ForgetRuns(stateDir, workspace string, agentNames ...string) {
	if stateDir == "" {
		return
	}
	for _, a := range agentNames {
		agents.Forget(agents.LeasePath(stateDir, workspace, a))
	}
}

// CheckIdle fails when a run, or a subagent's claim, holds the agent's
// replica.
func CheckIdle(stateDir, workspace, agent string) error {
	held := agents.Holders(agents.LeasePath(stateDir, workspace, agent))
	if len(held) == 0 {
		return nil
	}
	h := held[0]
	if h.Claim() {
		err := fmt.Errorf("%s/%s is claimed for a subagent of %s; release it first: gitstead ws release %s %s", workspace, agent, h.Parent.Agent, workspace, agent)
		return err
	}
	runs := make([]string, 0, len(held))
	for _, h := range held {
		run := fmt.Sprintf("pid %d", h.PID)
		if h.Profile != "" {
			run = h.Profile + " " + run
		}
		runs = append(runs, run)
	}
	err := fmt.Errorf("%s/%s is running (%s); stop it first: gitstead ws stop %s %s", workspace, agent, strings.Join(runs, ", "), workspace, agent)
	return err
}
