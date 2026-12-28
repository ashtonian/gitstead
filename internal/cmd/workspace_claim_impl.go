package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/filelock"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// WSClaimCmd claims a replica of its own for a running agent's subagent.
type WSClaimCmd struct {
	For   string `help:"The running agent to claim for, as workspace/agent (default $GITSTEAD_WORKSPACE/$GITSTEAD_AGENT, which 'ws run' sets, else the agent whose replica --at is in)."`
	At    string `help:"Where the subagent was to work: the folder the claimer is in (default the current one). The claim prints the new replica's counterpart of it."`
	Label string `help:"What the claim is for, shown in ws status, such as the subagent's name."`
	Hook  string `help:"Read the claim from an agent's hook input on stdin and answer as the hook must: claude-worktree-create." enum:",claude-worktree-create" default:""`
}

// claimJSON is what ws claim took.
type claimJSON struct {
	Workspace string `json:"workspace"`
	Agent     string `json:"agent"`
	For       string `json:"for"`
	// Path is the new replica's counterpart of where the claimer was.
	Path    string `json:"path"`
	Replica string `json:"replica"`
	New     bool   `json:"new"`
}

func (c *WSClaimCmd) Run(ctx context.Context, rt *Runtime) error {
	out, restore := answerTo(rt, c.Hook != "")
	defer restore()
	if c.Hook != "" {
		in, err := claudeHookInputFor(c.Hook)
		if err != nil {
			return err
		}
		c.At, c.Label = orDefault(c.At, in.Cwd), orDefault(c.Label, in.Name)
	}
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	at, err := absDir(c.At)
	if err != nil {
		return err
	}
	name, parent, err := c.parent(st, at)
	if err != nil {
		return err
	}
	holder := agents.Holder{Started: time.Now(), Parent: &parent, Label: c.Label}
	picked, err := claimReplica(ctx, rt, cfg, st, name, holder)
	if err != nil {
		return err
	}
	ws := st.Workspaces[name]
	r := ws.Replica(picked.Agent)
	doc := claimJSON{
		Workspace: name, Agent: picked.Agent, For: name + "/" + parent.Agent,
		Path: counterpart(ws, parent.Agent, at, r), Replica: r.Path, New: picked.New,
	}
	if rt.JSON {
		err = rt.Emit(doc)
		return err
	}
	if !rt.Quiet && c.Hook == "" {
		fmt.Fprintf(os.Stderr, "gitstead: claimed %s/%s for a subagent of %s\n", name, picked.Agent, parent.Agent)
	}
	_, err = fmt.Fprintln(out, doc.Path)
	return err
}

// parent is the run a claim is for, and its workspace: --for, else the
// agent 'ws run' started this under, else the one whose replica at is in.
// A claim made from a subagent's replica is its parent run's: every claim
// lasts as long as a run does. Started under a run (GITSTEAD_RUN) that has
// since ended, it claims for no later run of the same agent. In a replica
// several profiles' runs share, the run is the one it was started under;
// without one, it must be the only run there.
func (c *WSClaimCmd) parent(st *state.State, at string) (string, agents.RunRef, error) {
	name, agent, found := strings.Cut(c.For, "/")
	if c.For != "" && !found {
		err := fmt.Errorf("--for %q: give workspace/agent", c.For)
		return "", agents.RunRef{}, err
	}
	if c.For == "" {
		name, agent = os.Getenv("GITSTEAD_WORKSPACE"), os.Getenv("GITSTEAD_AGENT")
	}
	if name == "" || agent == "" {
		name, agent = placeOf(st, at)
	}
	if name == "" || agent == "" {
		err := fmt.Errorf("%s is in no agent's replica, and no agent is named: claim from inside a run 'gitstead ws run' started, or pass --for workspace/agent", at)
		return "", agents.RunRef{}, err
	}
	path := agents.LeasePath(st.Dir(), name, agent)
	held := agents.Holders(path)
	switch {
	case len(held) == 0:
		err := fmt.Errorf("%s/%s isn't running: a claim lasts as long as the run that takes it, so only a running agent can take one", name, agent)
		return "", agents.RunRef{}, err
	case held[0].Claim():
		parent := *held[0].Parent
		return name, parent, nil
	}
	caller := callerRunOf(name, agent)
	if caller != nil {
		for _, h := range held {
			run := h.Ref(agent)
			if run.Is(*caller) {
				return name, run, nil
			}
		}
		err := fmt.Errorf("the run of %s/%s this was started under (pid %d) has ended", name, agent, caller.PID)
		return "", agents.RunRef{}, err
	}
	if len(held) > 1 {
		err := fmt.Errorf("%d runs share %s/%s; claim from inside the one the claim is for", len(held), name, agent)
		return "", agents.RunRef{}, err
	}
	run := held[0].Ref(agent)
	return name, run, nil
}

// callerRun is the run this command was started under, from the
// environment ws run gives an agent's command; nil outside one, as in the
// shell a run leaves behind.
func callerRun() *agents.RunRef {
	agent := os.Getenv("GITSTEAD_AGENT")
	run := os.Getenv(config.RunVar)
	pid, err := strconv.Atoi(run)
	if agent == "" || err != nil {
		return nil
	}
	ref := &agents.RunRef{Agent: agent, PID: pid}
	return ref
}

// callerRunOf is callerRun when that is a run of workspace's agent, nil
// otherwise: agents of different workspaces have the same names, so the
// agent's alone doesn't say whose run this was started under.
func callerRunOf(workspace, agent string) *agents.RunRef {
	run := callerRun()
	if run == nil || run.Agent != agent {
		return nil
	}
	if os.Getenv("GITSTEAD_WORKSPACE") != workspace {
		return nil
	}
	return run
}

// counterpart is r's folder that corresponds to at, in parent's replica:
// the same copy's, or wherever at is within the replica, else r's own.
func counterpart(ws *state.WorkspaceState, parent, at string, r *state.ReplicaState) string {
	from := ws.Replica(parent)
	if from == nil {
		return r.Path
	}
	root := resolvedPath(from.Path)
	rel, inside := pathutil.Below(root, at)
	if !inside || rel == "." {
		return r.Path
	}
	path := filepath.Join(r.Path, rel)
	_, err := os.Stat(path)
	if err != nil {
		return r.Path
	}
	return path
}

// WSWhereCmd prints where a run started in a folder would run: the
// workspace, and the agent whose replica the folder is in, or none in the
// workspace's own folder, where it would claim one. It fails where ws run
// would need names: outside every workspace, and in a shared folder. For
// shell launchers deciding whether to start an agent through ws run.
type WSWhereCmd struct {
	Dir string `arg:"" optional:"" help:"The folder (default the current one)."`
}

func (c *WSWhereCmd) Run(ctx context.Context, rt *Runtime) error {
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	at, err := absDir(c.Dir)
	if err != nil {
		return err
	}
	name, agent := placeOf(st, at)
	if name == "" {
		err = fmt.Errorf("%s is in no workspace's folder", at)
		return err
	}
	if st.Workspaces[name].Isolation == config.IsolationShared {
		err = fmt.Errorf("%s is %s's shared folder, which every agent works in: name the agent to run", at, name)
		return err
	}
	if rt.JSON {
		doc := map[string]string{"workspace": name, "agent": agent}
		err = rt.Emit(doc)
		return err
	}
	where := strings.TrimSpace(name + " " + agent)
	fmt.Println(where)
	return nil
}

// WSReleaseCmd releases a subagent's claim.
type WSReleaseCmd struct {
	Target string `arg:"" optional:"" help:"The claimed replica: a path in it, or workspace/agent (default the current folder)."`
	Keep   bool   `help:"Keep a replica made past the workspace's agents even when it holds no unique work; by default it is removed. A sync still retires it once it is idle for shrink_after."`
	Hook   string `help:"Read what to release from an agent's hook input on stdin: claude-worktree-remove." enum:",claude-worktree-remove" default:""`
}

func (c *WSReleaseCmd) Run(ctx context.Context, rt *Runtime) error {
	_, restore := answerTo(rt, c.Hook != "")
	defer restore()
	if c.Hook != "" {
		in, err := claudeHookInputFor(c.Hook)
		if err != nil {
			return err
		}
		c.Target = orDefault(c.Target, in.WorktreePath)
	}
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	name, agent, err := c.target(st)
	if err != nil {
		return err
	}
	// From inside a run, only that run's own claims: a late release never
	// ends a claim another run took since.
	path := agents.LeasePath(st.Dir(), name, agent)
	err = agents.Unclaim(path, callerRun())
	switch {
	case errors.Is(err, agents.ErrRunning):
		err = fmt.Errorf("%s/%s is an agent's own run, not a subagent's claim; 'gitstead ws stop %s %s' ends runs", name, agent, name, agent)
		return err
	case errors.Is(err, agents.ErrNotClaimed):
		err = fmt.Errorf("%s/%s: %w", name, agent, err)
		return err
	case err != nil:
		return err
	}
	doc := map[string]any{"workspace": name, "agent": agent, "released": true, "removed": false}
	if !c.Keep {
		removed, err := reapOnDemand(ctx, rt, cfg, st, name, agent)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gitstead: %s/%s released, but %v\n", name, agent, err)
		}
		doc["removed"] = removed
	}
	if rt.JSON {
		err = rt.Emit(doc)
		return err
	}
	if !rt.Quiet {
		fmt.Fprintf(os.Stderr, "gitstead: released %s/%s\n", name, agent)
	}
	return nil
}

// target is the replica c names: workspace/agent, else the one its path,
// or the current folder, is in.
func (c *WSReleaseCmd) target(st *state.State) (string, string, error) {
	name, agent, found := strings.Cut(c.Target, "/")
	named := found && !filepath.IsAbs(c.Target) && st.Workspaces[name] != nil
	if named {
		r := st.Workspaces[name].Replica(agent)
		if r == nil {
			err := fmt.Errorf("no agent %q in workspace %q", agent, name)
			return "", "", err
		}
		return name, agent, nil
	}
	at, err := absDir(c.Target)
	if err != nil {
		return "", "", err
	}
	name, agent = placeOf(st, at)
	if agent == "" {
		err = fmt.Errorf("%s is in no workspace's replica", at)
		return "", "", err
	}
	return name, agent, nil
}

// claimReplica takes a replica of workspace name for holder, a run or a
// subagent's claim (see workspace.Pick), and readies it: a new one's copies
// are made, then it starts afresh at its base, freshly fetched. On failure
// nothing stays taken.
//
// A replica can turn out to hold work. A new one comes with its name's last
// agent's: a worktree's branch outlives the worktree. A reused one's commits
// may have been on a remote branch deleted since its last fetch. Such a
// replica is kept, holding the work for its agent to find, and the claim
// goes on to the next. Pick passes over what a pass left holding work, so
// the replicas there are and max_agents bound the passes.
//
// Only replicas holding work as of their last fetch leave it none, and they may
// have landed since: those are fetched and asked once more before it refuses.
//
// So is a replica passed over that can't be readied for a reason of its own,
// such as a lock a crashed git command left in it: it would fail every claim
// for as long as that lasts. What would fail every replica ends the claim,
// as failing to ready a replica just made does.
//
// With still none free, the claim reclaims the replica holding work that
// has been idle longest past reclaim_after (reclaimForClaim), else refuses,
// saying of each held replica how to free it.
func claimReplica(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, name string, holder agents.Holder) (*workspace.Picked, error) {
	var unready []string
	// fetched is the refusal before the refetch, which the passes after it
	// take for what no fetch changes.
	var fetched *workspace.NoneFreeError
	for {
		err := st.Reload() // other commands change it during a pass
		if err != nil {
			return nil, err
		}
		ws := st.Workspaces[name]
		if ws == nil {
			err = fmt.Errorf("workspace %q is not created; run 'gitstead ws create %s' first", name, name)
			return nil, err
		}
		spec := workspace.FromState(cfg, st, ws)
		if spec.Shared() {
			err = fmt.Errorf("every agent of %q works in its one folder, so it has no replica to claim", name)
			return nil, err
		}
		picked, err := workspace.Pick(ctx, spec, ws, st.Dir(), holder, unready, fetched)
		var none *workspace.NoneFreeError
		refused := errors.As(err, &none)
		// Only a replica commits alone hold can turn vacant by fetching: with
		// none, another pass would find what this one did.
		if refused && len(none.Freeable) > 0 && fetched == nil {
			fetched = none
			refetchReplicas(ctx, cfg, st, spec, none.Freeable)
			continue
		}
		if refused {
			picked, err = reclaimForClaim(ctx, rt, cfg, st, spec, holder, none)
			return picked, err
		}
		if err != nil {
			return nil, err
		}
		// Pick inspects the replicas before it, which takes time, too.
		err = st.Reload()
		if err != nil {
			picked.Release()
			return nil, err
		}
		if !stillFree(st.Workspaces[name], picked) {
			picked.Release()
			continue
		}
		vacant, landed, err := readyReplica(ctx, rt, cfg, st, name, picked, false)
		reportLanded(rt, name, picked.Agent, landed)
		if err != nil {
			picked.Release()
			endsClaim := picked.New || failsEveryReplica(ctx, err)
			if endsClaim {
				err = fmt.Errorf("readying %s/%s: %w", name, picked.Agent, err)
				return nil, err
			}
			unready = append(unready, picked.Agent)
			fmt.Fprintf(os.Stderr, "gitstead: passing over %s/%s: %v\n", name, picked.Agent, err)
			continue
		}
		if vacant {
			return picked, nil
		}
		picked.Release()
		found := "has commits origin doesn't have any more"
		if picked.New {
			found = "was made on a branch holding its last agent's work"
		}
		fmt.Fprintf(os.Stderr, "gitstead: %s/%s %s; kept it for that work, claiming another\n", name, picked.Agent, found)
	}
}

// failsEveryReplica reports whether err, from readying a replica under ctx,
// is likely to come back with every other. Submodules that can't be checked
// out are one such, and leave the replica with changes, which hold it: going on
// would do that to the next one too. The ignored files each is given come from
// the same clone, and each cleaned one runs the same hooks.
func failsEveryReplica(ctx context.Context, err error) bool {
	var submodules *gitops.SubmoduleError
	var carry *gitops.CarryError
	var hooks *hook.Error
	everyones := ctx.Err() != nil ||
		errors.Is(err, errRepoUnfetched) ||
		errors.Is(err, filelock.ErrLocked) ||
		errors.As(err, &submodules) ||
		errors.As(err, &carry) ||
		errors.As(err, &hooks)
	return everyones
}

// readyReplica makes picked's copies when it is new, fetches its repos and
// starts it afresh, unless it then holds an agent's work (false). A replica
// a claim reclaimed starts afresh whatever its branch brings back: the work
// its last agent left there, which starting afresh archives. It returns the
// archives starting afresh made, recorded already, failing or not.
func readyReplica(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, name string, picked *workspace.Picked, reclaimed bool) (bool, []state.ArchiveEntry, error) {
	if picked.New {
		err := makeReplica(ctx, rt, cfg, st, name, picked.Agent)
		if err != nil {
			return false, nil, err
		}
	}
	spec := workspace.FromState(cfg, st, st.Workspaces[name])
	err := fetchReplica(ctx, cfg, st, spec, picked.Agent)
	if err != nil {
		return false, nil, err
	}
	vacant := reclaimed
	if !reclaimed {
		vacant, err = workspace.Vacant(ctx, spec, picked.Agent)
	}
	if err != nil || !vacant {
		return false, nil, err
	}
	used := !picked.New
	archives, err := startAfresh(ctx, cfg, st, spec, picked.Agent, used)
	if err != nil {
		return false, archives, err
	}
	return true, archives, nil
}

// reportLanded says where starting agent's replica of workspace name afresh
// archived its last agent's landed commits, and the ignored files kept of
// those it cleaned.
func reportLanded(rt *Runtime, name, agent string, archives []state.ArchiveEntry) {
	if rt.Quiet {
		return
	}
	for _, a := range archives {
		fmt.Fprintf(os.Stderr, "gitstead: %s/%s: what its last agent left, merged since or ignored by git, archived to %s (%s)\n", name, agent, tildify(a.Path), a.Work)
	}
}

// stillFree reports whether ws, read once picked's lease is held, still has its
// replica as Pick found it: there and not being retired, or yet to be made.
func stillFree(ws *state.WorkspaceState, picked *workspace.Picked) bool {
	if ws == nil {
		return false
	}
	r := ws.Replica(picked.Agent)
	if r == nil {
		return picked.New
	}
	free := !picked.New && r.Retiring.IsZero()
	return free
}

// refetchLimit bounds how long a claim about to refuse waits for its fetches
// altogether.
const refetchLimit = 30 * time.Second

// refetchReplicas brings up to date what the named agents' replicas know of
// origin -- those Pick found commits alone hold, which that can free, or
// couldn't read (NoneFreeError.Freeable) -- saying which it couldn't: those
// go by what they knew. Fetching one it can't read prunes refs to commits
// the replica doesn't have.
func refetchReplicas(ctx context.Context, cfg *config.Config, st *state.State, spec *workspace.Spec, names []string) {
	var targets []workspace.Located
	for _, agent := range names {
		targets = append(targets, workspace.OfAgent(spec.Targets(), agent)...)
	}
	fctx, cancel := context.WithTimeout(ctx, refetchLimit)
	defer cancel()
	results := fetchCopies(fctx, cfg, st, spec, targets, fetchPushed(spec))
	timedOut := errors.Is(fctx.Err(), context.DeadlineExceeded)
	if timedOut {
		fmt.Fprintf(os.Stderr, "gitstead: fetching the replicas of %s that hold work took over %s; going by the last fetch ('gitstead ws fetch %s' has longer)\n", spec.Name, refetchLimit, spec.Name)
		return
	}
	for _, r := range results {
		if r.Err != nil {
			fmt.Fprintf(os.Stderr, "gitstead: fetching %s: %v\n", r.Path, r.Err)
		}
	}
}

// vacantOnceFetched fetches agent's replica, then asks whether it is vacant.
// The fetch drops the remote branches deleted since the last one, and with
// them what showed their commits were pushed.
func vacantOnceFetched(ctx context.Context, cfg *config.Config, st *state.State, spec *workspace.Spec, agent string) (bool, error) {
	err := fetchReplica(ctx, cfg, st, spec, agent)
	if err != nil {
		return false, err
	}
	vacant, err := workspace.Vacant(ctx, spec, agent)
	return vacant, err
}

// fetchReplica fetches the copies of agent's replica as a claim does before
// asking whether it holds work, or starting it afresh.
func fetchReplica(ctx context.Context, cfg *config.Config, st *state.State, spec *workspace.Spec, agent string) error {
	targets := workspace.OfAgent(spec.Targets(), agent)
	var errs []error
	for _, r := range fetchCopies(ctx, cfg, st, spec, targets, fetchPushed(spec)) {
		if r.Err != nil {
			errs = append(errs, fmt.Errorf("fetching %s: %w", r.Path, r.Err))
		}
	}
	err := errors.Join(errs...)
	return err
}

// makeReplica makes the copies of agent's new replica of workspace name,
// which a claim holds, as ws ensure makes missing copies, and nothing else
// of the workspace.
func makeReplica(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, name, agent string) error {
	decl := cfg.FindWorkspace(name)
	if decl == nil {
		err := fmt.Errorf("workspace %q isn't declared in config, so it has no max_agents to grow to", name)
		return err
	}
	scope := workspace.Scope{
		Only: func(n string) bool {
			same := n == name
			return same
		},
		Grow: map[string][]string{name: {agent}},
	}
	prefix := name + "/" + agent
	include := func(a reconcile.Action) bool {
		mine := a.Target == prefix || strings.HasPrefix(a.Target, prefix+"/")
		included := mine && reconcile.Safe(a)
		return included
	}
	plan := workspace.Compute(ctx, cfg, st, scope)
	results := workspace.Apply(ctx, cfg, reconcileEnv(cfg, st), plan, scope, include)
	rt.noteChanges(ctx, plan, results)
	var errs []error
	for _, r := range results {
		if r.Err != nil && include(r.Action) {
			errs = append(errs, fmt.Errorf("%s: %w", r.Action.Target, r.Err))
		}
	}
	for _, b := range plan.Blocked {
		if b.Target == prefix || strings.HasPrefix(b.Target, prefix+"/") {
			errs = append(errs, fmt.Errorf("%s: %s", b.Target, b.Reason))
		}
	}
	err := errors.Join(errs...)
	if err != nil {
		return err
	}
	made := st.Workspaces[name].Replica(agent)
	if made == nil {
		err = fmt.Errorf("no copy of %s was made", prefix)
		return err
	}
	return nil
}

// startAfresh puts each copy of agent's replica, fetched, back on the
// agent's branch at its base, records the archives of the commits that
// leaves on no branch -- a vacant replica's are its last agent's landed
// ones -- and forgets the pull request that agent published from it. With
// used, the replica was another agent's: copies whose ignored files are to be
// cleaned are, and get their post_create hooks again. It returns those
// archives, failing or not.
func startAfresh(ctx context.Context, cfg *config.Config, st *state.State, spec *workspace.Spec, agent string, used bool) ([]state.ArchiveEntry, error) {
	archives, startErr := spec.StartAfresh(ctx, st.Workspaces[spec.Name], agent, cfg.Backup.ArchiveDir, used)
	err := st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
		st.Bury(nil, archives)
		ws := st.Workspaces[spec.Name]
		if ws == nil || startErr != nil {
			return nil
		}
		r := ws.Replica(agent)
		if r == nil {
			return nil
		}
		for i := range r.Copies {
			r.Copies[i].PR, r.Copies[i].Request, r.Copies[i].Published = "", nil, time.Time{}
		}
		return nil
	})
	err = errors.Join(startErr, err)
	if err != nil || !used {
		return archives, err
	}
	err = rerunPostCreate(ctx, cfg, st, spec, agent)
	return archives, err
}

// reapOnDemand removes agent's replica of workspace name when it was made
// past the agents the workspace always has and is vacant, freshly fetched: no
// one resumes such a replica by name. It reports whether it removed it.
// Retiring takes the lease, so a replica a new run or claim took meanwhile
// is kept.
func reapOnDemand(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, name, agent string) (bool, error) {
	ws := st.Workspaces[name]
	if ws == nil {
		return false, nil
	}
	spec := workspace.FromState(cfg, st, ws)
	r := spec.Replica(agent)
	if r == nil || !r.OnDemand {
		return false, nil
	}
	vacant, err := vacantOnceFetched(ctx, cfg, st, spec, agent)
	if err != nil {
		err = fmt.Errorf("kept: %w", err)
		return false, err
	}
	if !vacant {
		return false, nil
	}
	guard := deletionGuard(cfg, st)
	opts := workspace.RetireOptions{StateDir: st.Dir(), ArchiveDir: cfg.Backup.ArchiveDir, Timeout: cfg.Sync.CloneTimeout, Guard: guard}
	retired := workspace.Retire(ctx, spec, ws, agent, nil, opts)
	reportIgnoredDeleted(rt, spec, retired)
	byAgent := map[string]workspace.Retired{agent: retired}
	err = recordRetired(ctx, cfg, st, name, byAgent, false)
	if err != nil {
		err = fmt.Errorf("recording %s/%s's removal: %w", name, agent, err)
		return false, err
	}
	if len(retired.Kept) > 0 {
		err = fmt.Errorf("kept %s: %w", retired.Kept[0].Label(spec), retired.Kept[0].Err)
		return false, err
	}
	removed := len(retired.Removed) > 0
	return removed, nil
}

// placeOf finds dir among recorded workspaces: the workspace whose folder
// it is in, and the agent whose replica it is in (replicaAt) -- "" in the
// workspace's own folder, or in a shared one, which is every agent's.
func placeOf(st *state.State, dir string) (name, agent string) {
	name, agent = replicaAt(st, dir)
	if agent != "" && st.Workspaces[name].Isolation != config.IsolationShared {
		return name, agent
	}
	name, agent = "", ""
	dir = resolvedPath(dir)
	best := -1
	for _, w := range st.Workspaces {
		root := resolvedPath(w.Dir)
		if len(root) > best && pathutil.Within(root, dir) {
			name, best = w.Name, len(root)
		}
	}
	return name, agent
}

// absDir is dir, default the current folder, absolute and with its symlinks
// resolved.
func absDir(dir string) (string, error) {
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = wd
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	resolved := resolvedPath(abs)
	return resolved, nil
}

// answerTo returns where a command's answer goes: for a hook, the real
// stdout, the one line the hook reads, with everything else sent to stderr
// until restore, as --json does.
func answerTo(rt *Runtime, hook bool) (out io.Writer, restore func()) {
	if !hook || rt.JSON {
		restore = func() {}
		return os.Stdout, restore
	}
	stdout := os.Stdout
	rt.Out, os.Stdout = stdout, os.Stderr
	restore = func() { os.Stdout = stdout }
	return stdout, restore
}

// claudeHookInput is what a Claude Code hook passes on stdin.
type claudeHookInput struct {
	Event        string `json:"hook_event_name"`
	Cwd          string `json:"cwd"`
	Name         string `json:"name"`
	WorktreePath string `json:"worktree_path"`
}

// claudeHookInputFor reads hook's input from stdin.
func claudeHookInputFor(hook string) (claudeHookInput, error) {
	var in claudeHookInput
	stdin := int(os.Stdin.Fd())
	if term.IsTerminal(stdin) {
		err := fmt.Errorf("--hook %s reads the hook's input on stdin", hook)
		return in, err
	}
	data := readStdin(os.Stdin, 1<<20, 5*time.Second)
	err := json.Unmarshal(data, &in)
	if err != nil {
		err = fmt.Errorf("reading %s hook input: %w", hook, err)
		return in, err
	}
	return in, nil
}
