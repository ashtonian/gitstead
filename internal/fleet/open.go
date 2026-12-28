package fleet

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ashtonian/gitstead/internal/launch"
	"github.com/ashtonian/gitstead/internal/state"
)

// Opened is what opening one part of a fleet did.
type Opened struct {
	// Fleet is the part's plan name, and Group its group's; "" for a fleet
	// without groups.
	Fleet, Group string
	Launcher     string
	Agents       int
}

// OpenAll opens each part. A tmux launcher attaching takes over this
// terminal, so the parts tmux opens go last, and only the last of them
// attaches, unless noAttach is set. It returns the parts that opened, in the
// order they did, and an error for each that didn't.
func (s *Service) OpenAll(ctx context.Context, openings []Opening, noAttach bool) ([]Opened, error) {
	isTmux := func(o Opening) bool {
		_, ok := o.Launcher.(*launch.Tmux)
		return ok
	}
	ordered := slices.Concat(
		slices.DeleteFunc(slices.Clone(openings), isTmux),
		slices.DeleteFunc(slices.Clone(openings), func(o Opening) bool {
			elsewhere := !isTmux(o)
			return elsewhere
		}),
	)
	lastTmux := -1
	for i, o := range ordered {
		if isTmux(o) {
			lastTmux = i
		}
	}
	var all []Opened
	var errs []error
	for i, o := range ordered {
		// An attach replaces gitstead, so only the last tmux part attaches,
		// and only when every part before it opened: an error is never
		// lost behind it.
		attach := i == lastTmux && len(errs) == 0
		opened, err := s.Open(ctx, o, noAttach || !attach)
		if err != nil {
			err = fmt.Errorf("opening %s with %s: %w", o.Plan.Fleet, o.Launcher.Name(), err)
			errs = append(errs, err)
			continue
		}
		all = append(all, opened)
	}
	err := errors.Join(errs...)
	return all, err
}

// Open opens one part with its launcher and records what that left. A tmux
// launcher that attaches, which noAttach keeps it from, replaces this
// process, so nothing after it runs.
func (s *Service) Open(ctx context.Context, o Opening, noAttach bool) (Opened, error) {
	planned := o.Plan
	opened := Opened{Fleet: planned.Fleet, Group: o.Group, Launcher: o.Launcher.Name(), Agents: planned.Agents()}
	if planned.Agents() == 0 {
		err := errors.New("nothing to open: the workspaces have no agents")
		return opened, err
	}
	var muxy *launch.Muxy
	switch l := o.Launcher.(type) {
	case *launch.Tmux:
		l.NoAttach = noAttach
	case *launch.Muxy:
		fs := s.st.Fleets[planned.Fleet]
		if fs != nil {
			l.Recorded = fs.MuxyProjects
		}
		l.InUse = projectsInUse(s.st, planned.Fleet)
		muxy = l
	}
	s.journal.Record(ctx, "fleet_open", planned.Fleet, o.Launcher.Name())
	if muxy == nil {
		// A tmux attach replaces this process, so record before opening.
		err := s.record(ctx, o, nil)
		if err != nil {
			return opened, err
		}
		err = o.Launcher.Open(ctx, planned)
		return opened, err
	}
	err := muxy.Open(ctx, planned)
	if err != nil {
		if len(muxy.Projects) > 0 {
			_ = s.record(ctx, o, muxy)
		}
		return opened, err
	}
	err = s.record(ctx, o, muxy)
	return opened, err
}

// record records that o was opened, and with which projects when muxy opened
// it; those Muxy made for an earlier open stay recorded otherwise.
func (s *Service) record(ctx context.Context, o Opening, muxy *launch.Muxy) error {
	name := o.Plan.Fleet
	err := s.st.Update(ctx, s.cfg.LockTimeout, func(locked *state.State) error {
		fs := &state.FleetState{Name: name, Launcher: o.Launcher.Name(), Opened: s.now()}
		old := locked.Fleets[name]
		switch {
		case muxy != nil:
			fs.MuxyProjects = muxy.Projects
		case old != nil:
			fs.MuxyProjects = old.MuxyProjects
		}
		locked.Fleets[name] = fs
		return nil
	})
	return err
}

// projectsInUse are the Muxy projects the last open of every fleet but
// fleet recorded -- another fleet's, or another group's of the same one.
func projectsInUse(st *state.State, fleet string) map[string]bool {
	inUse := map[string]bool{}
	for name, fs := range st.Fleets {
		if name == fleet {
			continue
		}
		for _, id := range fs.MuxyProjects {
			inUse[id] = true
		}
	}
	return inUse
}
