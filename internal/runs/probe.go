package runs

import (
	"context"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/ctxutil"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Probe runs, for each running run of workspace name's agents whose profile
// has a status probe, the probe in its replica, each within
// sync.inspect_timeout, and keeps what it says in running.
func (s *Service) Probe(ctx context.Context, name string, running map[string]workspace.AgentRun) {
	ws := s.st.Workspaces[name]
	if ws == nil {
		return
	}
	for _, r := range ws.Replicas {
		agentRuns := running[r.Agent].Runs
		for i := range agentRuns {
			run := &agentRuns[i]
			profile := s.cfg.FindAgent(run.Profile)
			if !run.Running || profile == nil || profile.Status == "" {
				continue
			}
			env, err := s.Env(ctx, name, r.Agent)
			if err != nil {
				run.Status = "status probe not run: " + err.Error()
				continue
			}
			probeCtx, cancel := ctxutil.WithTimeout(ctx, s.cfg.Sync.InspectTimeout)
			run.Status = agents.Probe(probeCtx, r.Path, profile.Status, append(envList(profile.Env), env...))
			cancel()
		}
	}
}
