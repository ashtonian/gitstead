package config

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// maxAgentsLimit is the most replicas a workspace may have (max_agents'
// validation).
const maxAgentsLimit = 64

// ErrMaxAgentsAtLimit reports a workspace whose max_agents can't go higher.
var ErrMaxAgentsAtLimit = errors.New("max_agents is at its limit")

// MaxAgentsSetting is where a declared workspace gets the max_agents it has
// on this machine, for a command that raises it: the most specific of its
// machine section's entry for it, its own entry, its machine section's
// workspace_defaults and workspace_defaults that sets one. When none does,
// or what one sets is below the workspace's agents, its agents are its
// max_agents, and its own entry is where a higher one goes.
type MaxAgentsSetting struct {
	Workspace string
	// Value is the workspace's max_agents: the replicas it may have.
	Value int
	// Key names where it is set, or would be, as config spells it there:
	// workspace_defaults.max_agents, or a workspaces entry's max_agents.
	Key string
	// File is the config file that holds Key; Shared reports a setting
	// that every workspace without one of its own takes too.
	File   string
	Shared bool
	// seqKey and entry name the list entry Key is a field of; "" for a
	// dotted key.
	seqKey, entry string
	// dotted is Key as a dotted path, for one that isn't an entry's field.
	dotted string
}

// MaxAgentsSetting tells where workspace name's max_agents comes from.
func (c *Config) MaxAgentsSetting(name string) (MaxAgentsSetting, error) {
	decl := c.FindWorkspace(name)
	if decl == nil {
		err := fmt.Errorf("workspace %q isn't declared in config", name)
		return MaxAgentsSetting{}, err
	}
	resolved := c.WithDefaults(*decl)
	s := MaxAgentsSetting{Workspace: name, Value: resolved.MaxAgents}
	top := c.TopLevel()
	machine, applied := c.MachineSection()
	var section Machine
	if applied {
		section = top.Machines[machine]
	}
	machineEntry := findNamed(section.Workspaces, name)
	topEntry := top.FindWorkspace(name)
	var setAt int
	switch {
	case machineEntry != nil && machineEntry.MaxAgents != 0:
		setAt = machineEntry.MaxAgents
		s.entryOf("machines."+machine+".workspaces", name)
	case topEntry != nil && topEntry.MaxAgents != 0:
		setAt = topEntry.MaxAgents
		s.entryOf("workspaces", name)
	case section.WorkspaceDefaults != nil && section.WorkspaceDefaults.MaxAgents != nil:
		setAt = *section.WorkspaceDefaults.MaxAgents
		s.dottedOf("machines." + machine + ".workspace_defaults.max_agents")
	case top.WorkspaceDefaults.MaxAgents != 0:
		setAt = top.WorkspaceDefaults.MaxAgents
		s.dottedOf("workspace_defaults.max_agents")
	}
	// Below its agents, a max_agents doesn't count: the agents do, and
	// raising it belongs to the workspace alone.
	if setAt < resolved.Agents {
		s = MaxAgentsSetting{Workspace: name, Value: resolved.MaxAgents}
		if machineEntry != nil {
			s.entryOf("machines."+machine+".workspaces", name)
		} else {
			s.entryOf("workspaces", name)
		}
	}
	s.File = c.originFile(s.origin())
	return s, nil
}

func (s *MaxAgentsSetting) entryOf(seqKey, name string) {
	s.seqKey, s.entry = seqKey, name
	s.Key = fmt.Sprintf("%s entry %q max_agents", seqKey, name)
}

func (s *MaxAgentsSetting) dottedOf(key string) {
	s.dotted = key
	s.Key = key
	s.Shared = true
}

// origin is the key the loader records where s is set.
func (s MaxAgentsSetting) origin() string {
	if s.seqKey != "" {
		key := fmt.Sprintf("%s entry %q", s.seqKey, s.entry)
		return key
	}
	return s.dotted
}

// originFile is the file the loader read key from; "" when none set it.
func (c *Config) originFile(key string) string {
	o, ok := c.origins[key]
	if !ok {
		return ""
	}
	return o.file
}

// originKey is key as the file that sets it spells it: a machine section
// keyed there by an alias of the machine is written by that alias.
func (c *Config) originKey(key string) string {
	o, ok := c.origins[key]
	if !ok || o.alias == "" {
		return key
	}
	machine, _ := c.MachineSection()
	spelled := strings.Replace(key, "machines."+machine+".", "machines."+o.alias+".", 1)
	return spelled
}

// RaisableIn reports why s can't be raised by one in the config file at
// path: a *FragmentError when another file holds it, which gitstead leaves
// to its owner, or ErrMaxAgentsAtLimit; nil when it can.
func (s MaxAgentsSetting) RaisableIn(path string) error {
	if s.Value >= maxAgentsLimit {
		err := fmt.Errorf("%s's max_agents is %d: %w", s.Workspace, s.Value, ErrMaxAgentsAtLimit)
		return err
	}
	if s.File != "" && !sameFile(s.File, path) {
		err := &FragmentError{What: s.Key, Fragment: s.File, Config: ExpandHome(path)}
		return err
	}
	return nil
}

// RaiseMaxAgents raises workspace name's max_agents by one where it comes
// from (MaxAgentsSetting), in the config file at path, and returns the
// setting as raised. What RaisableIn refuses it refuses. The file is checked
// to load before it is written.
func (c *Config) RaiseMaxAgents(ctx context.Context, path, name string) (MaxAgentsSetting, error) {
	s, err := c.MaxAgentsSetting(name)
	if err != nil {
		return s, err
	}
	err = s.RaisableIn(path)
	if err != nil {
		return s, err
	}
	to := s.Value + 1
	doc, err := OpenDocument(path)
	if err != nil {
		return s, err
	}
	if s.seqKey != "" {
		seqKey := c.originKey(s.seqKey)
		err = doc.SetEntryField(seqKey, Named(name), "max_agents", to)
	} else {
		key := c.originKey(s.dotted)
		err = doc.Set(key, to)
	}
	if err != nil {
		return s, err
	}
	err = doc.Save(ctx)
	if err != nil {
		return s, err
	}
	s.File = doc.Path()
	s.Value = to
	return s, nil
}

// sameFile reports whether a and b name one file, however each is spelled.
func sameFile(a, b string) bool {
	pa := filepath.Clean(ExpandHome(a))
	pb := filepath.Clean(ExpandHome(b))
	ra, errA := filepath.EvalSymlinks(pa)
	rb, errB := filepath.EvalSymlinks(pb)
	if errA != nil || errB != nil {
		same := pa == pb
		return same
	}
	same := ra == rb
	return same
}

// findNamed is the workspace named name among ws; nil when there is none.
func findNamed(ws []Workspace, name string) *Workspace {
	i := slices.IndexFunc(ws, func(w Workspace) bool {
		named := w.Name == name
		return named
	})
	if i < 0 {
		return nil
	}
	found := &ws[i]
	return found
}
