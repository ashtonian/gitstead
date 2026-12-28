package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/ctxutil"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// WSStatusCmd shows the status of a workspace's copies.
type WSStatusCmd struct {
	Name     string `arg:"" help:"Workspace name." predictor:"workspace"`
	Requests bool   `help:"Ask the forges where the copies' pull and merge requests stand, instead of showing what the last sync read."`
	Idle     bool   `help:"Say of each agent no run or claim is in whether its replica is free or holds work, and when a claim may reclaim it. Slower: it reads those replicas as a claim does."`
}

func (c *WSStatusCmd) Run(ctx context.Context, rt *Runtime) error {
	spec, st, err := operationalSpec(ctx, rt, c.Name)
	if err != nil {
		return err
	}
	hs := workspace.Health(ctx, spec, spec.Targets())
	runs := workspace.AgentRuns(st, c.Name)
	var idle map[string]idleView
	if c.Idle {
		idle = inspectIdle(ctx, spec, st, runs)
	}
	cfg, err := rt.LoadConfig(ctx)
	if err == nil {
		probeStatuses(ctx, cfg, st, c.Name, runs)
	}
	if c.Requests {
		if err != nil {
			return err
		}
		read, requestsErr := refreshRequests(ctx, rt, cfg, st, publishedCopies(cfg, st, st.Workspaces[c.Name]))
		if requestsErr != nil {
			return requestsErr
		}
		for _, r := range read {
			if r.err != nil {
				fmt.Fprintf(rt.Err, "  %s: reading %s: %v\n", r.label, r.url, r.err)
			}
		}
	}
	if rt.JSON {
		views := statusViews(spec, st, hs, runs, idle)
		err = rt.Emit(views)
		return err
	}
	printAgents(rt.Out, st, c.Name, runs, idle, rt.Now())
	tw := tabwriter.NewWriter(rt.Out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "COPY\tBRANCH\tSTATE\tUPSTREAM\tAHEAD/BEHIND\tNOTES")
	for _, h := range hs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d/%d\t%s\n",
			shortLabel(spec, h.Located, rt.home()), cmp.Or(h.Branch, "-"), h.State(), cmp.Or(h.Upstream, "-"),
			h.Ahead, h.Behind, strings.Join(h.Remarks(), "; "))
	}
	tw.Flush()
	noun := human.Plural(len(hs), "copy", "copies")
	flagged := workspace.Flagged(hs)
	switch {
	case flagged > 0:
		fmt.Fprintf(rt.Out, "\n%s: %d of %d copies need attention\n", c.Name, flagged, len(hs))
	case workspace.OK(hs):
		fmt.Fprintf(rt.Out, "\n%s: %d %s, all up to date\n", c.Name, len(hs), noun)
	default:
		// Work in a copy puts it on its own branch, or behind: nothing to act on.
		fmt.Fprintf(rt.Out, "\n%s: %d %s, none needs attention\n", c.Name, len(hs), noun)
	}
	return nil
}

// WSOverviewCmd shows copy health across every workspace: who is dirty,
// ahead, stuck or done.
type WSOverviewCmd struct{}

func (c *WSOverviewCmd) Run(ctx context.Context, rt *Runtime) error {
	// The workspaces there are show without a config that loads.
	s, _ := open(ctx, rt)
	if s.st == nil {
		return s.stErr
	}
	cfg, st := s.cfg, s.st
	if len(st.Workspaces) == 0 && !rt.JSON {
		fmt.Fprintln(rt.Out, "No workspaces created. See 'gitstead ws create --help'.")
		return nil
	}
	type row struct {
		spec *workspace.Spec
		h    workspace.CopyHealth
		runs map[string]workspace.AgentRun
	}
	var rows []row
	for _, n := range slices.Sorted(maps.Keys(st.Workspaces)) {
		spec := workspace.FromState(cfg, st, st.Workspaces[n])
		runs := workspace.AgentRuns(st, n)
		probeStatuses(ctx, cfg, st, n, runs)
		for _, h := range workspace.Health(ctx, spec, spec.Targets()) {
			rows = append(rows, row{spec, h, runs})
		}
	}
	if rt.JSON {
		views := make([]copyStatusJSON, 0, len(rows))
		for _, r := range rows {
			v := healthView(r.spec, r.h)
			v.addRun(r.runs, nil)
			v.addRequest(st)
			views = append(views, v)
		}
		err := rt.Emit(views)
		return err
	}

	tw := tabwriter.NewWriter(rt.Out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "COPY\tAGENT\tBRANCH\tSTATE\tAHEAD/BEHIND\tNOTES")
	counts := map[string]int{}
	for _, r := range rows {
		s := r.h.State()
		counts[s]++
		notes := r.h.Remarks()
		cs := st.CopyAt(r.spec.Name, r.h.Agent, r.h.Path)
		if cs != nil && cs.PR != "" {
			notes = append(notes, state.RequestText(cs.PR, cs.Request))
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d/%d\t%s\n", r.h.Label(r.spec), cmp.Or(r.runs[r.h.Agent].State, "-"), cmp.Or(r.h.Branch, "-"), s, r.h.Ahead, r.h.Behind, strings.Join(notes, "; "))
	}
	tw.Flush()
	var parts []string
	for _, s := range []string{"clean", "dirty", "untracked", "rebase", "merge", "cherry-pick", "missing"} {
		if counts[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[s], s))
		}
	}
	fmt.Fprintf(rt.Out, "\n%d copies across %d workspaces: %s\n", len(rows), len(st.Workspaces), strings.Join(parts, ", "))
	return nil
}

// WSCheckCmd checks a workspace is set up and up to date.
type WSCheckCmd struct {
	Name  string `arg:"" help:"Workspace name." predictor:"workspace"`
	Agent string `help:"Only check this agent's copies."`
}

func (c *WSCheckCmd) Run(ctx context.Context, rt *Runtime) error {
	spec, _, err := operationalSpec(ctx, rt, c.Name)
	if err != nil {
		return err
	}
	targets, err := spec.AgentTargets(c.Agent)
	if err != nil {
		return err
	}
	hs := workspace.Health(ctx, spec, targets)
	remarked := workspace.Remarked(hs)
	failed := problems(remarked, "%s: %d of %d copies are not set up and up to date", c.Name, remarked, len(hs))
	if rt.JSON {
		views := healthViews(spec, hs)
		err = rt.finish(views, failed)
		return err
	}
	for _, h := range hs {
		remarks := h.Remarks()
		if len(remarks) == 0 {
			if !rt.Quiet {
				fmt.Fprintf(rt.Out, "  ok    %s (%s)\n", shortLabel(spec, h.Located, rt.home()), cmp.Or(h.Branch, "-"))
			}
			continue
		}
		fmt.Fprintf(rt.Out, "  FLAG  %s: %s\n", shortLabel(spec, h.Located, rt.home()), strings.Join(remarks, "; "))
	}
	if failed != nil {
		return failed
	}
	if !rt.Quiet {
		fmt.Fprintf(rt.Out, "%s: all %d copies up to date\n", c.Name, len(hs))
	}
	return nil
}

// WSFetchCmd fetches each of a workspace's repos once and brings every copy
// up to date from it.
type WSFetchCmd struct {
	Name string `arg:"" help:"Workspace name." predictor:"workspace"`
}

func (c *WSFetchCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	spec, st, err := operationalSpec(ctx, rt, c.Name)
	if err != nil {
		return err
	}
	results := rt.copies(ctx, cfg, st).Fetch(ctx, spec, spec.Targets())
	err = reportOps(rt, spec, "fetched", results)
	return err
}

// WSCommitCmd commits changes in every copy.
type WSCommitCmd struct {
	Name    string `arg:"" help:"Workspace name." predictor:"workspace"`
	Message string `short:"m" required:"" help:"Commit message."`
	AddAll  bool   `name:"add-all" help:"Also stage untracked files (git add -A)."`
	Agent   string `help:"Only commit this agent's copies."`
}

func (c *WSCommitCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	spec, st, err := operationalSpec(ctx, rt, c.Name)
	if err != nil {
		return err
	}
	targets, err := spec.AgentTargets(c.Agent)
	if err != nil {
		return err
	}
	results := rt.copies(ctx, cfg, st).Commit(ctx, targets, c.Message, c.AddAll)
	err = reportOps(rt, spec, "committed", results)
	return err
}

// WSPullCmd brings every copy up to what ws status compares it with.
type WSPullCmd struct {
	Name        string `arg:"" help:"Workspace name." predictor:"workspace"`
	Rebase      bool   `help:"Rebase onto the upstream, or for a branch without one the base it started from, instead of only fast-forwarding."`
	BackupFirst bool   `help:"Back up copies with uncommitted work before pulling." default:"true" name:"backup-first"`
}

func (c *WSPullCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	spec, st, err := operationalSpec(ctx, rt, c.Name)
	if err != nil {
		return err
	}
	opts := copies.PullOptions{Rebase: c.Rebase, BackupFirst: c.BackupFirst}
	results := rt.copies(ctx, cfg, st).Pull(ctx, spec, opts, copyReporter{rt: rt, spec: spec})
	err = reportOps(rt, spec, "pulled", results)
	return err
}

// WSPushCmd pushes every copy.
type WSPushCmd struct {
	Name        string `arg:"" help:"Workspace name." predictor:"workspace"`
	SetUpstream bool   `name:"set-upstream" help:"Publish each branch as origin/<branch>."`
}

func (c *WSPushCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	spec, st, err := operationalSpec(ctx, rt, c.Name)
	if err != nil {
		return err
	}
	results := rt.copies(ctx, cfg, st).Push(ctx, spec.Targets(), c.SetUpstream)
	err = reportOps(rt, spec, "pushed", results)
	return err
}

// WSExecCmd runs a command in each copy.
type WSExecCmd struct {
	Name    string   `arg:"" help:"Workspace name." predictor:"workspace"`
	Agent   string   `help:"Only run in this agent's copies."`
	Command []string `arg:"" help:"Command to run in each copy (after --)."`
}

func (c *WSExecCmd) Run(ctx context.Context, rt *Runtime) error {
	if len(c.Command) == 0 {
		err := errors.New("no command given (usage: gitstead ws exec <name> -- <command>)")
		return err
	}
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	spec, st, err := operationalSpec(ctx, rt, c.Name)
	if err != nil {
		return err
	}
	targets, err := spec.AgentTargets(c.Agent)
	if err != nil {
		return err
	}
	results, err := rt.copies(ctx, cfg, st).Exec(ctx, targets, c.Command)
	if err != nil {
		return err
	}
	failed := 0
	for _, r := range results {
		fmt.Fprintf(rt.Out, "=== %s ===\n", shortLabel(spec, r.Located, rt.home()))
		if r.Output != "" {
			fmt.Fprintln(rt.Out, r.Output)
		}
		if r.Err != nil {
			failed++
			fmt.Fprintf(rt.Out, "(error: %v)\n", r.Err)
		}
	}
	err = rt.finish(opsJSON(results), outcome(failed, len(results), "copies failed"))
	return err
}

// WSBackupCmd backs up every copy's uncommitted work.
type WSBackupCmd struct {
	Name    string `arg:"" help:"Workspace to back up." predictor:"workspace"`
	Agent   string `help:"Only back up this agent's copies."`
	Offsite bool   `help:"Also push each copy's WIP and unpushed commits offsite (remote_sync), even when remote_sync.enabled is off."`
}

func (c *WSBackupCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	ws, ok := st.Workspaces[c.Name]
	if !ok {
		err = fmt.Errorf("workspace %q is not created; run 'gitstead ws create %s' first", c.Name, c.Name)
		return err
	}
	outcomes, err := rt.copies(ctx, cfg, st).BackupWorkspace(ctx, ws, c.Agent, c.Offsite)
	if err != nil {
		return err
	}

	saved, failed := 0, 0
	for _, o := range outcomes {
		errs := o.Failures()
		if len(errs) > 0 {
			failed++
			fmt.Fprintf(rt.Err, "  %s: %v\n", o.Name, errors.Join(errs...))
		}
		if o.Backup != nil {
			if o.Backup.Outcome == gitops.BackupSaved {
				saved++
			}
			if o.Backup.Dirty() && (!rt.Quiet || len(o.Backup.Skipped) > 0) {
				fmt.Fprintf(rt.Out, "  %s: %s\n", o.Name, describeBackup(o.Backup))
			}
		}
		if !o.OffsitePlan.Empty() && !rt.Quiet {
			fmt.Fprintf(rt.Out, "  %s: %s\n", o.Name, describeOffsite(o.OffsitePlan, false))
		}
	}
	if !rt.Quiet {
		fmt.Fprintf(rt.Out, "Saved %d new backup(s) for %q\n", saved, c.Name)
	}
	err = rt.finish(copiesJSON(outcomes), outcome(failed, len(outcomes), "copies of %q failed to back up", c.Name))
	return err
}

// WSRestoreCmd restores a copy's backed-up work, as restore does a repo's.
type WSRestoreCmd struct {
	Name  string `arg:"" help:"Workspace name." predictor:"workspace"`
	Agent string `help:"Only restore this agent's copies."`
	Into  string `help:"Clone and apply into this scratch dir (needs a single copy: --agent, in a one-repo workspace)." default:""`
	Apply bool   `help:"Apply the backup onto the copy's working tree (refuses a dirty one without --force)."`
	Force bool   `help:"With --apply, apply onto a dirty working tree."`
}

func (c *WSRestoreCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	spec, st, err := operationalSpec(ctx, rt, c.Name)
	if err != nil {
		return err
	}
	targets, err := spec.AgentTargets(c.Agent)
	if err != nil {
		return err
	}
	if c.Into != "" && len(targets) != 1 {
		err = errors.New("--into needs a single copy (use --agent)")
		return err
	}
	opts := copies.RestoreOptions{Into: c.Into, Apply: c.Apply, Force: c.Force}
	results := rt.copies(ctx, cfg, st).RestoreCopies(ctx, spec, targets, opts, copyReporter{rt: rt, spec: spec})

	failed, attempted := 0, 0
	docs := []restoreJSON{}
	for _, r := range results {
		if nothingToRestore(r) {
			continue
		}
		attempted++
		if r.Backup != nil {
			docs = append(docs, restoredJSON(r))
		}
		if r.Err != nil {
			failed++
		}
	}
	if len(docs) == 0 {
		fmt.Fprintln(rt.Out, "No local backups found. `gitstead remote-sync --list` shows what went offsite, and how to restore it.")
	}
	err = rt.finish(docs, outcome(failed, attempted, "copies could not be restored"))
	return err
}

// --- shared helpers ---

// shortLabel names a copy within its workspace: agent[/folder], or the
// shared folder.
func shortLabel(spec *workspace.Spec, l workspace.Located, home string) string {
	if l.Agent == "" {
		path := human.Tildify(l.Path, home)
		return path
	}
	label := strings.TrimPrefix(l.Label(spec), spec.Name+"/")
	return label
}

func reportOps(rt *Runtime, spec *workspace.Spec, verb string, results []workspace.OpResult) error {
	quiet := rt.Quiet
	ok, skipped, failed := 0, 0, 0
	for _, r := range results {
		label := shortLabel(spec, r.Located, rt.home())
		switch {
		case r.Err != nil:
			failed++
			fmt.Fprintf(rt.Out, "  %s: ERROR %v\n", label, r.Err)
		case r.Skipped:
			skipped++
			if !quiet {
				fmt.Fprintf(rt.Out, "  %s: %s\n", label, cmp.Or(r.Output, "skipped"))
			}
		default:
			ok++
			if !quiet {
				fmt.Fprintf(rt.Out, "  %s: %s\n", label, cmp.Or(r.Output, verb))
			}
		}
	}
	if !quiet {
		fmt.Fprintf(rt.Out, "%s: %d %s, %d skipped, %d failed\n", spec.Name, ok, verb, skipped, failed)
	}
	err := rt.finish(opsJSON(results), outcome(failed, len(results), "copies failed"))
	return err
}

// statusViews is a workspace's copies' health with their agents' runs and
// what inspectIdle found, nil when it wasn't asked.
func statusViews(spec *workspace.Spec, st *state.State, hs []workspace.CopyHealth, runs map[string]workspace.AgentRun, idle map[string]idleView) []copyStatusJSON {
	views := healthViews(spec, hs)
	for i := range views {
		views[i].addRun(runs, idle)
		views[i].addRequest(st)
	}
	return views
}

// copyStatusJSON is the stable JSON shape of a copy's health, shared by
// `ws status --json` and `ws overview --json`.
type copyStatusJSON struct {
	Workspace string `json:"workspace"`
	Agent     string `json:"agent,omitempty"`
	// AgentState is the agent's lifecycle state: ready, running, claimed,
	// stopping, stopped, missing or retiring; Runs its latest run of each
	// profile, the latest last.
	AgentState string              `json:"agent_state,omitempty"`
	Runs       []workspace.RunView `json:"runs,omitempty"`
	// ClaimedFor is, for a replica claimed for a subagent, the agent that
	// claimed it, and ClaimLabel what for.
	ClaimedFor string `json:"claimed_for,omitempty"`
	ClaimLabel string `json:"claim_label,omitempty"`
	// Replica says, of an agent no run or claim is in, whether its replica
	// is free or holds work, and when a claim may reclaim it: what
	// ws status --idle inspects for, and nothing else does.
	Replica   *idleView `json:"replica,omitempty"`
	Repo      string    `json:"repo,omitempty"`
	Path      string    `json:"path"`
	Branch    string    `json:"branch,omitempty"`
	State     string    `json:"state"` // missing|clean|dirty|untracked|rebase|merge|cherry-pick
	Present   bool      `json:"present"`
	Dirty     bool      `json:"dirty"`
	Untracked bool      `json:"untracked"`
	Locked    bool      `json:"locked"`
	Stuck     string    `json:"stuck,omitempty"`
	Upstream  string    `json:"upstream,omitempty"`
	Ahead     int       `json:"ahead"`
	Behind    int       `json:"behind"`
	// Issues are what a person should look at; Notes how the copy differs
	// from one just set up and brought up to date (workspace.CopyHealth).
	Issues []string `json:"issues,omitempty"`
	Notes  []string `json:"notes,omitempty"`
	// PR is the request ws publish opened or found, and Request what its
	// forge last said of it.
	PR      string               `json:"pr,omitempty"`
	Request *state.RequestStatus `json:"request,omitempty"`
}

// probeStatuses runs, for each running run of workspace name's agents whose
// profile has a status probe, the probe in its replica, each within
// sync.inspect_timeout, and keeps what it says in runs.
func probeStatuses(ctx context.Context, cfg *config.Config, st *state.State, name string, runs map[string]workspace.AgentRun) {
	ws := st.Workspaces[name]
	if ws == nil || cfg == nil {
		return
	}
	for _, r := range ws.Replicas {
		ar := runs[r.Agent]
		for i := range ar.Runs {
			v := &ar.Runs[i]
			profile := cfg.FindAgent(v.Profile)
			if !v.Running || profile == nil || profile.Status == "" {
				continue
			}
			env, err := agentEnv(ctx, cfg, st, name, r.Agent)
			if err != nil {
				v.Status = "status probe not run: " + err.Error()
				continue
			}
			pctx, cancel := ctxutil.WithTimeout(ctx, cfg.Sync.InspectTimeout)
			v.Status = agents.Probe(pctx, r.Path, profile.Status, append(envList(profile.Env), env...))
			cancel()
		}
	}
}

func (v *copyStatusJSON) addRun(runs map[string]workspace.AgentRun, idle map[string]idleView) {
	ar, ok := runs[v.Agent]
	if !ok {
		return
	}
	v.AgentState, v.Runs = ar.State, ar.Runs
	if ar.Claim != nil {
		v.ClaimedFor, v.ClaimLabel = ar.Claim.Parent.Agent, ar.Claim.Label
	}
	replica, inspected := idle[v.Agent]
	if inspected {
		v.Replica = &replica
	}
}

func (v *copyStatusJSON) addRequest(st *state.State) {
	cs := st.CopyAt(v.Workspace, v.Agent, v.Path)
	if cs != nil {
		v.PR, v.Request = cs.PR, cs.Request
	}
}

// runText is what ws status says of run v.
func runText(v workspace.RunView) string {
	if v.Gone {
		text := fmt.Sprintf("its run (pid %d) is gone, and what it started still holds the replica; 'gitstead ws stop' names it", v.PID)
		return text
	}
	if v.Running {
		text := fmt.Sprintf("since %s (pid %d)", v.Started.Local().Format(time.DateTime), v.PID)
		since, what, waiting := workspace.WaitingFor(&v.RunState)
		if waiting {
			text += fmt.Sprintf("; waiting since %s: %s", since.Local().Format(time.TimeOnly), what)
		}
		if v.Status != "" {
			text += "; " + v.Status
		}
		return text
	}
	if !v.Ended.IsZero() {
		text := fmt.Sprintf("exit %d at %s", v.ExitCode, v.Ended.Local().Format(time.DateTime))
		return text
	}
	text := fmt.Sprintf("started %s, end not recorded", v.Started.Local().Format(time.DateTime))
	return text
}

// printAgents lists a workspace's agents and their runs. What inspectIdle
// found is listed too, unless idle is nil: of each agent no run or claim is
// in, what its replica holds at now.
func printAgents(out io.Writer, st *state.State, name string, runs map[string]workspace.AgentRun, idle map[string]idleView, now time.Time) {
	ws := st.Workspaces[name]
	if ws == nil || len(ws.Replicas) == 0 {
		return
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	inspected := idle != nil
	header := []string{"AGENT", "STATE", "PROFILE", "LAST RUN"}
	if inspected {
		header = append(header, "REPLICA")
	}
	fmt.Fprintln(tw, strings.Join(header, "\t"))
	unused := 0
	for _, r := range ws.Replicas {
		ar := runs[r.Agent]
		if !workspace.InUse(ar.State) {
			unused++
		}
		replica := "in use"
		view, free := idle[r.Agent]
		if free {
			replica = view.text(now)
		}
		row := func(agentState, profile, last string) {
			cells := []string{r.Agent, agentState, profile, last}
			if inspected {
				cells = append(cells, replica)
			}
			fmt.Fprintln(tw, strings.Join(cells, "\t"))
		}
		h := ar.Claim
		if h != nil {
			last := fmt.Sprintf("for a subagent of %s since %s", h.Parent.Agent, h.Started.Local().Format(time.DateTime))
			if h.Label != "" {
				last += " (" + h.Label + ")"
			}
			row(ar.State, "-", last)
			continue
		}
		shown := ar.Shown()
		if len(shown) == 0 {
			row(ar.State, "-", "-")
			continue
		}
		// A row per running run: profiles sharing the replica each have one.
		for _, v := range shown {
			row(ar.StateOf(v), cmp.Or(v.Profile, "-"), runText(v))
		}
	}
	tw.Flush()
	if unused > 0 && !inspected {
		fmt.Fprintf(out, "%d of %d %s idle; 'gitstead ws status %s --idle' says which replicas are free and when a claim may reclaim the others\n",
			unused, len(ws.Replicas), human.Plural(unused, "agent is", "agents are"), name)
	}
	for _, r := range ws.Replicas {
		for _, c := range r.Copies {
			if c.PR != "" {
				line := fmt.Sprintf("%s published %s: %s", workspace.LabelOf(ws, r.Agent, c.Path), c.Published.Local().Format(time.DateTime), state.RequestText(c.PR, c.Request))
				if c.Request != nil {
					line += ", read " + c.Request.Read.Local().Format(time.DateTime)
				}
				fmt.Fprintln(out, line)
			}
		}
	}
	var retired []state.Tombstone
	for _, t := range st.Tombstones {
		if t.Workspace == name {
			retired = append(retired, t)
		}
	}
	const shownRetired = 5
	if len(retired) > shownRetired {
		retired = retired[len(retired)-shownRetired:]
	}
	for _, t := range retired {
		line := fmt.Sprintf("retired %s/%s %s", t.Workspace, t.Agent, t.Retired.Local().Format(time.DateTime))
		if t.Archive != "" {
			line += ", archive " + t.Archive
			if !slices.ContainsFunc(st.Archives, func(a state.ArchiveEntry) bool {
				matched := a.ID == t.Archive
				return matched
			}) {
				line += " (deleted)"
			}
		}
		if t.PR != "" {
			line += ", " + t.PR
		}
		fmt.Fprintln(out, line)
	}
	fmt.Fprintln(out)
}

func healthViews(spec *workspace.Spec, hs []workspace.CopyHealth) []copyStatusJSON {
	views := make([]copyStatusJSON, 0, len(hs))
	for _, h := range hs {
		views = append(views, healthView(spec, h))
	}
	return views
}

func healthView(spec *workspace.Spec, h workspace.CopyHealth) copyStatusJSON {
	view := copyStatusJSON{
		Workspace: spec.Name, Agent: h.Agent, Repo: h.Repo, Path: h.Path, Branch: h.Branch,
		State: h.State(), Present: h.Present, Dirty: h.Dirty, Untracked: h.Untracked, Locked: h.Locked,
		Stuck: h.Stuck, Upstream: h.Upstream, Ahead: h.Ahead, Behind: h.Behind, Issues: h.Issues, Notes: h.Notes,
	}
	return view
}

func printIndentedJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	err := enc.Encode(v)
	return err
}
