package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/oplog"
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

// Runtime is what main gives every command: the global flags and the process
// around it. Each command's Run takes it beside the context.
type Runtime struct {
	Config     string
	State      string
	Verbose    bool
	Quiet      bool
	VersionStr string
	// Flags are the config keys set on the command line (ConfigFlags).
	Flags koanf.Provider
	// JSON asks for the result as JSON, which Emit writes to Doc.
	JSON bool

	// In is what the user types, Out what commands print for people and Err
	// where notes and errors go. Doc is where the --json document goes: the
	// process's stdout, which under --json carries nothing else, so Out is
	// then stderr.
	In  io.Reader
	Out io.Writer
	Err io.Writer
	Doc io.Writer
	// Getenv reads the process's environment, Now its clock.
	Getenv func(string) string
	Now    func() time.Time
	// Pick puts a choice to whoever is at the terminal; nil for a huh
	// select on stderr when stdin and stderr are terminals. Use picker() to
	// read it.
	Pick Picker

	// changes keeps what the plans the command applied did, for --json.
	changes changesJSON
	// emitted records that the command's document was written to Doc.
	emitted bool
	// verifyMuxyProjects has SyncMuxyProjects ask Muxy even when state
	// agrees with the projects recorded; sync sets it.
	verifyMuxyProjects bool

	// session is what has been loaded for this run (ownSession); a step run
	// on a copy of the Runtime shares it.
	session *session
}

// ConfigPath is the config file's path: the one given, else the default.
func (rt *Runtime) ConfigPath() string {
	if rt.Config == "" {
		configPath := config.DefaultConfigPath()
		return configPath
	}
	configPath := config.ExpandHome(rt.Config)
	return configPath
}

// StatePath is the state file's path: the one given, else the default.
func (rt *Runtime) StatePath() string {
	if rt.State == "" {
		statePath := config.DefaultStatePath()
		return statePath
	}
	statePath := config.ExpandHome(rt.State)
	return statePath
}

// LoadConfig loads and validates the config file. Only the default file may
// be missing, when none was given: one given by --config or $GITSTEAD_CONFIG,
// whatever its path, must exist.
func (rt *Runtime) LoadConfig(ctx context.Context) (*config.Config, error) {
	s := rt.ownSession()
	s.needConfig(ctx, rt)
	return s.cfg, s.cfgErr
}

// ReloadConfig loads the config file again, after a command changed it.
func (rt *Runtime) ReloadConfig(ctx context.Context) (*config.Config, error) {
	s := rt.ownSession()
	s.loadConfig(ctx, rt)
	return s.cfg, s.cfgErr
}

// caller is the run this command was started under, as its environment names
// it.
func (rt *Runtime) caller() agents.Caller {
	caller := agents.Caller{
		Workspace: rt.Getenv("GITSTEAD_WORKSPACE"),
		Agent:     rt.Getenv("GITSTEAD_AGENT"),
		RunPID:    rt.Getenv(config.RunVar),
	}
	return caller
}

// home is the user's home directory, "" when the environment names none.
func (rt *Runtime) home() string {
	home := rt.Getenv("HOME")
	return home
}

// tildify prepares text for display: credentials in URLs hidden, paths under
// the home directory shortened.
func (rt *Runtime) tildify(text string) string {
	shown := human.Tildify(text, rt.home())
	return shown
}

// Emit writes v, the command's result, as the one JSON document --json
// prints. Any credential in a URL within it is redacted, whatever put it
// there.
func (rt *Runtime) Emit(v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	if err != nil {
		return err
	}
	_, err = io.WriteString(rt.Doc, repourl.Redact(buf.String()))
	rt.emitted = err == nil
	return err
}

// relay writes data, the --json document of gitstead run elsewhere, as this
// command's, once it has checked it is one.
func (rt *Runtime) relay(data []byte, from string) error {
	var doc json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(data))
	err := dec.Decode(&doc)
	failed := err != nil || !errors.Is(dec.Decode(new(json.RawMessage)), io.EOF)
	if failed {
		err = fmt.Errorf("gitstead on %s didn't print one JSON document (is it older than this one?): %s", from, human.FirstLine(string(data)))
		return err
	}
	err = rt.Emit(doc)
	return err
}

// errNoJSON is what a command with no result to print as JSON returns under
// --json: one that takes the terminal, or only changes your shell.
func errNoJSON(what string) error {
	err := fmt.Errorf("%s has no JSON output", what)
	return err
}

// LoadState loads the state file; one that doesn't exist yet is an empty state.
func (rt *Runtime) LoadState() (*state.State, error) {
	s := rt.ownSession()
	s.needState(rt)
	return s.st, s.stErr
}

// Logger returns the logger config's log settings ask for.
func (rt *Runtime) Logger(ctx context.Context) *slog.Logger {
	s := rt.ownSession()
	s.needConfig(ctx, rt)
	return s.log
}

// journal is the operation log, which config's log settings may switch off.
func (rt *Runtime) journal(ctx context.Context) *oplog.Journal {
	s := rt.ownSession()
	s.needConfig(ctx, rt)
	return s.journal
}
