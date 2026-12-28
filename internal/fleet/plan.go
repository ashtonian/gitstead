package fleet

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/launch"
	"github.com/ashtonian/gitstead/internal/state"
)

// Options are how a fleet's agents are opened.
type Options struct {
	// Launcher opens every part; "" for each part's own, else
	// launchers.default.
	Launcher string
	// Agent is the profile every agent runs; "" for each part's own, else
	// each workspace's.
	Agent string
	// Command, when set, is run in every terminal instead of a profile.
	Command string
	// Fresh starts every agent afresh, even when it could resume a session.
	Fresh bool
}

// Opening is one part of a fleet to open: its plan, and the launcher that
// opens it.
type Opening struct {
	Group    string
	Plan     launch.Plan
	Launcher launch.Launcher
}

// OfWorkspace is workspace name as a fleet of one.
func OfWorkspace(name string) *config.Fleet {
	alone := &config.Fleet{Name: name, Workspaces: []string{name}}
	return alone
}

// Parts are the parts of f to open or plan: every one, or the group named
// group.
func Parts(f *config.Fleet, group string) ([]config.FleetGroup, error) {
	parts := f.Parts()
	if group == "" {
		return parts, nil
	}
	i := slices.IndexFunc(parts, func(p config.FleetGroup) bool {
		named := p.Name == group
		return named
	})
	if i < 0 {
		var names []string
		for _, p := range parts {
			if p.Name != "" {
				names = append(names, p.Name)
			}
		}
		if len(names) == 0 {
			err := fmt.Errorf("fleet %q has no groups", f.Name)
			return nil, err
		}
		err := fmt.Errorf("fleet %q has no group %q; its groups are %s", f.Name, group, strings.Join(names, ", "))
		return nil, err
	}
	only := parts[i : i+1]
	return only, nil
}

// Openings plans each of parts, which are f's -- here, or by gitstead on the
// fleet's host -- and picks its launcher.
func (s *Service) Openings(ctx context.Context, f *config.Fleet, parts []config.FleetGroup, opts Options) ([]Opening, error) {
	openings := make([]Opening, 0, len(parts))
	for _, part := range parts {
		planOf := s.Plan
		if f.Host != "" {
			planOf = hostPlan
		}
		planned, err := planOf(ctx, f, part, opts)
		if err != nil {
			return nil, err
		}
		launcher, err := launch.New(cmp.Or(opts.Launcher, part.Launcher), s.cfg.Launchers, s.terminal.env())
		if err != nil {
			return nil, err
		}
		openings = append(openings, Opening{Group: part.Name, Plan: planned, Launcher: launcher})
	}
	return openings, nil
}

// hostPlan is the launch plan gitstead on f's host makes of part.
func hostPlan(ctx context.Context, f *config.Fleet, part config.FleetGroup, opts Options) (launch.Plan, error) {
	// The flags that shape the plan, for the host's gitstead.
	var args []string
	if part.Name != "" {
		args = append(args, "--group", part.Name)
	}
	agent := cmp.Or(opts.Agent, part.Agent)
	if agent != "" {
		args = append(args, "--agent", agent)
	}
	if opts.Command != "" {
		args = append(args, "--cmd", opts.Command)
	}
	if opts.Fresh {
		args = append(args, "--fresh")
	}
	planned, err := launch.RemotePlan(ctx, f.Host, f.RemoteCommand, f.Name, args...)
	return planned, err
}

// Plan is the launch plan of part of f on this machine, made after checking
// that every account its workspaces need signing from can sign without a
// terminal: an agent that can't would stall on its first commit.
func (s *Service) Plan(ctx context.Context, f *config.Fleet, part config.FleetGroup, opts Options) (launch.Plan, error) {
	var copies []state.CopyState
	for _, name := range part.Workspaces {
		ws := s.st.Workspaces[name]
		if ws != nil {
			for _, r := range ws.Replicas {
				copies = append(copies, r.Copies...)
			}
		}
	}
	err := s.runs.CheckSigning(ctx, copies)
	if err != nil {
		return launch.Plan{}, err
	}
	self, err := s.selfInvocation()
	if err != nil {
		return launch.Plan{}, err
	}
	planned, err := launch.Build(s.cfg, s.st, launch.Request{
		Fleet: f.PlanName(part), Workspaces: part.Workspaces,
		Agent: cmp.Or(opts.Agent, part.Agent), Command: opts.Command, Fresh: opts.Fresh, Self: self,
	})
	return planned, err
}

// selfInvocation is how a terminal runs this gitstead, with its config and
// state.
func (s *Service) selfInvocation() (launch.Invocation, error) {
	bin, err := os.Executable()
	if err != nil {
		return launch.Invocation{}, err
	}
	resolved, err := filepath.EvalSymlinks(bin)
	if err == nil {
		bin = resolved
	}
	self := launch.Invocation{Bin: bin, Config: absolute(s.files.Config), State: absolute(s.files.State)}
	return self, nil
}

// absolute is path as it is from any folder, "" staying "".
func absolute(path string) string {
	if path == "" {
		return ""
	}
	path = config.ExpandHome(path)
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return abs
}
