package agent

import "strconv"

// Caller names the run a command was started under, as the environment
// `ws run` gives an agent's command does; empty outside one.
type Caller struct {
	Workspace string // GITSTEAD_WORKSPACE
	Agent     string // GITSTEAD_AGENT
	RunPID    string // GITSTEAD_RUN; empty in the shell a run leaves behind
}

// Run is the run c names, nil for none.
func (c Caller) Run() *RunRef {
	pid, err := strconv.Atoi(c.RunPID)
	if c.Agent == "" || err != nil {
		return nil
	}
	run := &RunRef{Agent: c.Agent, PID: pid}
	return run
}

// RunOf is Run when that is a run of workspace's agent, nil otherwise: agents
// of different workspaces have the same names, so the agent's alone doesn't
// say whose run it is.
func (c Caller) RunOf(workspace, agent string) *RunRef {
	if c.Workspace != workspace || c.Agent != agent {
		return nil
	}
	run := c.Run()
	return run
}
