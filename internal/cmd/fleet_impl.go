package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/fleet"
	"github.com/ashtonian/gitstead/internal/launch"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/runs"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// FleetCmd groups the fleet subcommands.
type FleetCmd struct {
	Open   FleetOpenCmd   `cmd:"" help:"Open a fleet's agents, side by side, with its launcher."`
	Plan   FleetPlanCmd   `cmd:"" help:"Print a fleet's launch plan: what launchers and plugins get."`
	List   FleetListCmd   `cmd:"" name:"ls" help:"List fleets."`
	Status FleetStatusCmd `cmd:"" help:"Show the agents and copies of a fleet's workspaces."`
	Stop   FleetStopCmd   `cmd:"" help:"End the running agents of a fleet's workspaces."`
}

// launchFlags are what opening a fleet or a workspace takes.
type launchFlags struct {
	Launcher string `help:"Launcher to open it with: tmux, iterm, muxy, auto or a plugin (default: the fleet's, else launchers.default)."`
	Agent    string `help:"Agent profile every agent runs (default: each workspace's)."`
	Cmd      string `help:"A command every agent's terminal runs instead of an agent profile."`
	Fresh    bool   `help:"Start every agent afresh, even when its profile can resume a session."`
	NoAttach bool   `name:"no-attach" help:"tmux: build the session without attaching to it."`
	Print    bool   `help:"Print what the launcher would do (tmux commands, iTerm's AppleScript, else the plan) instead of doing it."`
}

// FleetOpenCmd opens a fleet: each of its groups with its own launcher.
type FleetOpenCmd struct {
	Name     string `arg:"" help:"Fleet name." predictor:"fleet"`
	Group    string `help:"Open only this group of the fleet."`
	NoEnsure bool   `name:"no-ensure" help:"Don't make the fleet's missing workspaces and copies first."`
	launchFlags
}

// options are the flags that say how agents are opened.
func (f launchFlags) options() fleet.Options {
	opts := fleet.Options{Launcher: f.Launcher, Agent: f.Agent, Command: f.Cmd, Fresh: f.Fresh}
	return opts
}

func (c *FleetOpenCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	f := cfg.FindFleet(c.Name)
	if f == nil {
		err = fmt.Errorf("no fleet %q in config", c.Name)
		return err
	}
	parts, err := fleet.Parts(f, c.Group)
	if err != nil {
		return err
	}
	service := rt.fleets(ctx, cfg, st)
	if f.Host == "" && !c.NoEnsure && !c.Print {
		var names []string
		for _, part := range parts {
			names = append(names, part.Workspaces...)
		}
		err = ensureFleet(ctx, rt, service, names)
		if err != nil {
			return err
		}
	}
	openings, err := service.Openings(ctx, f, parts, c.options())
	if err != nil {
		return err
	}
	if c.Print {
		err = printOpenings(ctx, rt, openings)
		return err
	}
	// Under --json stdout isn't a terminal to attach.
	opened, err := service.OpenAll(ctx, openings, c.NoAttach || rt.JSON)
	doc := openedJSON{Fleet: f.Name}
	for _, part := range opened {
		doc.Agents += part.Agents
		doc.Groups = append(doc.Groups, newOpenedJSON(part))
	}
	if len(f.Groups) == 0 && len(doc.Groups) == 1 {
		doc.Launcher, doc.Groups = doc.Groups[0].Launcher, nil
	}
	err = rt.finish(doc, err)
	return err
}

// printOpenings prints what each part's launcher would do, or under --json
// the plans: the one plan of a fleet of one group, else a list.
func printOpenings(ctx context.Context, rt *Runtime, openings []fleet.Opening) error {
	if rt.JSON {
		if len(openings) == 1 {
			err := rt.Emit(openings[0].Plan)
			return err
		}
		plans := make([]launch.Plan, len(openings))
		for i, o := range openings {
			plans[i] = o.Plan
		}
		err := rt.Emit(plans)
		return err
	}
	for i, o := range openings {
		if len(openings) > 1 {
			if i > 0 {
				fmt.Fprintln(rt.Out)
			}
			fmt.Fprintf(rt.Out, "# %s, with %s\n", o.Plan.Fleet, o.Launcher.Name())
		}
		err := printLaunch(ctx, rt.Out, o.Launcher, o.Plan)
		if err != nil {
			return err
		}
	}
	return nil
}

// ensureFleet makes what is missing of the named workspaces before they are
// opened, and prints each change.
func ensureFleet(ctx context.Context, rt *Runtime, service *fleet.Service, names []string) error {
	applied := service.Ensure(ctx, names)
	if applied.Plan.Empty() {
		return nil
	}
	reportApplied(rt, applied, plan.Safe)
	err := changesOutcome(applied)
	return err
}

// openedJSON is what opening a fleet, or a part of one, did.
type openedJSON struct {
	Fleet    string `json:"fleet"`
	Group    string `json:"group,omitempty"`
	Launcher string `json:"launcher,omitempty"`
	Agents   int    `json:"agents"`
	// Groups are what opening each group of a fleet of several did.
	Groups []openedJSON `json:"groups,omitempty"`
}

func newOpenedJSON(opened fleet.Opened) openedJSON {
	doc := openedJSON{Fleet: opened.Fleet, Group: opened.Group, Launcher: opened.Launcher, Agents: opened.Agents}
	return doc
}

// printer is a launcher that can say what it would do: the script that opens
// the plan.
type printer interface {
	Print(ctx context.Context, p launch.Plan) (string, error)
}

var (
	_ printer = (*launch.Tmux)(nil)
	_ printer = (*launch.ITerm)(nil)
)

// printLaunch prints what the launcher would do.
func printLaunch(ctx context.Context, out io.Writer, l launch.Launcher, planned launch.Plan) error {
	p, ok := l.(printer)
	if ok {
		steps, err := p.Print(ctx, planned)
		if err != nil {
			return err
		}
		fmt.Fprint(out, steps)
		return nil
	}
	err := printIndentedJSON(out, planned)
	return err
}

// FleetPlanCmd prints a fleet's launch plans: one per group. Under --json
// it prints one plan, what a launcher plugin or a fleet on another host
// reads: a fleet of several groups names one with --group.
type FleetPlanCmd struct {
	Name  string `arg:"" help:"Fleet name." predictor:"fleet"`
	Group string `help:"Plan only this group of the fleet; under --json, required for a fleet of several."`
	Agent string `help:"Agent profile every agent runs (default: each group's, else each workspace's)."`
	Cmd   string `help:"A command every agent's terminal runs instead of an agent profile."`
	Fresh bool   `help:"Start every agent afresh."`
}

func (c *FleetPlanCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	f := cfg.FindFleet(c.Name)
	if f == nil {
		err = fmt.Errorf("no fleet %q in config", c.Name)
		return err
	}
	parts, err := fleet.Parts(f, c.Group)
	if err != nil {
		return err
	}
	if rt.JSON && len(parts) > 1 {
		err = fmt.Errorf("fleet %q has %d groups: --json plans one, named with --group", c.Name, len(parts))
		return err
	}
	tw := tabwriter.NewWriter(rt.Out, 0, 0, 2, ' ', 0)
	grouped := len(f.Groups) > 0
	if grouped {
		fmt.Fprint(tw, "GROUP\t")
	}
	fmt.Fprintln(tw, "WORKSPACE\tAGENT\tSTATE\tPROFILE\tDIR")
	service := rt.fleets(ctx, cfg, st)
	opts := fleet.Options{Agent: c.Agent, Command: c.Cmd, Fresh: c.Fresh}
	for _, part := range parts {
		planned, planErr := service.Plan(ctx, f, part, opts)
		if planErr != nil {
			return planErr
		}
		if rt.JSON {
			err = rt.Emit(planned)
			return err
		}
		for _, ws := range planned.Workspaces {
			for _, a := range ws.Agents {
				if grouped {
					fmt.Fprintf(tw, "%s\t", part.Name)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", ws.Name, a.Name, a.State, cmp.Or(a.Profile, "-"), rt.tildify(a.Dir))
			}
		}
	}
	err = tw.Flush()
	return err
}

// FleetListCmd lists fleets.
type FleetListCmd struct{}

func (c *FleetListCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	doc := []fleetListJSON{}
	for _, listed := range rt.fleets(ctx, cfg, st).List() {
		doc = append(doc, newFleetListJSON(listed))
	}
	if rt.JSON {
		err = rt.Emit(doc)
		return err
	}
	if len(doc) == 0 {
		fmt.Fprintln(rt.Out, "No fleets. Declare one under fleets: in config.")
		return nil
	}
	tw := tabwriter.NewWriter(rt.Out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FLEET\tWORKSPACES\tLAUNCHER\tHOST\tRUNNING\tLAST OPENED")
	for _, l := range doc {
		running := "-"
		if l.Host == "" {
			running = fmt.Sprintf("%d/%d", l.Running, l.Agents)
		}
		opened := "-"
		if !l.Opened.IsZero() {
			opened = l.Opened.Local().Format(time.DateTime) + " (" + l.OpenedWith + ")"
		}
		launchers := l.Launcher
		if len(l.Groups) > 0 {
			var each []string
			for _, g := range l.Groups {
				each = append(each, g.Name+":"+g.Launcher)
			}
			launchers = strings.Join(each, ",")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", l.Name, strings.Join(l.Workspaces, ","), launchers, cmp.Or(l.Host, "-"), running, opened)
	}
	err = tw.Flush()
	return err
}

// fleetListJSON is a fleet as fleet ls lists it.
type fleetListJSON struct {
	Name string `json:"name"`
	// Workspaces are every group's, each once.
	Workspaces []string `json:"workspaces"`
	// Launcher is a fleet of one group's; a fleet of groups has one in each.
	Launcher string           `json:"launcher,omitempty"`
	Groups   []fleetGroupJSON `json:"groups,omitempty"`
	Host     string           `json:"host,omitempty"`
	Running  int              `json:"running"`
	Agents   int              `json:"agents"`
	// Opened is when a part of it was last opened, and OpenedWith with
	// what launcher.
	Opened     time.Time `json:"opened,omitzero"`
	OpenedWith string    `json:"opened_with,omitempty"`
}

// fleetGroupJSON is a group of a fleet, as fleet ls lists it.
type fleetGroupJSON struct {
	Name       string    `json:"name"`
	Workspaces []string  `json:"workspaces"`
	Agent      string    `json:"agent,omitempty"`
	Launcher   string    `json:"launcher"`
	Opened     time.Time `json:"opened,omitzero"`
}

func newFleetListJSON(l fleet.Listed) fleetListJSON {
	doc := fleetListJSON{
		Name: l.Name, Workspaces: l.Workspaces, Launcher: l.Launcher, Host: l.Host,
		Running: l.Running, Agents: l.Agents, Opened: l.Opened, OpenedWith: l.OpenedWith,
	}
	for _, g := range l.Groups {
		doc.Groups = append(doc.Groups, fleetGroupJSON(g))
	}
	return doc
}

// FleetStatusCmd shows a fleet's agents and copies.
type FleetStatusCmd struct {
	Name string `arg:"" help:"Fleet name." predictor:"fleet"`
}

func (c *FleetStatusCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	f := cfg.FindFleet(c.Name)
	if f == nil {
		err = fmt.Errorf("no fleet %q in config", c.Name)
		return err
	}
	if f.Host != "" {
		err = onHost(ctx, rt, f, "fleet", "status", c.Name)
		return err
	}
	if rt.JSON {
		// Each workspace's copies, by workspace.
		doc := map[string][]copyStatusJSON{}
		var errs []error
		for _, name := range f.AllWorkspaces() {
			spec, st, specErr := operationalSpec(ctx, rt, name)
			if specErr != nil {
				errs = append(errs, specErr)
				continue
			}
			runs := workspace.AgentRuns(st, name)
			rt.runs(cfg, st).Probe(ctx, name, runs)
			doc[name] = statusViews(spec, st, workspace.Health(ctx, spec, spec.Targets()), runs, nil)
		}
		err = rt.finish(doc, errors.Join(errs...))
		return err
	}
	for i, name := range f.AllWorkspaces() {
		if i > 0 {
			fmt.Fprintln(rt.Out)
		}
		fmt.Fprintf(rt.Out, "== %s\n", name)
		err = (&WSStatusCmd{Name: name}).Run(ctx, rt)
		if err != nil {
			fmt.Fprintf(rt.Err, "  %v\n", err)
		}
	}
	return nil
}

// FleetStopCmd ends a fleet's running agents.
type FleetStopCmd struct {
	Name    string        `arg:"" help:"Fleet name." predictor:"fleet"`
	Timeout time.Duration `help:"How long to wait for each run to end." default:"30s"`
	Kill    bool          `help:"Kill a run, and everything it started, that hasn't ended by the timeout."`
}

func (c *FleetStopCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	f := cfg.FindFleet(c.Name)
	if f == nil {
		err = fmt.Errorf("no fleet %q in config", c.Name)
		return err
	}
	if f.Host != "" {
		args := []string{"fleet", "stop", c.Name, "--timeout", c.Timeout.String()}
		if c.Kill {
			args = append(args, "--kill")
		}
		err = onHost(ctx, rt, f, args...)
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	stopped := &fleetStopReporter{runReporter: runReporter{rt}, doc: []stopJSON{}}
	opts := runs.StopOptions{Timeout: c.Timeout, Kill: c.Kill}
	rt.fleets(ctx, cfg, st).Stop(ctx, f, opts, stopped)
	err = rt.finish(stopped.doc, errors.Join(stopped.errs...))
	return err
}

// fleetStopReporter prints how each run of a fleet ended, and collects what
// stopping each workspace came to.
type fleetStopReporter struct {
	runReporter
	doc  []stopJSON
	errs []error
}

func (r *fleetStopReporter) WorkspaceStopped(name string, stopped []runs.StoppedRun, err error) {
	doc, err := (&WSStopCmd{Name: name}).conclude(r.rt, stopped, err)
	r.doc = append(r.doc, doc...)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("%s: %w", name, err))
	}
}

// onHost runs gitstead with args on the fleet's host, on this terminal; under
// --json, without one, its JSON passed through as this command's.
func onHost(ctx context.Context, rt *Runtime, f *config.Fleet, args ...string) error {
	host := fleet.NewHost(f, rt.terminal())
	if !rt.JSON {
		err := host.Run(ctx, args...)
		return err
	}
	doc, err := host.Document(ctx, args...)
	if len(doc) == 0 {
		return err // the run concludes with the error as its document
	}
	err = errors.Join(err, rt.relay(doc, f.Host))
	return err
}
