package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/sync/errgroup"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/ctxutil"
	"github.com/ashtonian/gitstead/internal/gitops"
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
	runs := agentRuns(st, c.Name)
	if c.Idle {
		inspectIdle(ctx, spec, st, runs)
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
		views := statusViews(spec, st, hs, runs)
		err = rt.Emit(views)
		return err
	}
	printAgents(rt.Out, st, c.Name, runs, c.Idle, rt.Now())
	tw := tabwriter.NewWriter(rt.Out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "COPY\tBRANCH\tSTATE\tUPSTREAM\tAHEAD/BEHIND\tNOTES")
	for _, h := range hs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d/%d\t%s\n",
			shortLabel(spec, h.Located), dashIfEmpty(h.Branch), h.State(), dashIfEmpty(h.Upstream),
			h.Ahead, h.Behind, strings.Join(h.Remarks(), "; "))
	}
	tw.Flush()
	copies := plural(len(hs), "copy", "copies")
	flagged := workspace.Flagged(hs)
	switch {
	case flagged > 0:
		fmt.Fprintf(rt.Out, "\n%s: %d of %d copies need attention\n", c.Name, flagged, len(hs))
	case workspace.OK(hs):
		fmt.Fprintf(rt.Out, "\n%s: %d %s, all up to date\n", c.Name, len(hs), copies)
	default:
		// Work in a copy puts it on its own branch, or behind: nothing to act on.
		fmt.Fprintf(rt.Out, "\n%s: %d %s, none needs attention\n", c.Name, len(hs), copies)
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
		runs map[string]agentRun
	}
	var rows []row
	for _, n := range slices.Sorted(maps.Keys(st.Workspaces)) {
		spec := workspace.FromState(cfg, st, st.Workspaces[n])
		runs := agentRuns(st, n)
		probeStatuses(ctx, cfg, st, n, runs)
		for _, h := range workspace.Health(ctx, spec, spec.Targets()) {
			rows = append(rows, row{spec, h, runs})
		}
	}
	if rt.JSON {
		views := make([]copyStatusJSON, 0, len(rows))
		for _, r := range rows {
			v := healthView(r.spec, r.h)
			v.addRun(r.runs)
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
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d/%d\t%s\n", r.h.Label(r.spec), dashIfEmpty(r.runs[r.h.Agent].state), dashIfEmpty(r.h.Branch), s, r.h.Ahead, r.h.Behind, strings.Join(notes, "; "))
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
	targets, err := agentTargets(spec, c.Agent)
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
				fmt.Fprintf(rt.Out, "  ok    %s (%s)\n", shortLabel(spec, h.Located), dashIfEmpty(h.Branch))
			}
			continue
		}
		fmt.Fprintf(rt.Out, "  FLAG  %s: %s\n", shortLabel(spec, h.Located), strings.Join(remarks, "; "))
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
	results := fetchCopies(ctx, cfg, st, spec, spec.Targets(), gitops.Fetch)
	err = reportOps(rt, spec, "fetched", results)
	return err
}

// errRepoUnfetched reports a copy whose repo couldn't be fetched, as none of
// the repo's copies then can.
var errRepoUnfetched = errors.New("fetching its repo")

// fetchPushed returns the fetch that says which commits of spec's copies are
// pushed and where their base is: all that deciding whether a copy can be
// started afresh or removed needs.
func fetchPushed(spec *workspace.Spec) fetchFunc {
	fetch := func(ctx context.Context, repoPath, sshKey string) error {
		base := spec.BaseRef
		if base == "" {
			base = gitops.DefaultBase(ctx, repoPath)
		}
		err := gitops.FetchPushed(ctx, repoPath, sshKey, base)
		return err
	}
	return fetch
}

// fetchCopies runs fetch, gitops.Fetch or fetchPushed's, on the repos targets
// are copies of, each once -- worktrees share their repo's fetch -- then
// brings each clone up to date from its repo's clone. A copy of a repo
// gitstead can't find is fetched on its own. Each repo and each copy has
// sync.timeout_per_repo. A repo's fetch is retried as sync retries it: one
// that another command is fetching too can fail on a ref both update.
func fetchCopies(ctx context.Context, cfg *config.Config, st *state.State, spec *workspace.Spec, targets []workspace.Located, fetch fetchFunc) []workspace.OpResult {
	sourceOf := make(map[string]string, len(targets)) // by the copy's path
	var sources []string
	for _, t := range targets {
		src := workspace.SourceOf(ctx, t.Copy)
		sourceOf[t.Path] = src
		if src != "" && !slices.Contains(sources, src) {
			sources = append(sources, src)
		}
	}
	errs := make([]error, len(sources))
	var g errgroup.Group
	g.SetLimit(max(cfg.Concurrency, 1))
	for i, src := range sources {
		g.Go(func() error {
			key, rule := repoAt(st, src)
			sync := cfg.ResolveForRepo(key).Sync
			errs[i] = fetchWithin(ctx, sync.TimeoutPerRepo, func(ctx context.Context) error {
				err := fetchWithRetry(ctx, fetch, src, cfg.ResolveSSHKey(key, rule), sync)
				return err
			})
			return nil
		})
	}
	_ = g.Wait()
	fetched := make(map[string]error, len(sources))
	for i, src := range sources {
		fetched[src] = errs[i]
	}
	results := workspace.ForEach(ctx, targets, cfg.Concurrency, func(ctx context.Context, t workspace.Located) (string, bool, error) {
		src := sourceOf[t.Path]
		if src != "" && fetched[src] != nil {
			err := fmt.Errorf("%w at %s: %w", errRepoUnfetched, src, fetched[src])
			return "", false, err
		}
		// A worktree has what its repo just fetched.
		worktree := spec.Isolation == config.IsolationWorktree || spec.Shared()
		if src != "" && worktree {
			return "", false, nil
		}
		err := fetchWithin(ctx, cfg.ResolveForRepo(t.Repo).Sync.TimeoutPerRepo, func(ctx context.Context) error {
			if src == "" {
				err := fetch(ctx, t.Path, t.SSHKey)
				return err
			}
			err := gitops.RefreshFromSource(ctx, t.Path, src)
			return err
		})
		return "", false, err
	})
	return results
}

// fetchWithin runs fetch within limit, sync.timeout_per_repo's.
func fetchWithin(ctx context.Context, limit time.Duration, fetch func(context.Context) error) error {
	fctx, cancel := ctxutil.WithTimeout(ctx, limit)
	defer cancel()
	err := fetch(fctx)
	err = ctxutil.TimedOut(fctx, err, "fetch", limit, "sync.timeout_per_repo")
	return err
}

// repoAt is the key of the tracked repo whose clone is at path, and the rule
// that discovered it; "" when there is none.
func repoAt(st *state.State, path string) (key, rule string) {
	for k, r := range st.Repos {
		if r.LocalPath == path {
			return k, r.DiscoveredBy
		}
	}
	return "", ""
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
	spec, _, err := operationalSpec(ctx, rt, c.Name)
	if err != nil {
		return err
	}
	targets, err := agentTargets(spec, c.Agent)
	if err != nil {
		return err
	}
	results := workspace.ForEach(ctx, targets, cfg.Concurrency, func(ctx context.Context, t workspace.Located) (string, bool, error) {
		committed, err := gitops.Commit(ctx, t.Path, c.Message, c.AddAll)
		if err != nil {
			return "", false, err
		}
		if !committed {
			return "nothing to commit", true, nil
		}
		return "committed", false, nil
	})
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
	targets := spec.Targets()
	var unsaved map[string]error
	if c.BackupFirst {
		unsaved = backupDirtyCopies(ctx, rt, cfg, spec, targets)
	}

	// git pull fetches a branch's upstream itself. A branch without one is
	// brought up to what it started from instead, which is fetched first as
	// ws fetch fetches it: its repo's clone once, then each clone copy's view
	// of origin from that.
	baselines := map[string]workspace.Baseline{}
	var fromBase []workspace.Located
	for _, t := range targets {
		if !gitops.HasGitDir(t.Path) || unsaved[t.Path] != nil {
			continue
		}
		b := spec.Baseline(ctx, t)
		baselines[t.Path] = b
		if b.Upstream == "" && b.Ref != "" {
			fromBase = append(fromBase, t)
		}
	}
	unfetched := map[string]error{}
	for _, r := range fetchCopies(ctx, cfg, st, spec, fromBase, gitops.Fetch) {
		if r.Err != nil {
			unfetched[r.Path] = r.Err
		}
	}

	results := workspace.ForEachByRepo(ctx, targets, cfg.Concurrency, func(ctx context.Context, t workspace.Located) (string, bool, error) {
		b, present := baselines[t.Path]
		switch {
		case unsaved[t.Path] != nil:
			err := fmt.Errorf("not pulled, safety backup failed: %w", unsaved[t.Path])
			return "", false, err
		case !present:
			err := fmt.Errorf("not pulled: it is missing; 'gitstead ws ensure %s' makes missing copies", spec.Name)
			return "", false, err
		case unfetched[t.Path] != nil:
			err := fmt.Errorf("not pulled: %w", unfetched[t.Path])
			return "", false, err
		case b.Upstream != "":
			out, err := gitops.Pull(ctx, t.Path, t.SSHKey, !c.Rebase, c.Rebase)
			last := lastLine(out)
			return last, false, err
		}
		out, skipped, err := workspace.UpdateToBase(ctx, t.Path, b.Ref, c.Rebase)
		return out, skipped, err
	})
	err = reportOps(rt, spec, "pulled", results)
	return err
}

// backupDirtyCopies backs up every copy with uncommitted work before an
// operation that changes it, so a bad pull never loses it. It returns the
// copies, by path, whose backup failed, which the operation must leave alone.
func backupDirtyCopies(ctx context.Context, rt *Runtime, cfg *config.Config, spec *workspace.Spec, targets []workspace.Located) map[string]error {
	failed := map[string]error{}
	for _, t := range targets {
		if !gitops.HasGitDir(t.Path) {
			continue
		}
		backup := backupConfigFor(cfg.ResolveForRepo(t.Repo))
		br, err := gitops.Backup(ctx, t.Path, backup)
		if err != nil {
			failed[t.Path] = err
			continue
		}
		if br.Dirty() && !rt.Quiet {
			fmt.Fprintf(rt.Out, "  safety backup: %s (%s)\n", shortLabel(spec, t), describeBackup(br))
		}
	}
	return failed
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
	spec, _, err := operationalSpec(ctx, rt, c.Name)
	if err != nil {
		return err
	}
	results := workspace.ForEach(ctx, spec.Targets(), cfg.Concurrency, func(ctx context.Context, t workspace.Located) (string, bool, error) {
		out, err := gitops.Push(ctx, t.Path, t.SSHKey, c.SetUpstream)
		last := lastLine(out)
		return last, false, err
	})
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
	targets, err := agentTargets(spec, c.Agent)
	if err != nil {
		return err
	}
	// Each agent's environment, made before the commands run at once: giving
	// an agent its ports writes the state.
	envs := map[string][]string{}
	for _, t := range targets {
		_, made := envs[t.Agent]
		if made {
			continue
		}
		envs[t.Agent], err = agentEnv(ctx, cfg, st, spec.Name, t.Agent)
		if err != nil {
			return err
		}
	}
	results := workspace.ForEach(ctx, targets, cfg.Concurrency, func(ctx context.Context, t workspace.Located) (string, bool, error) {
		cmd := exec.CommandContext(ctx, c.Command[0], c.Command[1:]...)
		cmd.Dir = t.Path
		cmd.Env = append(config.Environ(), envs[t.Agent]...)
		out, err := cmd.CombinedOutput()
		text := strings.TrimRight(string(out), "\n")
		return text, false, err
	})
	failed := 0
	for _, r := range results {
		fmt.Fprintf(rt.Out, "=== %s ===\n", shortLabel(spec, r.Located))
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
	machine := ""
	if c.Offsite {
		machine, err = ensureMachine(ctx, cfg, st)
		if err != nil {
			return err
		}
	}

	var jobs []copyJob
	for _, r := range ws.Replicas {
		if c.Agent != "" && r.Agent != c.Agent {
			continue
		}
		for _, cs := range r.Copies {
			if !gitops.HasGitDir(cs.Path) {
				continue
			}
			job := copyJobFor(cfg, st, ws, r.Agent, cs, true)
			if c.Offsite {
				job.offsite = copyOffsite(cfg, st, machine, c.Name, cs, job.sshKey)
			}
			if job.backup != nil || job.offsite != nil {
				jobs = append(jobs, job)
			}
		}
	}
	outcomes := runCopies(ctx, rt.Logger(ctx), jobs, cfg.Concurrency)
	err = st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
		recordCopies(st, outcomes)
		return nil
	})
	if err != nil {
		err = fmt.Errorf("recording backups: %w", err)
		return err
	}

	saved, failed := 0, 0
	for _, o := range outcomes {
		errs := o.failed()
		if len(errs) > 0 {
			failed++
			fmt.Fprintf(rt.Err, "  %s: %v\n", o.job.label, errors.Join(errs...))
		}
		br := o.backup
		if br != nil {
			if br.Outcome == gitops.BackupSaved {
				saved++
			}
			if br.Dirty() && (!rt.Quiet || len(br.Skipped) > 0) {
				fmt.Fprintf(rt.Out, "  %s: %s\n", o.job.label, describeBackup(br))
			}
		}
		if !o.offsitePlan.Empty() && !rt.Quiet {
			fmt.Fprintf(rt.Out, "  %s: %s\n", o.job.label, describeOffsite(o.offsitePlan, false))
		}
	}
	if !rt.Quiet {
		fmt.Fprintf(rt.Out, "Saved %d new backup(s) for %q\n", saved, c.Name)
	}
	err = rt.finish(copiesJSON(outcomes), outcome(failed, len(jobs), "copies of %q failed to back up", c.Name))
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
	spec, _, err := operationalSpec(ctx, rt, c.Name)
	if err != nil {
		return err
	}
	targets, err := agentTargets(spec, c.Agent)
	if err != nil {
		return err
	}
	if c.Into != "" && len(targets) != 1 {
		err = errors.New("--into needs a single copy (use --agent)")
		return err
	}

	found, failed, attempted := 0, 0, 0
	docs := []restoreJSON{}
	for _, t := range targets {
		label := t.Label(spec)
		if !gitops.HasGitDir(t.Path) {
			fmt.Fprintf(rt.Out, "  %s: not present (run 'gitstead ws ensure %s' to make it again, then restore)\n", label, c.Name)
			continue
		}
		patchDir := cfg.ResolveForRepo(t.Repo).Backup.PatchDir
		b, err := gitops.FindBackup(ctx, t.Path, patchDir, "latest")
		if errors.Is(err, gitops.ErrNoBackup) {
			fmt.Fprintf(rt.Out, "  %s: no local backup found\n", label)
			continue
		}
		attempted++
		if err != nil {
			failed++
			fmt.Fprintf(rt.Err, "  %s: %v\n", label, err)
			continue
		}
		found++
		doc, err := restoreBackup(ctx, rt.Out, t.Path, label, b, c.Into, c.Apply, c.Force)
		docs = append(docs, doc)
		if err != nil {
			failed++
			fmt.Fprintf(rt.Err, "  %s: %v\n", label, err)
		}
	}
	if found == 0 {
		fmt.Fprintln(rt.Out, "No local backups found. `gitstead remote-sync --list` shows what went offsite, and how to restore it.")
	}
	err = rt.finish(docs, outcome(failed, attempted, "copies could not be restored"))
	return err
}

// --- shared helpers ---

// agentTargets returns the workspace's targets, only the agent's when agent
// is set.
func agentTargets(spec *workspace.Spec, agent string) ([]workspace.Located, error) {
	targets := spec.Targets()
	if agent == "" {
		return targets, nil
	}
	if spec.Shared() {
		err := fmt.Errorf("workspace %q is shared: its agents have no copies of their own", spec.Name)
		return nil, err
	}
	targets = workspace.OfAgent(targets, agent)
	if len(targets) == 0 {
		err := fmt.Errorf("no agent %q in workspace %q", agent, spec.Name)
		return nil, err
	}
	return targets, nil
}

// shortLabel names a copy within its workspace: agent[/folder], or the
// shared folder.
func shortLabel(spec *workspace.Spec, l workspace.Located) string {
	if l.Agent == "" {
		path := tildify(l.Path)
		return path
	}
	label := strings.TrimPrefix(l.Label(spec), spec.Name+"/")
	return label
}

func reportOps(rt *Runtime, spec *workspace.Spec, verb string, results []workspace.OpResult) error {
	quiet := rt.Quiet
	ok, skipped, failed := 0, 0, 0
	for _, r := range results {
		label := shortLabel(spec, r.Located)
		switch {
		case r.Err != nil:
			failed++
			fmt.Fprintf(rt.Out, "  %s: ERROR %v\n", label, r.Err)
		case r.Skipped:
			skipped++
			if !quiet {
				fmt.Fprintf(rt.Out, "  %s: %s\n", label, orDefault(r.Output, "skipped"))
			}
		default:
			ok++
			if !quiet {
				fmt.Fprintf(rt.Out, "  %s: %s\n", label, orDefault(r.Output, verb))
			}
		}
	}
	if !quiet {
		fmt.Fprintf(rt.Out, "%s: %d %s, %d skipped, %d failed\n", spec.Name, ok, verb, skipped, failed)
	}
	err := rt.finish(opsJSON(results), outcome(failed, len(results), "copies failed"))
	return err
}

// statusViews is a workspace's copies' health with their agents' runs.
func statusViews(spec *workspace.Spec, st *state.State, hs []workspace.CopyHealth, runs map[string]agentRun) []copyStatusJSON {
	views := healthViews(spec, hs)
	for i := range views {
		views[i].addRun(runs)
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
	AgentState string    `json:"agent_state,omitempty"`
	Runs       []runView `json:"runs,omitempty"`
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

// agentRun is an agent's lifecycle state and its runs.
type agentRun struct {
	state string
	// runs are its latest run of each profile, the latest last.
	runs []runView
	// claim is the subagent's claim holding the replica, when one does.
	claim *agents.Holder
	// idle says what the replica holds while no run or claim is in it,
	// when inspectIdle has asked.
	idle *idleView
}

// runView is an agent's latest run of a profile, whether it is running,
// and what the profile's status probe says while it runs.
type runView struct {
	state.RunState
	Running bool `json:"running"`
	// Gone reports a run whose own process has exited while what it
	// started still holds the replica (agents.Holder.RunGone).
	Gone   bool   `json:"run_gone,omitempty"`
	Status string `json:"agent_status,omitempty"`
}

// shown are the runs ws status lists: each running one, else the latest.
func (ar agentRun) shown() []runView {
	running := slices.DeleteFunc(slices.Clone(ar.runs), func(v runView) bool {
		idle := !v.Running
		return idle
	})
	if len(running) > 0 || len(ar.runs) == 0 {
		return running
	}
	latest := ar.runs[len(ar.runs)-1:]
	return latest
}

// probeStatuses runs, for each running run of workspace name's agents whose
// profile has a status probe, the probe in its replica, each within
// sync.inspect_timeout, and keeps what it says in runs.
func probeStatuses(ctx context.Context, cfg *config.Config, st *state.State, name string, runs map[string]agentRun) {
	ws := st.Workspaces[name]
	if ws == nil || cfg == nil {
		return
	}
	for _, r := range ws.Replicas {
		ar := runs[r.Agent]
		for i := range ar.runs {
			v := &ar.runs[i]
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

// agentRuns returns the state of each agent of a recorded workspace.
func agentRuns(st *state.State, name string) map[string]agentRun {
	out := map[string]agentRun{}
	ws := st.Workspaces[name]
	if ws == nil {
		return out
	}
	for i := range ws.Replicas {
		r := &ws.Replicas[i]
		ar := agentRun{state: workspace.AgentState(st.Dir(), name, r)}
		if ar.state == workspace.AgentClaimed {
			h, held := agents.Read(agents.LeasePath(st.Dir(), name, r.Agent))
			if held && h.Claim() {
				ar.claim = &h
			}
		}
		running := workspace.RunningRuns(st.Dir(), name, r)
		for _, run := range r.Runs {
			v := runView{RunState: run}
			at := slices.IndexFunc(running, func(rr workspace.Running) bool {
				same := rr.Run != nil && rr.Run.PID == run.PID && rr.Run.Started.Equal(run.Started)
				return same
			})
			if at >= 0 {
				v.Running = true
				v.Gone = running[at].Holder.RunGone()
			}
			ar.runs = append(ar.runs, v)
		}
		out[r.Agent] = ar
	}
	return out
}

func (v *copyStatusJSON) addRun(runs map[string]agentRun) {
	ar, ok := runs[v.Agent]
	if !ok {
		return
	}
	v.AgentState, v.Runs, v.Replica = ar.state, ar.runs, ar.idle
	if ar.claim != nil {
		v.ClaimedFor, v.ClaimLabel = ar.claim.Parent.Agent, ar.claim.Label
	}
}

func (v *copyStatusJSON) addRequest(st *state.State) {
	cs := st.CopyAt(v.Workspace, v.Agent, v.Path)
	if cs != nil {
		v.PR, v.Request = cs.PR, cs.Request
	}
}

// runState is the state ws status shows for run v of an agent in state:
// a stop asked of one run of several shows on that run's row.
func runState(agentState string, v runView) string {
	if v.Running && v.StopRequested.After(v.Started) {
		return workspace.AgentStopping
	}
	if v.Running && agentState == workspace.AgentStopping {
		return workspace.AgentRunning
	}
	return agentState
}

// runText is what ws status says of run v.
func runText(v runView) string {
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

// printAgents lists a workspace's agents and their runs. With inspected,
// what inspectIdle found is listed too: of each agent no run or claim is
// in, what its replica holds at now.
func printAgents(out io.Writer, st *state.State, name string, runs map[string]agentRun, inspected bool, now time.Time) {
	ws := st.Workspaces[name]
	if ws == nil || len(ws.Replicas) == 0 {
		return
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	header := []string{"AGENT", "STATE", "PROFILE", "LAST RUN"}
	if inspected {
		header = append(header, "REPLICA")
	}
	fmt.Fprintln(tw, strings.Join(header, "\t"))
	idle := 0
	for _, r := range ws.Replicas {
		ar := runs[r.Agent]
		if !inUse(ar.state) {
			idle++
		}
		replica := "in use"
		if ar.idle != nil {
			replica = ar.idle.text(now)
		}
		row := func(agentState, profile, last string) {
			cells := []string{r.Agent, agentState, profile, last}
			if inspected {
				cells = append(cells, replica)
			}
			fmt.Fprintln(tw, strings.Join(cells, "\t"))
		}
		h := ar.claim
		if h != nil {
			last := fmt.Sprintf("for a subagent of %s since %s", h.Parent.Agent, h.Started.Local().Format(time.DateTime))
			if h.Label != "" {
				last += " (" + h.Label + ")"
			}
			row(ar.state, "-", last)
			continue
		}
		shown := ar.shown()
		if len(shown) == 0 {
			row(ar.state, "-", "-")
			continue
		}
		// A row per running run: profiles sharing the replica each have one.
		for _, v := range shown {
			row(runState(ar.state, v), dashIfEmpty(v.Profile), runText(v))
		}
	}
	tw.Flush()
	if idle > 0 && !inspected {
		fmt.Fprintf(out, "%d of %d %s idle; 'gitstead ws status %s --idle' says which replicas are free and when a claim may reclaim the others\n",
			idle, len(ws.Replicas), plural(idle, "agent is", "agents are"), name)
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

func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	last := lines[len(lines)-1]
	return last
}
