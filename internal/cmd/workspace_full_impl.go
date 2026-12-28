package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"charm.land/huh/v2"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/claims"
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

// claimOrAsk claims a replica of workspace name for holder
// (claims.Service.Claim). When none is free and someone is at the terminal
// (Runtime.picker), it asks them how to make room: reclaim a held replica
// now, its work archived as a claim reclaiming one idle past reclaim_after
// archives it, or raise max_agents in config by one, for a new replica.
// Without anyone to ask, or when they quit, it refuses as the claim did. It
// returns the config as it then is: loaded again when they raised max_agents.
func claimOrAsk(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, name string, holder agents.Holder) (*workspace.Picked, *config.Config, error) {
	report := claimReporter{rt}
	for {
		service := rt.claims(ctx, cfg, st)
		picked, err := service.Claim(ctx, name, holder, report)
		var none *workspace.NoneFreeError
		refused := errors.As(err, &none)
		if !refused {
			return picked, cfg, err
		}
		pick := rt.picker()
		if pick == nil {
			return nil, cfg, err
		}
		choices, note := roomChoices(rt, none, service.RoomFor(none))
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
			picked, err = service.Reclaim(ctx, name, holder, *chosen.reclaim, report)
			if err != nil || picked != nil {
				return picked, cfg, err
			}
			fmt.Fprintf(rt.Err, "gitstead: %s/%s changed or was taken since it was listed; asking again\n", name, chosen.reclaim.Agent)
		case chosen.raise:
			raised, raiseErr := service.RaiseMaxAgents(ctx, name, report)
			if raiseErr != nil {
				return nil, cfg, raiseErr
			}
			rt.useConfig(raised)
			cfg = raised
		default:
			return nil, cfg, err
		}
	}
}

// roomChoices are the ways out of none that ws run offers, which room says
// there are, last quitting, and a note saying what it can't offer and why.
func roomChoices(rt *Runtime, none *workspace.NoneFreeError, room claims.Room) ([]roomChoice, string) {
	var choices []roomChoice
	for i := range room.Reclaimable {
		h := &room.Reclaimable[i]
		label := fmt.Sprintf("Reclaim %s (archived first; 'gitstead archives restore' brings it back)", none.Describe(*h))
		choices = append(choices, roomChoice{label: label, reclaim: h})
	}
	var notes []string
	for _, h := range room.Kept {
		note := "can't reclaim " + none.Describe(h)
		notes = append(notes, note)
	}
	if room.NotRaisable != nil {
		why := fmt.Sprintf("can't raise max_agents: %v", room.NotRaisable)
		notes = append(notes, why)
	} else {
		raise := raiseChoice(rt, room.MaxAgents)
		choices = append(choices, raise)
	}
	choices = append(choices, roomChoice{label: "Quit"})
	note := strings.Join(notes, "\n")
	return choices, note
}

// raiseChoice is the choice to raise setting by one.
func raiseChoice(rt *Runtime, setting config.MaxAgentsSetting) roomChoice {
	where := fmt.Sprintf("%s in %s", setting.Key, rt.tildify(rt.ConfigPath()))
	if setting.Shared {
		where += ", which every workspace without its own takes"
	}
	label := fmt.Sprintf("Raise max_agents to %d and start a new replica (%s)", setting.Value+1, where)
	choice := roomChoice{label: label, raise: true}
	return choice
}
