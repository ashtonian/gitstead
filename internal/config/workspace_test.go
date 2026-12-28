package config

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestValidateWorkspaces(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		err  string
	}{
		{"one repo", Config{Workspaces: []Workspace{{Name: "app", Repos: []string{"github.com/me/app"}}}}, ""},
		{"a path is shared", Config{Workspaces: []Workspace{{Name: "notes", Path: "~/notes", Agents: 2}}}, ""},
		{"no repos", Config{Workspaces: []Workspace{{Name: "app"}}}, "set one of repos, set and path"},
		{"repos and path", Config{Workspaces: []Workspace{{Name: "app", Repos: []string{"x"}, Path: "/p"}}}, "set one of repos, set and path"},
		{"unknown set", Config{Workspaces: []Workspace{{Name: "app", Set: "nope"}}}, `unknown set "nope"`},
		{"a path with clones", Config{Workspaces: []Workspace{{Name: "app", Path: "/p", Isolation: "clone"}}}, "a workspace over a path is shared"},
		{"shared over two repos", Config{Workspaces: []Workspace{{Name: "app", Repos: []string{"a", "b"}, Isolation: "shared"}}}, "exactly one repo"},
		{"a dot in the name", Config{Workspaces: []Workspace{{Name: "foo.bar", Repos: []string{"x"}}}}, "a name is letters"},
		{"a slash in the name", Config{Workspaces: []Workspace{{Name: "foo/bar", Repos: []string{"x"}}}}, "a name is letters"},
		{"duplicate", Config{Workspaces: []Workspace{{Name: "a", Repos: []string{"x"}}, {Name: "a", Repos: []string{"y"}}}}, "duplicate workspace"},
		{"agent names collide", Config{Workspaces: []Workspace{{Name: "a", Repos: []string{"x"}, Agents: 2, AgentName: "bot"}}}, `gives "bot" twice`},
		{"names past agents collide", Config{Workspaces: []Workspace{{Name: "a", Repos: []string{"x"}, Agents: 1, MaxAgents: 2, AgentName: "bot"}}}, `gives "bot" twice`},
		{"agent name escapes", Config{Workspaces: []Workspace{{Name: "a", Repos: []string{"x"}, AgentName: "../{{.N}}"}}}, "a name is letters"},
		{"bad branch", Config{Workspaces: []Workspace{{Name: "a", Repos: []string{"x"}, Branch: "agents/{{.Agent}}.lock"}}}, "git doesn't allow"},
		{"bad template field", Config{Workspaces: []Workspace{{Name: "a", Repos: []string{"x"}, Branch: "{{.Nope}}"}}}, "branch"},
		{"credentials in a repo", Config{Workspaces: []Workspace{{Name: "a", Repos: []string{"https://u:p@github.com/me/x.git"}}}}, "credential"},
		{"duplicate agent", Config{Agents: []AgentProfile{{Name: "c", Command: "c"}, {Name: "c", Command: "d"}}}, "duplicate agent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.cfg.WorkspaceDefaults = WorkspaceDefaults{Root: "/ws", Isolation: "worktree", Agents: 1, AgentName: "agent-{{.N}}", Branch: "agents/{{.Workspace}}/{{.Agent}}"}
			err := validateWorkspaces(&tt.cfg)
			unexpected := tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err))
			if unexpected {
				t.Errorf("validateWorkspaces = %v, want %q", err, tt.err)
			}
		})
	}
}

func TestWithDefaults(t *testing.T) {
	cfg := &Config{WorkspaceDefaults: WorkspaceDefaults{Root: "/ws", Isolation: "worktree", Agents: 3, AgentName: "agent-{{.N}}", Branch: "agents/{{.Workspace}}/{{.Agent}}"}}

	w := cfg.WithDefaults(Workspace{Name: "app", Repos: []string{"x"}})
	names, err := w.AgentNames()
	unexpected := err != nil || w.Dir() != "/ws/app" || w.Isolation != "worktree" || len(names) != 3 || names[2] != "agent-3"
	if unexpected {
		t.Errorf("w = %+v, names %v, err %v", w, names, err)
	}
	b, err := w.BranchFor("agent-2", 2, "app")
	if err != nil || b != "agents/app/agent-2" {
		t.Errorf("branch = %q, %v", b, err)
	}
	w = cfg.WithDefaults(Workspace{Name: "notes", Path: "/n"})
	if w.Isolation != "shared" {
		t.Errorf("a workspace over a path has isolation %q", w.Isolation)
	}
}

// TestMaxAgents: a workspace grows to max_agents, its own or
// workspace_defaults', never below the agents it always has, and names every
// agent it can have after those.
func TestMaxAgents(t *testing.T) {
	d := WorkspaceDefaults{Root: "/ws", Isolation: "clone", Agents: 2, MaxAgents: 5, AgentName: "agent-{{.N}}", Branch: "b/{{.Agent}}"}
	cfg := &Config{WorkspaceDefaults: d}
	tests := []struct {
		name      string
		w         Workspace
		agents    int
		claimable []string
	}{
		{"the default ceiling", Workspace{Name: "app"}, 2, []string{"agent-1", "agent-2", "agent-3", "agent-4", "agent-5"}},
		{"its own ceiling", Workspace{Name: "app", MaxAgents: 3}, 2, []string{"agent-1", "agent-2", "agent-3"}},
		{"a ceiling below its agents", Workspace{Name: "app", Agents: 6, MaxAgents: 3}, 6, []string{"agent-1", "agent-2", "agent-3", "agent-4", "agent-5", "agent-6"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := cfg.WithDefaults(tt.w)
			agents, err := w.AgentNames()
			if err != nil || len(agents) != tt.agents {
				t.Errorf("AgentNames = %v, %v; want %d", agents, err, tt.agents)
			}
			claimable, err := w.ClaimNames()
			if err != nil || !reflect.DeepEqual(claimable, tt.claimable) {
				t.Errorf("ClaimNames = %v, %v; want %v", claimable, err, tt.claimable)
			}
		})
	}
	unset := &Config{WorkspaceDefaults: WorkspaceDefaults{Agents: 2, AgentName: "agent-{{.N}}"}}
	names, _ := unset.WithDefaults(Workspace{Name: "app"}).ClaimNames()
	if len(names) != 2 {
		t.Errorf("without max_agents a workspace can have %v; want only its agents", names)
	}
}

func TestValidBranch(t *testing.T) {
	for name, want := range map[string]bool{
		"agents/app/agent-1": true, "feature": true,
		"": false, "-x": false, "a..b": false, "a//b": false, "a/": false, "a.": false,
		"a b": false, "a:b": false, "a/.b": false, "a.lock": false, "a@{b": false, "@": false,
	} {
		got := ValidBranch(name)
		if got != want {
			t.Errorf("ValidBranch(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestValidateClone(t *testing.T) {
	bad := "blob:everything"
	badSparse := []string{"src/*"}
	for _, cfg := range []Config{
		{Clone: CloneConfig{Filter: "blob"}},
		{Accounts: []Account{{Name: "a", Clone: &CloneOverride{Filter: &bad}}}},
		{Overrides: []Override{{Repos: []string{"*"}, Clone: &CloneOverride{Filter: &bad}}}},
		{Overrides: []Override{{Repos: []string{"*"}, Clone: &CloneOverride{Sparse: &badSparse}}}},
	} {
		err := validateClone(&cfg)
		if err == nil {
			t.Errorf("validateClone(%+v) accepted a bad filter or sparse directory", cfg)
		}
	}
	for _, f := range []string{"", "blob:none", "blob:limit=1m", "tree:0"} {
		err := validateClone(&Config{Clone: CloneConfig{Filter: f}})
		if err != nil {
			t.Errorf("filter %q: %v", f, err)
		}
	}
	for dir, ok := range map[string]bool{
		"services/api": true, "docs": true, ".github": true,
		"": false, ".": false, "/src": false, "../x": false, "src/": false, "./src": false, "a//b": false, "src/*": false, "!src": false,
	} {
		err := validateClone(&Config{Clone: CloneConfig{Sparse: []string{dir}}})
		if (err == nil) != ok {
			t.Errorf("sparse %q: err = %v, want ok = %v", dir, err, ok)
		}
	}
}

func TestCloneFor_AccountThenOverride(t *testing.T) {
	none, one, yes, skip := "blob:none", 1, true, "skip"
	full := []string{}
	cfg := &Config{
		Clone: CloneConfig{Depth: 50, LFS: "auto", Sparse: []string{"src"}},
		Accounts: []Account{{Name: "work", Hosts: []string{"github.com"}, Owners: []string{"acme"},
			Clone: &CloneOverride{Filter: &none, Submodules: &yes, LFS: &skip}}},
		Overrides: []Override{{Repos: []string{"github.com/acme/big"}, Clone: &CloneOverride{Depth: &one, Sparse: &full}}},
	}
	want := CloneConfig{Filter: "blob:none", Depth: 1, Submodules: true, LFS: "skip", Sparse: []string{}}
	got := cfg.CloneFor("github.com/acme/big", "")
	if !reflect.DeepEqual(got, want) {
		t.Errorf("acme/big = %+v, want %+v", got, want)
	}
	want = CloneConfig{Depth: 50, LFS: "auto", Sparse: []string{"src"}}
	got = cfg.CloneFor("github.com/me/x", "")
	if !reflect.DeepEqual(got, want) {
		t.Errorf("me/x = %+v, want %+v", got, want)
	}
}

func TestValidateFleets(t *testing.T) {
	base := func() Config {
		base := Config{
			Workspaces: []Workspace{{Name: "app", Repos: []string{"x"}}},
			Launchers: LaunchersConfig{Default: "auto", Title: "{{.Agent}}", Tmux: TmuxConfig{Session: "s"},
				ITerm: ITermConfig{Badge: ""}, Muxy: MuxyConfig{ProjectName: "{{.Workspace}}", Color: "auto"}},
		}
		return base
	}
	tests := []struct {
		name   string
		change func(*Config)
		err    string
	}{
		{"fine", func(c *Config) { c.Fleets = []Fleet{{Name: "daily", Workspaces: []string{"app"}, Launcher: "tmux"}} }, ""},
		{"a plugin launcher", func(c *Config) { c.Fleets = []Fleet{{Name: "d", Workspaces: []string{"app"}, Launcher: "wezterm"}} }, ""},
		{"twice", func(c *Config) { c.Fleets = []Fleet{{Name: "d", Workspaces: []string{"app", "app"}}} }, "twice"},
		{"duplicate", func(c *Config) {
			c.Fleets = []Fleet{{Name: "d", Workspaces: []string{"app"}}, {Name: "d", Workspaces: []string{"app"}}}
		}, "duplicate fleet"},
		{"bad name", func(c *Config) { c.Fleets = []Fleet{{Name: "a.b", Workspaces: []string{"app"}}} }, "a name is"},
		{"bad color", func(c *Config) { c.Launchers.Muxy.Color = "blue" }, "#RRGGBB"},
		{"bad template", func(c *Config) { c.Launchers.Title = "{{.Nope}}" }, "launchers.title"},
		{"plugin named like a builtin", func(c *Config) { c.Launchers.Plugins = map[string]map[string]any{"tmux": {}} }, "built-in"},
		{"unknown agent", func(c *Config) {
			c.Agents = []AgentProfile{{Name: "claude", Command: "claude"}}
			c.Fleets = []Fleet{{Name: "d", Workspaces: []string{"app"}, Agent: "codex"}}
		}, "unknown agent"},
		{"groups", func(c *Config) {
			c.Agents = []AgentProfile{{Name: "claude", Command: "claude"}, {Name: "codex", Command: "codex"}}
			c.Fleets = []Fleet{{Name: "d", Groups: []FleetGroup{
				{Workspaces: []string{"app"}, Agent: "claude", Launcher: "tmux"},
				{Workspaces: []string{"app"}, Agent: "codex", Launcher: "muxy"},
			}}}
		}, ""},
		{"groups beside workspaces", func(c *Config) {
			c.Fleets = []Fleet{{Name: "d", Workspaces: []string{"app"}, Groups: []FleetGroup{{Workspaces: []string{"app"}}}}}
		}, "not beside them"},
		{"groups beside a launcher", func(c *Config) {
			c.Fleets = []Fleet{{Name: "d", Launcher: "tmux", Groups: []FleetGroup{{Workspaces: []string{"app"}}}}}
		}, "not beside them"},
		{"neither", func(c *Config) { c.Fleets = []Fleet{{Name: "d"}} }, "list its workspaces, or its groups"},
		{"groups by one name", func(c *Config) {
			c.Fleets = []Fleet{{Name: "d", Groups: []FleetGroup{
				{Workspaces: []string{"app"}, Launcher: "tmux"},
				{Name: "tmux", Workspaces: []string{"app"}, Launcher: "iterm"},
			}}}
		}, "name its groups apart"},
		{"a group by another fleet's name", func(c *Config) {
			c.Fleets = []Fleet{
				{Name: "d-tmux", Workspaces: []string{"app"}},
				{Name: "d", Groups: []FleetGroup{{Workspaces: []string{"app"}, Launcher: "tmux"}}},
			}
		}, "name its groups apart"},
		{"bad group name", func(c *Config) {
			c.Fleets = []Fleet{{Name: "d", Groups: []FleetGroup{{Name: "a.b", Workspaces: []string{"app"}}}}}
		}, "a name is"},
		{"a group by its agent's dotted name", func(c *Config) {
			c.Agents = []AgentProfile{{Name: "claude.v2", Command: "claude"}}
			c.Fleets = []Fleet{{Name: "d", Groups: []FleetGroup{{Workspaces: []string{"app"}, Agent: "claude.v2"}}}}
		}, ""},
		{"groups one tmux session apart", func(c *Config) {
			c.Agents = []AgentProfile{{Name: "claude.v2", Command: "claude"}, {Name: "claude-v2", Command: "claude"}}
			c.Fleets = []Fleet{{Name: "d", Groups: []FleetGroup{
				{Workspaces: []string{"app"}, Agent: "claude.v2"},
				{Workspaces: []string{"app"}, Agent: "claude-v2"},
			}}}
		}, "name its groups apart"},
		{"a group's unknown agent", func(c *Config) {
			c.Agents = []AgentProfile{{Name: "claude", Command: "claude"}}
			c.Fleets = []Fleet{{Name: "d", Groups: []FleetGroup{{Workspaces: []string{"app"}, Agent: "codex"}}}}
		}, "unknown agent"},
		{"a group's workspace twice", func(c *Config) {
			c.Fleets = []Fleet{{Name: "d", Groups: []FleetGroup{{Name: "g", Workspaces: []string{"app", "app"}}}}}
		}, `group "g" lists workspace "app" twice`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base()
			tt.change(&cfg)
			err := validateFleets(&cfg)
			unexpected := tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err))
			if unexpected {
				t.Errorf("validateFleets = %v, want %q", err, tt.err)
			}
		})
	}
}

func TestHooksFor(t *testing.T) {
	allow, install, none := []string{"direnv allow"}, []string{"npm ci"}, []string{}
	cfg := &Config{
		Hooks:     HooksConfig{PostClone: []string{"direnv allow"}, PostCreate: []string{"echo top"}},
		Accounts:  []Account{{Name: "work", Hosts: []string{"github.com"}, Owners: []string{"acme"}, Hooks: &HooksOverride{PostCreate: &allow}}},
		Overrides: []Override{{Repos: []string{"github.com/acme/web"}, Hooks: &HooksOverride{PostClone: &install, PostCreate: &none}}},
	}
	for _, tt := range []struct {
		key  string
		want RepoHooks
	}{
		{"github.com/me/x", RepoHooks{PostClone: []string{"direnv allow"}, PostCreate: []string{"echo top"}}},
		{"github.com/acme/api", RepoHooks{PostClone: []string{"direnv allow"}, PostCreate: []string{"direnv allow"}}},
		{"github.com/acme/web", RepoHooks{PostClone: []string{"npm ci"}, PostCreate: []string{}}},
	} {
		got := cfg.HooksFor(tt.key, "")
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: %+v, want %+v", tt.key, got, tt.want)
		}
	}
}

func TestWorkspacePostCreate(t *testing.T) {
	envCopy, none := []string{`cp "$GITSTEAD_SOURCE/.env" .env`}, []string{}
	cfg := &Config{WorkspaceDefaults: WorkspaceDefaults{Hooks: WorkspaceHooks{PostCreate: &envCopy}}}
	got := cfg.WithDefaults(Workspace{Name: "a"}).PostCreate()
	if !reflect.DeepEqual(got, envCopy) {
		t.Errorf("a workspace without hooks takes the defaults', got %v", got)
	}
	got = cfg.WithDefaults(Workspace{Name: "b", Hooks: WorkspaceHooks{PostCreate: &none}}).PostCreate()
	if len(got) != 0 {
		t.Errorf("an empty list runs nothing, got %v", got)
	}
	blank := []string{"  "}
	cfg.Workspaces = []Workspace{{Name: "c", Hooks: WorkspaceHooks{PostCreate: &blank}}}
	err := validateHooks(cfg)
	if err == nil {
		t.Error("an empty command must be rejected")
	}
}

func TestMirrorFor(t *testing.T) {
	on, off := true, false
	cfg := &Config{
		Mirror:    MirrorConfig{Enabled: true, Dir: "/m"},
		Accounts:  []Account{{Name: "work", Hosts: []string{"github.com"}, Owners: []string{"acme"}, Mirror: &MirrorOverride{LFS: &on}}},
		Overrides: []Override{{Repos: []string{"github.com/acme/huge"}, Mirror: &MirrorOverride{Enabled: &off}}},
	}
	for key, want := range map[string]RepoMirror{
		"github.com/me/x":      {Enabled: true},
		"github.com/acme/api":  {Enabled: true, LFS: true},
		"github.com/acme/huge": {LFS: true},
	} {
		got := cfg.MirrorFor(key, "")
		if got != want {
			t.Errorf("%s: %+v, want %+v", key, got, want)
		}
	}
	got := cfg.MirrorPath("github.com/me/x")
	want := filepath.Join("/m", "github.com", "me", "x.git")
	if got != want {
		t.Errorf("MirrorPath = %s", got)
	}
}

func TestFleetParts(t *testing.T) {
	tests := []struct {
		name  string
		fleet Fleet
		plans []string
		all   []string
	}{
		{"one launcher", Fleet{Name: "daily", Workspaces: []string{"app", "notes"}, Launcher: "tmux"}, []string{"daily"}, []string{"app", "notes"}},
		{"groups by name, agent, launcher and place", Fleet{Name: "all", Groups: []FleetGroup{
			{Name: "main", Workspaces: []string{"app"}, Agent: "claude"},
			{Workspaces: []string{"notes", "app"}, Agent: "codex", Launcher: "muxy"},
			{Workspaces: []string{"web"}, Launcher: "iterm"},
			{Workspaces: []string{"app"}},
		}}, []string{"all-main", "all-codex", "all-iterm", "all-group-4"}, []string{"app", "notes", "web"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var plans []string
			for _, part := range tt.fleet.Parts() {
				plans = append(plans, tt.fleet.PlanName(part))
			}
			if !reflect.DeepEqual(plans, tt.plans) {
				t.Errorf("plan names = %v, want %v", plans, tt.plans)
			}
			all := tt.fleet.AllWorkspaces()
			if !reflect.DeepEqual(all, tt.all) {
				t.Errorf("AllWorkspaces = %v, want %v", all, tt.all)
			}
		})
	}
}
