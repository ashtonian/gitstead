package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/logfile"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/knadh/koanf/v2"
	"github.com/willabides/kongplete"
)

// CLI defines the top-level command structure.
type CLI struct {
	// Global flags
	Config  string `help:"Config file path ($GITSTEAD_CONFIG); without it, $XDG_CONFIG_HOME/gitstead/config.yaml (~/.config/gitstead/config.yaml) if it exists, else the defaults." env:"GITSTEAD_CONFIG" type:"path"`
	State   string `help:"State file path ($GITSTEAD_STATE); without it, $XDG_DATA_HOME/gitstead/state.yaml (~/.local/share/gitstead/state.yaml)." env:"GITSTEAD_STATE" type:"path"`
	Verbose bool   `help:"Verbose output." short:"v"`
	Quiet   bool   `help:"Suppress non-error output." short:"q"`
	// Concurrency reaches config through ConfigFlags, not this field.
	Concurrency int  `help:"Max concurrent git operations (config concurrency, default 8)." short:"j"`
	JSON        bool `help:"Print the command's result as one JSON document on stdout; everything else goes to stderr."`
	// Machine reaches config through ConfigFlags, not this field.
	Machine string `help:"Use this machine's machines: section of the config instead of this machine's own ($GITSTEAD_MACHINE); with config, preview it."`

	// Commands
	Version    VersionCmd    `cmd:"" help:"Print version information."`
	Setup      SetupCmd      `cmd:"" aliases:"init" help:"Set up gitstead, or change your setup: accounts, what to track, layout, features. Each question starts at what it finds; --yes takes those answers without asking."`
	Bootstrap  BootstrapCmd  `cmd:"" help:"Set up a fresh machine: setup, doctor, discover, sync, install agent."`
	Discover   DiscoverCmd   `cmd:"" help:"Discover repos from configured providers."`
	Sync       SyncCmd       `cmd:"" help:"Fetch all tracked repos and backup uncommitted changes."`
	Plan       PlanCmd       `cmd:"" help:"Show what applying config would change, without changing anything."`
	Apply      ApplyCmd      `cmd:"" help:"Make repos and workspaces match config, including moves and removals."`
	Backup     BackupCmd     `cmd:"" help:"Backup uncommitted changes."`
	Maintain   MaintainCmd   `cmd:"" help:"Remove the temporary packs interrupted fetches left in clones and workspace copies, and run git's maintenance in them."`
	Restore    RestoreCmd    `cmd:"" help:"Restore a backup (print steps, apply, or --into a scratch dir)."`
	Status     StatusCmd     `cmd:"" help:"Show state of all managed repos."`
	Top        TopCmd        `cmd:"" help:"A live view of every repo and workspace copy: working trees, agents, activity."`
	Doctor     DoctorCmd     `cmd:"" help:"Diagnose tooling, auth, config, and repo health."`
	Accounts   AccountsCmd   `cmd:"" help:"List accounts, and make their identities your git's own under their folders (includeIf)."`
	Exec       ExecCmd       `cmd:"" help:"Run a command in each matching repo (after --)."`
	Clone      CloneCmd      `cmd:"" help:"Manually clone and track a repo."`
	Adopt      AdoptCmd      `cmd:"" help:"Import existing local repos into management."`
	Remove     RemoveCmd     `cmd:"" help:"Stop tracking repos."`
	Manifest   ManifestCmd   `cmd:"" help:"Export/import a portable manifest of the tracked repo set."`
	RemoteSync RemoteSyncCmd `cmd:"" name:"remote-sync" help:"Back up and push WIP and unpushed commits offsite now (remote_sync); --list shows what is there."`
	ConfigShow ConfigCmd     `cmd:"" name:"config" help:"Print resolved configuration."`
	Report     ReportCmd     `cmd:"" help:"Summarize recent activity from the operation log."`
	Log        LogCmd        `cmd:"" help:"Print recent operation-log events."`
	Workspace  WorkspaceCmd  `cmd:"" aliases:"ws,wg" help:"Manage workspaces: repos worked on by several agents, each in a copy of its own."`
	Fleet      FleetCmd      `cmd:"" help:"Open fleets: several workspaces' agents side by side, with one launcher."`
	Archives   ArchivesCmd   `cmd:"" help:"The catalog of what was saved before copies and repos were taken away, and restoring it."`
	Hooks      HooksCmd      `cmd:"" help:"Run post_clone or post_create hooks again."`
	Mirror     MirrorCmd     `cmd:"" help:"Make or update full mirrors of repos' upstreams, for an offsite copy (config 'mirror:')."`
	Path       PathCmd       `cmd:"" help:"Print the path of a repo, workspace or agent's folder from part of its name."`
	Cd         CdCmd         `cmd:"" help:"Change directory to a repo, workspace or agent's folder (needs shell-init)."`
	Open       OpenCmd       `cmd:"" help:"Open a repo, workspace or agent's folder in your editor; --web opens the repo's page."`
	ShellInit  ShellInitCmd  `cmd:"" name:"shell-init" help:"Print the shell function that makes gitstead cd change directory."`

	InstallAgent       InstallAgentCmd              `cmd:"" name:"install-agent" help:"Install/remove a periodic sync agent (launchd/systemd/cron)."`
	InstallCompletions kongplete.InstallCompletions `cmd:"" name:"install-completions" help:"Output a shell completion script (bash/zsh/fish)."`
}

// ConfigFlags maps each global flag that sets a config key to that key, so
// the flag overrides the file and the environment and is validated with
// them.
var ConfigFlags = map[string]string{
	"concurrency": "concurrency",
	"machine":     "machine",
}

// Context is passed to all command Run methods.
type Context struct {
	Config     string
	State      string
	Verbose    bool
	Quiet      bool
	VersionStr string
	// Flags are the config keys set on the command line (ConfigFlags).
	Flags koanf.Provider
	// JSON asks for the result as JSON, which Emit writes to Out: the real
	// stdout, while os.Stdout carries everything else to stderr.
	JSON bool
	Out  io.Writer

	// Ctx is the root context for the command, cancelled on SIGINT/SIGTERM so
	// in-flight git and API operations stop cleanly. Use GoCtx() to read it
	// (it falls back to context.Background() when unset, e.g. in tests).
	Ctx context.Context
	// Now reads the clock for what goes by how long ago something was, such
	// as a replica's idle time; nil for time.Now. Use now() to read it.
	Now func() time.Time
	// Pick puts a choice to whoever is at the terminal; nil for a huh
	// select on stderr when stdin and stderr are terminals. Use picker() to
	// read it.
	Pick Picker

	// changes keeps what the plans the command applied did, for --json.
	changes changesJSON
	// emitted records that the command's document was written to Out.
	emitted bool
	// verifyMuxyProjects has SyncMuxyProjects ask Muxy even when state
	// agrees with the projects recorded; sync sets it.
	verifyMuxyProjects bool

	// Lazily loaded
	cfg    *config.Config
	st     *state.State
	logger *slog.Logger
}

// now is the time by c's clock (Now).
func (c *Context) now() time.Time {
	clock := time.Now
	if c.Now != nil {
		clock = c.Now
	}
	now := clock()
	return now
}

// GoCtx returns the root context.Context for git/API operations, defaulting to
// context.Background() when no signal-aware context was injected.
func (c *Context) GoCtx() context.Context {
	if c.Ctx != nil {
		return c.Ctx
	}
	goCtx := context.Background()
	return goCtx
}

// ConfigPath is the config file's path: the one given, else the default.
func (c *Context) ConfigPath() string {
	if c.Config == "" {
		configPath := config.DefaultConfigPath()
		return configPath
	}
	configPath := config.ExpandHome(c.Config)
	return configPath
}

// StatePath is the state file's path: the one given, else the default.
func (c *Context) StatePath() string {
	if c.State == "" {
		statePath := config.DefaultStatePath()
		return statePath
	}
	statePath := config.ExpandHome(c.State)
	return statePath
}

// LoadConfig loads and validates the config file. Only the default file may
// be missing, when none was given: one given by --config or $GITSTEAD_CONFIG,
// whatever its path, must exist.
func (c *Context) LoadConfig() (*config.Config, error) {
	if c.cfg != nil {
		return c.cfg, nil
	}
	var opts []config.Option
	if c.Config == "" {
		opts = append(opts, config.WithOptionalFile())
	}
	if c.Flags != nil {
		opts = append(opts, config.WithFlags(c.Flags))
	}
	cfg, err := config.Load(c.GoCtx(), c.ConfigPath(), opts...)
	if err != nil {
		return nil, err
	}
	c.cfg = cfg
	return cfg, nil
}

// ReloadConfig loads the config file again, after a command changed it.
func (c *Context) ReloadConfig() (*config.Config, error) {
	c.cfg = nil
	reloadConfig, err := c.LoadConfig()
	return reloadConfig, err
}

// Emit writes v, the command's result, as the one JSON document --json
// prints. Any credential in a URL within it is redacted, whatever put it
// there.
func (c *Context) Emit(v any) error {
	out := c.Out
	if out == nil {
		out = os.Stdout
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	if err != nil {
		return err
	}
	_, err = io.WriteString(out, repourl.Redact(buf.String()))
	c.emitted = err == nil
	return err
}

// relay writes data, the --json document of gitstead run elsewhere, as this
// command's, once it has checked it is one.
func (c *Context) relay(data []byte, from string) error {
	var doc json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(data))
	err := dec.Decode(&doc)
	failed := err != nil || !errors.Is(dec.Decode(new(json.RawMessage)), io.EOF)
	if failed {
		err = fmt.Errorf("gitstead on %s didn't print one JSON document (is it older than this one?): %s", from, firstLineOf(string(data)))
		return err
	}
	err = c.Emit(doc)
	return err
}

// errNoJSON is what a command with no result to print as JSON returns under
// --json: one that takes the terminal, or only changes your shell.
func errNoJSON(what string) error {
	err := fmt.Errorf("%s has no JSON output", what)
	return err
}

// LoadState loads the state file, creating it if it doesn't exist.
func (c *Context) LoadState() (*state.State, error) {
	if c.st != nil {
		return c.st, nil
	}
	st, err := state.Load(c.StatePath())
	if err != nil {
		return nil, err
	}
	c.st = st
	return st, nil
}

// Logger returns a configured slog.Logger.
func (c *Context) Logger() *slog.Logger {
	if c.logger != nil {
		return c.logger
	}
	// A config that doesn't load is the command's error to report; its log
	// settings are the defaults meanwhile.
	settings := config.Defaults().Log
	cfg, loadConfigErr := c.LoadConfig()
	if loadConfigErr == nil {
		settings = cfg.Log
	}
	configured := slog.LevelInfo
	_ = configured.UnmarshalText([]byte(settings.Level)) // validated with the config
	// --verbose and --quiet are for this terminal; the file, read later, keeps
	// the configured level unless --verbose asks for more.
	terminal, file := configured, configured
	switch {
	case c.Verbose:
		terminal, file = slog.LevelDebug, slog.LevelDebug
	case c.Quiet:
		terminal = slog.LevelError
	}
	handler := func(w io.Writer, level slog.Level) slog.Handler {
		opts := &slog.HandlerOptions{Level: level}
		if settings.Format == "text" {
			textHandler := slog.NewTextHandler(w, opts)
			return textHandler
		}
		jsonHandler := slog.NewJSONHandler(w, opts)
		return jsonHandler
	}
	h := handler(os.Stderr, terminal)
	if settings.File != "" {
		f, err := openLogFile(config.ExpandHome(settings.File))
		if err != nil {
			fmt.Fprintf(os.Stderr, "gitstead: logging only to stderr: %v\n", err)
		} else {
			h = slog.NewMultiHandler(h, handler(f, file))
		}
	}
	c.logger = slog.New(h)
	// Packages that log through slog's default logger follow the same
	// settings.
	slog.SetDefault(c.logger)
	return c.logger
}

// openLogFile opens path for appending, making its directory, after moving
// it aside once it has grown past its bound. A log that can't be rotated is
// still opened: its growth is reported, not a reason to stop logging.
func openLogFile(path string) (*os.File, error) {
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return nil, err
	}
	_, err = logfile.Rotate(path, logfile.MaxBytes)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gitstead: %v\n", err)
	}
	logFile, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	return logFile, err
}
