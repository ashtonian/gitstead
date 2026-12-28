package claims

import (
	"context"
	"fmt"
	"slices"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Room is what would make room in a workspace that has no replica free.
type Room struct {
	// Reclaimable are the held replicas that can be reclaimed now (Reclaim),
	// and Kept those that can't, each longest idle first.
	Reclaimable, Kept []workspace.HeldReplica
	// MaxAgents is where the workspace's max_agents is set, to be raised by
	// one (RaiseMaxAgents); NotRaisable, when set, is why it can't be.
	MaxAgents   config.MaxAgentsSetting
	NotRaisable error
}

// RoomFor returns what would make room for the claim none refused.
func (s *Service) RoomFor(none *workspace.NoneFreeError) Room {
	held := slices.Clone(none.Held)
	slices.SortStableFunc(held, func(a, b workspace.HeldReplica) int {
		order := a.LastActive.Compare(b.LastActive)
		return order
	})
	var room Room
	for _, h := range held {
		if h.CanReclaim() {
			room.Reclaimable = append(room.Reclaimable, h)
		} else {
			room.Kept = append(room.Kept, h)
		}
	}
	room.MaxAgents, room.NotRaisable = s.raisable(none.Workspace)
	return room
}

// raisable returns where workspace name's max_agents is set, or why raising
// it there isn't possible: only a workspace created from config takes its
// replicas from config.
func (s *Service) raisable(name string) (config.MaxAgentsSetting, error) {
	ws := s.st.Workspaces[name]
	if ws == nil || !ws.Declared {
		err := fmt.Errorf("%s wasn't created from config, so config doesn't set its replicas", name)
		return config.MaxAgentsSetting{}, err
	}
	setting, err := s.cfg.MaxAgentsSetting(name)
	if err != nil {
		return config.MaxAgentsSetting{}, err
	}
	err = setting.RaisableIn(s.file.Path())
	return setting, err
}

// RaiseMaxAgents raises workspace name's max_agents by one where config sets
// it and returns the config as it then is.
func (s *Service) RaiseMaxAgents(ctx context.Context, name string, report Reporter) (*config.Config, error) {
	raised, err := s.cfg.RaiseMaxAgents(ctx, s.file.Path(), name)
	if err != nil {
		return nil, err
	}
	report.MaxAgentsRaised(raised)
	cfg, err := s.file.Load(ctx)
	return cfg, err
}
