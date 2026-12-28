package fleet

import (
	"cmp"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Listed is a fleet config declares, and what is known of it here.
type Listed struct {
	Name string
	// Workspaces are every group's, each once.
	Workspaces []string
	// Launcher is a fleet of one group's; a fleet of groups has one in each.
	Launcher string
	Groups   []ListedGroup
	Host     string
	// Running counts the Agents that have a run; both are 0 for a fleet on
	// another host.
	Running, Agents int
	// Opened is when a part of it was last opened, zero for never, and
	// OpenedWith with what launcher.
	Opened     time.Time
	OpenedWith string
}

// ListedGroup is a group of a listed fleet.
type ListedGroup struct {
	Name       string
	Workspaces []string
	Agent      string
	Launcher   string
	Opened     time.Time
}

// List returns every fleet config declares, in its order.
func (s *Service) List() []Listed {
	listed := make([]Listed, 0, len(s.cfg.Fleets))
	for i := range s.cfg.Fleets {
		listed = append(listed, s.list(&s.cfg.Fleets[i]))
	}
	return listed
}

func (s *Service) list(f *config.Fleet) Listed {
	l := Listed{Name: f.Name, Workspaces: f.AllWorkspaces(), Host: f.Host}
	for _, part := range f.Parts() {
		launcher := cmp.Or(part.Launcher, s.cfg.Launchers.Default)
		fs := s.st.Fleets[f.PlanName(part)]
		if fs != nil && fs.Opened.After(l.Opened) {
			l.Opened, l.OpenedWith = fs.Opened, fs.Launcher
		}
		if part.Name == "" {
			l.Launcher = launcher
			continue
		}
		g := ListedGroup{Name: part.Name, Workspaces: part.Workspaces, Agent: part.Agent, Launcher: launcher}
		if fs != nil {
			g.Opened = fs.Opened
		}
		l.Groups = append(l.Groups, g)
	}
	if f.Host != "" {
		return l
	}
	for _, name := range l.Workspaces {
		for _, ar := range workspace.AgentRuns(s.st, name) {
			l.Agents++
			if ar.State == workspace.AgentRunning || ar.State == workspace.AgentStopping {
				l.Running++
			}
		}
	}
	return l
}

// Forget drops from st, which the caller saves, what opening left of a fleet
// that can't be opened again: one that is no longer in cfg, or the one ws
// open keeps for a workspace that is gone. Nothing else removes such a
// record, and while it stays the Muxy projects it names count as in use, so
// no other fleet's open prunes them.
func Forget(cfg *config.Config, st *state.State) {
	openable := make(map[string]bool)
	for i := range cfg.Fleets {
		f := &cfg.Fleets[i]
		for _, part := range f.Parts() {
			name := f.PlanName(part)
			openable[name] = true
		}
	}
	for name := range st.Workspaces {
		openable[name] = true
	}
	for name := range st.Fleets {
		if !openable[name] {
			delete(st.Fleets, name)
		}
	}
}
