package config

import (
	"bytes"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/ashtonian/gitstead/internal/repourl"
)

// Isolation modes: how each agent's copies are made.
const (
	IsolationWorktree       = "worktree"        // a linked worktree of the repo's clone
	IsolationClone          = "clone"           // a clone with its own objects, copied from the repo's clone
	IsolationReferenceClone = "reference-clone" // a clone borrowing the repo's clone's objects
	IsolationShared         = "shared"          // every agent works in the one folder
)

// How many runs a replica holds at once (runs_per_replica).
const (
	RunsOne           = "one"             // one run, whatever its profile
	RunsOnePerProfile = "one_per_profile" // one run of each profile, side by side
)

// AgentProfile is a command workspaces launch agents with.
type AgentProfile struct {
	Name string `koanf:"name" yaml:"name" validate:"required"`
	// Command is typed into an interactive shell in the agent's replica, so
	// shell functions and aliases work.
	Command string `koanf:"command" yaml:"command" validate:"required"`
	// Resume is typed instead of Command when the agent has run in the
	// replica before, such as `claude --continue`.
	Resume string            `koanf:"resume" yaml:"resume,omitempty"`
	Env    map[string]string `koanf:"env" yaml:"env,omitempty"`
	// Status, if set, is a shell command run in a running agent's replica,
	// with its environment, whose first line of output is the agent's status
	// in ws status: what it is working on, say.
	Status string `koanf:"status" yaml:"status,omitempty"`
}

// WorkspaceDefaults are the settings a workspace doesn't set itself.
type WorkspaceDefaults struct {
	// Root holds a directory per workspace.
	Root      string `koanf:"root"       yaml:"root"       default:"~/workspaces"`
	Isolation string `koanf:"isolation"  yaml:"isolation"  default:"worktree" validate:"oneof=worktree clone reference-clone shared"`
	// Agents is how many agents a workspace has, each with its own replica.
	Agents int `koanf:"agents" yaml:"agents" default:"1" validate:"min=1,max=64"`
	// MaxAgents is how many replicas a workspace may grow to as runs and
	// their subagents claim copies of their own (ws run without an agent, ws
	// claim): past Agents, a replica is made when every other one is busy.
	// 0, or a number below Agents, is Agents.
	MaxAgents int `koanf:"max_agents" yaml:"max_agents,omitempty" validate:"min=0,max=64"`
	// ReclaimAfter is how long a replica holding work no one runs in stays
	// its last agent's after the last sign of work in it: a claim that finds
	// no replica free, and no room for another, retires the one idle longest
	// past it -- its work archived -- and makes it afresh. Any work in the
	// replica starts the time over. 0 never reclaims one.
	ReclaimAfter time.Duration `koanf:"reclaim_after" yaml:"reclaim_after" default:"72h" validate:"min=0"`
	// ShrinkAfter is how long a replica made past Agents stays once no run
	// or claim is in it and it holds nothing an agent has still to finish:
	// the sync that finds it without a sign of work for this long retires
	// it, so a workspace that grew for a burst of work goes back to its
	// Agents. 0 keeps every replica until ws prune or ws retire.
	ShrinkAfter time.Duration `koanf:"shrink_after" yaml:"shrink_after" default:"72h" validate:"min=0"`
	// RunsPerReplica is how many runs a replica holds at once: one, of any
	// profile; or one_per_profile, so different profiles' agents work in
	// the same replica side by side. A replica claimed for a run or a
	// subagent is held whole either way.
	RunsPerReplica string `koanf:"runs_per_replica" yaml:"runs_per_replica" default:"one" validate:"oneof=one one_per_profile"`
	// AgentName names agent N ({{.N}}, {{.Workspace}}).
	AgentName string `koanf:"agent_name" yaml:"agent_name" default:"agent-{{.N}}"`
	// Branch names a new copy's branch ({{.Workspace}}, {{.Agent}}, {{.N}},
	// {{.Repo}}). Existing copies keep theirs.
	Branch string `koanf:"branch" yaml:"branch" default:"agents/{{.Workspace}}/{{.Agent}}"`
	// BaseRef is what new branches start from; empty for the upstream's
	// default branch.
	BaseRef string `koanf:"base_ref" yaml:"base_ref,omitempty"`
	// Agent is the agent profile workspaces' agents run; empty for the first
	// declared, or detected, one.
	Agent string `koanf:"agent" yaml:"agent,omitempty"`
	// Hooks are every workspace's own hooks, unless it sets its own.
	Hooks WorkspaceHooks `koanf:"hooks" yaml:"hooks,omitempty"`
	// Env is set for each agent's commands, after its profile's env; values
	// are templates of AgentVars ({{.Port}}, {{add .Port 1}}, {{.Cache}}).
	// A workspace's own env adds to it, name by name.
	Env map[string]string `koanf:"env" yaml:"env,omitempty"`
	// Ports gives each agent a block of ports of its own.
	Ports PortsConfig `koanf:"ports" yaml:"ports"`
	// CacheRoot holds a directory per workspace that its agents share for
	// build caches; empty for $XDG_CACHE_HOME/gitstead/workspaces.
	CacheRoot string `koanf:"cache_root" yaml:"cache_root,omitempty"`
}

// Workspace is one repo, or several related ones, worked on by a number of
// agents, each in a replica of its own. Its repos are tracked repo keys,
// globs over them, local paths or URLs; a path or URL not yet tracked is
// adopted or cloned first. With Path instead, every agent works in that
// folder.
type Workspace struct {
	Name  string   `koanf:"name"  yaml:"name"            validate:"required"`
	Repos []string `koanf:"repos" yaml:"repos,omitempty"`
	// Set selects the repos with a named set instead.
	Set  string `koanf:"set"  yaml:"set,omitempty"`
	Path string `koanf:"path" yaml:"path,omitempty"`
	// Root holds the workspace's directory; default workspace_defaults.root.
	Root      string `koanf:"root"        yaml:"root,omitempty"`
	Isolation string `koanf:"isolation"   yaml:"isolation,omitempty" validate:"omitempty,oneof=worktree clone reference-clone shared"`
	Agents    int    `koanf:"agents"      yaml:"agents,omitempty"    validate:"min=0,max=64"`
	MaxAgents int    `koanf:"max_agents"  yaml:"max_agents,omitempty" validate:"min=0,max=64"`
	// ReclaimAfter: see WorkspaceDefaults.ReclaimAfter; nil for that.
	ReclaimAfter *time.Duration `koanf:"reclaim_after" yaml:"reclaim_after,omitempty" validate:"omitempty,min=0"`
	// ShrinkAfter: see WorkspaceDefaults.ShrinkAfter; nil for that.
	ShrinkAfter *time.Duration `koanf:"shrink_after" yaml:"shrink_after,omitempty" validate:"omitempty,min=0"`
	// RunsPerReplica: see WorkspaceDefaults.RunsPerReplica.
	RunsPerReplica string              `koanf:"runs_per_replica" yaml:"runs_per_replica,omitempty" validate:"omitempty,oneof=one one_per_profile"`
	AgentName      string              `koanf:"agent_name"  yaml:"agent_name,omitempty"`
	Branch         string              `koanf:"branch"      yaml:"branch,omitempty"`
	BaseRef        string              `koanf:"base_ref"    yaml:"base_ref,omitempty"`
	Agent          string              `koanf:"agent"       yaml:"agent,omitempty"`
	RemoteSync     *RemoteSyncOverride `koanf:"remote_sync" yaml:"remote_sync,omitempty"`
	Hooks          WorkspaceHooks      `koanf:"hooks"       yaml:"hooks,omitempty"`
	Env            map[string]string   `koanf:"env"         yaml:"env,omitempty"`
	Ports          PortsOverride       `koanf:"ports"       yaml:"ports,omitempty"`
}

// FindWorkspace returns the declared workspace with name, or nil.
func (c *Config) FindWorkspace(name string) *Workspace {
	for i := range c.Workspaces {
		if c.Workspaces[i].Name == name {
			decl := &c.Workspaces[i]
			return decl
		}
	}
	return nil
}

// FindAgent returns the named agent profile, or nil.
func (c *Config) FindAgent(name string) *AgentProfile {
	for i := range c.Agents {
		if c.Agents[i].Name == name {
			profile := &c.Agents[i]
			return profile
		}
	}
	return nil
}

// WithDefaults returns w with every setting it leaves empty taken from
// workspace_defaults. A workspace over a path is shared.
func (c *Config) WithDefaults(w Workspace) Workspace {
	d := c.WorkspaceDefaults
	if w.Root == "" {
		w.Root = d.Root
	}
	if w.Isolation == "" {
		w.Isolation = d.Isolation
		if w.Path != "" {
			w.Isolation = IsolationShared
		}
	}
	if w.Agents == 0 {
		w.Agents = d.Agents
	}
	if w.MaxAgents == 0 {
		w.MaxAgents = d.MaxAgents
	}
	if w.MaxAgents < w.Agents {
		w.MaxAgents = w.Agents
	}
	if w.ReclaimAfter == nil {
		w.ReclaimAfter = &d.ReclaimAfter
	}
	if w.ShrinkAfter == nil {
		w.ShrinkAfter = &d.ShrinkAfter
	}
	if w.RunsPerReplica == "" {
		w.RunsPerReplica = d.RunsPerReplica
	}
	if w.AgentName == "" {
		w.AgentName = d.AgentName
	}
	if w.Branch == "" {
		w.Branch = d.Branch
	}
	if w.BaseRef == "" {
		w.BaseRef = d.BaseRef
	}
	if w.Agent == "" {
		w.Agent = d.Agent
	}
	if w.Hooks.PostCreate == nil {
		w.Hooks.PostCreate = d.Hooks.PostCreate
	}
	if len(d.Env) > 0 {
		env := maps.Clone(d.Env)
		maps.Copy(env, w.Env)
		w.Env = env
	}
	if w.Ports.Base == nil {
		w.Ports.Base = &d.Ports.Base
	}
	if w.Ports.Count == nil {
		w.Ports.Count = &d.Ports.Count
	}
	w.Root, w.Path = ExpandHome(w.Root), ExpandHome(w.Path)
	return w
}

// PortBlock is where the agents' port blocks start and how big each is; a
// count of 0 hands out none. w must have its defaults.
func (w Workspace) PortBlock() (base, count int) {
	if w.Ports.Base == nil || w.Ports.Count == nil || *w.Ports.Base == 0 {
		return 0, 0
	}
	return *w.Ports.Base, *w.Ports.Count
}

// Dir is the workspace's directory under its root. w must have its defaults.
func (w Workspace) Dir() string {
	dir := filepath.Join(w.Root, w.Name)
	return dir
}

// AgentNames names the workspace's agents, 1 to Agents: those it always
// has. w must have its defaults.
func (w Workspace) AgentNames() ([]string, error) {
	names, err := w.agentNames(w.Agents)
	return names, err
}

// ClaimNames names every agent the workspace can have, 1 to MaxAgents: its
// Agents, then those made when runs claim more. w must have its defaults.
func (w Workspace) ClaimNames() ([]string, error) {
	names, err := w.agentNames(w.MaxAgents)
	return names, err
}

// agentNames names agents 1 to count from AgentName.
func (w Workspace) agentNames(count int) ([]string, error) {
	tmpl, err := template.New("agent_name").Option("missingkey=error").Parse(w.AgentName)
	if err != nil {
		err = fmt.Errorf("agent_name %q: %w", w.AgentName, err)
		return nil, err
	}
	names := make([]string, 0, count)
	for n := 1; n <= count; n++ {
		var b bytes.Buffer
		err = tmpl.Execute(&b, struct {
			N         int
			Workspace string
		}{n, w.Name})
		if err != nil {
			err = fmt.Errorf("agent_name %q: %w", w.AgentName, err)
			return nil, err
		}
		name := b.String()
		if !validName(name) {
			err = fmt.Errorf("agent_name %q gives %q for agent %d; a name is letters, digits, '-', '_' and '.', starting with a letter or digit", w.AgentName, name, n)
			return nil, err
		}
		if slices.Contains(names, name) {
			err = fmt.Errorf("agent_name %q gives %q twice; include {{.N}}", w.AgentName, name)
			return nil, err
		}
		names = append(names, name)
	}
	return names, nil
}

// BranchFor names the branch of agent n's copy of the repo named repo. w must
// have its defaults.
func (w Workspace) BranchFor(agent string, n int, repo string) (string, error) {
	tmpl, err := template.New("branch").Option("missingkey=error").Parse(w.Branch)
	if err != nil {
		err = fmt.Errorf("branch %q: %w", w.Branch, err)
		return "", err
	}
	var b bytes.Buffer
	err = tmpl.Execute(&b, struct {
		Workspace, Agent, Repo string
		N                      int
	}{w.Name, agent, repo, n})
	if err != nil {
		err = fmt.Errorf("branch %q: %w", w.Branch, err)
		return "", err
	}
	branch := b.String()
	if !ValidBranch(branch) {
		err = fmt.Errorf("branch %q gives %q, which git doesn't allow as a branch name", w.Branch, branch)
		return "", err
	}
	return branch, nil
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// validName reports whether name is usable as a workspace or agent name: in
// paths, branch names, refs and terminal session names.
func validName(name string) bool {
	valid := len(name) <= 64 && nameRE.MatchString(name) && !strings.HasSuffix(name, ".lock") && !strings.Contains(name, "..")
	return valid
}

// ValidBranch reports whether git accepts name as a branch name, following
// git check-ref-format's rules.
func ValidBranch(name string) bool {
	if name == "" || name == "@" || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") ||
		strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r) {
			return false
		}
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// validateWorkspaces checks the agents and workspaces config declares.
func validateWorkspaces(cfg *Config) error {
	agents := map[string]bool{}
	for _, a := range cfg.Agents {
		if !validName(a.Name) {
			err := fmt.Errorf("agent %q: a name is letters, digits, '-', '_' and '.', starting with a letter or digit", a.Name)
			return err
		}
		if agents[a.Name] {
			err := fmt.Errorf("duplicate agent name: %q", a.Name)
			return err
		}
		agents[a.Name] = true
	}

	defaultAgent := cfg.WorkspaceDefaults.Agent
	unknown := defaultAgent != "" && len(cfg.Agents) > 0 && cfg.FindAgent(defaultAgent) == nil
	if unknown {
		err := fmt.Errorf("workspace_defaults.agent: unknown agent %q (declare it under agents:)", defaultAgent)
		return err
	}
	err := checkEnv("workspace_defaults", cfg.WorkspaceDefaults.Env)
	if err != nil {
		return err
	}
	names := map[string]bool{}
	for _, decl := range cfg.Workspaces {
		if names[decl.Name] {
			err = fmt.Errorf("duplicate workspace name: %q", decl.Name)
			return err
		}
		names[decl.Name] = true
		err = cfg.CheckWorkspace(decl)
		if err != nil {
			return err
		}
	}
	return nil
}

// CheckWorkspace validates one workspace, declared or given on the command
// line.
func (c *Config) CheckWorkspace(decl Workspace) error {
	if !validName(decl.Name) || strings.Contains(decl.Name, ".") {
		err := fmt.Errorf("workspace %q: a name is letters, digits, '-' and '_', starting with a letter or digit", decl.Name)
		return err
	}
	err := validateWorkspace(c, decl)
	if err != nil {
		err = fmt.Errorf("workspace %q: %w", decl.Name, err)
		return err
	}
	return nil
}

func validateWorkspace(cfg *Config, decl Workspace) error {
	err := checkEnv("env", decl.Env)
	if err != nil {
		return err
	}
	sources := 0
	for _, set := range []bool{len(decl.Repos) > 0, decl.Set != "", decl.Path != ""} {
		if set {
			sources++
		}
	}
	if sources != 1 {
		err = fmt.Errorf("set one of repos, set and path")
		return err
	}
	if decl.Set != "" {
		_, ok := cfg.FindSet(decl.Set)
		if !ok {
			err = fmt.Errorf("unknown set %q", decl.Set)
			return err
		}
	}
	for _, r := range decl.Repos {
		err = repourl.CheckNoCredentials(r)
		if err != nil {
			return err
		}
	}
	w := cfg.WithDefaults(decl)
	if decl.Path != "" && w.Isolation != IsolationShared {
		err = fmt.Errorf("a workspace over a path is shared; drop isolation: %s", w.Isolation)
		return err
	}
	if w.Isolation == IsolationShared && decl.Path == "" && (decl.Set != "" || len(decl.Repos) != 1) {
		err = fmt.Errorf("shared isolation works in one folder: give path, or exactly one repo")
		return err
	}
	// Every name up to max_agents, which includes the agents it always has.
	_, err = w.ClaimNames()
	if err != nil {
		return err
	}
	unknown := w.Agent != "" && len(cfg.Agents) > 0 && cfg.FindAgent(w.Agent) == nil
	if unknown {
		err = fmt.Errorf("unknown agent %q (declare it under agents:)", w.Agent)
		return err
	}
	_, err = w.BranchFor("agent", 1, "repo")
	return err
}

// SetMember is what a set selects a tracked repo by.
type SetMember struct {
	Key string
	// Rule is the discovery rule that found it, Account the account that
	// covers it; "" for none.
	Rule, Account string
	HasTag        func(string) bool
	Archived      bool
}

// MemberOf describes tracked repo key, found by rule, for matching sets.
func (c *Config) MemberOf(key, rule string, hasTag func(string) bool, archived bool) SetMember {
	m := SetMember{Key: key, Rule: rule, HasTag: hasTag, Archived: archived}
	a := c.AccountFor(key, rule)
	if a != nil {
		m.Account = a.Name
	}
	return m
}

// Matches reports whether repo m is in the set: never an archived one under
// ExcludeArchived; then one any Repos glob, Tags tag, Accounts account or
// Rules rule selects, or every repo when the set names none.
func (s *RepoSet) Matches(m SetMember) bool {
	if s.ExcludeArchived && m.Archived {
		return false
	}
	if len(s.Repos) == 0 && len(s.Tags) == 0 && len(s.Accounts) == 0 && len(s.Rules) == 0 {
		return true
	}
	globbed := func(g string) bool {
		matched := repourl.MatchKey(g, m.Key)
		return matched
	}
	selected := slices.ContainsFunc(s.Repos, globbed) ||
		slices.ContainsFunc(s.Tags, m.HasTag) ||
		(m.Account != "" && slices.Contains(s.Accounts, m.Account)) ||
		(m.Rule != "" && slices.Contains(s.Rules, m.Rule))
	return selected
}
