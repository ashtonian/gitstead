package setup

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/pathtemplate"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/scheduler"
)

// Answers are every choice setup makes. They double as the --answers file,
// so one machine's setup can be repeated on another.
type Answers struct {
	BaseDir  string    `yaml:"base_dir"`
	Layout   string    `yaml:"layout"` // a config.Layouts preset, or "custom" to keep path_template
	Accounts []Account `yaml:"accounts"`
	// Adopt lists existing clones to track where they are.
	Adopt []string `yaml:"adopt,omitempty"`

	Backups bool `yaml:"backups"`
	// Schedule installs the background sync, every ScheduleInterval; false
	// removes one setup installed. ScheduleInterval is a duration that
	// divides an hour or a day; "" means 15m.
	Schedule         bool   `yaml:"schedule"`
	ScheduleInterval string `yaml:"schedule_interval,omitempty"`
	// Linger keeps a Linux schedule running while you are logged out
	// (loginctl enable-linger).
	Linger     bool `yaml:"linger,omitempty"`
	RemoteSync bool `yaml:"remote_sync"`
	// Update fast-forwards clean clones that are behind during sync
	// (sync.update: ff-only-clean).
	Update        bool   `yaml:"update"`
	ReconcileAuto string `yaml:"reconcile_auto"`
	Cleanup       string `yaml:"cleanup"`
	// Workspaces sets up agents' workspaces; nil leaves them as they are.
	Workspaces *Workspaces `yaml:"workspaces,omitempty"`

	// Shell adds `gitstead cd` and tab completion to your shell's startup
	// file (see ShellRC).
	Shell bool `yaml:"shell"`
	// GitIncludes makes each account's identity your git's own for repos you
	// clone yourself under its folders: `gitstead accounts gitconfig
	// --install`, which adds one include.path to your global git config.
	GitIncludes bool `yaml:"git_includes"`
	// Clone clones what the accounts track, and makes the config's other
	// changes that move and delete nothing, once the config is written:
	// `gitstead discover --apply`.
	Clone bool `yaml:"clone"`
}

// DefaultScheduleInterval is how often the background sync runs unless the
// answers say otherwise.
const DefaultScheduleInterval = 15 * time.Minute

// Interval is how often the background sync runs.
func (a Answers) Interval() time.Duration {
	d, err := time.ParseDuration(a.ScheduleInterval)
	if err == nil {
		return d
	}
	return DefaultScheduleInterval
}

// Workspaces are the answers for running coding agents in workspaces: the
// agent profiles, where workspaces live, how many agents each gets, and the
// launcher that opens them. Workspaces themselves are created later, for
// repos that are tracked by then.
type Workspaces struct {
	Root     string                `yaml:"root"`
	Agents   int                   `yaml:"agents"`
	Profiles []config.AgentProfile `yaml:"profiles"`
	// Agent is the profile agents run unless a workspace names another.
	Agent    string `yaml:"agent,omitempty"`
	Launcher string `yaml:"launcher"`
}

// Account is one account's answers. Setup writes it as an account, a provider
// of the same name using the account's token, and a discovery rule per
// tracked owner.
type Account struct {
	Name         string             `yaml:"name"`
	Type         string             `yaml:"type"` // github | gitlab | gitea
	Host         string             `yaml:"host"`
	URL          string             `yaml:"url,omitempty"` // API base of a self-hosted provider
	Login        string             `yaml:"login,omitempty"`
	TokenCommand string             `yaml:"token_command,omitempty"`
	TokenEnv     string             `yaml:"token_env,omitempty"`
	Track        []Track            `yaml:"track"`
	SSHKey       string             `yaml:"ssh_key,omitempty"`
	Protocol     string             `yaml:"protocol"` // ssh | https
	Git          config.GitIdentity `yaml:"git,omitempty"`
	Signing      config.Signing     `yaml:"signing,omitempty"`
	BaseDir      string             `yaml:"base_dir,omitempty"` // this account's repos go here instead
}

// Track is an owner whose repos an account tracks, narrowed to those in one
// of Languages, with all of Topics, and whose name matches NamePattern, when
// set.
type Track struct {
	Owner string `yaml:"owner"`
	Kind  string `yaml:"kind"` // self | org | group
	// Rule is the discovery rule this is, by name: one already in config,
	// or empty for one setup names. An owner can have several.
	Rule      string   `yaml:"rule,omitempty"`
	Languages []string `yaml:"languages,omitempty"`
	Topics    []string `yaml:"topics,omitempty"`
	// Names are patterns over repo names -- words (billing) or globs
	// (svc-*), see config.NameMatches; NamePattern a regular expression. A
	// repo must match both, when both are set. Skip are the names of repos
	// picked off the list by hand.
	Names       []string `yaml:"names,omitempty"`
	NamePattern string   `yaml:"name_pattern,omitempty"`
	Skip        []string `yaml:"skip,omitempty"`
}

// Narrowed reports whether t keeps only some of the owner's repos.
func (t Track) Narrowed() bool {
	narrowed := len(t.Languages) > 0 || len(t.Topics) > 0 || len(t.Names) > 0 || t.NamePattern != "" || len(t.Skip) > 0
	return narrowed
}

// Owners are the owners an account covers: the ones it tracks.
func (a Account) Owners() []string {
	var owners []string
	for _, t := range a.Track {
		if !slices.Contains(owners, t.Owner) {
			owners = append(owners, t.Owner)
		}
	}
	return owners
}

// Tracks reports whether the account tracks repos of owner.
func (a Account) Tracks(owner string) bool {
	for _, o := range a.Owners() {
		if strings.EqualFold(o, owner) || strings.HasPrefix(strings.ToLower(owner), strings.ToLower(o)+"/") {
			return true
		}
	}
	return false
}

// Validate checks answers before they are rendered.
func (a Answers) Validate() error {
	w := a.Workspaces
	if w != nil {
		err := w.validate()
		if err != nil {
			err = fmt.Errorf("workspaces: %w", err)
			return err
		}
	}
	if a.BaseDir == "" {
		err := fmt.Errorf("base_dir is empty")
		return err
	}
	if a.ScheduleInterval != "" {
		d, err := time.ParseDuration(a.ScheduleInterval)
		if err != nil {
			err = fmt.Errorf("schedule_interval %q: %w", a.ScheduleInterval, err)
			return err
		}
		err = scheduler.ValidInterval(d)
		if err != nil {
			err = fmt.Errorf("schedule_interval: %w", err)
			return err
		}
	}
	_, ok := config.Layouts[a.Layout]
	if !ok && a.Layout != "custom" {
		err := fmt.Errorf("layout %q is not one of owner/name, host/owner/name, name or custom", a.Layout)
		return err
	}
	names := map[string]bool{}
	for _, acct := range a.Accounts {
		switch {
		case acct.Name == "":
			err := fmt.Errorf("an account has no name")
			return err
		case names[acct.Name]:
			err := fmt.Errorf("two accounts are named %q", acct.Name)
			return err
		case acct.Host == "":
			err := fmt.Errorf("account %q has no host", acct.Name)
			return err
		case acct.Type != "github" && acct.Type != "gitlab" && acct.Type != "gitea":
			err := fmt.Errorf("account %q: type %q is not github, gitlab or gitea", acct.Name, acct.Type)
			return err
		case acct.Protocol != "ssh" && acct.Protocol != "https":
			err := fmt.Errorf("account %q: protocol %q is not ssh or https", acct.Name, acct.Protocol)
			return err
		}
		names[acct.Name] = true
		for _, t := range acct.Track {
			if t.Kind != "self" && t.Kind != "org" && t.Kind != "group" {
				err := fmt.Errorf("account %q: owner %q has kind %q, not self, org or group", acct.Name, t.Owner, t.Kind)
				return err
			}
			_, err := regexp.Compile(t.NamePattern)
			if err != nil {
				err = fmt.Errorf("account %q: owner %q: name_pattern: %w", acct.Name, t.Owner, err)
				return err
			}
			for _, g := range t.Names {
				err = config.CheckNameGlob(g)
				if err != nil {
					err = fmt.Errorf("account %q: owner %q: names: %w", acct.Name, t.Owner, err)
					return err
				}
			}
			if slices.Contains(t.Skip, "") {
				err = fmt.Errorf("account %q: owner %q: skip: an empty name", acct.Name, t.Owner)
				return err
			}
		}
	}
	return nil
}

func (w Workspaces) validate() error {
	if w.Root == "" {
		err := fmt.Errorf("root is empty")
		return err
	}
	if w.Agents < 1 || w.Agents > 64 {
		err := fmt.Errorf("agents is %d, not 1 to 64", w.Agents)
		return err
	}
	names := map[string]bool{}
	for _, p := range w.Profiles {
		if p.Name == "" || strings.TrimSpace(p.Command) == "" {
			err := fmt.Errorf("an agent profile needs a name and a command")
			return err
		}
		if names[p.Name] {
			err := fmt.Errorf("two agent profiles are named %q", p.Name)
			return err
		}
		names[p.Name] = true
	}
	if w.Agent != "" && !names[w.Agent] {
		err := fmt.Errorf("agent %q isn't one of the profiles", w.Agent)
		return err
	}
	if !slices.Contains(config.BuiltinLaunchers, w.Launcher) {
		err := fmt.Errorf("launcher %q is not one of %s", w.Launcher, strings.Join(config.BuiltinLaunchers, ", "))
		return err
	}
	return nil
}

// Defaults proposes answers: the existing config's choices where there is
// one, otherwise what was detected, with the recommended features on. The
// background sync is on unless an existing config runs without one or
// another tool installed one; shell
// integration is on unless your shell has it already; git includes are on
// for several accounts, one of them at least with an identity or key of its
// own to give; cloning is on when there are accounts to clone from.
func Defaults(det Detected, existing *config.Config, home string) Answers {
	a := Answers{
		BaseDir: "~/repos", Layout: "host/owner/name",
		Backups: true, Schedule: true, ScheduleInterval: human.Interval(DefaultScheduleInterval), Linger: true,
		ReconcileAuto: "safe", Cleanup: "mark_stale",
	}
	if existing != nil {
		a.BaseDir = tildePath(existing.BaseDir, home)
		a.Layout = layoutOf(existing)
		a.Backups, a.RemoteSync = existing.Backup.Enabled, existing.RemoteSync.Enabled
		a.Update = existing.Sync.Update == "ff-only-clean"
		a.ReconcileAuto, a.Cleanup = existing.Reconcile.Auto, existing.Cleanup.Policy
		a.Accounts = existingAccounts(existing)
	} else if det.Layout.Matches > 0 {
		a.BaseDir, a.Layout = tildePath(det.Layout.BaseDir, home), det.Layout.Layout
	}
	if existing != nil || det.Schedule != nil {
		a.Schedule = det.Schedule != nil
	}
	if det.Schedule != nil {
		a.ScheduleInterval = human.Interval(det.Schedule.Interval)
	}
	if det.OtherSchedule != "" {
		a.Schedule = false
	}
	if len(a.Accounts) == 0 {
		a.Accounts = detectedAccounts(det)
	}
	a.Workspaces = defaultWorkspaces(det, existing, home)
	a.Shell = det.ShellRC != nil && !det.ShellIntegrated
	own := slices.ContainsFunc(a.Accounts, func(acct Account) bool {
		known := acct.SSHKey != "" || acct.Git.Email != ""
		return known
	})
	a.GitIncludes = det.GitIncludes || len(a.Accounts) > 1 && own
	a.Clone = len(a.Accounts) > 0
	return a
}

// defaultWorkspaces proposes workspace answers: the existing config's when it
// sets workspaces up, else on when an agent was found on PATH.
func defaultWorkspaces(det Detected, existing *config.Config, home string) *Workspaces {
	if existing != nil && (len(existing.Agents) > 0 || len(existing.Workspaces) > 0) {
		d := existing.WorkspaceDefaults
		workspaces := &Workspaces{
			Root: tildePath(d.Root, home), Agents: d.Agents, Profiles: existing.Agents,
			Agent: d.Agent, Launcher: existing.Launchers.Default,
		}
		return workspaces
	}
	if len(det.Agents) == 0 {
		return nil
	}
	workspaces := &Workspaces{Root: "~/workspaces", Agents: 2, Profiles: det.Agents, Launcher: "auto"}
	return workspaces
}

func detectedAccounts(det Detected) []Account {
	perLogin := map[string]int{}
	for _, gh := range det.GH {
		perLogin[gh.Login]++
	}
	var accounts []Account
	for _, gh := range det.GH {
		acct := Account{
			Name: gh.Login, Type: "github", Host: gh.Host, Login: gh.Login,
			Track:    []Track{{Owner: gh.Login, Kind: "self"}},
			SSHKey:   det.KeyFor(gh.Host, gh.Login),
			Protocol: "https",
		}
		// `gh auth token --user` reads only a login gh stores.
		env := gh.TokenEnv()
		if env != "" {
			acct.TokenEnv = env
		} else {
			acct.TokenCommand = fmt.Sprintf("gh auth token --hostname %s --user %s", gh.Host, gh.Login)
		}
		if perLogin[gh.Login] > 1 {
			acct.Name = gh.Login + "-" + strings.Split(gh.Host, ".")[0]
		}
		if gh.Host != "github.com" {
			acct.URL = "https://" + gh.Host
		}
		if acct.SSHKey != "" || gh.GitProtocol == "ssh" {
			acct.Protocol = "ssh"
		}
		accounts = append(accounts, acct)
	}
	return accounts
}

// existingAccounts reads accounts back from a config setup wrote, so a re-run
// starts from the current choices.
func existingAccounts(cfg *config.Config) []Account {
	var accounts []Account
	for _, ca := range cfg.Accounts {
		acct := Account{Name: ca.Name, SSHKey: ca.SSHKey, Git: ca.Git, Signing: ca.Signing, Protocol: "ssh", Type: "github"}
		if len(ca.Hosts) > 0 {
			acct.Host = ca.Hosts[0]
		}
		var selfRules, userRules []config.DiscoveryRule
		for _, p := range cfg.Providers {
			if p.Account != ca.Name {
				continue
			}
			acct.Type, acct.URL = config.NormalizeProviderType(p.Type), p.URL
			acct.TokenCommand, acct.TokenEnv = p.TokenCommand, p.TokenEnv
			if p.CloneProtocol != "" {
				acct.Protocol = p.CloneProtocol
			}
			for _, r := range cfg.Discovery {
				if r.Provider != p.Name {
					continue
				}
				switch ruleKind(r) {
				case "org":
					acct.Track = append(acct.Track, trackOf(r, r.Org, "org"))
				case "group":
					acct.Track = append(acct.Track, trackOf(r, r.Group, "group"))
				case "user":
					userRules = append(userRules, r)
				case "self":
					selfRules = append(selfRules, r)
				}
			}
		}
		// The account's own login is the owner it covers that isn't an
		// organization it tracks; a user rule for that login is its own repos,
		// and one for anybody else is a rule setup leaves alone.
		for _, o := range ca.Owners {
			if acct.Login == "" && !acct.Tracks(o) {
				acct.Login = o
			}
		}
		for _, r := range userRules {
			if acct.Login == "" {
				acct.Login = r.User
			}
			if strings.EqualFold(r.User, acct.Login) {
				selfRules = append(selfRules, r)
			}
		}
		if acct.Login != "" {
			var self []Track
			for _, r := range selfRules {
				self = append(self, trackOf(r, acct.Login, "self"))
			}
			acct.Track = append(self, acct.Track...)
		}
		accounts = append(accounts, acct)
	}
	return accounts
}

// trackOf is the Track rule r describes for owner.
func trackOf(r config.DiscoveryRule, owner, kind string) Track {
	track := Track{Owner: owner, Kind: kind, Rule: r.Name, Languages: r.Languages, Topics: r.Topics, Names: r.Names,
		NamePattern: r.NamePattern, Skip: r.Skip}
	return track
}

// ruleKind is what a discovery rule covers, as setup sees it: an
// organization's repos ("org"), a group's ("group"), a user's ("user"), or
// the token's own ("self") -- the rules Track describes, which setup edits.
// Anything else -- a search, or a GitHub rule widened beyond the repos the
// token owns -- is "", a rule setup leaves as it is.
func ruleKind(r config.DiscoveryRule) string {
	switch {
	case r.Query != "":
		return ""
	case r.Org != "":
		return "org"
	case r.Group != "":
		return "group"
	case r.User != "":
		return "user"
	case len(r.Affiliation) == 0 || slices.Equal(r.Affiliation, []string{"owner"}):
		return "self"
	}
	return ""
}

// Manages reports whether rule r is one of the account's that setup edits:
// an organization's, a group's or the account's own repos, as opposed to a
// search or another user's repos, which it leaves as they are.
func (a Account) Manages(r config.DiscoveryRule) bool {
	switch ruleKind(r) {
	case "org", "group", "self":
		return true
	case "user":
		manages := a.Login == "" || strings.EqualFold(r.User, a.Login)
		return manages
	}
	return false
}

// AdoptCandidates are existing clones that discovery won't pick up by
// itself: untracked, and either outside every account's tracked owners or
// not where the layout would put them. Adopting tracks them where they are.
func AdoptCandidates(det Detected, a Answers, tracked map[string]bool, home string) []Clone {
	var out []Clone
	for _, c := range det.Clones {
		if tracked[c.Path] {
			continue
		}
		if covered(c, a) && c.Path == templatePath(c, a, home) {
			continue // discovery finds it and records it where it is
		}
		out = append(out, c)
	}
	return out
}

// UnderBaseDir reports whether a clone lives under the answers' base_dir,
// the ones setup adopts unless told otherwise.
func UnderBaseDir(c Clone, a Answers, home string) bool {
	rel, err := filepath.Rel(expandFrom(a.BaseDir, home), c.Path)
	under := err == nil && filepath.IsLocal(rel)
	return under
}

func covered(c Clone, a Answers) bool {
	id, err := repourl.Parse(c.Origin)
	if err != nil {
		return false
	}
	for _, acct := range a.Accounts {
		if acct.Host == id.Host && acct.Tracks(id.Owner) {
			return true
		}
	}
	return false
}

func templatePath(c Clone, a Answers, home string) string {
	id, err := repourl.Parse(c.Origin)
	if err != nil {
		return ""
	}
	tmpl, ok := config.Layouts[a.Layout]
	if !ok {
		return ""
	}
	rel, err := pathtemplate.Resolve(tmpl, pathtemplate.RepoData{Host: id.Host, Owner: id.Owner, Name: id.Name, FullName: id.FullName})
	if err != nil {
		return ""
	}
	path := filepath.Join(expandFrom(a.BaseDir, home), rel)
	return path
}

func layoutOf(cfg *config.Config) string {
	if cfg.Layout != "" {
		return cfg.Layout
	}
	for name, tmpl := range config.Layouts {
		if cfg.PathTemplate == tmpl {
			return name
		}
	}
	return "custom"
}

// tildePath writes a path under home as ~/..., the way people write config.
func tildePath(path, home string) string {
	rel, err := filepath.Rel(home, path)
	if err == nil && filepath.IsLocal(rel) {
		shortened := filepath.Join("~", rel)
		return shortened
	}
	return path
}

func expandFrom(path, home string) string {
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		expanded := filepath.Join(home, path[2:])
		return expanded
	}
	return path
}

// HomeDir is the user's home directory, or "" if unknown.
func HomeDir() string {
	home, _ := os.UserHomeDir()
	return home
}
