package config

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Fleet opens several workspaces side by side: as one group, with one
// launcher, or as several groups, each with its own launcher and profile.
type Fleet struct {
	Name string `koanf:"name" yaml:"name" validate:"required"`
	// Workspaces, Agent and Launcher make the fleet one group; Groups makes
	// it several instead.
	Workspaces []string `koanf:"workspaces" yaml:"workspaces,omitempty"`
	// Agent is the profile every agent of the fleet runs; empty for each
	// workspace's own.
	Agent string `koanf:"agent" yaml:"agent,omitempty"`
	// Launcher opens the terminals: tmux, iterm, muxy, auto, or a plugin's
	// name; empty for launchers.default.
	Launcher string `koanf:"launcher" yaml:"launcher,omitempty"`
	// Groups are the fleet's parts, each opened with its own launcher: the
	// same workspaces can be in several, running other profiles.
	Groups []FleetGroup `koanf:"groups" yaml:"groups,omitempty" validate:"dive"`
	// Host is the SSH destination the workspaces live on; empty for this
	// machine. gitstead there makes the launch plan.
	Host string `koanf:"host" yaml:"host,omitempty"`
	// RemoteCommand runs gitstead on Host, with any flags it needs there.
	RemoteCommand string `koanf:"remote_command" yaml:"remote_command,omitempty"`
}

// FleetGroup is part of a fleet: workspaces whose agents run one profile,
// opened with one launcher.
type FleetGroup struct {
	// Name tells the group apart: its tmux session, Muxy projects and
	// recorded state go by <fleet>-<name>. Empty for its agent's name, else
	// its launcher's.
	Name       string   `koanf:"name"       yaml:"name,omitempty"`
	Workspaces []string `koanf:"workspaces" yaml:"workspaces" validate:"required,min=1"`
	// Agent and Launcher are as a fleet's.
	Agent    string `koanf:"agent"    yaml:"agent,omitempty"`
	Launcher string `koanf:"launcher" yaml:"launcher,omitempty"`
}

// Parts are what opening the fleet opens, each with its own launcher: its
// groups, each named (FleetGroup.Name, else its agent, its launcher or its
// place), or the fleet as one group, named "".
func (f *Fleet) Parts() []FleetGroup {
	if len(f.Groups) == 0 {
		whole := FleetGroup{Workspaces: f.Workspaces, Agent: f.Agent, Launcher: f.Launcher}
		return []FleetGroup{whole}
	}
	parts := make([]FleetGroup, len(f.Groups))
	for i, g := range f.Groups {
		switch {
		case g.Name != "":
		case g.Agent != "":
			g.Name = g.Agent
		case g.Launcher != "":
			g.Name = g.Launcher
		default:
			g.Name = fmt.Sprintf("group-%d", i+1)
		}
		parts[i] = g
	}
	return parts
}

// PlanName is what part's launch plan, tmux session and recorded state go
// by: the fleet's name, or for one of its groups, <fleet>-<group>.
func (f *Fleet) PlanName(part FleetGroup) string {
	if part.Name == "" {
		return f.Name
	}
	return f.Name + "-" + part.Name
}

// AllWorkspaces lists the workspaces of every part of the fleet, each once,
// in order.
func (f *Fleet) AllWorkspaces() []string {
	var all []string
	for _, part := range f.Parts() {
		for _, w := range part.Workspaces {
			if !slices.Contains(all, w) {
				all = append(all, w)
			}
		}
	}
	return all
}

// LaunchersConfig is how fleets and `ws open` open terminals.
type LaunchersConfig struct {
	// Default is the launcher used when a fleet or `ws open` names none:
	// auto picks tmux inside tmux ($TMUX), Muxy inside Muxy ($MUXY_SESSION_ID
	// or TERM_PROGRAM=muxy), iTerm inside iTerm, else tmux.
	Default string `koanf:"default" yaml:"default" default:"auto"`
	// Title names each agent's terminal ({{.Fleet}}, {{.Workspace}},
	// {{.Agent}}, {{.Profile}}).
	Title string `koanf:"title" yaml:"title" default:"{{.Workspace}}/{{.Agent}}"`
	// Check makes each terminal check its agent's copies first.
	Check bool `koanf:"check" yaml:"check" default:"true"`
	// KeepShell leaves a shell in the replica when the agent exits.
	KeepShell bool                      `koanf:"keep_shell" yaml:"keep_shell" default:"true"`
	Tmux      TmuxConfig                `koanf:"tmux"       yaml:"tmux"`
	ITerm     ITermConfig               `koanf:"iterm"      yaml:"iterm"`
	Muxy      MuxyConfig                `koanf:"muxy"       yaml:"muxy"`
	Plugins   map[string]map[string]any `koanf:"plugins"    yaml:"plugins,omitempty"`
}

// TmuxConfig is the tmux launcher's: a session per fleet, a window per
// workspace (or agent), a pane per agent.
type TmuxConfig struct {
	Session   string `koanf:"session"    yaml:"session"    default:"gitstead-{{.Fleet}}"`
	WindowPer string `koanf:"window_per" yaml:"window_per" default:"workspace" validate:"oneof=workspace agent"`
	Layout    string `koanf:"layout"     yaml:"layout"     default:"tiled" validate:"oneof=tiled even-horizontal even-vertical main-vertical main-horizontal"`
	// MaxPanes caps a window's panes; more agents spill into another window.
	MaxPanes   int  `koanf:"max_panes"   yaml:"max_panes"   default:"4" validate:"min=1,max=64"`
	PaneTitles bool `koanf:"pane_titles" yaml:"pane_titles" default:"true"`
	// ControlMode attaches with tmux -CC, as native iTerm windows: auto does
	// inside iTerm.
	ControlMode string `koanf:"control_mode" yaml:"control_mode" default:"auto" validate:"oneof=auto always never"`
	// Socket runs on a separate tmux server (tmux -L).
	Socket string `koanf:"socket" yaml:"socket,omitempty"`
	// OnExists is what opening a fleet whose session exists does: attach to
	// it, add the agents missing from it, or recreate it.
	OnExists     string `koanf:"on_exists"      yaml:"on_exists"      default:"add-missing" validate:"oneof=attach add-missing recreate"`
	RemainOnExit bool   `koanf:"remain_on_exit" yaml:"remain_on_exit" default:"true"`
}

// ITermConfig is the iTerm launcher's: a window per fleet, a tab per
// workspace (or agent), a split per agent.
type ITermConfig struct {
	Window   string `koanf:"window"    yaml:"window"    default:"new"       validate:"oneof=new current"`
	TabPer   string `koanf:"tab_per"   yaml:"tab_per"   default:"workspace" validate:"oneof=workspace agent"`
	Split    string `koanf:"split"     yaml:"split"     default:"grid"      validate:"oneof=grid columns rows"`
	MaxPanes int    `koanf:"max_panes" yaml:"max_panes" default:"4"         validate:"min=1,max=64"`
	Profile  string `koanf:"profile"   yaml:"profile"   default:"Default"`
	// Badge is each pane's watermark ({{.Workspace}}, {{.Agent}}, ...);
	// empty turns it off.
	Badge string `koanf:"badge" yaml:"badge" default:"{{.Agent}}"`
	Focus bool   `koanf:"focus" yaml:"focus" default:"true"`
	// TypeDelay is the pause before typing into a new split, while its shell
	// starts.
	TypeDelay time.Duration `koanf:"type_delay" yaml:"type_delay" default:"150ms" validate:"min=0"`
}

// MuxyConfig is the Muxy launcher's: a project per workspace, a tab per
// agent, on this machine or a Muxy server over SSH.
type MuxyConfig struct {
	// Host is the SSH destination of the Muxy server; empty for the fleet's
	// host, or this machine.
	Host        string `koanf:"host"         yaml:"host,omitempty"`
	ProjectName string `koanf:"project_name" yaml:"project_name" default:"{{.Workspace}}"`
	// Open is how agents' tabs appear: layout writes a layout to apply with
	// Apply Layout; sessions starts them as server sessions, listed under
	// Existing Terminals; state adds them as tabs to the desktop app's saved
	// state, restarting it.
	Open string `koanf:"open" yaml:"open" default:"layout" validate:"oneof=layout sessions state"`
	// LayoutName names the layout file; empty for the agent profile's name.
	LayoutName string `koanf:"layout_name" yaml:"layout_name,omitempty"`
	// Restart is whether open: state may quit and relaunch the desktop app:
	// ask, always or never.
	Restart string `koanf:"restart" yaml:"restart" default:"ask" validate:"oneof=ask always never"`
	// Color is each project's color: auto picks one per workspace, none
	// leaves it, or #RRGGBB.
	Color string `koanf:"color" yaml:"color" default:"auto"`
	// PruneProjects removes the projects it made for workspaces no longer
	// in the fleet.
	PruneProjects bool `koanf:"prune_projects" yaml:"prune_projects,omitempty"`
	// SyncProjects keeps a project on this machine's Muxy server for every
	// workspace here, opened or not: made with the workspace, made again
	// where it moves, and removed with it once no terminal runs in it.
	SyncProjects bool `koanf:"sync_projects" yaml:"sync_projects,omitempty"`
	// Command is the muxy CLI; empty for muxy on PATH, else the app's.
	Command string `koanf:"command" yaml:"command,omitempty"`
}

// BuiltinLaunchers are the launchers gitstead has itself.
var BuiltinLaunchers = []string{"auto", "tmux", "iterm", "muxy"}

// FindFleet returns the named fleet, or nil.
func (c *Config) FindFleet(name string) *Fleet {
	for i := range c.Fleets {
		if c.Fleets[i].Name == name {
			fleet := &c.Fleets[i]
			return fleet
		}
	}
	return nil
}

var colorRE = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)

// validateFleets checks fleets and launchers.
func validateFleets(cfg *Config) error {
	l := cfg.Launchers
	for name := range l.Plugins {
		if !validName(name) || strings.Contains(name, ".") || slices.Contains(BuiltinLaunchers, name) {
			err := fmt.Errorf("launchers.plugins: %q can't name a plugin: use letters, digits, '-' and '_', and not a built-in launcher's name", name)
			return err
		}
	}
	known := func(launcher string) bool {
		_, plugin := l.Plugins[launcher]
		known := launcher == "" || slices.Contains(BuiltinLaunchers, launcher) || plugin || validName(launcher)
		return known
	}
	if !known(l.Default) {
		err := fmt.Errorf("launchers.default %q is not a launcher", l.Default)
		return err
	}
	c := l.Muxy.Color
	if c != "auto" && c != "none" && !colorRE.MatchString(c) {
		err := fmt.Errorf("launchers.muxy.color %q: use auto, none or #RRGGBB", c)
		return err
	}
	for _, tmpl := range []struct{ key, value string }{
		{"launchers.title", l.Title}, {"launchers.tmux.session", l.Tmux.Session},
		{"launchers.iterm.badge", l.ITerm.Badge}, {"launchers.muxy.project_name", l.Muxy.ProjectName},
	} {
		_, err := RenderLaunch(tmpl.value, LaunchNames{Fleet: "f", Workspace: "w", Agent: "a", Profile: "p"})
		if err != nil {
			err = fmt.Errorf("%s: %w", tmpl.key, err)
			return err
		}
	}

	// Each part of a fleet is one tmux session and one record, by its plan
	// name. A group named after its agent may have a '.', which a tmux
	// session name can't (the launcher makes it a '-'), so plan names
	// differ in more than that.
	fleets := map[string]bool{}
	sessions := map[string]string{}
	for _, f := range cfg.Fleets {
		if !validName(f.Name) || strings.Contains(f.Name, ".") {
			err := fmt.Errorf("fleet %q: a name is letters, digits, '-' and '_', starting with a letter or digit", f.Name)
			return err
		}
		if fleets[f.Name] {
			err := fmt.Errorf("duplicate fleet name: %q", f.Name)
			return err
		}
		fleets[f.Name] = true
		oneGroup := len(f.Workspaces) > 0 || f.Agent != "" || f.Launcher != ""
		if len(f.Groups) > 0 && oneGroup {
			err := fmt.Errorf("fleet %q: give workspaces, agent and launcher in each of its groups, not beside them", f.Name)
			return err
		}
		if len(f.Groups) == 0 && len(f.Workspaces) == 0 {
			err := fmt.Errorf("fleet %q: list its workspaces, or its groups", f.Name)
			return err
		}
		for _, g := range f.Groups {
			badName := g.Name != "" && (!validName(g.Name) || strings.Contains(g.Name, "."))
			if badName {
				err := fmt.Errorf("fleet %q group %q: a name is letters, digits, '-' and '_', starting with a letter or digit", f.Name, g.Name)
				return err
			}
		}
		for _, part := range f.Parts() {
			what := fmt.Sprintf("fleet %q", f.Name)
			if part.Name != "" {
				what = fmt.Sprintf("fleet %q group %q", f.Name, part.Name)
			}
			plan := f.PlanName(part)
			session := strings.ReplaceAll(plan, ".", "-")
			if other, taken := sessions[session]; taken {
				err := fmt.Errorf("%s goes by %q, as %s does: name its groups apart", what, plan, other)
				return err
			}
			sessions[session] = what
			if err := validateFleetPart(cfg, f, part, what, known); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateFleetPart checks the workspaces, launcher and agent of one part
// of fleet f, which what names.
func validateFleetPart(cfg *Config, f Fleet, part FleetGroup, what string, known func(string) bool) error {
	seen := map[string]bool{}
	for _, w := range part.Workspaces {
		if seen[w] {
			err := fmt.Errorf("%s lists workspace %q twice", what, w)
			return err
		}
		seen[w] = true
		notWorkspace := f.Host == "" && cfg.FindWorkspace(w) == nil && !validName(w)
		if notWorkspace {
			err := fmt.Errorf("%s: %q is not a workspace name", what, w)
			return err
		}
	}
	if !known(part.Launcher) {
		err := fmt.Errorf("%s: launcher %q is not a launcher", what, part.Launcher)
		return err
	}
	unknownAgent := part.Agent != "" && f.Host == "" && len(cfg.Agents) > 0 && cfg.FindAgent(part.Agent) == nil
	if unknownAgent {
		err := fmt.Errorf("%s: unknown agent %q (declare it under agents:)", what, part.Agent)
		return err
	}
	return nil
}

// LaunchNames fill in a launcher's templates.
type LaunchNames struct {
	Fleet, Workspace, Agent, Profile string
}

// RenderLaunch renders a launcher template.
func RenderLaunch(tmpl string, names LaunchNames) (string, error) {
	rendered, err := render("template", tmpl, names)
	return rendered, err
}
