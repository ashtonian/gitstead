package runs

import (
	"context"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Service runs the agents of the workspaces st records, as cfg says.
type Service struct {
	cfg *config.Config
	st  *state.State
	now func() time.Time
}

// New returns a Service for the agents of cfg and st. now says when a run
// started, ended, was asked to stop or began to wait.
func New(cfg *config.Config, st *state.State, now func() time.Time) *Service {
	service := &Service{cfg: cfg, st: st, now: now}
	return service
}

// Reporter hears of what can't wait for the end: an agent holds the terminal
// for as long as it runs, and a run can take minutes to end.
type Reporter interface {
	// CopyRemarks is called before an agent starts, for each copy of its
	// replica whose health has remarks.
	CopyRemarks(spec *workspace.Spec, health workspace.CopyHealth)
	// RunStopped is called for each run that was asked to end, once it has or
	// the wait for it is over.
	RunStopped(run StoppedRun)
}

// Profile is the agent profile a run in workspace ws is of: command alone,
// when there is one, else the profile called name, else the workspace's.
func (s *Service) Profile(ws, name, command string) (config.AgentProfile, error) {
	if command != "" {
		profile := config.AgentProfile{Command: command}
		return profile, nil
	}
	if name == "" {
		w := s.cfg.FindWorkspace(ws)
		if w != nil {
			name = s.cfg.WithDefaults(*w).Agent
		} else {
			name = s.cfg.WorkspaceDefaults.Agent
		}
	}
	profile, err := agents.Profile(s.cfg, name)
	return profile, err
}

// Env is the environment of agent's commands in workspace ws, giving the
// agent its ports first if it has none (see workspace.AgentEnv).
func (s *Service) Env(ctx context.Context, ws, agent string) ([]string, error) {
	update := func(ctx context.Context, change func(*state.State) error) error {
		err := s.st.Update(ctx, s.cfg.LockTimeout, change)
		return err
	}
	settings := workspace.SettingsFor(s.cfg, ws)
	env, err := workspace.AgentEnv(ctx, s.st, update, settings, ws, agent)
	return env, err
}

// record changes the record of agent's replica in workspace ws, if there still
// is one, under the state lock.
func (s *Service) record(ctx context.Context, ws, agent string, change func(*state.ReplicaState)) error {
	err := s.st.Update(ctx, s.cfg.LockTimeout, func(locked *state.State) error {
		recorded := locked.Workspaces[ws]
		if recorded == nil {
			return nil
		}
		replica := recorded.Replica(agent)
		if replica != nil {
			change(replica)
		}
		return nil
	})
	return err
}

// envList is vars as an environment lists them.
func envList(vars map[string]string) []string {
	list := make([]string, 0, len(vars))
	for name, value := range vars {
		list = append(list, name+"="+value)
	}
	return list
}
