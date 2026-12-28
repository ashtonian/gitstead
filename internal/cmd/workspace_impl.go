package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// WorkspaceCmd groups the workspace subcommands.
type WorkspaceCmd struct {
	Create   WSCreateCmd   `cmd:"" help:"Create a workspace from flags, or one declared in config, and make its agents' copies."`
	Ensure   WSEnsureCmd   `cmd:"" help:"Make what is missing of one workspace or all of them (idempotent)."`
	Adopt    WSAdoptCmd    `cmd:"" help:"Adopt a directory of existing checkouts as a workspace, one agent per checkout."`
	List     WSListCmd     `cmd:"" name:"ls" help:"List workspaces."`
	Status   WSStatusCmd   `cmd:"" help:"Show the status of a workspace's copies."`
	Overview WSOverviewCmd `cmd:"" help:"Copy health across every workspace."`
	Check    WSCheckCmd    `cmd:"" help:"Check a workspace is set up and up to date (non-zero exit when not)."`
	Fetch    WSFetchCmd    `cmd:"" help:"Fetch each repo once and bring every copy up to date from it."`
	Commit   WSCommitCmd   `cmd:"" help:"Commit changes in every copy."`
	Pull     WSPullCmd     `cmd:"" help:"Bring every copy up to its upstream, or to the base a branch without one started from (fast-forward only by default)."`
	Push     WSPushCmd     `cmd:"" help:"Push every copy."`
	Exec     WSExecCmd     `cmd:"" help:"Run a command in each copy (after --)."`
	Open     WSOpenCmd     `cmd:"" help:"Open the workspace's agents with a launcher: tmux, iTerm, Muxy or a plugin."`
	Run      WSRunCmd      `cmd:"" help:"Run an agent in its replica, in this terminal: what each pane of 'ws open' runs. Without an agent, claim a free replica."`
	Claim    WSClaimCmd    `cmd:"" help:"Claim a replica for a running agent's subagent, for as long as the agent runs: a free one, else a new one up to max_agents, else one idle past reclaim_after, its work archived and the replica made afresh."`
	Release  WSReleaseCmd  `cmd:"" help:"Release a subagent's claim, removing a replica made past the workspace's agents once it holds nothing."`
	Where    WSWhereCmd    `cmd:"" help:"Print where a run started in a folder would run: its workspace, and the agent whose replica it is in (non-zero exit where ws run needs names)."`
	Env      WSEnvCmd      `cmd:"" help:"Print an agent's environment -- its ports, cache and workspace env -- as shell exports."`
	Waiting  WSWaitingCmd  `cmd:"" help:"Tell gitstead an agent is waiting for you: for agents' own notification hooks."`
	Stop     WSStopCmd     `cmd:"" help:"End agents' runs, as closing their terminals would."`
	Publish  WSPublishCmd  `cmd:"" help:"Push agents' branches, and with --pr open a pull request per repo."`
	Land     WSLandCmd     `cmd:"" help:"Have the forge merge the requests ws publish opened, now or once their checks pass."`
	Retire   WSRetireCmd   `cmd:"" help:"Retire agents: archive their copies' unique work, remove the copies, keep tombstones."`
	Backup   WSBackupCmd   `cmd:"" help:"Back up every copy's uncommitted work."`
	Restore  WSRestoreCmd  `cmd:"" help:"Restore a copy's backed-up work (print, --into or --apply)."`
	Prune    WSPruneCmd    `cmd:"" help:"Remove copies with no unique work (clean, nothing unpushed); never touches work in progress."`
	Remove   WSRemoveCmd   `cmd:"" name:"rm" help:"Forget a workspace, or with --delete remove its copies."`
}

// WSCreateCmd creates a workspace. With no repos, set or path it creates the
// one config declares; otherwise it creates one from the flags, which --save
// writes to config.
type WSCreateCmd struct {
	Name      string   `arg:"" help:"Workspace name." predictor:"workspace"`
	Repo      []string `help:"A repo: a tracked key, a glob over them, a local path or a URL; repeatable. Untracked paths are adopted, URLs cloned."`
	Set       string   `help:"The repos of a named set."`
	Path      string   `help:"A folder every agent shares, instead of repos."`
	Agents    int      `help:"Number of agents, each with a copy of every repo (default workspace_defaults.agents)."`
	Isolation string   `help:"How copies are made: worktree, clone, reference-clone or shared (default workspace_defaults.isolation)." enum:",worktree,clone,reference-clone,shared" default:""`
	Branch    string   `help:"Branch template for new copies (default workspace_defaults.branch)."`
	BaseRef   string   `help:"Where new branches start (default: the upstream's default branch)." name:"base-ref"`
	Root      string   `help:"Directory holding the workspace (default workspace_defaults.root)."`
	Save      bool     `help:"Write the workspace to the config file, which then declares it."`
	Force     bool     `help:"With --save, replace a workspace of the same name in config."`
	Open      bool     `help:"After creating, open its agents with a launcher (see ws open)."`
	Agent     string   `help:"With --open, the agent profile each agent runs."`
	Cmd       string   `help:"With --open, a command each agent's terminal runs instead of an agent profile."`
	Launcher  string   `help:"With --open, the launcher: tmux, iterm, muxy, auto or a plugin."`
}

func (c *WSCreateCmd) flags() bool {
	flags := len(c.Repo) > 0 || c.Set != "" || c.Path != ""
	return flags
}

func (c *WSCreateCmd) workspace() config.Workspace {
	w := config.Workspace{
		Name: c.Name, Repos: c.Repo, Set: c.Set, Path: c.Path, Agents: c.Agents,
		Isolation: c.Isolation, Branch: c.Branch, BaseRef: c.BaseRef, Root: c.Root,
	}
	return w
}

func (c *WSCreateCmd) Run(ctx context.Context, rt *Runtime) error {
	// Creating takes the state lock change by change; it is released before
	// tmux takes over the terminal.
	if rt.JSON {
		if c.Open {
			err := errNoJSON("ws create --open")
			return err
		}
		err := rt.finishChanges(c.create(ctx, rt))
		return err
	}
	err := c.create(ctx, rt)
	if err != nil {
		return err
	}
	if c.Open {
		err = (&WSOpenCmd{Name: c.Name, NoEnsure: true, launchFlags: launchFlags{Launcher: c.Launcher, Agent: c.Agent, Cmd: c.Cmd}}).Run(ctx, rt)
		return err
	}
	return nil
}

func (c *WSCreateCmd) create(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	declared := cfg.FindWorkspace(c.Name) != nil
	if !c.flags() {
		if c.Save {
			err = fmt.Errorf("--save needs the workspace's --repo, --set or --path")
			return err
		}
		if !declared {
			err = fmt.Errorf("workspace %q is not declared in config; give its --repo, --set or --path", c.Name)
			return err
		}
		err = ensureWorkspaces(ctx, rt, cfg, st, c.Name, nil, true)
		return err
	}

	w := c.workspace()
	checkWorkspaceErr := cfg.CheckWorkspace(w)
	if checkWorkspaceErr != nil {
		return checkWorkspaceErr
	}
	if c.Save {
		saveWorkspaceErr := config.SaveWorkspace(ctx, rt.ConfigPath(), w, c.Force)
		if saveWorkspaceErr != nil {
			return saveWorkspaceErr
		}
		cfg, err = rt.ReloadConfig(ctx)
		if err != nil {
			return err
		}
		if !rt.Quiet {
			fmt.Fprintf(rt.Out, "Saved workspace %q to config.\n", c.Name)
		}
		rt.journal(ctx).Record(ctx, "ws_create", c.Name, "saved")
		err = ensureWorkspaces(ctx, rt, cfg, st, c.Name, nil, true)
		return err
	}
	if declared {
		err = fmt.Errorf("workspace %q is declared in config; edit it there and run 'gitstead ws ensure %s', or --save --force to replace it", c.Name, c.Name)
		return err
	}
	if st.Workspaces[c.Name] != nil {
		err = fmt.Errorf("workspace %q already exists; 'gitstead ws ensure %s' makes what is missing of it", c.Name, c.Name)
		return err
	}
	rt.journal(ctx).Record(ctx, "ws_create", c.Name, "")
	err = ensureWorkspaces(ctx, rt, cfg, st, c.Name, []config.Workspace{w}, true)
	return err
}

// WSEnsureCmd makes what is missing of workspaces.
type WSEnsureCmd struct {
	Name string `arg:"" optional:"" help:"Workspace to ensure; every one if omitted." predictor:"workspace"`
}

func (c *WSEnsureCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	unknown := c.Name != "" && st.Workspaces[c.Name] == nil && cfg.FindWorkspace(c.Name) == nil
	if unknown {
		err = fmt.Errorf("workspace %q is neither declared in config nor recorded", c.Name)
		return err
	}
	err = rt.finishChanges(ensureWorkspaces(ctx, rt, cfg, st, c.Name, nil, true))
	return err
}

// ensureWorkspaces makes what is missing of the named workspace, or of all of
// them: workspaces declared in config or given in extra, agents and repos
// added to them, copies gone from disk, and the repos they name that aren't
// tracked yet. Moves and removals wait for `gitstead apply`.
func ensureWorkspaces(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, name string, extra []config.Workspace, sayIfNothing bool) error {
	scope := workspace.Scope{Extra: extra}
	if name != "" {
		scope.Only = func(n string) bool {
			ok := n == name
			return ok
		}
	}
	planner := rt.workspacePlanner(cfg, st)
	planned := planner.Compute(ctx, cfg, scope)
	if planned.Empty() {
		if sayIfNothing && !rt.Quiet {
			fmt.Fprintln(rt.Out, "Workspaces match config.")
		}
		return nil
	}
	results := planner.Apply(ctx, cfg, planned, scope, plan.Safe)
	reportApplied(ctx, rt, planned, results, plan.Safe)
	err := changesOutcome(results, planned)
	return err
}

// WSAdoptCmd records an existing directory of checkouts as a workspace.
type WSAdoptCmd struct {
	Name string `arg:"" help:"Name to record the workspace under."`
	Dir  string `arg:"" help:"Directory whose git subdirectories become agents' copies." type:"path"`
}

func (c *WSAdoptCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	err = cfg.CheckWorkspace(config.Workspace{Name: c.Name, Path: c.Dir})
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	ws, err := scanWorkspace(ctx, st, c.Name, c.Dir)
	if err != nil {
		return err
	}
	err = st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
		if st.Workspaces[c.Name] != nil {
			workspaceAlreadyExistsErr := fmt.Errorf("workspace %q already exists", c.Name)
			return workspaceAlreadyExistsErr
		}
		st.Workspaces[c.Name] = ws
		return nil
	})
	if err != nil {
		return err
	}
	rt.journal(ctx).Record(ctx, "ws_create", c.Name, "adopted "+ws.Dir)
	fmt.Fprintf(rt.Out, "Adopted %q: %d agents under %s (%s)\n", c.Name, len(ws.Replicas), ws.Dir, ws.Isolation)
	for _, r := range ws.Replicas {
		repo := r.Copies[0].Repo
		if repo == "" {
			repo = "untracked repo"
		}
		fmt.Fprintf(rt.Out, "  %s: %s\n", r.Agent, repo)
	}
	err = rt.finish(ws, nil)
	return err
}

// scanWorkspace builds a workspace from the git checkouts directly in dir:
// one agent per checkout, named after its folder. They are worktrees when
// every one is a linked worktree, else clones.
func scanWorkspace(ctx context.Context, st *state.State, name, dir string) (*state.WorkspaceState, error) {
	abs, err := filepath.Abs(config.ExpandHome(dir))
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		err = fmt.Errorf("scanning %s: %w", abs, err)
		return nil, err
	}
	ws := &state.WorkspaceState{Name: name, Dir: abs, Isolation: config.IsolationWorktree, CreatedAt: time.Now()}
	for _, e := range entries {
		p := filepath.Join(abs, e.Name())
		notRepo := !e.IsDir() || gitops.IsStaging(e.Name()) || !gitops.HasGitDir(p)
		if notRepo {
			continue
		}
		dirs := gitops.ResolveGitDirs(ctx, p)
		if dirs.GitDir == dirs.CommonDir {
			ws.Isolation = config.IsolationClone
		}
		cs := state.CopyState{Path: p, CopyID: gitops.ReadCopyID(ctx, p)}
		id, parseRemoteURLErr := gitops.ParseRemoteURL(ctx, p)
		if parseRemoteURLErr == nil && !repourl.HasCredentials(id.URL) {
			key := id.Key()
			if st.Repos[key] != nil {
				cs.Repo = id.Key()
			}
			cs.URL = id.URL
		}
		b, gitErr := gitops.Git(ctx, p, "symbolic-ref", "--short", "-q", "HEAD")
		if gitErr == nil {
			cs.Branch = b
		}
		ws.Replicas = append(ws.Replicas, state.ReplicaState{Agent: e.Name(), Path: p, Copies: []state.CopyState{cs}})
	}
	if len(ws.Replicas) == 0 {
		err = fmt.Errorf("no git repositories found under %s", abs)
		return nil, err
	}
	if ws.Isolation == config.IsolationWorktree {
		for i := range ws.Replicas {
			ws.Replicas[i].Copies[0].URL = ""
		}
	}
	return ws, nil
}

// WSListCmd lists workspaces.
type WSListCmd struct{}

func (c *WSListCmd) Run(ctx context.Context, rt *Runtime) error {
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	cfg, _ := rt.LoadConfig(ctx) // best-effort: list declared-but-not-created too

	names := map[string]bool{}
	for n := range st.Workspaces {
		names[n] = true
	}
	if cfg != nil {
		for _, w := range cfg.Workspaces {
			names[w.Name] = true
		}
	}
	// A workspace, as ws ls --json lists it.
	type listed struct {
		Name      string `json:"name"`
		Isolation string `json:"isolation"`
		Agents    int    `json:"agents"`
		// MaxAgents is how many replicas claims may bring the workspace to;
		// Running and Claimed count the replicas a run and a subagent's
		// claim hold now.
		MaxAgents int `json:"max_agents"`
		Running   int `json:"running"`
		Claimed   int `json:"claimed"`
		Copies    int `json:"copies"`
		// Status is created, declared (not created yet) or removed from config.
		Status string `json:"status"`
		Dir    string `json:"dir"`
	}
	rows := []listed{}
	for _, n := range slices.Sorted(maps.Keys(names)) {
		ws, ok := st.Workspaces[n]
		if ok {
			copies := 0
			for _, r := range ws.Replicas {
				copies += len(r.Copies)
			}
			status := "created"
			undeclared := cfg != nil && cfg.FindWorkspace(n) == nil && ws.Declared
			if undeclared {
				status = "removed from config"
			}
			spec := workspace.FromState(cfg, st, ws)
			row := listed{Name: n, Isolation: ws.Isolation, Agents: len(ws.Replicas), MaxAgents: len(spec.Claimable), Copies: copies, Status: status, Dir: ws.Dir}
			for _, ar := range workspace.AgentRuns(st, n) {
				switch ar.State {
				case workspace.AgentRunning, workspace.AgentStopping:
					row.Running++
				case workspace.AgentClaimed:
					row.Claimed++
				}
			}
			rows = append(rows, row)
			continue
		}
		w := cfg.WithDefaults(*cfg.FindWorkspace(n))
		claimable, _ := w.ClaimNames()
		rows = append(rows, listed{Name: n, Isolation: w.Isolation, Agents: w.Agents, MaxAgents: len(claimable), Status: "declared", Dir: w.Dir()})
	}
	if rt.JSON {
		err = rt.Emit(rows)
		return err
	}
	if len(rows) == 0 {
		fmt.Fprintln(rt.Out, "No workspaces. Declare one in config, or create one with 'gitstead ws create <name> --repo <repo>'.")
		return nil
	}
	tw := tabwriter.NewWriter(rt.Out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "WORKSPACE\tISOLATION\tAGENTS\tIN USE\tCOPIES\tSTATUS\tDIR")
	for _, r := range rows {
		copies := strconv.Itoa(r.Copies)
		if r.Status == "declared" {
			copies = "-"
		}
		agentsOfMax := fmt.Sprintf("%d of %d", r.Agents, r.MaxAgents)
		inUse := "-"
		if r.Running+r.Claimed > 0 {
			inUse = fmt.Sprintf("%d running, %d claimed", r.Running, r.Claimed)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Name, r.Isolation, agentsOfMax, inUse, copies, r.Status, rt.tildify(r.Dir))
	}
	err = tw.Flush()
	return err
}

// WSRemoveCmd forgets a workspace or removes its copies.
type WSRemoveCmd struct {
	Name    string        `arg:"" help:"Workspace to remove." predictor:"workspace"`
	Delete  bool          `help:"Also retire each copy: archive its unique work, then remove it."`
	Yes     bool          `help:"Skip confirmation."`
	DryRun  bool          `name:"dry-run" help:"Show what would be removed, the ignored files in each copy included, without removing it."`
	Force   bool          `help:"Discard copies' unique work instead of archiving it, and every ignored file with it."`
	Offsite bool          `help:"Push each copy's WIP and unpushed commits offsite (remote_sync) before deleting it; a copy that can't be pushed is kept."`
	Stop    bool          `help:"Stop running agents first, instead of keeping their copies."`
	Timeout time.Duration `help:"With --stop, how long to wait for each run to end, and then for what it started to leave the replica." default:"30s"`
}

func (c *WSRemoveCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	// Unlocked through the prompt and the removals; recording them is one
	// locked write at the end.
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	ws, ok := st.Workspaces[c.Name]
	if !ok {
		err = fmt.Errorf("workspace %q is not created", c.Name)
		return err
	}
	spec := workspace.FromState(cfg, st, ws)
	copies := spec.Copies()

	if c.DryRun {
		would := []copyRefJSON{}
		if c.Delete {
			would = wouldRemove(ctx, rt.Out, spec, copies, c.Force)
		} else {
			fmt.Fprintf(rt.Out, "Would forget workspace %q; its %d copies would stay on disk.\n", c.Name, len(copies))
		}
		err = rt.finish(map[string][]copyRefJSON{"would_remove": would}, nil)
		return err
	}
	if !c.Yes && rt.JSON {
		err = errNeedsYes("ws rm")
		return err
	}
	if !c.Yes {
		action := "forget"
		if c.Delete {
			action = "delete"
			if c.Force {
				action = "delete, discarding unique work in,"
			}
			printIgnored(ctx, rt.Out, spec, copies, c.Force, false)
		}
		question := fmt.Sprintf("Remove workspace %q: %s its %d copies?", c.Name, action, len(copies))
		if !rt.confirm(question) {
			fmt.Fprintln(rt.Out, "Cancelled.")
			return nil
		}
	}
	cfgWorkspace := cfg.FindWorkspace(c.Name)
	if cfgWorkspace != nil && !rt.Quiet {
		fmt.Fprintf(rt.Err, "note: %q is still declared in config, so the next apply makes it again; remove it there too.\n", c.Name)
	}

	if !c.Delete {
		err = st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
			delete(st.Workspaces, c.Name)
			return nil
		})
		if err == nil {
			for _, r := range ws.Replicas {
				workspace.ForgetRuns(st.Dir(), c.Name, r.Agent)
			}
			rt.journal(ctx).Record(ctx, "ws_remove", c.Name, "forgot; files kept")
		}
		err = rt.finish(map[string]any{"workspace": c.Name, "forgotten": err == nil}, err)
		return err
	}

	machine := ""
	if c.Offsite && !c.Force {
		machine, err = ensureMachine(ctx, cfg, st)
		if err != nil {
			return err
		}
	}
	guard := deletionGuard(cfg, st)
	opts := workspace.RetireOptions{StateDir: st.Dir(), ArchiveDir: cfg.Backup.ArchiveDir, Stop: c.Stop, StopTimeout: c.Timeout, Discard: c.Force, Timeout: cfg.Sync.CloneTimeout, Guard: guard, Now: rt.Now}
	retired := map[string]workspace.Retired{}
	var doc retiredJSON
	kept := 0
	for _, r := range ws.Replicas {
		var paths []string
		for _, l := range workspace.OfAgent(copies, r.Agent) {
			if c.Offsite && !c.Force && gitops.HasGitDir(l.Path) {
				cs := st.CopyAt(c.Name, l.Agent, l.Path)
				if cs != nil {
					job := copyJobFor(cfg, st, ws, l.Agent, *cs, true, rt.Logger(ctx))
					job.offsite = copyOffsite(cfg, st, machine, c.Name, *cs, job.sshKey)
					errs := runCopies(ctx, rt.Logger(ctx), []copyJob{job}, 1)[0].failed()
					if len(errs) > 0 {
						kept++
						fmt.Fprintf(rt.Err, "  %s: kept, it couldn't be taken offsite: %v\n", l.Label(spec), errors.Join(errs...))
						doc.Kept = append(doc.Kept, targetError{l.Label(spec), "couldn't be taken offsite: " + errors.Join(errs...).Error()})
						continue
					}
				}
			}
			paths = append(paths, l.Path)
		}
		if len(paths) == 0 {
			continue
		}
		res := workspace.Retire(ctx, spec, ws, r.Agent, paths, opts)
		retired[r.Agent] = res
		kept += len(res.Kept)
		reportRetired(rt.Out, rt.Err, rt.home(), spec, res, rt.Quiet)
		doc.add(spec, res)
	}
	err = recordRetired(ctx, cfg, st, c.Name, retired, kept == 0)
	if err != nil {
		return err
	}
	if doc.Removed == nil {
		doc.Removed = []copyRefJSON{}
	}
	if kept > 0 {
		err = rt.finish(doc, outcome(kept, len(copies), "copies of %q could not be removed and are still recorded", c.Name))
		return err
	}
	// Made anew: the copies just removed are no longer recorded.
	guard = deletionGuard(cfg, st)
	err = workspace.RemoveCache(guard, spec.Settings.CacheDir)
	if err != nil {
		rt.Logger(ctx).Warn("workspace removed, but not its agents' cache", "workspace", c.Name, "error", err)
	}
	rt.journal(ctx).Record(ctx, "ws_remove", c.Name, "")
	err = rt.finish(doc, nil)
	return err
}

// reportRetired prints what a retirement removed, the ignored files that went
// with it, and what it kept.
func reportRetired(out, errOut io.Writer, home string, spec *workspace.Spec, r workspace.Retired, quiet bool) {
	archived := map[string]state.ArchiveEntry{}
	for _, a := range r.Archives {
		archived[a.Source] = a
	}
	for _, l := range r.Removed {
		if quiet {
			continue
		}
		archive, saved := archived[l.Path]
		if saved {
			fmt.Fprintf(out, "  %s: removed, %s archived to %s\n", l.Label(spec), cmp.Or(archive.Work, "unique work"), human.Tildify(archive.Path, home))
		} else {
			fmt.Fprintf(out, "  %s: removed\n", l.Label(spec))
		}
		found, held := r.Ignored[l.Path]
		if held {
			fmt.Fprintf(out, "    deleted %s%s\n", found, found.Fate())
		}
	}
	for _, k := range r.Kept {
		fmt.Fprintf(errOut, "  %s: kept: %v\n", k.Label(spec), k.Err)
	}
}

// recordRetired drops the retired copies from state with their tombstones
// and archives, forgetting the workspace when forget is set and nothing of
// it is left, then tidies the directories and leases they left.
func recordRetired(ctx context.Context, cfg *config.Config, st *state.State, name string, retired map[string]workspace.Retired, forget bool) error {
	err := st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
		ws := st.Workspaces[name]
		if ws == nil {
			return nil
		}
		for agent, r := range retired {
			workspace.DropCopies(ws, agent, r.Paths()...)
			st.Bury(r.Tombstones, r.Archives)
		}
		if forget && (len(ws.Replicas) == 0 || ws.Isolation == config.IsolationShared) {
			delete(st.Workspaces, name)
		}
		return nil
	})
	if err != nil {
		return err
	}
	keep := cfg.KeepDirs(st.Dir())
	for agent, r := range retired {
		for _, p := range r.Paths() {
			pathutil.RemoveEmptyParents(p, keep)
		}
		ws := st.Workspaces[name]
		gone := ws == nil || ws.Replica(agent) == nil
		if gone {
			workspace.ForgetRuns(st.Dir(), name, agent)
		}
	}
	return nil
}

// operationalSpec returns a created workspace as state records it, the
// source of truth for what exists on disk.
func operationalSpec(ctx context.Context, rt *Runtime, name string) (*workspace.Spec, *state.State, error) {
	// A config that doesn't load doesn't stop work on a workspace that exists.
	s, _ := open(ctx, rt)
	if s.st == nil {
		return nil, nil, s.stErr
	}
	ws, ok := s.st.Workspaces[name]
	if !ok {
		err := fmt.Errorf("workspace %q is not created; run 'gitstead ws create %s' first", name, name)
		return nil, nil, err
	}
	spec := workspace.FromState(s.cfg, s.st, ws)
	return spec, s.st, nil
}
