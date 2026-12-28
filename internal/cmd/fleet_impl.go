package cmd

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/launch"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/shellutil"
	"github.com/ashtonian/gitstead/internal/state"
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

// opening is one part of a fleet being opened: its plan, and the launcher
// that opens it.
type opening struct {
	group    string
	plan     launch.Plan
	launcher launch.Launcher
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
	parts, err := fleetParts(f, c.Group)
	if err != nil {
		return err
	}
	if f.Host == "" && !c.NoEnsure && !c.Print {
		var names []string
		for _, part := range parts {
			names = append(names, part.Workspaces...)
		}
		err = ensureFleet(ctx, rt, cfg, st, names)
		if err != nil {
			return err
		}
	}
	var openings []opening
	for _, part := range parts {
		planned, err := c.plan(ctx, rt, cfg, st, f, part)
		if err != nil {
			return err
		}
		l, err := launch.New(cmp.Or(c.Launcher, part.Launcher), cfg.Launchers, launch.ProcessEnv(rt.Getenv, rt.In, rt.Out, rt.Err, rt.confirm))
		if err != nil {
			return err
		}
		openings = append(openings, opening{group: part.Name, plan: planned, launcher: l})
	}
	if c.Print {
		err = printOpenings(ctx, rt, openings)
		return err
	}
	err = c.open(ctx, rt, cfg, st, f, openings)
	return err
}

// plan is the launch plan of part of fleet f: made here, or by gitstead on
// the fleet's host.
func (c *FleetOpenCmd) plan(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, f *config.Fleet, part config.FleetGroup) (launch.Plan, error) {
	agent := cmp.Or(c.Agent, part.Agent)
	if f.Host == "" {
		planned, err := fleetPlan(ctx, rt, cfg, st, f.PlanName(part), part.Workspaces, agent, c.Cmd, c.Fresh)
		return planned, err
	}
	// The flags that shape the plan, for the host's gitstead.
	var args []string
	if part.Name != "" {
		args = append(args, "--group", part.Name)
	}
	if agent != "" {
		args = append(args, "--agent", agent)
	}
	if c.Cmd != "" {
		args = append(args, "--cmd", c.Cmd)
	}
	if c.Fresh {
		args = append(args, "--fresh")
	}
	planned, err := launch.RemotePlan(ctx, f.Host, f.RemoteCommand, f.Name, args...)
	return planned, err
}

// open opens each part. A tmux launcher attaching takes over this terminal,
// so the parts tmux opens go last, and only the last of them attaches.
func (c *FleetOpenCmd) open(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, f *config.Fleet, openings []opening) error {
	isTmux := func(o opening) bool {
		_, ok := o.launcher.(*launch.Tmux)
		return ok
	}
	ordered := slices.Concat(
		slices.DeleteFunc(slices.Clone(openings), isTmux),
		slices.DeleteFunc(slices.Clone(openings), func(o opening) bool {
			elsewhere := !isTmux(o)
			return elsewhere
		}),
	)
	lastTmux := -1
	for i, o := range ordered {
		if isTmux(o) {
			lastTmux = i
		}
	}
	doc := openedJSON{Fleet: f.Name}
	var errs []error
	for i, o := range ordered {
		// An attach replaces gitstead, so only the last tmux part attaches,
		// and only when every part before it opened: an error is never
		// lost behind it.
		attach := i == lastTmux && len(errs) == 0
		flags := c.launchFlags
		if isTmux(o) && !attach {
			flags.NoAttach = true
		}
		opened, err := openPlan(ctx, rt, cfg, st, o.plan, o.launcher, flags)
		if err != nil {
			err = fmt.Errorf("opening %s with %s: %w", o.plan.Fleet, o.launcher.Name(), err)
			errs = append(errs, err)
			continue
		}
		opened.Group = o.group
		doc.Agents += opened.Agents
		doc.Groups = append(doc.Groups, opened)
	}
	if len(f.Groups) == 0 && len(doc.Groups) == 1 {
		doc.Launcher, doc.Groups = doc.Groups[0].Launcher, nil
	}
	err := rt.finish(doc, errors.Join(errs...))
	return err
}

// fleetParts are the parts of f to open or plan: every one, or the group
// named group.
func fleetParts(f *config.Fleet, group string) ([]config.FleetGroup, error) {
	parts := f.Parts()
	if group == "" {
		return parts, nil
	}
	i := slices.IndexFunc(parts, func(p config.FleetGroup) bool {
		named := p.Name == group
		return named
	})
	if i < 0 {
		var names []string
		for _, p := range parts {
			if p.Name != "" {
				names = append(names, p.Name)
			}
		}
		if len(names) == 0 {
			err := fmt.Errorf("fleet %q has no groups", f.Name)
			return nil, err
		}
		err := fmt.Errorf("fleet %q has no group %q; its groups are %s", f.Name, group, strings.Join(names, ", "))
		return nil, err
	}
	only := parts[i : i+1]
	return only, nil
}

// printOpenings prints what each part's launcher would do, or under --json
// the plans: the one plan of a fleet of one group, else a list.
func printOpenings(ctx context.Context, rt *Runtime, openings []opening) error {
	if rt.JSON {
		if len(openings) == 1 {
			err := rt.Emit(openings[0].plan)
			return err
		}
		plans := make([]launch.Plan, len(openings))
		for i, o := range openings {
			plans[i] = o.plan
		}
		err := rt.Emit(plans)
		return err
	}
	for i, o := range openings {
		if len(openings) > 1 {
			if i > 0 {
				fmt.Fprintln(rt.Out)
			}
			fmt.Fprintf(rt.Out, "# %s, with %s\n", o.plan.Fleet, o.launcher.Name())
		}
		err := printLaunch(ctx, rt.Out, o.launcher, o.plan)
		if err != nil {
			return err
		}
	}
	return nil
}

// ensureFleet makes what is missing of the fleet's workspaces declared in
// config, as `ws ensure` does; moves and removals wait for `gitstead apply`.
func ensureFleet(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, names []string) error {
	scope := workspace.Scope{Only: func(n string) bool {
		named := slices.Contains(names, n)
		return named
	}}
	applied := rt.converger(ctx, cfg, st).Ensure(ctx, scope)
	if applied.Plan.Empty() {
		return nil
	}
	reportApplied(rt, applied, plan.Safe)
	err := changesOutcome(applied)
	return err
}

// fleetPlan plans opening workspaces, after checking every account they
// need signing from can sign without a terminal: an agent that can't would
// stall on its first commit.
func fleetPlan(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, fleet string, names []string, agent, command string, fresh bool) (launch.Plan, error) {
	var copies []state.CopyState
	for _, name := range names {
		ws := st.Workspaces[name]
		if ws != nil {
			for _, r := range ws.Replicas {
				copies = append(copies, r.Copies...)
			}
		}
	}
	err := checkSigning(ctx, cfg, st, copies)
	if err != nil {
		return launch.Plan{}, err
	}
	self, err := selfInvocation(rt)
	if err != nil {
		return launch.Plan{}, err
	}
	planned, err := launch.Build(cfg, st, launch.Request{
		Fleet: fleet, Workspaces: names, Agent: agent, Command: command, Fresh: fresh, Self: self,
	})
	return planned, err
}

// checkSigning makes a test signature for each account with signing.mode
// required that covers a repo copies are of: an agent that can't sign
// without a terminal would stall on its first commit. Every agent launch --
// fleet open, ws open, ws run -- passes through it.
func checkSigning(ctx context.Context, cfg *config.Config, st *state.State, copies []state.CopyState) error {
	tested := map[string]bool{}
	var errs []error
	for _, c := range copies {
		repo := st.Repos[c.Repo]
		if repo == nil {
			continue
		}
		a := cfg.AccountFor(c.Repo, repo.DiscoveredBy)
		if a == nil || a.Signing.Mode != "required" || tested[a.Name] {
			continue
		}
		tested[a.Name] = true
		err := gitops.TestSign(ctx, reconcile.AccountConfig(a))
		if err != nil {
			errs = append(errs, fmt.Errorf("account %q requires signing, but a test signature failed, so agents would stall on their first commit: %w", a.Name, err))
		}
	}
	err := errors.Join(errs...)
	return err
}

// selfInvocation is how a terminal runs this gitstead, with this run's
// config and state.
func selfInvocation(rt *Runtime) (launch.Invocation, error) {
	bin, err := os.Executable()
	if err != nil {
		return launch.Invocation{}, err
	}
	resolved, err := filepath.EvalSymlinks(bin)
	if err == nil {
		bin = resolved
	}
	abs := func(p string) string {
		if p == "" {
			return ""
		}
		p = config.ExpandHome(p)
		a, err := filepath.Abs(p)
		if err == nil {
			return a
		}
		return p
	}
	self := launch.Invocation{Bin: bin, Config: abs(rt.Config), State: abs(rt.State)}
	return self, nil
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

// projectsInUse are the Muxy projects the last open of every fleet but
// fleet recorded -- another fleet's, or another group's of the same one.
func projectsInUse(st *state.State, fleet string) map[string]bool {
	inUse := map[string]bool{}
	for name, fs := range st.Fleets {
		if name == fleet {
			continue
		}
		for _, id := range fs.MuxyProjects {
			inUse[id] = true
		}
	}
	return inUse
}

// openPlan opens plan with launcher l and records what it left. A tmux
// launcher that attaches replaces this process, so nothing after it runs.
func openPlan(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, planned launch.Plan, l launch.Launcher, flags launchFlags) (openedJSON, error) {
	opened := openedJSON{Fleet: planned.Fleet, Launcher: l.Name(), Agents: planned.Agents()}
	if planned.Agents() == 0 {
		err := errors.New("nothing to open: the workspaces have no agents")
		return opened, err
	}
	var muxy *launch.Muxy
	switch l := l.(type) {
	case *launch.Tmux:
		// Under --json stdout isn't a terminal to attach.
		l.NoAttach = flags.NoAttach || rt.JSON
	case *launch.Muxy:
		fs := st.Fleets[planned.Fleet]
		if fs != nil {
			l.Recorded = fs.MuxyProjects
		}
		l.InUse = projectsInUse(st, planned.Fleet)
		muxy = l
	}
	// A tmux attach replaces this process, so record before opening.
	record := func() error {
		err := st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
			fs := &state.FleetState{Name: planned.Fleet, Launcher: l.Name(), Opened: rt.Now()}
			old := st.Fleets[planned.Fleet]
			switch {
			case muxy != nil:
				fs.MuxyProjects = muxy.Projects
			case old != nil:
				fs.MuxyProjects = old.MuxyProjects
			}
			st.Fleets[planned.Fleet] = fs
			return nil
		})
		return err
	}
	rt.journal(ctx).Record(ctx, "fleet_open", planned.Fleet, l.Name())
	if muxy == nil {
		err := record()
		if err != nil {
			return opened, err
		}
		err = l.Open(ctx, planned)
		return opened, err
	}
	err := l.Open(ctx, planned)
	if err != nil {
		if len(muxy.Projects) > 0 {
			_ = record()
		}
		return opened, err
	}
	err = record()
	return opened, err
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
	parts, err := fleetParts(f, c.Group)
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
	for _, part := range parts {
		planned, err := fleetPlan(ctx, rt, cfg, st, f.PlanName(part), part.Workspaces, cmp.Or(c.Agent, part.Agent), c.Cmd, c.Fresh)
		if err != nil {
			return err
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
	for i := range cfg.Fleets {
		doc = append(doc, listFleet(cfg, st, &cfg.Fleets[i]))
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

// listFleet is what fleet ls says of f.
func listFleet(cfg *config.Config, st *state.State, f *config.Fleet) fleetListJSON {
	l := fleetListJSON{Name: f.Name, Workspaces: f.AllWorkspaces(), Host: f.Host}
	for _, part := range f.Parts() {
		launcher := cmp.Or(part.Launcher, cfg.Launchers.Default)
		fs := st.Fleets[f.PlanName(part)]
		if fs != nil && fs.Opened.After(l.Opened) {
			l.Opened, l.OpenedWith = fs.Opened, fs.Launcher
		}
		if part.Name == "" {
			l.Launcher = launcher
			continue
		}
		g := fleetGroupJSON{Name: part.Name, Workspaces: part.Workspaces, Agent: part.Agent, Launcher: launcher}
		if fs != nil {
			g.Opened = fs.Opened
		}
		l.Groups = append(l.Groups, g)
	}
	if f.Host != "" {
		return l
	}
	for _, name := range l.Workspaces {
		for _, ar := range workspace.AgentRuns(st, name) {
			l.Agents++
			if ar.State == workspace.AgentRunning || ar.State == workspace.AgentStopping {
				l.Running++
			}
		}
	}
	return l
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
		err = onHost(rt, f, "fleet", "status", c.Name)
		return err
	}
	if rt.JSON {
		// Each workspace's copies, by workspace.
		doc := map[string][]copyStatusJSON{}
		var errs []error
		for _, name := range f.AllWorkspaces() {
			spec, st, err := operationalSpec(ctx, rt, name)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			runs := workspace.AgentRuns(st, name)
			probeStatuses(ctx, cfg, st, name, runs)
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
		err = onHost(rt, f, args...)
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	doc := []stopJSON{}
	var errs []error
	for _, name := range f.AllWorkspaces() {
		stopped, err := stopAgents(ctx, rt, cfg, st, name, "", "", c.Timeout, c.Kill)
		doc = append(doc, stopped...)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	err = rt.finish(doc, errors.Join(errs...))
	return err
}

// onHost runs gitstead with args on the fleet's host, on this terminal; under
// --json, without one, its JSON passed through as this command's.
func onHost(rt *Runtime, f *config.Fleet, args ...string) error {
	remote := f.RemoteCommand
	if remote == "" {
		remote = "gitstead"
	}
	if rt.JSON {
		args = append(args, "--json")
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellutil.Quote(a)
	}
	sshArgs := []string{"-t", f.Host, remote + " " + strings.Join(quoted, " ")}
	if !rt.JSON {
		cmd := exec.Command("ssh", sshArgs...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = rt.In, rt.Out, rt.Err
		err := cmd.Run()
		return err
	}
	// A terminal would mix the remote's stderr into its JSON.
	var out bytes.Buffer
	cmd := exec.Command("ssh", sshArgs[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = rt.In, &out, rt.Err
	err := cmd.Run()
	if out.Len() == 0 {
		return err // the run concludes with the error as its document
	}
	err = errors.Join(err, rt.relay(out.Bytes(), f.Host))
	return err
}
