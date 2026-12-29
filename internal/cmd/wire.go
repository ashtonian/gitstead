package cmd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/ashtonian/gitstead/internal/activity"
	"github.com/ashtonian/gitstead/internal/archives"
	"github.com/ashtonian/gitstead/internal/claims"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/fleet"
	"github.com/ashtonian/gitstead/internal/health"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/inventory"
	"github.com/ashtonian/gitstead/internal/logfile"
	"github.com/ashtonian/gitstead/internal/mirror"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/requests"
	"github.com/ashtonian/gitstead/internal/retirement"
	"github.com/ashtonian/gitstead/internal/runs"
	"github.com/ashtonian/gitstead/internal/schedules"
	"github.com/ashtonian/gitstead/internal/setup"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/syncrun"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// session is what a command works with, loaded once for a run.
type session struct {
	// cfg is the config, nil when it doesn't load; cfgErr then says why.
	cfg    *config.Config
	cfgErr error
	// st is the state, nil when it doesn't load; stErr then says why.
	st    *state.State
	stErr error
	// log and journal follow cfg's log settings, or the default ones when
	// there is no cfg.
	log     *slog.Logger
	journal *oplog.Journal
}

// open returns rt's session with the config and the state loaded: the same
// one each time. The error is the config's, else the state's. The session
// comes with it, for a command that can carry on without one of the two.
func open(ctx context.Context, rt *Runtime) (*session, error) {
	s, err := openConfig(ctx, rt)
	_, stErr := openState(rt)
	if err != nil {
		return s, err
	}
	return s, stErr
}

// openConfig is open for a command that works from the config alone, or may
// end before it needs the state: one that can't be read isn't its concern. The
// session's logger and journal are set up whether the config loads or not.
func openConfig(ctx context.Context, rt *Runtime) (*session, error) {
	s := rt.ownSession()
	opened := s.cfg != nil || s.cfgErr != nil
	if !opened {
		s.cfg, s.cfgErr = rt.configFile().Load(ctx)
		s.follow(rt)
	}
	return s, s.cfgErr
}

// openState is open for a command that works from the state alone, or may end
// before it needs the config. A state file that doesn't exist yet is an empty
// state.
func openState(rt *Runtime) (*session, error) {
	s := rt.ownSession()
	opened := s.st != nil || s.stErr != nil
	if !opened {
		s.st, s.stErr = state.Load(rt.StatePath())
	}
	return s, s.stErr
}

// ownSession is rt's session, with whatever has been loaded into it so far.
func (rt *Runtime) ownSession() *session {
	if rt.session == nil {
		rt.session = &session{}
	}
	return rt.session
}

// openedSession is rt's session, nil unless its config and state were both
// loaded.
func (rt *Runtime) openedSession() *session {
	s := rt.session
	if s == nil || s.cfg == nil || s.st == nil {
		return nil
	}
	return s
}

// useConfig makes cfg the session's config, after a use case changed the
// config file.
func (s *session) useConfig(rt *Runtime, cfg *config.Config) {
	s.cfg, s.cfgErr = cfg, nil
	s.follow(rt)
}

// follow makes the logger and the journal what the config's log settings ask
// for. The logger stays the one the first config set up.
func (s *session) follow(rt *Runtime) {
	settings := s.logSettings()
	if s.log == nil {
		s.log = newLogger(rt, settings)
		// The GitLab client and pkg/config log through slog's default logger,
		// so it follows the same settings.
		slog.SetDefault(s.log)
	}
	// Next to the state file, so it follows GITSTEAD_STATE and --state.
	path := filepath.Join(filepath.Dir(rt.StatePath()), "events.jsonl")
	s.journal = oplog.NewJournal(path, settings.Events, s.log, rt.Now)
}

// logSettings are the config's. A config that doesn't load is the command's
// error to report, and the defaults stand in for it meanwhile.
func (s *session) logSettings() config.LogConfig {
	if s.cfgErr == nil {
		return s.cfg.Log
	}
	defaults := config.Defaults()
	return defaults.Log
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

// configFile is the config file this run works with. Only the default one may
// be missing: one given by --config or $GITSTEAD_CONFIG, whatever its path,
// must exist.
func (rt *Runtime) configFile() config.File {
	var opts []config.Option
	if rt.Config == "" {
		opts = append(opts, config.WithOptionalFile())
	}
	if rt.Flags != nil {
		opts = append(opts, config.WithFlags(rt.Flags))
	}
	file := config.NewFile(rt.ConfigPath(), opts...)
	return file
}

// newLogger returns the logger settings ask for: on rt's stderr, and in
// log.file when there is one.
func newLogger(rt *Runtime, settings config.LogConfig) *slog.Logger {
	configured := slog.LevelInfo
	_ = configured.UnmarshalText([]byte(settings.Level)) // validated with the config
	// --verbose and --quiet are for this terminal; the file, read later, keeps
	// the configured level unless --verbose asks for more.
	terminal, file := configured, configured
	switch {
	case rt.Verbose:
		terminal, file = slog.LevelDebug, slog.LevelDebug
	case rt.Quiet:
		terminal = slog.LevelError
	}
	h := logHandler(rt.Err, settings.Format, terminal)
	if settings.File != "" {
		f, err := openLogFile(rt.Err, config.ExpandHome(settings.File))
		if err != nil {
			fmt.Fprintf(rt.Err, "gitstead: logging only to stderr: %v\n", err)
		} else {
			h = slog.NewMultiHandler(h, logHandler(f, settings.Format, file))
		}
	}
	logger := slog.New(h)
	return logger
}

// logHandler writes entries at level and above to w, in log.format.
func logHandler(w io.Writer, format string, level slog.Level) slog.Handler {
	opts := &slog.HandlerOptions{Level: level}
	if format == "text" {
		textHandler := slog.NewTextHandler(w, opts)
		return textHandler
	}
	jsonHandler := slog.NewJSONHandler(w, opts)
	return jsonHandler
}

// openLogFile opens path for appending, making its directory, after moving
// it aside once it has grown past its bound. A log that can't be rotated is
// still opened: its growth is reported, not a reason to stop logging.
func openLogFile(errOut io.Writer, path string) (*os.File, error) {
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return nil, err
	}
	_, err = logfile.Rotate(path, logfile.MaxBytes)
	if err != nil {
		fmt.Fprintf(errOut, "gitstead: %v\n", err)
	}
	logFile, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	return logFile, err
}

// hookRunner runs hooks within hooks.timeout, logging each checkout's last
// run of each event under <state dir>/hooks.
func (rt *Runtime) hookRunner(s *session) hook.Runner {
	logDir := filepath.Join(s.st.Dir(), "hooks")
	runner := hook.Runner{LogDir: logDir, Timeout: s.cfg.Hooks.Timeout, Now: rt.Now}
	return runner
}

// planTimeouts are what bounds a plan's actions.
func planTimeouts(cfg *config.Config) reconcile.Timeouts {
	timeouts := reconcile.Timeouts{Clone: cfg.Sync.CloneTimeout, LockWait: cfg.LockTimeout, Inspect: cfg.Sync.InspectTimeout}
	return timeouts
}

// stateUpdater returns a func that applies a change to st under the state
// lock: it waits up to lock_timeout for the lock, re-reads the file, applies
// change and saves. Plans that do slow work (clones, fetches, archives) do it
// unlocked and record the outcome through this, so they never hold up another
// command for longer than a write.
func stateUpdater(cfg *config.Config, st *state.State) func(ctx context.Context, change func(*state.State) error) error {
	update := func(ctx context.Context, change func(*state.State) error) error {
		err := st.Update(ctx, cfg.LockTimeout, change)
		return err
	}
	return update
}

// repoPlanner plans the repos cfg tracks.
func (rt *Runtime) repoPlanner(s *session) *reconcile.Planner {
	planner := reconcile.NewPlanner(rt.hookRunner(s), planTimeouts(s.cfg), s.cfg.KeepDirs(s.st.Dir()))
	return planner
}

// converger plans across the repos and workspaces of s, and applies plans. A
// change is saved to the state one at a time under its lock, so other gitstead
// runs keep working while a plan applies: the caller must not hold that lock
// itself.
func (rt *Runtime) converger(s *session) *converge.Planner {
	opts := workspace.PlannerOptions{
		Hooks:      rt.hookRunner(s),
		Timeouts:   planTimeouts(s.cfg),
		KeepDirs:   s.cfg.KeepDirs(s.st.Dir()),
		ArchiveDir: s.cfg.Backup.ArchiveDir,
		IgnoredFor: s.cfg.IgnoredFor,
		Now:        rt.Now,
	}
	update := stateUpdater(s.cfg, s.st)
	workspaces := workspace.NewPlanner(rt.repoPlanner(s), s.st, update, opts)
	planner := converge.NewPlanner(s.cfg, s.st, update, workspaces, s.journal)
	return planner
}

// workspaces creates the workspaces of s.
func (rt *Runtime) workspaces(s *session) *converge.Workspaces {
	workspaces := converge.NewWorkspaces(
		s.cfg, rt.configFile(), s.st,
		rt.converger(s), rt.hookRunner(s),
		s.journal, rt.Now,
	)
	return workspaces
}

// copies works on the repos and workspace copies of s.
func (rt *Runtime) copies(s *session) *copies.Service {
	service := copies.New(s.cfg, s.st, s.journal, s.log, rt.Now)
	return service
}

// archives keeps the archives s catalogs.
func (rt *Runtime) archives(s *session) *archives.Service {
	service := archives.New(s.cfg, s.st, s.journal, s.log, rt.Now)
	return service
}

// inventory keeps the repos of s.
func (rt *Runtime) inventory(s *session) *inventory.Service {
	service := inventory.New(
		s.cfg, rt.configFile(), s.st,
		rt.repoPlanner(s), rt.converger(s),
		rt.archives(s), rt.hookRunner(s),
		s.journal, rt.Now,
	)
	return service
}

// mirrors keeps the mirrors of the repos of s.
func (rt *Runtime) mirrors(s *session) *mirror.Service {
	service := mirror.New(s.cfg, s.st, s.journal, rt.Now)
	return service
}

// schedules manages this machine's background schedules, those gitstead
// installed recorded in s.
func (rt *Runtime) schedules(s *session) (*schedules.Service, error) {
	backupDir := filepath.Join(filepath.Dir(rt.StatePath()), "backups")
	host, err := schedules.ThisMachine(backupDir, rt.Now)
	if err != nil {
		return nil, err
	}
	service := schedules.New(host, s.st, rt.Now)
	return service, nil
}

// health checks what s describes on this machine.
func (rt *Runtime) health(s *session) *health.Service {
	machine := func() (*schedules.Service, error) {
		service, err := rt.schedules(s)
		return service, err
	}
	login := health.Login{
		Home:        rt.home(),
		User:        rt.Getenv("USER"),
		Logname:     rt.Getenv("LOGNAME"),
		SSHAuthSock: rt.Getenv("SSH_AUTH_SOCK"),
	}
	service := health.New(s.cfg, rt.configFile(), s.st, machine, rt.archives(s), login, rt.Now)
	return service
}

// requests works with the requests of the workspaces of s.
func (rt *Runtime) requests(s *session) *requests.Service {
	service := requests.New(s.cfg, s.st, s.journal, rt.Now)
	return service
}

// retirement takes away copies of the workspaces of s.
func (rt *Runtime) retirement(s *session) *retirement.Service {
	service := retirement.New(s.cfg, s.st, rt.copies(s), s.journal, s.log, rt.Now)
	return service
}

// claims gives out replicas of the workspaces of s.
func (rt *Runtime) claims(s *session) *claims.Service {
	service := claims.New(
		s.cfg, rt.configFile(), s.st,
		rt.copies(s), rt.converger(s), rt.workspaces(s), rt.retirement(s),
		s.journal, rt.home(), rt.Now,
	)
	return service
}

// syncs syncs the repos and workspaces of s.
func (rt *Runtime) syncs(s *session) *syncrun.Service {
	service := syncrun.New(
		s.cfg, s.st,
		rt.inventory(s), rt.copies(s), rt.archives(s),
		rt.claims(s), rt.requests(s), rt.mirrors(s),
		rt.hookRunner(s), s.journal, s.log, rt.Now,
	)
	return service
}

// runs runs the agents of the workspaces of s.
func (rt *Runtime) runs(s *session) *runs.Service {
	service := runs.New(s.cfg, s.st, rt.Now)
	return service
}

// fleets opens the fleets and workspaces of s.
func (rt *Runtime) fleets(s *session) *fleet.Service {
	files := fleet.Files{Config: rt.Config, State: rt.State}
	service := fleet.New(
		s.cfg, s.st, files,
		rt.converger(s), rt.runs(s), s.journal,
		rt.terminal(), rt.Now,
	)
	return service
}

// muxyProjects keeps Muxy's projects in step with the workspaces of s. It
// works once the command has ended, so it asks nothing.
func (rt *Runtime) muxyProjects(s *session) *fleet.Projects {
	terminal := rt.terminal()
	terminal.Confirm = nil
	projects := fleet.NewProjects(s.cfg, s.st, terminal)
	return projects
}

// fleetHost runs gitstead on the host f is on.
func (rt *Runtime) fleetHost(f *config.Fleet) *fleet.Host {
	host := fleet.NewHost(f, rt.terminal())
	return host
}

// setupDetector looks at this machine for setup; with probe, on the network
// too.
func setupDetector(home string, probe bool) *setup.Detector {
	detector := &setup.Detector{
		Home: home, Run: setup.ExecRunner, RunCombined: setup.ExecCombinedRunner, Probe: probe,
		AccountsInclude: inventory.AccountsIncludeFile(),
	}
	return detector
}

// setupChecker checks the config setup is about to write; with probe, on the
// network too.
func setupChecker(probe bool) setup.Checker {
	checker := setup.Checker{Probe: probe, RunCombined: setup.ExecCombinedRunner}
	return checker
}

// activity reads what agents' terminals show, remembering each one's screen
// from one look to the next.
func (rt *Runtime) activity() *activity.Tracker {
	tracker := activity.NewTracker()
	return tracker
}

// terminal is the terminal this run has, for what takes it over.
func (rt *Runtime) terminal() fleet.Terminal {
	terminal := fleet.Terminal{In: rt.In, Out: rt.Out, Err: rt.Err, Getenv: rt.Getenv, Confirm: rt.confirm}
	return terminal
}

// latestState reads the state as it is now, beside any session: top looks
// again and again while other runs change it.
func (rt *Runtime) latestState() (*state.State, error) {
	st, err := state.Load(rt.StatePath())
	return st, err
}

// completionState is the state completion offers names from, nil when it
// doesn't load. Completion runs before flags are parsed, so only the
// environment can name the file.
func completionState(getenv func(string) string) *state.State {
	path := getenv("GITSTEAD_STATE")
	if path == "" {
		path = config.DefaultStatePath()
	}
	st, err := state.Load(path)
	if err != nil {
		return nil
	}
	return st
}

// completionConfig is the config completion offers names from, found as
// completionState finds the state.
func completionConfig(ctx context.Context, getenv func(string) string) *config.Config {
	path := getenv("GITSTEAD_CONFIG")
	var opts []config.Option
	if path == "" {
		path, opts = config.DefaultConfigPath(), append(opts, config.WithOptionalFile())
	}
	cfg, err := config.Load(ctx, path, opts...)
	if err != nil {
		return nil
	}
	return cfg
}
