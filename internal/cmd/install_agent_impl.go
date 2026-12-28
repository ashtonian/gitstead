package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os/user"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/schedules"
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
	service, err := rt.schedules(st)
	if err != nil {
		return err
	}

	switch {
	case c.List:
		err = rt.finish(scheduleList(st), listSchedules(rt.Out, st))
		return err
	case c.Uninstall:
		doc, uninstallErr := c.uninstall(ctx, rt, cfg, service)
		uninstallErr = rt.finish(doc, uninstallErr)
		return uninstallErr
	}
	doc, err := c.install(ctx, rt, cfg, service)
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

func (c *InstallAgentCmd) install(ctx context.Context, rt *Runtime, cfg *config.Config, service *schedules.Service) (scheduleJSON, error) {
	doc := scheduleJSON{Name: c.Name, Planned: c.Print, Actions: []string{}}
	s, notes, err := c.schedule(rt)
	if err != nil {
		return doc, err
	}
	sel := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}
	result, err := service.Install(ctx, cfg, s, sel, c.options())
	doc.Kind = string(result.Schedule.Kind)
	doc.Actions = append(doc.Actions, c.printSteps(rt.Out, result.Steps)...)
	if c.Print && len(result.Steps) > 0 {
		printNotes(rt.Out, notes)
		doc.Notes = notes
		return doc, err
	}
	if err != nil {
		return doc, err
	}
	notes = append(notes, result.Notes...)
	printNotes(rt.Out, notes)
	doc.Notes = notes
	fmt.Fprintf(rt.Out, "\ngitstead will sync %s every %s. Check it with `gitstead doctor`; remove it with `gitstead install-agent --uninstall --name %s`.\n",
		describeSelection(s.Sync), s.Every(), s.Name)
	return doc, nil
}

func (c *InstallAgentCmd) options() schedules.Options {
	opts := schedules.Options{DryRun: c.Print, Force: c.Force, Linger: c.Linger}
	return opts
}

// schedule builds the schedule the flags describe, with notes on what the
// scheduled environment won't have.
func (c *InstallAgentCmd) schedule(rt *Runtime) (scheduler.Schedule, []string, error) {
	kind := scheduler.Kind(c.Kind)
	if kind == "" {
		kind = scheduler.DefaultKind()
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
		Name: c.Name, Kind: kind, Interval: c.Interval, Bin: c.Bin,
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

func (c *InstallAgentCmd) uninstall(ctx context.Context, rt *Runtime, cfg *config.Config, service *schedules.Service) (scheduleJSON, error) {
	doc := scheduleJSON{Name: c.Name, Actions: []string{}}
	named := scheduler.Schedule{Name: c.Name, Kind: scheduler.Kind(c.Kind), Daemon: c.Daemon}
	result, err := service.Uninstall(ctx, cfg, named, c.options())
	doc.Kind = string(result.Schedule.Kind)
	doc.Planned = c.Print && len(result.Steps) > 0
	doc.Actions = append(doc.Actions, c.printSteps(rt.Out, result.Steps)...)
	return doc, err
}

// printSteps prints what was done to the machine's schedules, or with --print
// would be, and returns the actions of every step.
func (c *InstallAgentCmd) printSteps(out io.Writer, steps []schedules.Step) []string {
	var actions []string
	for _, step := range steps {
		actions = append(actions, step.Actions...)
		name, kind := step.Schedule.Name, step.Schedule.Kind
		switch {
		case step.Change == schedules.Displaced:
			printActions(out, fmt.Sprintf("remove the %s schedule another tool installed", kind), step.Actions)
		case step.Change == schedules.Moved:
			printActions(out, fmt.Sprintf("remove the %s schedule", kind), step.Actions)
		case step.Change == schedules.Added && c.Print:
			printActions(out, fmt.Sprintf("install plan (%s)", kind), step.Actions)
		case step.Change == schedules.Removed && c.Print:
			printActions(out, fmt.Sprintf("uninstall plan (%s)", kind), step.Actions)
		case step.Err != nil: // the command's error says it
		case step.Change == schedules.Added:
			printActions(out, fmt.Sprintf("Installed schedule %q (%s)", name, kind), step.Actions)
		case step.Change == schedules.Removed:
			printActions(out, fmt.Sprintf("Removed schedule %q (%s)", name, kind), step.Actions)
		}
	}
	return actions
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
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", name, kind, schedules.Recorded(s).Every(), describeSelection(s.Sync), s.Bin)
	}
	err := tw.Flush()
	return err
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
