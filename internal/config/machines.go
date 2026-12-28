package config

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"
)

// Machine is one machine's own settings, laid over the rest of the config on
// that machine: where its clones and workspaces go, how many agents it runs,
// and repos only it tracks. One config file then serves every machine.
//
// base_dir, clone_protocol and each workspace_defaults and backup key it
// sets replace the top-level value. overrides, repos and discovery are added
// after the top-level lists, so an override here wins over a top-level one
// for the same repo. A workspace or fleet with a top-level one's name
// changes the keys it sets of that one; with a new name it is declared on
// this machine only.
//
// Aliases are other names the section goes by: a section any file keys by
// one is this machine's, merged with the rest of its sections. A file that
// shouldn't know the machine's name -- a fragment from another context's
// dotfiles -- then keys its section by a generic name such as laptop.
type Machine struct {
	Aliases           []string                  `koanf:"aliases"            yaml:"aliases,omitempty"`
	BaseDir           string                    `koanf:"base_dir"           yaml:"base_dir,omitempty"`
	CloneProtocol     string                    `koanf:"clone_protocol"     yaml:"clone_protocol,omitempty" validate:"omitempty,oneof=ssh https"`
	WorkspaceDefaults *MachineWorkspaceDefaults `koanf:"workspace_defaults" yaml:"workspace_defaults,omitempty"`
	Backup            *MachineBackup            `koanf:"backup"             yaml:"backup,omitempty"`
	Overrides         []Override                `koanf:"overrides"          yaml:"overrides,omitempty"  validate:"dive"`
	Repos             []ManualRepo              `koanf:"repos"              yaml:"repos,omitempty"      validate:"dive"`
	Discovery         []DiscoveryRule           `koanf:"discovery"          yaml:"discovery,omitempty"  validate:"dive"`
	Workspaces        []Workspace               `koanf:"workspaces"         yaml:"workspaces,omitempty" validate:"dive"`
	Fleets            []Fleet                   `koanf:"fleets"             yaml:"fleets,omitempty"     validate:"dive"`
}

// MachineWorkspaceDefaults sets workspace_defaults keys for one machine. A
// nil pointer leaves the top-level value; env adds to it, name by name.
type MachineWorkspaceDefaults struct {
	Root           *string           `koanf:"root"       yaml:"root,omitempty"`
	Isolation      *string           `koanf:"isolation"  yaml:"isolation,omitempty"  validate:"omitempty,oneof=worktree clone reference-clone shared"`
	Agents         *int              `koanf:"agents"     yaml:"agents,omitempty"     validate:"omitempty,min=1,max=64"`
	MaxAgents      *int              `koanf:"max_agents" yaml:"max_agents,omitempty" validate:"omitempty,min=0,max=64"`
	ReclaimAfter   *time.Duration    `koanf:"reclaim_after" yaml:"reclaim_after,omitempty" validate:"omitempty,min=0"`
	ShrinkAfter    *time.Duration    `koanf:"shrink_after" yaml:"shrink_after,omitempty" validate:"omitempty,min=0"`
	RunsPerReplica *string           `koanf:"runs_per_replica" yaml:"runs_per_replica,omitempty" validate:"omitempty,oneof=one one_per_profile"`
	AgentName      *string           `koanf:"agent_name" yaml:"agent_name,omitempty"`
	Branch         *string           `koanf:"branch"     yaml:"branch,omitempty"`
	BaseRef        *string           `koanf:"base_ref"   yaml:"base_ref,omitempty"`
	Agent          *string           `koanf:"agent"      yaml:"agent,omitempty"`
	CacheRoot      *string           `koanf:"cache_root" yaml:"cache_root,omitempty"`
	Env            map[string]string `koanf:"env"        yaml:"env,omitempty"`
}

// MachineBackup sets backup keys for one machine, any of BackupCfg's. A nil
// pointer leaves the top-level value. Each key is validated as BackupCfg's
// is, when set.
type MachineBackup struct {
	Enabled             *bool          `koanf:"enabled"                yaml:"enabled,omitempty"`
	Strategy            *string        `koanf:"strategy"               yaml:"strategy,omitempty"               validate:"omitempty,oneof=stash-ref patch both"`
	IncludeUntracked    *bool          `koanf:"include_untracked"      yaml:"include_untracked,omitempty"`
	PatchDir            *string        `koanf:"patch_dir"              yaml:"patch_dir,omitempty"`
	KeepAll             *time.Duration `koanf:"keep_all"               yaml:"keep_all,omitempty"               validate:"omitempty,min=0"`
	KeepDaily           *time.Duration `koanf:"keep_daily"             yaml:"keep_daily,omitempty"             validate:"omitempty,min=0"`
	MaxPerCopy          *int           `koanf:"max_per_copy"           yaml:"max_per_copy,omitempty"           validate:"omitempty,min=0"`
	MaxUntrackedFileMB  *int           `koanf:"max_untracked_file_mb"  yaml:"max_untracked_file_mb,omitempty"  validate:"omitempty,min=0"`
	MaxUntrackedTotalMB *int           `koanf:"max_untracked_total_mb" yaml:"max_untracked_total_mb,omitempty" validate:"omitempty,min=0"`
	ArchiveDir          *string        `koanf:"archive_dir"            yaml:"archive_dir,omitempty"`
	ArchiveRetention    *time.Duration `koanf:"archive_retention"      yaml:"archive_retention,omitempty"      validate:"omitempty,min=0"`
}

// machineLookupTimeout bounds asking macOS for this machine's name.
const machineLookupTimeout = 2 * time.Second

// MachineSection reports the machine this config was loaded for and whether
// a machines: section by that name was laid over it.
func (c *Config) MachineSection() (name string, applied bool) {
	return c.Machine, c.machineApplied
}

// TopLevel is the config as its top level sets it, without this machine's
// section: what a command that writes top-level settings back from what it
// read, as setup does, starts from, so one machine's settings never become
// every machine's.
func (c *Config) TopLevel() *Config {
	if c.topLevel == nil {
		return c
	}
	return c.topLevel
}

// MachineNames lists the machines: sections, sorted.
func (c *Config) MachineNames() []string {
	names := slices.Sorted(maps.Keys(c.Machines))
	return names
}

// applyMachines lays this machine's section over cfg, after checking that
// every section names a machine as a section must and leaves a valid config
// on its own machine, so a mistake in one machine's section shows on every
// machine that loads the file. This machine's section is the one its name
// keys, or else the one with its name among its aliases, so --machine
// laptop previews the machine whose alias is laptop. It runs after
// normalize and normalizes what it adds.
func applyMachines(ctx context.Context, cfg *Config) error {
	if len(cfg.Machines) == 0 {
		return nil
	}
	if cfg.Machine == "" {
		cfg.Machine = detectMachine(ctx)
	}
	current := ""
	for _, name := range cfg.MachineNames() {
		if !validMachineName(name) {
			err := &invalidError{fmt.Errorf("machines: %w", machineNameError(name))}
			return err
		}
		merged, err := cfg.forMachine(ctx, name)
		if err != nil {
			return err
		}
		err = merged.validate()
		if err != nil {
			err = &invalidError{fmt.Errorf("machines.%s: %w", name, err)}
			return err
		}
		if strings.EqualFold(name, cfg.Machine) && (current == "" || name == cfg.Machine) {
			current = name
		}
	}
	if current == "" {
		current = cfg.sectionAliased(cfg.Machine)
	}
	if current == "" {
		return nil
	}
	merged, err := cfg.forMachine(ctx, current)
	if err != nil {
		return err
	}
	top := *cfg
	merged.Machine, merged.machineApplied, merged.topLevel = current, true, &top
	*cfg = *merged
	return nil
}

// sectionAliased is the section one of whose aliases is alias, ignoring
// case, or "" when none is.
func (c *Config) sectionAliased(alias string) string {
	for _, name := range c.MachineNames() {
		aliased := slices.ContainsFunc(c.Machines[name].Aliases, func(a string) bool {
			same := strings.EqualFold(a, alias)
			return same
		})
		if aliased {
			return name
		}
	}
	return ""
}

// validMachineName reports whether name may name a machine, as a section's
// key or an alias: a valid name without a '.', which joins config keys.
func validMachineName(name string) bool {
	valid := validName(name) && !strings.Contains(name, ".")
	return valid
}

func machineNameError(name string) error {
	err := fmt.Errorf("%q can't name a machine: use letters, digits, '-' and '_', starting with a letter or digit", name)
	return err
}

// forMachine returns cfg with machine name's section laid over it,
// normalized. cfg itself is left as it was.
func (c *Config) forMachine(ctx context.Context, name string) (*Config, error) {
	m := c.Machines[name]
	out := *c
	// normalize writes into these lists' elements; each is the copy's own.
	out.Providers = slices.Clone(c.Providers)
	out.Discovery = append(slices.Clone(c.Discovery), m.Discovery...)
	out.Repos = append(slices.Clone(c.Repos), m.Repos...)
	out.Overrides = append(slices.Clone(c.Overrides), m.Overrides...)
	if m.BaseDir != "" {
		out.BaseDir = m.BaseDir
	}
	if m.CloneProtocol != "" {
		out.CloneProtocol = m.CloneProtocol
	}
	out.WorkspaceDefaults = m.WorkspaceDefaults.over(c.WorkspaceDefaults)
	out.Backup = m.Backup.over(c.Backup)
	out.Workspaces = slices.Clone(c.Workspaces)
	for _, w := range m.Workspaces {
		named := func(t Workspace) bool {
			same := t.Name == w.Name
			return same
		}
		i := slices.IndexFunc(out.Workspaces, named)
		if i >= 0 {
			out.Workspaces[i] = w.over(out.Workspaces[i])
		} else {
			out.Workspaces = append(out.Workspaces, w)
		}
	}
	out.Fleets = slices.Clone(c.Fleets)
	for _, f := range m.Fleets {
		named := func(t Fleet) bool {
			same := t.Name == f.Name
			return same
		}
		i := slices.IndexFunc(out.Fleets, named)
		if i >= 0 {
			out.Fleets[i] = f.over(out.Fleets[i])
		} else {
			out.Fleets = append(out.Fleets, f)
		}
	}
	err := normalize(ctx, &out)
	if err != nil {
		err = fmt.Errorf("machines.%s: %w", name, err)
		return nil, err
	}
	merged := &out
	return merged, nil
}

// over returns base with the keys d sets replaced, and d's env added to
// base's.
func (d *MachineWorkspaceDefaults) over(base WorkspaceDefaults) WorkspaceDefaults {
	if d == nil {
		return base
	}
	for _, f := range []struct {
		set *string
		to  *string
	}{
		{d.Root, &base.Root}, {d.Isolation, &base.Isolation}, {d.AgentName, &base.AgentName},
		{d.Branch, &base.Branch}, {d.BaseRef, &base.BaseRef}, {d.Agent, &base.Agent}, {d.CacheRoot, &base.CacheRoot},
		{d.RunsPerReplica, &base.RunsPerReplica},
	} {
		if f.set != nil {
			*f.to = *f.set
		}
	}
	if d.Agents != nil {
		base.Agents = *d.Agents
	}
	if d.MaxAgents != nil {
		base.MaxAgents = *d.MaxAgents
	}
	setIf(&base.ReclaimAfter, d.ReclaimAfter)
	setIf(&base.ShrinkAfter, d.ShrinkAfter)
	base.Env = mergeEnv(base.Env, d.Env)
	return base
}

// over returns base with the keys b sets replaced.
func (b *MachineBackup) over(base BackupCfg) BackupCfg {
	if b == nil {
		return base
	}
	setIf(&base.Enabled, b.Enabled)
	setIf(&base.Strategy, b.Strategy)
	setIf(&base.IncludeUntracked, b.IncludeUntracked)
	setIf(&base.PatchDir, b.PatchDir)
	setIf(&base.KeepAll, b.KeepAll)
	setIf(&base.KeepDaily, b.KeepDaily)
	setIf(&base.MaxPerCopy, b.MaxPerCopy)
	setIf(&base.MaxUntrackedFileMB, b.MaxUntrackedFileMB)
	setIf(&base.MaxUntrackedTotalMB, b.MaxUntrackedTotalMB)
	setIf(&base.ArchiveDir, b.ArchiveDir)
	setIf(&base.ArchiveRetention, b.ArchiveRetention)
	return base
}

// setIf sets *to to *set when set is set.
func setIf[T any](to, set *T) {
	if set != nil {
		*to = *set
	}
}

// over returns base with every key w sets replaced; w's env adds to
// base's, name by name. A key w leaves empty keeps base's value.
func (w Workspace) over(base Workspace) Workspace {
	if len(w.Repos) > 0 || w.Set != "" || w.Path != "" {
		// A workspace's repos come from one of repos, set and path.
		base.Repos, base.Set, base.Path = w.Repos, w.Set, w.Path
	}
	for _, f := range []struct {
		set string
		to  *string
	}{
		{w.Root, &base.Root}, {w.Isolation, &base.Isolation}, {w.AgentName, &base.AgentName},
		{w.Branch, &base.Branch}, {w.BaseRef, &base.BaseRef}, {w.Agent, &base.Agent},
		{w.RunsPerReplica, &base.RunsPerReplica},
	} {
		if f.set != "" {
			*f.to = f.set
		}
	}
	if w.Agents != 0 {
		base.Agents = w.Agents
	}
	if w.MaxAgents != 0 {
		base.MaxAgents = w.MaxAgents
	}
	if w.ReclaimAfter != nil {
		base.ReclaimAfter = w.ReclaimAfter
	}
	if w.ShrinkAfter != nil {
		base.ShrinkAfter = w.ShrinkAfter
	}
	if w.RemoteSync != nil {
		base.RemoteSync = w.RemoteSync
	}
	if w.Hooks.PostCreate != nil {
		base.Hooks.PostCreate = w.Hooks.PostCreate
	}
	if w.Ports.Base != nil {
		base.Ports.Base = w.Ports.Base
	}
	if w.Ports.Count != nil {
		base.Ports.Count = w.Ports.Count
	}
	base.Env = mergeEnv(base.Env, w.Env)
	return base
}

// over returns base with every key f sets replaced.
func (f Fleet) over(base Fleet) Fleet {
	// Groups, or workspaces, are the fleet's parts: a machine giving one
	// drops the other the fleet had. Giving both is validation's to refuse.
	switch {
	case len(f.Groups) > 0 && len(f.Workspaces) == 0:
		base.Workspaces, base.Agent, base.Launcher = nil, "", ""
	case len(f.Workspaces) > 0 && len(f.Groups) == 0:
		base.Groups = nil
	}
	if len(f.Groups) > 0 {
		base.Groups = f.Groups
	}
	if len(f.Workspaces) > 0 {
		base.Workspaces = f.Workspaces
	}
	for _, v := range []struct {
		set string
		to  *string
	}{
		{f.Agent, &base.Agent}, {f.Launcher, &base.Launcher}, {f.Host, &base.Host}, {f.RemoteCommand, &base.RemoteCommand},
	} {
		if v.set != "" {
			*v.to = v.set
		}
	}
	return base
}

// mergeEnv is base with add's names added or replaced, in a map of its own.
func mergeEnv(base, add map[string]string) map[string]string {
	if len(add) == 0 {
		return base
	}
	out := maps.Clone(base)
	if out == nil {
		out = make(map[string]string, len(add))
	}
	maps.Copy(out, add)
	return out
}

// detectMachine is this machine's name for machines: on macOS its local
// host name (System Settings > Sharing), which DHCP doesn't change;
// elsewhere, or when that can't be read, the host name up to its first dot.
func detectMachine(ctx context.Context) string {
	if runtime.GOOS == "darwin" {
		lctx, cancel := context.WithTimeout(ctx, machineLookupTimeout)
		out, err := exec.CommandContext(lctx, "scutil", "--get", "LocalHostName").Output()
		cancel()
		name := strings.TrimSpace(string(out))
		if err == nil && name != "" {
			return name
		}
	}
	host, err := os.Hostname()
	if err != nil {
		return ""
	}
	name, _, _ := strings.Cut(host, ".")
	return name
}
