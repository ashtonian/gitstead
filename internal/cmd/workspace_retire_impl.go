package cmd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/forge"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// WSRetireCmd retires agents: their runs stopped (with --stop), their
// copies' unique work archived and verified, the copies removed, and a
// tombstone and catalog entry kept for each.
type WSRetireCmd struct {
	Name    string        `arg:"" help:"Workspace name." predictor:"workspace"`
	Agents  []string      `arg:"" optional:"" help:"Agents to retire."`
	All     bool          `help:"Retire every agent of the workspace."`
	Stop    bool          `help:"Stop running agents first, instead of keeping their copies."`
	Timeout time.Duration `help:"With --stop, how long to wait for each run to end, and then for what it started to leave the replica." default:"30s"`
	Force   bool          `help:"Discard the copies' unique work instead of archiving it, and every ignored file with it."`
	DryRun  bool          `name:"dry-run" help:"Show what would be removed, the ignored files in each copy included, without removing it."`
	Yes     bool          `help:"Skip confirmation."`
}

func (c *WSRetireCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	ws := st.Workspaces[c.Name]
	if ws == nil {
		err = fmt.Errorf("workspace %q is not created", c.Name)
		return err
	}
	var names []string
	switch {
	case c.All && len(c.Agents) > 0:
		err = errors.New("give agents or --all, not both")
		return err
	case c.All:
		for _, r := range ws.Replicas {
			names = append(names, r.Agent)
		}
	case len(c.Agents) == 0:
		err = errors.New("give the agents to retire, or --all")
		return err
	default:
		for _, a := range c.Agents {
			replica := ws.Replica(a)
			if replica == nil {
				err = fmt.Errorf("no agent %q in workspace %q", a, c.Name)
				return err
			}
		}
		names = c.Agents
	}
	spec := workspace.FromState(cfg, st, ws)
	var copies []workspace.Located
	for _, a := range names {
		copies = append(copies, workspace.OfAgent(spec.Copies(), a)...)
	}
	if c.DryRun {
		would := wouldRemove(ctx, rt.Out, spec, copies, c.Force)
		err = rt.finish(map[string][]copyRefJSON{"would_remove": would}, nil)
		return err
	}
	if !c.Yes && rt.JSON {
		err = errNeedsYes("ws retire")
		return err
	}
	list := strings.Join(names, ", ")
	if !c.Yes {
		what := "archive their unique work and remove their copies"
		if c.Force {
			what = "remove their copies, discarding their unique work"
		}
		printIgnored(ctx, rt.Out, spec, copies, c.Force, false)
		question := fmt.Sprintf("Retire %s of %q: %s?", list, c.Name, what)
		if !rt.confirm(question) {
			fmt.Fprintln(rt.Out, "Cancelled.")
			return nil
		}
	}
	declared := cfg.FindWorkspace(c.Name)
	if declared != nil {
		wanted, namesErr := cfg.WithDefaults(*declared).AgentNames()
		if namesErr == nil {
			for _, a := range names {
				if slices.Contains(wanted, a) {
					fmt.Fprintf(rt.Err, "note: %s is still declared (agents: %d), so the next apply makes it again; lower agents in config to keep it retired.\n", a, len(wanted))
					break
				}
			}
		}
	}

	if spec.Shared() && !c.Stop {
		for _, a := range names {
			err = workspace.CheckIdle(st.Dir(), c.Name, a)
			if err != nil {
				return err
			}
		}
	}
	markRetiring := func(locked *state.State) error {
		current := locked.Workspaces[c.Name]
		if current == nil {
			return nil
		}
		for _, a := range names {
			r := current.Replica(a)
			if r != nil {
				r.Retiring = rt.Now()
			}
		}
		return nil
	}
	err = st.Update(ctx, cfg.LockTimeout, markRetiring)
	if err != nil {
		return err
	}

	guard := deletionGuard(cfg, st)
	opts := workspace.RetireOptions{StateDir: st.Dir(), ArchiveDir: cfg.Backup.ArchiveDir, Stop: c.Stop, StopTimeout: c.Timeout, Discard: c.Force, Timeout: cfg.Sync.CloneTimeout, Guard: guard, Now: rt.Now}
	retired := map[string]workspace.Retired{}
	var doc retiredJSON
	kept, total := 0, 0
	for _, a := range names {
		if spec.Shared() {
			retired[a] = workspace.Retired{}
			continue
		}
		r := workspace.Retire(ctx, spec, ws, a, nil, opts)
		retired[a] = r
		kept += len(r.Kept)
		total += len(r.Kept) + len(r.Removed)
		reportRetired(rt.Out, rt.Err, rt.home(), spec, r, rt.Quiet)
		doc.add(spec, r)
	}
	if spec.Shared() {
		if c.Stop {
			for _, a := range names {
				_, err = agentsStop(ctx, st.Dir(), c.Name, a, c.Timeout)
				if err != nil {
					return err
				}
			}
		}
		drop := func(locked *state.State) error {
			current := locked.Workspaces[c.Name]
			if current == nil {
				return nil
			}
			for _, a := range names {
				current.DropReplica(a)
			}
			return nil
		}
		err = st.Update(ctx, cfg.LockTimeout, drop)
		if err != nil {
			return err
		}
		for _, a := range names {
			workspace.ForgetRuns(st.Dir(), c.Name, a)
		}
	} else {
		err = recordRetired(ctx, cfg, st, c.Name, retired, false)
		if err != nil {
			return err
		}
	}
	logged := strings.Join(names, ",")
	rt.journal(ctx).Record(ctx, "ws_retire", c.Name, logged)
	if kept > 0 {
		failure := outcome(kept, total, "copies could not be retired and are still recorded; their agents show as retiring")
		err = rt.finish(doc, failure)
		return err
	}
	if !rt.Quiet {
		fmt.Fprintf(rt.Out, "Retired %s of %q.\n", list, c.Name)
	}
	err = rt.finish(doc, nil)
	return err
}

// WSPublishCmd pushes agents' branches and opens a pull request per repo.
type WSPublishCmd struct {
	Name   string   `arg:"" help:"Workspace name." predictor:"workspace"`
	Agents []string `arg:"" optional:"" help:"Agents whose branches to publish; every agent if omitted."`
	PR     bool     `help:"Open a pull (or merge) request for each copy's branch, or find the open one."`
	Draft  bool     `help:"Open the requests as drafts."`
	Base   string   `help:"Branch the requests target (default: the repo's default branch)."`
	Title  string   `help:"Request title (default: the branch's last commit's subject)."`
	Body   string   `help:"Request body (default: the branch's commits, one per line)."`
}

func (c *WSPublishCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	spec, st, err := operationalSpec(ctx, rt, c.Name)
	if err != nil {
		return err
	}
	targets, err := branchCopies(spec, c.Agents)
	if err != nil {
		return err
	}

	type published struct {
		l  workspace.Located
		pr string
	}
	var done []published
	hosts := newForges(cfg, st)
	// What publishing did to one copy, as --json prints it.
	type publishJSON struct {
		Copy   string `json:"copy"`
		Path   string `json:"path"`
		Branch string `json:"branch,omitempty"`
		Pushed bool   `json:"pushed"`
		PR     string `json:"pr,omitempty"`
		Error  string `json:"error,omitempty"`
	}
	doc := []publishJSON{}
	failed := 0
	for _, l := range targets {
		label := l.Label(spec)
		branch, branchErr := gitops.Git(ctx, l.Path, "symbolic-ref", "--short", "HEAD")
		if branchErr != nil {
			failed++
			fmt.Fprintf(rt.Err, "  %s: not on a branch; nothing to publish\n", label)
			doc = append(doc, publishJSON{Copy: label, Path: l.Path, Error: "not on a branch"})
			continue
		}
		rs, statusErr := gitops.GetStatus(ctx, l.Path)
		if statusErr == nil && (rs.HasStaged || rs.HasUnstaged || rs.HasUntracked) {
			fmt.Fprintf(rt.Err, "  %s: has uncommitted changes, which aren't published\n", label)
		}
		_, pushErr := gitops.Push(ctx, l.Path, l.SSHKey, true)
		if pushErr != nil {
			failed++
			fmt.Fprintf(rt.Err, "  %s: push failed: %v\n", label, pushErr)
			doc = append(doc, publishJSON{Copy: label, Path: l.Path, Branch: branch, Error: "push failed: " + pushErr.Error()})
			continue
		}
		p := published{l: l}
		if !c.PR {
			fmt.Fprintf(rt.Out, "  %s: pushed %s\n", label, branch)
			done = append(done, p)
			doc = append(doc, publishJSON{Copy: label, Path: l.Path, Branch: branch, Pushed: true})
			continue
		}
		url, requestErr := c.openPR(ctx, hosts, l, branch)
		if requestErr != nil {
			failed++
			fmt.Fprintf(rt.Err, "  %s: pushed %s, but %v\n", label, branch, requestErr)
			done = append(done, p)
			doc = append(doc, publishJSON{Copy: label, Path: l.Path, Branch: branch, Pushed: true, Error: requestErr.Error()})
			continue
		}
		p.pr = url
		fmt.Fprintf(rt.Out, "  %s: pushed %s; %s\n", label, branch, url)
		done = append(done, p)
		doc = append(doc, publishJSON{Copy: label, Path: l.Path, Branch: branch, Pushed: true, PR: url})
	}

	record := func(locked *state.State) error {
		for _, p := range done {
			cs := locked.CopyAt(c.Name, p.l.Agent, p.l.Path)
			if cs == nil {
				continue
			}
			cs.Published = rt.Now()
			// What was read of its request was of the commits before.
			cs.Request = nil
			if p.pr != "" {
				cs.PR = p.pr
			}
		}
		return nil
	}
	err = st.Update(ctx, cfg.LockTimeout, record)
	if err != nil {
		return err
	}
	summary := fmt.Sprintf("published=%d failed=%d", len(done), failed)
	rt.journal(ctx).Record(ctx, "ws_publish", c.Name, summary)
	failure := outcome(failed, len(targets), "copies could not be published")
	err = rt.finish(doc, failure)
	return err
}

// openPR opens the request for a copy's branch as the account of the provider
// the repo comes from, or returns the open one. For a host gitstead can't open
// requests on it returns the URL of the page that does.
func (c *WSPublishCmd) openPR(ctx context.Context, hosts *forges, l workspace.Located, branch string) (string, error) {
	id, err := requestRepo(ctx, hosts.st, l)
	if err != nil {
		return "", err
	}
	base := c.Base
	if base == "" {
		base, err = defaultBranch(ctx, l.Path)
		if err != nil {
			err = fmt.Errorf("%w; give --base", err)
			return "", err
		}
	}
	title := c.Title
	body := c.Body
	if title == "" {
		title, _ = gitops.Git(ctx, l.Path, "log", "-1", "--format=%s")
	}
	if body == "" {
		body, _ = gitops.Git(ctx, l.Path, "log", "--format=- %s", "origin/"+base+".."+branch)
	}
	host, err := hosts.of(ctx, l, id)
	if errors.Is(err, errNoForge) {
		compare := fmt.Sprintf("https://%s/%s/compare/%s...%s", id.Host, id.FullName, base, branch)
		return compare, nil
	}
	if err != nil {
		return "", err
	}
	// Some forges open a request with nothing in it. A base the copy hasn't
	// fetched is left to the forge to judge.
	commits, logErr := commitsPast(ctx, l.Path, "refs/remotes/origin/"+base)
	if logErr == nil && len(commits) == 0 {
		err = fmt.Errorf("it has no commits %s lacks to open a request for", base)
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	url, err := host.Open(ctx, forge.New{Branch: branch, Base: base, Title: title, Body: body, Draft: c.Draft})
	return url, err
}

// agentsStop ends the agent's runs, if it is running.
func agentsStop(ctx context.Context, stateDir, workspace, agent string, timeout time.Duration) (bool, error) {
	ended, err := agents.StopAll(ctx, agents.LeasePath(stateDir, workspace, agent), timeout, false)
	if err == nil && !ended {
		err = fmt.Errorf("%s/%s is still running after %s; gitstead ws stop --kill ends it", workspace, agent, timeout)
	}
	return ended, err
}
