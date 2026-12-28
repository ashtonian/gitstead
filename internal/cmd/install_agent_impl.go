package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/state"
)

// InstallAgentCmd installs, lists or removes background syncs using the
// host's scheduler: launchd (macOS), a systemd user timer (Linux), or cron.
type InstallAgentCmd struct {
	Name      string        `help:"Schedule name; install several to sync different repos at different intervals." default:"default"`
	Interval  time.Duration `help:"How often to run sync; must divide an hour or a day." default:"15m"`
	Repos     string        `help:"Sync only repos matching this glob." default:"" predictor:"repo"`
	Tag       string        `help:"Sync only repos with this tag." default:"" predictor:"tag"`
	Set       string        `help:"Sync only this named set (from config 'sets:')." default:"" predictor:"set"`
	Kind      string        `help:"Backend: launchd, systemd, or cron (default: per-OS)." default:"" enum:",launchd,systemd,cron"`
	Bin       string        `help:"gitstead binary the schedule runs (default: the gitstead on PATH)." default:"" type:"path"`
	Daemon    bool          `help:"macOS: install a LaunchDaemon that runs as you, so sync runs when nobody is logged in (uses sudo)."`
	Linger    bool          `help:"Linux: enable lingering, so the timer runs while you are logged out (loginctl enable-linger)."`
	Log       string        `help:"Log file for sync output (launchd, cron; systemd logs to the journal); default $XDG_DATA_HOME/gitstead/gitstead.log (~/.local/share/gitstead/gitstead.log)." type:"path"`
	List      bool          `help:"List installed schedules."`
	Uninstall bool          `help:"Remove the named schedule instead of installing it."`
	Print     bool          `help:"Print the planned actions and unit files without applying them."`
	Force     bool          `help:"Replace, or with --uninstall remove, a schedule of this name another tool installed (a dotfiles repo, home-manager); without it install-agent leaves one alone."`
}

func (c *InstallAgentCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	if c.Name == "" {
		c.Name = scheduler.DefaultName
	}
	host, err := newHost(rt)
	if err != nil {
		return err
	}

	switch {
	case c.List:
		err = rt.finish(scheduleList(st), listSchedules(rt.Out, st))
		return err
	case c.Uninstall:
		doc, err := c.uninstall(ctx, rt.Out, rt.home(), cfg, st, host)
		err = rt.finish(doc, err)
		return err
	}
	doc, err := c.install(ctx, rt, cfg, st, host)
	err = rt.finish(doc, err)
	return err
}

// scheduleJSON is what install-agent did, or with --print would do: the
// steps on this machine, and what the schedule's environment will lack.
type scheduleJSON struct {
	Name    string   `json:"name"`
	Kind    string   `json:"kind"`
	Planned bool     `json:"planned,omitempty"` // --print: nothing was done
	Actions []string `json:"actions"`
	Notes   []string `json:"notes,omitempty"`
}

// scheduleList is the recorded schedules, by name.
func scheduleList(st *state.State) []*state.ScheduleState {
	out := []*state.ScheduleState{}
	for _, name := range slices.Sorted(maps.Keys(st.Schedules)) {
		out = append(out, st.Schedules[name])
	}
	return out
}

func (c *InstallAgentCmd) install(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, host scheduler.Host) (scheduleJSON, error) {
	doc := scheduleJSON{Name: c.Name, Planned: c.Print, Actions: []string{}}
	_, err := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}.Predicate(cfg)
	if err != nil {
		return doc, err
	}
	s, notes, err := c.schedule(rt)
	if err != nil {
		return doc, err
	}
	doc.Kind = string(s.Kind)
	err = s.Validate()
	if err != nil {
		return doc, err
	}

	// Another tool's schedule of this name is left alone, or with --force
	// replaced: removed first unless this install writes over it.
	others, err := unmanagedSchedules(host, st, s.Name)
	if err != nil {
		err = fmt.Errorf("looking for another tool's schedule %q: %w", s.Name, err)
		return doc, err
	}
	if len(others) > 0 && !c.Force {
		err = &unmanagedError{defs: others, where: definitionsWhere(others, rt.home()), force: "replaces"}
		return doc, err
	}
	for _, other := range others {
		if other.Kind == s.Kind && other.Daemon == s.Daemon {
			continue
		}
		actions, err := host.Uninstall(scheduler.Schedule{Name: other.Name, Kind: other.Kind, Daemon: other.Daemon}, c.Print)
		printActions(rt.Out, "remove the "+string(other.Kind)+" schedule another tool installed", actions)
		doc.Actions = append(doc.Actions, actions...)
		if err != nil {
			err = fmt.Errorf("removing another tool's %s schedule %q: %w", other.Kind, other.Name, err)
			return doc, err
		}
	}

	// Moving a schedule to another backend removes it from the old one.
	old := st.Schedules[s.Name]
	if old != nil && (scheduler.Kind(old.Kind) != s.Kind || old.Daemon != s.Daemon) {
		actions, err := host.Uninstall(scheduleOf(old), c.Print)
		printActions(rt.Out, "remove the "+old.Kind+" schedule", actions)
		doc.Actions = append(doc.Actions, actions...)
		if err != nil {
			err = fmt.Errorf("removing the %s schedule %q: %w", old.Kind, old.Name, err)
			return doc, err
		}
	}
	actions, err := host.Install(s, c.Print)
	doc.Actions = append(doc.Actions, actions...)
	if c.Print {
		printActions(rt.Out, fmt.Sprintf("install plan (%s)", s.Kind), actions)
		printNotes(rt.Out, notes)
		doc.Notes = notes
		return doc, err
	}
	if err != nil {
		err = fmt.Errorf("installing the %s schedule %q: %w", s.Kind, s.Name, err)
		return doc, err
	}
	printActions(rt.Out, fmt.Sprintf("Installed schedule %q (%s)", s.Name, s.Kind), actions)

	err = st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
		st.Schedules[s.Name] = recordOf(s, rt.Now())
		return nil
	})
	if err != nil {
		err = fmt.Errorf("recording the schedule: %w", err)
		return doc, err
	}

	notes = append(notes, c.afterInstall(s, host)...)
	printNotes(rt.Out, notes)
	doc.Notes = notes
	fmt.Fprintf(rt.Out, "\ngitstead will sync %s every %s. Check it with `gitstead doctor`; remove it with `gitstead install-agent --uninstall --name %s`.\n",
		describeSelection(s.Sync), s.Every(), s.Name)
	return doc, nil
}

// schedule builds the schedule the flags describe, with notes on what the
// scheduled environment won't have.
func (c *InstallAgentCmd) schedule(rt *Runtime) (scheduler.Schedule, []string, error) {
	kind := scheduler.Kind(c.Kind)
	if kind == "" {
		kind = scheduler.DefaultKind()
	}
	bin := c.Bin
	if bin == "" {
		exe, err := os.Executable()
		if err != nil {
			err = fmt.Errorf("finding the gitstead binary: %w", err)
			return scheduler.Schedule{}, nil, err
		}
		bin, err = scheduler.StableBinary(exe, exec.LookPath, scheduler.SameFile)
		if err != nil {
			return scheduler.Schedule{}, nil, err
		}
	}
	env, notes := scheduler.CaptureEnv(rt.Getenv)
	var global []string
	if rt.Config != "" {
		global = append(global, "--config", config.ExpandHome(rt.Config))
	}
	if rt.State != "" {
		global = append(global, "--state", config.ExpandHome(rt.State))
	}
	var sync []string
	for _, f := range []struct{ flag, value string }{{"--repos", c.Repos}, {"--tag", c.Tag}, {"--set", c.Set}} {
		if f.value != "" {
			sync = append(sync, f.flag, f.value)
		}
	}
	s := scheduler.Schedule{
		Name: c.Name, Kind: kind, Interval: c.Interval, Bin: bin,
		Global: global, Sync: sync, Env: env, LogPath: c.logPath(), Daemon: c.Daemon,
	}
	if c.Daemon {
		u, err := user.Current()
		if err != nil {
			return s, nil, err
		}
		s.User, s.Home = u.Username, u.HomeDir
		notes = append(notes, "a daemon runs before anyone logs in, when the login keychain is locked: "+
			"a token_command that reads the keychain (gh auth token) fails then; read the token from a file instead")
	}
	return s, notes, nil
}

// afterInstall makes or suggests what lets the schedule run without a login.
func (c *InstallAgentCmd) afterInstall(s scheduler.Schedule, host scheduler.Host) []string {
	switch {
	case s.Kind == scheduler.Systemd:
		u, err := user.Current()
		if err != nil {
			return nil
		}
		lingering, err := host.Lingering(u.Username)
		switch {
		case err != nil:
			notes := []string{fmt.Sprintf("couldn't check lingering (%v); without it the timer stops when you log out", err)}
			return notes
		case lingering:
			return nil
		case c.Linger:
			err = host.EnableLingering(u.Username)
			if err != nil {
				notes := []string{fmt.Sprintf("enabling lingering failed (%v); run `loginctl enable-linger %s` (may need sudo)", err, u.Username)}
				return notes
			}
			notes := []string{"enabled lingering: the timer runs while you are logged out"}
			return notes
		default:
			notes := []string{"the timer stops when you log out; re-run with --linger (loginctl enable-linger) to keep it running"}
			return notes
		}
	case s.Kind == scheduler.Launchd && !s.Daemon:
		notes := []string{"a LaunchAgent runs only while you are logged in to the Mac; for a machine nobody logs in to, re-run with --daemon"}
		return notes
	}
	return nil
}

func (c *InstallAgentCmd) uninstall(ctx context.Context, out io.Writer, home string, cfg *config.Config, st *state.State, host scheduler.Host) (scheduleJSON, error) {
	s := scheduler.Schedule{Name: c.Name, Kind: scheduler.Kind(c.Kind), Daemon: c.Daemon}
	rec := st.Schedules[c.Name]
	if rec != nil {
		s = scheduleOf(rec)
	} else if s.Kind == "" {
		s.Kind = scheduler.DefaultKind()
	}
	if !c.Force {
		others, err := unmanagedSchedules(host, st, s.Name)
		if err != nil {
			doc := scheduleJSON{Name: s.Name, Kind: string(s.Kind), Actions: []string{}}
			err = fmt.Errorf("looking for another tool's schedule %q: %w", s.Name, err)
			return doc, err
		}
		others = slices.DeleteFunc(others, func(d scheduler.Definition) bool {
			moved := d.Kind != s.Kind || d.Daemon != s.Daemon
			return moved
		})
		if len(others) > 0 {
			doc := scheduleJSON{Name: s.Name, Kind: string(s.Kind), Actions: []string{}}
			err = &unmanagedError{defs: others, where: definitionsWhere(others, home), force: "removes"}
			return doc, err
		}
	}
	actions, err := host.Uninstall(s, c.Print)
	doc := scheduleJSON{Name: s.Name, Kind: string(s.Kind), Planned: c.Print, Actions: append([]string{}, actions...)}
	if c.Print {
		printActions(out, fmt.Sprintf("uninstall plan (%s)", s.Kind), actions)
		return doc, err
	}
	if err != nil {
		err = fmt.Errorf("removing the %s schedule %q: %w", s.Kind, s.Name, err)
		return doc, err
	}
	printActions(out, fmt.Sprintf("Removed schedule %q (%s)", s.Name, s.Kind), actions)
	err = st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
		delete(st.Schedules, c.Name)
		return nil
	})
	return doc, err
}

// unmanagedSchedules are the schedules defined on this machine under
// gitstead's naming that state has no record of gitstead installing: another
// tool's, such as a dotfiles repo's or home-manager's. A name keeps only that
// schedule's; "" keeps all.
func unmanagedSchedules(host scheduler.Host, st *state.State, name string) ([]scheduler.Definition, error) {
	defs, err := host.Definitions()
	defs = slices.DeleteFunc(defs, func(d scheduler.Definition) bool {
		rec := st.Schedules[d.Name]
		ours := rec != nil && scheduler.Kind(rec.Kind) == d.Kind && rec.Daemon == d.Daemon
		skip := ours || name != "" && d.Name != name
		return skip
	})
	return defs, err
}

// unmanagedHere is unmanagedSchedules on this machine.
func unmanagedHere(rt *Runtime, st *state.State, name string) ([]scheduler.Definition, error) {
	host, err := newHost(rt)
	if err != nil {
		return nil, err
	}
	others, err := unmanagedSchedules(host, st, name)
	return others, err
}

// definitionsWhere is where the definitions are, for a message.
func definitionsWhere(defs []scheduler.Definition, home string) string {
	var where []string
	for _, d := range defs {
		for _, w := range d.Where {
			where = append(where, human.Tildify(w, home))
		}
	}
	joined := strings.Join(where, ", ")
	return joined
}

// unmanagedError is a schedule install-agent leaves alone: another tool
// installed one of the name, and manages it.
type unmanagedError struct {
	defs  []scheduler.Definition // one schedule's
	where string                 // where they are, for the message
	force string                 // what --force does to it
}

func (e *unmanagedError) Error() string {
	note := fmt.Sprintf("background sync %s is installed by another tool (%s), which manages it: gitstead has no record of installing it, so it leaves it alone; --force %s it",
		e.defs[0].Job(), e.where, e.force)
	return note
}

func listSchedules(out io.Writer, st *state.State) error {
	if len(st.Schedules) == 0 {
		fmt.Fprintln(out, "No schedules installed. Add one with `gitstead install-agent`.")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tKIND\tEVERY\tSYNCS\tBINARY")
	for _, name := range slices.Sorted(maps.Keys(st.Schedules)) {
		s := st.Schedules[name]
		kind := s.Kind
		if s.Daemon {
			kind += " (daemon)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", name, kind, scheduleOf(s).Every(), describeSelection(s.Sync), s.Bin)
	}
	err := tw.Flush()
	return err
}

// newHost is the scheduler host for this machine and state file.
func newHost(rt *Runtime) (scheduler.Host, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return scheduler.Host{}, err
	}
	host := scheduler.Host{
		Home:      home,
		UID:       os.Getuid(),
		Run:       runScheduler,
		BackupDir: filepath.Join(filepath.Dir(rt.StatePath()), "backups"),
	}
	return host, nil
}

// runScheduler runs a scheduler tool (launchctl, systemctl, crontab, sudo).
// sudo asks for a password on the terminal itself.
func runScheduler(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) || stderr.Len() > 0 {
			err = fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
			return out, err
		}
		err = fmt.Errorf("%s: %w", name, err)
		return out, err
	}
	return out, nil
}

func scheduleOf(r *state.ScheduleState) scheduler.Schedule {
	s := scheduler.Schedule{
		Name: r.Name, Kind: scheduler.Kind(r.Kind), Daemon: r.Daemon, Interval: r.Interval, Bin: r.Bin,
		Global: r.Global, Sync: r.Sync, Env: r.Env, LogPath: r.LogPath,
	}
	if r.Daemon {
		u, err := user.Current()
		if err == nil {
			s.User, s.Home = u.Username, u.HomeDir
		}
	}
	return s
}

func recordOf(s scheduler.Schedule, now time.Time) *state.ScheduleState {
	record := &state.ScheduleState{
		Name: s.Name, Kind: string(s.Kind), Daemon: s.Daemon, Interval: s.Interval, Bin: s.Bin,
		Global: s.Global, Sync: s.Sync, Env: s.Env, LogPath: s.LogPath, Installed: now,
	}
	return record
}

func describeSelection(sync []string) string {
	if len(sync) == 0 {
		return "all repos"
	}
	joined := strings.Join(sync, " ")
	return joined
}

func printActions(out io.Writer, title string, actions []string) {
	fmt.Fprintf(out, "%s:\n", title)
	for _, a := range actions {
		fmt.Fprintf(out, "  - %s\n", a)
	}
}

func printNotes(out io.Writer, notes []string) {
	for _, n := range notes {
		fmt.Fprintf(out, "Note: %s\n", n)
	}
}

// logPath is where the schedule's output goes: --log, else gitstead.log in
// the data directory.
func (c *InstallAgentCmd) logPath() string {
	if c.Log == "" {
		path := config.DefaultScheduleLogPath()
		return path
	}
	path := config.ExpandHome(c.Log)
	return path
}
