package cmd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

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

// open returns rt's session with all of it loaded: the same one each time.
// The error is the config's, else the state's. The session comes with it, for
// a command that can carry on without one of the two.
func open(ctx context.Context, rt *Runtime) (*session, error) {
	s := rt.ownSession()
	s.needConfig(ctx, rt)
	s.needState(rt)
	if s.cfgErr != nil {
		return s, s.cfgErr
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

// needConfig loads the config, and the logger and journal it sets up, unless
// that was done.
func (s *session) needConfig(ctx context.Context, rt *Runtime) {
	if s.cfg != nil || s.cfgErr != nil {
		return
	}
	s.cfg, s.cfgErr = rt.configFile().Load(ctx)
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

// configFile is the config file this run works with. Only one that was named
// has to exist.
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

// useConfig makes cfg the session's config, after a use case changed the
// config file.
func (rt *Runtime) useConfig(cfg *config.Config) {
	s := rt.ownSession()
	s.cfg, s.cfgErr = cfg, nil
	s.follow(rt)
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

// needState loads the state, unless that was done.
func (s *session) needState(rt *Runtime) {
	if s.st != nil || s.stErr != nil {
		return
	}
	s.st, s.stErr = state.Load(rt.StatePath())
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
// run of each event under <state dir>/hooks; echo also gets the output.
func (rt *Runtime) hookRunner(cfg *config.Config, st *state.State) hook.Runner {
	logDir := filepath.Join(st.Dir(), "hooks")
	runner := hook.Runner{LogDir: logDir, Timeout: cfg.Hooks.Timeout, Now: rt.Now}
	return runner
}

// planTimeouts are what bounds a plan's actions.
func planTimeouts(cfg *config.Config) reconcile.Timeouts {
	timeouts := reconcile.Timeouts{Clone: cfg.Sync.CloneTimeout, LockWait: cfg.LockTimeout, Inspect: cfg.Sync.InspectTimeout}
	return timeouts
}

// repoPlanner plans the repos cfg tracks.
func (rt *Runtime) repoPlanner(cfg *config.Config, st *state.State) *reconcile.Planner {
	planner := reconcile.NewPlanner(rt.hookRunner(cfg, st), planTimeouts(cfg), cfg.KeepDirs(st.Dir()))
	return planner
}

// converger plans across the repos and workspaces of cfg and st, and applies
// plans. A change is saved to st one at a time under the state lock, so other
// gitstead runs keep working while a plan applies: the caller must not hold
// that lock itself.
func (rt *Runtime) converger(ctx context.Context, cfg *config.Config, st *state.State) *converge.Planner {
	opts := workspace.PlannerOptions{
		Hooks:      rt.hookRunner(cfg, st),
		Timeouts:   planTimeouts(cfg),
		KeepDirs:   cfg.KeepDirs(st.Dir()),
		ArchiveDir: cfg.Backup.ArchiveDir,
		IgnoredFor: cfg.IgnoredFor,
		Now:        rt.Now,
	}
	update := stateUpdater(cfg, st)
	workspaces := workspace.NewPlanner(rt.repoPlanner(cfg, st), st, update, opts)
	planner := converge.NewPlanner(cfg, st, update, workspaces, rt.journal(ctx))
	return planner
}

// workspaces creates the workspaces of cfg and st.
func (rt *Runtime) workspaces(ctx context.Context, cfg *config.Config, st *state.State) *converge.Workspaces {
	workspaces := converge.NewWorkspaces(
		cfg, rt.configFile(), st,
		rt.converger(ctx, cfg, st), rt.hookRunner(cfg, st),
		rt.journal(ctx), rt.Now,
	)
	return workspaces
}

// copies works on the repos and workspace copies of cfg and st.
func (rt *Runtime) copies(ctx context.Context, cfg *config.Config, st *state.State) *copies.Service {
	service := copies.New(cfg, st, rt.journal(ctx), rt.Logger(ctx), rt.Now)
	return service
}

// archives keeps the archives cfg and st catalog.
func (rt *Runtime) archives(ctx context.Context, cfg *config.Config, st *state.State) *archives.Service {
	service := archives.New(cfg, st, rt.journal(ctx), rt.Logger(ctx), rt.Now)
	return service
}

// inventory keeps the repos of cfg and st.
func (rt *Runtime) inventory(ctx context.Context, cfg *config.Config, st *state.State) *inventory.Service {
	service := inventory.New(
		cfg, rt.configFile(), st,
		rt.repoPlanner(cfg, st), rt.converger(ctx, cfg, st),
		rt.archives(ctx, cfg, st), rt.hookRunner(cfg, st),
		rt.journal(ctx), rt.Now,
	)
	return service
}

// mirrors keeps the mirrors of the repos of cfg and st.
func (rt *Runtime) mirrors(ctx context.Context, cfg *config.Config, st *state.State) *mirror.Service {
	service := mirror.New(cfg, st, rt.journal(ctx), rt.Now)
	return service
}

// schedules manages this machine's background schedules, those gitstead
// installed recorded in st.
func (rt *Runtime) schedules(st *state.State) (*schedules.Service, error) {
	backupDir := filepath.Join(filepath.Dir(rt.StatePath()), "backups")
	host, err := schedules.ThisMachine(backupDir, rt.Now)
	if err != nil {
		return nil, err
	}
	service := schedules.New(host, st, rt.Now)
	return service, nil
}

// health checks what cfg and st describe on this machine.
func (rt *Runtime) health(ctx context.Context, cfg *config.Config, st *state.State) *health.Service {
	machine := func() (*schedules.Service, error) {
		service, err := rt.schedules(st)
		return service, err
	}
	login := health.Login{
		Home:        rt.home(),
		User:        rt.Getenv("USER"),
		Logname:     rt.Getenv("LOGNAME"),
		SSHAuthSock: rt.Getenv("SSH_AUTH_SOCK"),
	}
	service := health.New(cfg, rt.configFile(), st, machine, rt.archives(ctx, cfg, st), login, rt.Now)
	return service
}

// requests works with the requests of the workspaces of cfg and st.
func (rt *Runtime) requests(ctx context.Context, cfg *config.Config, st *state.State) *requests.Service {
	service := requests.New(cfg, st, rt.journal(ctx), rt.Now)
	return service
}

// retirement takes away copies of the workspaces of cfg and st.
func (rt *Runtime) retirement(ctx context.Context, cfg *config.Config, st *state.State) *retirement.Service {
	service := retirement.New(cfg, st, rt.copies(ctx, cfg, st), rt.journal(ctx), rt.Logger(ctx), rt.Now)
	return service
}

// claims gives out replicas of the workspaces of cfg and st.
func (rt *Runtime) claims(ctx context.Context, cfg *config.Config, st *state.State) *claims.Service {
	service := claims.New(
		cfg, rt.configFile(), st,
		rt.copies(ctx, cfg, st), rt.converger(ctx, cfg, st), rt.workspaces(ctx, cfg, st), rt.retirement(ctx, cfg, st),
		rt.journal(ctx), rt.home(), rt.Now,
	)
	return service
}

// syncs syncs the repos and workspaces of cfg and st.
func (rt *Runtime) syncs(ctx context.Context, cfg *config.Config, st *state.State) *syncrun.Service {
	service := syncrun.New(
		cfg, st,
		rt.inventory(ctx, cfg, st), rt.copies(ctx, cfg, st), rt.archives(ctx, cfg, st),
		rt.claims(ctx, cfg, st), rt.requests(ctx, cfg, st), rt.mirrors(ctx, cfg, st),
		rt.hookRunner(cfg, st), rt.journal(ctx), rt.Logger(ctx), rt.Now,
	)
	return service
}

// runs runs the agents of the workspaces of cfg and st.
func (rt *Runtime) runs(cfg *config.Config, st *state.State) *runs.Service {
	service := runs.New(cfg, st, rt.Now)
	return service
}

// fleets opens the fleets and workspaces of cfg and st.
func (rt *Runtime) fleets(ctx context.Context, cfg *config.Config, st *state.State) *fleet.Service {
	files := fleet.Files{Config: rt.Config, State: rt.State}
	service := fleet.New(
		cfg, st, files,
		rt.converger(ctx, cfg, st), rt.runs(cfg, st), rt.journal(ctx),
		rt.terminal(), rt.Now,
	)
	return service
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
