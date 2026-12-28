package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"charm.land/huh/v2"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// roomChoice is one way ws run offers to make room in a full workspace.
type roomChoice struct {
	label string
	// reclaim is the held replica to reclaim now; nil for the others.
	reclaim *workspace.HeldReplica
	// raise adds a replica by raising max_agents in config.
	raise bool
}

// claimOrAsk claims a replica of workspace name for holder, as claimReplica
// does. When none is free and someone is at the terminal (Context.picker),
// it asks them how to make room: reclaim a held replica now, its work
// archived as a claim reclaiming one idle past reclaim_after archives it,
// or raise max_agents in config by one, for a new replica. Without anyone to
// ask, or when they quit, it refuses as claimReplica did. It returns the
// config as it then is: loaded again when they raised max_agents.
func claimOrAsk(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, name string, holder agents.Holder) (*workspace.Picked, *config.Config, error) {
	for {
		picked, err := claimReplica(ctx, rt, cfg, st, name, holder)
		var none *workspace.NoneFreeError
		refused := errors.As(err, &none)
		if !refused {
			return picked, cfg, err
		}
		pick := rt.picker()
		if pick == nil {
			return nil, cfg, err
		}
		declared := st.Workspaces[name] != nil && st.Workspaces[name].Declared
		choices, note := roomChoices(rt, cfg, none, declared)
		labels := make([]string, 0, len(choices))
		for _, c := range choices {
			labels = append(labels, c.label)
		}
		title, _, _ := strings.Cut(none.Error(), "\n")
		i, askErr := pick(ctx, title, note, labels)
		if errors.Is(askErr, huh.ErrUserAborted) {
			return nil, cfg, err
		}
		if askErr != nil {
			askErr = fmt.Errorf("asking how to make room in %s: %w", name, askErr)
			return nil, cfg, askErr
		}
		chosen := choices[i]
		switch {
		case chosen.reclaim != nil:
			picked, err = reclaimChosen(ctx, rt, cfg, st, name, holder, *chosen.reclaim)
			if err != nil || picked != nil {
				return picked, cfg, err
			}
			fmt.Fprintf(os.Stderr, "gitstead: %s/%s changed or was taken since it was listed; asking again\n", name, chosen.reclaim.Agent)
		case chosen.raise:
			raised, raiseErr := cfg.RaiseMaxAgents(ctx, rt.ConfigPath(), name)
			if raiseErr != nil {
				return nil, cfg, raiseErr
			}
			fmt.Fprintf(os.Stderr, "gitstead: raised %s's max_agents to %d (%s, in %s)\n", name, raised.Value, raised.Key, tildify(raised.File))
			reloaded, reloadErr := rt.ReloadConfig(ctx)
			if reloadErr != nil {
				return nil, cfg, reloadErr
			}
			cfg = reloaded
		default:
			return nil, cfg, err
		}
	}
}

// roomChoices are the ways out of none that ws run offers, last quitting,
// and a note saying what it can't offer and why. Held replicas come longest
// idle first. declared reports a workspace created from config, whose
// max_agents config decides.
func roomChoices(rt *Runtime, cfg *config.Config, none *workspace.NoneFreeError, declared bool) ([]roomChoice, string) {
	var choices []roomChoice
	var notes []string
	held := slices.Clone(none.Held)
	slices.SortStableFunc(held, func(a, b workspace.HeldReplica) int {
		order := a.LastActive.Compare(b.LastActive)
		return order
	})
	for i := range held {
		h := &held[i]
		described := none.Describe(*h)
		if !h.CanReclaim() {
			note := "can't reclaim " + described
			notes = append(notes, note)
			continue
		}
		label := fmt.Sprintf("Reclaim %s (archived first; 'gitstead archives restore' brings it back)", described)
		choices = append(choices, roomChoice{label: label, reclaim: h})
	}
	raise, why := raiseChoice(rt, cfg, none.Workspace, declared)
	if why != "" {
		notes = append(notes, why)
	} else {
		choices = append(choices, raise)
	}
	choices = append(choices, roomChoice{label: "Quit"})
	note := strings.Join(notes, "\n")
	return choices, note
}

// raiseChoice is the choice to raise workspace name's max_agents by one
// where config sets it, or why that isn't offered.
func raiseChoice(rt *Runtime, cfg *config.Config, name string, declared bool) (roomChoice, string) {
	if !declared {
		why := fmt.Sprintf("can't raise max_agents: %s wasn't created from config, so config doesn't set its replicas", name)
		return roomChoice{}, why
	}
	setting, err := cfg.MaxAgentsSetting(name)
	if err != nil {
		why := fmt.Sprintf("can't raise max_agents: %v", err)
		return roomChoice{}, why
	}
	err = setting.RaisableIn(rt.ConfigPath())
	if err != nil {
		why := fmt.Sprintf("can't raise max_agents: %v", err)
		return roomChoice{}, why
	}
	where := fmt.Sprintf("%s in %s", setting.Key, tildify(rt.ConfigPath()))
	if setting.Shared {
		where += ", which every workspace without its own takes"
	}
	label := fmt.Sprintf("Raise max_agents to %d and start a new replica (%s)", setting.Value+1, where)
	choice := roomChoice{label: label, raise: true}
	return choice, ""
}

// reclaimChosen reclaims held replica h of workspace name, which someone
// chose, for holder, as a claim reclaims one idle past reclaim_after:
// under its lease, inspected again, only while it can be reclaimed and
// shows no work newer than what they were shown, its work archived. It
// returns nil when a run or claim took it first or it changed since.
func reclaimChosen(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, name string, holder agents.Holder, h workspace.HeldReplica) (*workspace.Picked, error) {
	err := st.Reload()
	if err != nil {
		return nil, err
	}
	ws := st.Workspaces[name]
	if ws == nil {
		err = fmt.Errorf("workspace %q is not created; run 'gitstead ws create %s' first", name, name)
		return nil, err
	}
	spec := workspace.FromState(cfg, st, ws)
	picked, err := workspace.TakeHeld(spec, st.Dir(), h.Agent, holder)
	if takenFirst(err) {
		return nil, nil
	}
	if err != nil {
		err = fmt.Errorf("taking %s/%s to reclaim it: %w", name, h.Agent, err)
		return nil, err
	}
	unchanged := func(fresh workspace.HeldReplica) bool {
		same := fresh.CanReclaim() && !fresh.LastActive.After(h.LastActive)
		return same
	}
	r, err := retireHeld(ctx, rt, cfg, st, name, h.Agent, rt.now(), unchanged)
	if err != nil {
		picked.Release()
		return nil, err
	}
	if r == nil {
		picked.Release()
		return nil, nil
	}
	r.picked = picked
	r.picked.New = true
	r.chosen = true
	picked, err = readyReclaimed(ctx, rt, cfg, st, spec, r)
	return picked, err
}
