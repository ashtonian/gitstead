package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/claims"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/pathutil"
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
	answer, chatter := answerTo(rt, c.Hook != "")
	rt.Out = chatter
	defer func() { rt.Out = answer }()
	if c.Hook != "" {
		in, err := claudeHookInputFor(rt.In, c.Hook)
		if err != nil {
			return err
		}
		c.At, c.Label = cmp.Or(c.At, in.Cwd), cmp.Or(c.Label, in.Name)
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
	req := claims.Request{For: c.For, At: at, Label: c.Label, Caller: rt.caller()}
	claimed, err := rt.claims(ctx, cfg, st).ClaimForSubagent(ctx, req, claimReporter{rt})
	if err != nil {
		return err
	}
	doc := claimJSON{
		Workspace: claimed.Workspace, Agent: claimed.Agent, For: claimed.Workspace + "/" + claimed.Parent,
		Path: claimed.Path, Replica: claimed.Replica, New: claimed.New,
	}
	if rt.JSON {
		err = rt.Emit(doc)
		return err
	}
	if !rt.Quiet && c.Hook == "" {
		fmt.Fprintf(rt.Err, "gitstead: claimed %s/%s for a subagent of %s\n", claimed.Workspace, claimed.Agent, claimed.Parent)
	}
	_, err = fmt.Fprintln(answer, doc.Path)
	return err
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
	name, agent := workspace.PlaceOf(st, at)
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
	fmt.Fprintln(rt.Out, where)
	return nil
}

// WSReleaseCmd releases a subagent's claim.
type WSReleaseCmd struct {
	Target string `arg:"" optional:"" help:"The claimed replica: a path in it, or workspace/agent (default the current folder)."`
	Keep   bool   `help:"Keep a replica made past the workspace's agents even when it holds no unique work; by default it is removed. A sync still retires it once it is idle for shrink_after."`
	Hook   string `help:"Read what to release from an agent's hook input on stdin: claude-worktree-remove." enum:",claude-worktree-remove" default:""`
}

func (c *WSReleaseCmd) Run(ctx context.Context, rt *Runtime) error {
	answer, chatter := answerTo(rt, c.Hook != "")
	rt.Out = chatter
	defer func() { rt.Out = answer }()
	if c.Hook != "" {
		in, err := claudeHookInputFor(rt.In, c.Hook)
		if err != nil {
			return err
		}
		c.Target = cmp.Or(c.Target, in.WorktreePath)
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
	released, err := rt.claims(ctx, cfg, st).Release(ctx, name, agent, rt.caller().Run(), c.Keep, claimReporter{rt})
	if err != nil {
		return err
	}
	if released.NotRemoved != nil {
		fmt.Fprintf(rt.Err, "gitstead: %s/%s released, but %v\n", name, agent, released.NotRemoved)
	}
	doc := map[string]any{"workspace": name, "agent": agent, "released": true, "removed": released.Removed}
	if rt.JSON {
		err = rt.Emit(doc)
		return err
	}
	if !rt.Quiet {
		fmt.Fprintf(rt.Err, "gitstead: released %s/%s\n", name, agent)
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
	name, agent = workspace.PlaceOf(st, at)
	if agent == "" {
		err = fmt.Errorf("%s is in no workspace's replica", at)
		return "", "", err
	}
	return name, agent, nil
}

// claimReporter prints on stderr, where a claim's answer doesn't go, what a
// claim does while it works.
type claimReporter struct{ rt *Runtime }

func (r claimReporter) say(format string, args ...any) {
	fmt.Fprintf(r.rt.Err, "gitstead: "+format+"\n", args...)
}

func (r claimReporter) Retired(spec *workspace.Spec, retired workspace.Retired) {
	reportIgnoredDeleted(r.rt, spec, retired)
}

func (r claimReporter) ReplicaMade(applied converge.Applied) {
	r.rt.noteChanges(applied)
}

func (r claimReporter) FetchTimedOut(name string, limit time.Duration) {
	r.say("fetching the replicas of %s that hold work took over %s; going by the last fetch ('gitstead ws fetch %s' has longer)", name, limit, name)
}

func (r claimReporter) FetchFailed(path string, err error) {
	r.say("fetching %s: %v", path, err)
}

func (r claimReporter) StartedAfresh(name, agent string, archives []state.ArchiveEntry) {
	if r.rt.Quiet {
		return
	}
	for _, a := range archives {
		r.say("%s/%s: what its last agent left, merged since or ignored by git, archived to %s (%s)", name, agent, r.rt.tildify(a.Path), a.Work)
	}
}

func (r claimReporter) PassedOver(name, agent string, why error) {
	r.say("passing over %s/%s: %v", name, agent, why)
}

func (r claimReporter) HoldsWork(name, agent string, isNew bool) {
	found := "has commits origin doesn't have any more"
	if isNew {
		found = "was made on a branch holding its last agent's work"
	}
	r.say("%s/%s %s; kept it for that work, claiming another", name, agent, found)
}

func (r claimReporter) LeftOccupied(name, agent string, why error) {
	r.say("leaving %s/%s as it is: %v", name, agent, why)
}

func (r claimReporter) LeftHalfRetired(spec *workspace.Spec, kept workspace.KeptCopy) {
	r.say("reclaiming %s/%s kept %s: %v; 'gitstead ws retire %s %s' finishes it", spec.Name, kept.Agent, kept.Label(spec), kept.Err, spec.Name, kept.Agent)
}

func (r claimReporter) Reclaimed(reclaimed claims.Reclaimed) {
	said := reclaimed.Describe(r.rt.home())
	r.say("%s", said)
}

func (r claimReporter) MaxAgentsRaised(setting config.MaxAgentsSetting) {
	r.say("raised %s's max_agents to %d (%s, in %s)", setting.Workspace, setting.Value, setting.Key, r.rt.tildify(setting.File))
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
	resolved := pathutil.Resolved(abs)
	return resolved, nil
}

// answerTo returns where a command's answer goes and where the rest of what
// it prints does. A hook reads one line on stdout, so everything else goes to
// stderr, as --json has it.
func answerTo(rt *Runtime, hook bool) (answer, chatter io.Writer) {
	if hook && !rt.JSON {
		return rt.Out, rt.Err
	}
	return rt.Out, rt.Out
}

// claudeHookInput is what a Claude Code hook passes on stdin.
type claudeHookInput struct {
	Event        string `json:"hook_event_name"`
	Cwd          string `json:"cwd"`
	Name         string `json:"name"`
	WorktreePath string `json:"worktree_path"`
}

// claudeHookInputFor reads hook's input from stdin.
func claudeHookInputFor(stdin io.Reader, hook string) (claudeHookInput, error) {
	var in claudeHookInput
	if isTerminal(stdin) {
		err := fmt.Errorf("--hook %s reads the hook's input on stdin", hook)
		return in, err
	}
	data := readStdin(stdin, 1<<20, 5*time.Second)
	err := json.Unmarshal(data, &in)
	if err != nil {
		err = fmt.Errorf("reading %s hook input: %w", hook, err)
		return in, err
	}
	return in, nil
}
