package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/discovery"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/repourl"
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

func (c *WSRetireCmd) Run(ctx *Context) error {
	cfg, err := ctx.LoadConfig()
	if err != nil {
		return err
	}
	st, err := ctx.LoadState()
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
		would := wouldRemove(ctx.GoCtx(), spec, copies, c.Force)
		err = ctx.finish(map[string][]copyRefJSON{"would_remove": would}, nil)
		return err
	}
	if !c.Yes && ctx.JSON {
		err = errNeedsYes("ws retire")
		return err
	}
	list := strings.Join(names, ", ")
	if !c.Yes {
		what := "archive their unique work and remove their copies"
		if c.Force {
			what = "remove their copies, discarding their unique work"
		}
		printIgnored(ctx.GoCtx(), spec, copies, c.Force, false)
		question := fmt.Sprintf("Retire %s of %q: %s?", list, c.Name, what)
		if !confirm(question) {
			fmt.Println("Cancelled.")
			return nil
		}
	}
	declared := cfg.FindWorkspace(c.Name)
	if declared != nil {
		wanted, namesErr := cfg.WithDefaults(*declared).AgentNames()
		if namesErr == nil {
			for _, a := range names {
				if slices.Contains(wanted, a) {
					fmt.Fprintf(os.Stderr, "note: %s is still declared (agents: %d), so the next apply makes it again; lower agents in config to keep it retired.\n", a, len(wanted))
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
				r.Retiring = time.Now()
			}
		}
		return nil
	}
	err = st.Update(ctx.GoCtx(), cfg.LockTimeout, markRetiring)
	if err != nil {
		return err
	}

	guard := deletionGuard(cfg, st)
	opts := workspace.RetireOptions{StateDir: st.Dir(), ArchiveDir: cfg.Backup.ArchiveDir, Stop: c.Stop, StopTimeout: c.Timeout, Discard: c.Force, Timeout: cfg.Sync.CloneTimeout, Guard: guard}
	retired := map[string]workspace.Retired{}
	var doc retiredJSON
	kept, total := 0, 0
	for _, a := range names {
		if spec.Shared() {
			retired[a] = workspace.Retired{}
			continue
		}
		r := workspace.Retire(ctx.GoCtx(), spec, ws, a, nil, opts)
		retired[a] = r
		kept += len(r.Kept)
		total += len(r.Kept) + len(r.Removed)
		reportRetired(spec, r, ctx.Quiet)
		doc.add(spec, r)
	}
	if spec.Shared() {
		if c.Stop {
			for _, a := range names {
				_, err = agentsStop(ctx.GoCtx(), st.Dir(), c.Name, a, c.Timeout)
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
		err = st.Update(ctx.GoCtx(), cfg.LockTimeout, drop)
		if err != nil {
			return err
		}
		for _, a := range names {
			workspace.ForgetRuns(st.Dir(), c.Name, a)
		}
	} else {
		err = recordRetired(ctx.GoCtx(), cfg, st, c.Name, retired, false)
		if err != nil {
			return err
		}
	}
	logged := strings.Join(names, ",")
	logEvent(ctx, "ws_retire", c.Name, logged)
	if kept > 0 {
		failure := outcome(kept, total, "copies could not be retired and are still recorded; their agents show as retiring")
		err = ctx.finish(doc, failure)
		return err
	}
	if !ctx.Quiet {
		fmt.Printf("Retired %s of %q.\n", list, c.Name)
	}
	err = ctx.finish(doc, nil)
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

func (c *WSPublishCmd) Run(ctx *Context) error {
	cfg, err := ctx.LoadConfig()
	if err != nil {
		return err
	}
	spec, st, err := operationalSpec(ctx, c.Name)
	if err != nil {
		return err
	}
	if spec.Shared() {
		err = fmt.Errorf("workspace %q is shared: its agents have no branches of their own to publish", c.Name)
		return err
	}
	var targets []workspace.Located
	for _, l := range spec.Copies() {
		if len(c.Agents) == 0 || slices.Contains(c.Agents, l.Agent) {
			targets = append(targets, l)
		}
	}
	if len(targets) == 0 {
		err = fmt.Errorf("no copies of %v in workspace %q", c.Agents, c.Name)
		return err
	}

	type published struct {
		l  workspace.Located
		pr string
	}
	var done []published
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
		branch, branchErr := gitops.Git(ctx.GoCtx(), l.Path, "symbolic-ref", "--short", "HEAD")
		if branchErr != nil {
			failed++
			fmt.Fprintf(os.Stderr, "  %s: not on a branch; nothing to publish\n", label)
			doc = append(doc, publishJSON{Copy: label, Path: l.Path, Error: "not on a branch"})
			continue
		}
		rs, statusErr := gitops.GetStatus(ctx.GoCtx(), l.Path)
		if statusErr == nil && (rs.HasStaged || rs.HasUnstaged || rs.HasUntracked) {
			fmt.Fprintf(os.Stderr, "  %s: has uncommitted changes, which aren't published\n", label)
		}
		_, pushErr := gitops.Push(ctx.GoCtx(), l.Path, l.SSHKey, true)
		if pushErr != nil {
			failed++
			fmt.Fprintf(os.Stderr, "  %s: push failed: %v\n", label, pushErr)
			doc = append(doc, publishJSON{Copy: label, Path: l.Path, Branch: branch, Error: "push failed: " + pushErr.Error()})
			continue
		}
		p := published{l: l}
		if !c.PR {
			fmt.Printf("  %s: pushed %s\n", label, branch)
			done = append(done, p)
			doc = append(doc, publishJSON{Copy: label, Path: l.Path, Branch: branch, Pushed: true})
			continue
		}
		url, requestErr := c.openPR(ctx.GoCtx(), cfg, st, l, branch)
		if requestErr != nil {
			failed++
			fmt.Fprintf(os.Stderr, "  %s: pushed %s, but %v\n", label, branch, requestErr)
			done = append(done, p)
			doc = append(doc, publishJSON{Copy: label, Path: l.Path, Branch: branch, Pushed: true, Error: requestErr.Error()})
			continue
		}
		p.pr = url
		fmt.Printf("  %s: pushed %s; %s\n", label, branch, url)
		done = append(done, p)
		doc = append(doc, publishJSON{Copy: label, Path: l.Path, Branch: branch, Pushed: true, PR: url})
	}

	record := func(locked *state.State) error {
		for _, p := range done {
			cs := locked.CopyAt(c.Name, p.l.Agent, p.l.Path)
			if cs == nil {
				continue
			}
			cs.Published = time.Now()
			if p.pr != "" {
				cs.PR = p.pr
			}
		}
		return nil
	}
	err = st.Update(ctx.GoCtx(), cfg.LockTimeout, record)
	if err != nil {
		return err
	}
	summary := fmt.Sprintf("published=%d failed=%d", len(done), failed)
	logEvent(ctx, "ws_publish", c.Name, summary)
	failure := outcome(failed, len(targets), "copies could not be published")
	err = ctx.finish(doc, failure)
	return err
}

// prTimeout bounds one gh or glab command.
const prTimeout = 60 * time.Second

// openPR opens the request for a copy's branch with gh or glab, under the
// token of the provider the repo comes from, or returns the open one.
func (c *WSPublishCmd) openPR(ctx context.Context, cfg *config.Config, st *state.State, l workspace.Located, branch string) (string, error) {
	id := copyIdentity(st, state.CopyState{Repo: l.Repo, URL: l.URL})
	if id.Host == "" {
		parsed, parseErr := gitops.ParseRemoteURL(ctx, l.Path)
		if parseErr == nil {
			id = *parsed
		}
	}
	if id.Host == "" {
		noURL := errors.New("its origin isn't a URL gitstead can open a request against")
		return "", noURL
	}
	base := c.Base
	if base == "" {
		head, headErr := gitops.Git(ctx, l.Path, "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
		if headErr != nil {
			noBase := errors.New("the repo has no default branch on record (origin/HEAD); give --base")
			return "", noBase
		}
		base = strings.TrimPrefix(head, "origin/")
	}
	title := c.Title
	body := c.Body
	if title == "" {
		title, _ = gitops.Git(ctx, l.Path, "log", "-1", "--format=%s")
	}
	if body == "" {
		body, _ = gitops.Git(ctx, l.Path, "log", "--format=- %s", "origin/"+base+".."+branch)
	}

	kind, env, err := forge(cfg, st, l.Repo, id)
	if err != nil {
		return "", err
	}
	repo := id.FullName
	ctx, cancel := context.WithTimeout(ctx, prTimeout)
	defer cancel()
	run := func(name string, args ...string) (string, error) {
		path, lookErr := exec.LookPath(name)
		if lookErr != nil {
			missing := fmt.Errorf("%s isn't installed", name)
			return "", missing
		}
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Dir = l.Path
		cmd.Env = env
		out, runErr := cmd.CombinedOutput()
		said := strings.TrimSpace(string(out))
		return said, runErr
	}
	switch kind {
	case "github":
		if id.Host != "github.com" {
			repo = id.Host + "/" + repo
		}
		args := []string{"pr", "create", "--repo", repo, "--head", branch, "--base", base, "--title", title, "--body", body}
		if c.Draft {
			args = append(args, "--draft")
		}
		out, createErr := run("gh", args...)
		if createErr == nil {
			opened := lastURL(out)
			return opened, nil
		}
		if strings.Contains(out, "already exists") {
			existing := lastURL(out)
			if existing != "" {
				return existing, nil
			}
			viewed, viewErr := run("gh", "pr", "view", branch, "--repo", repo, "--json", "url", "--jq", ".url")
			return viewed, viewErr
		}
		err = fmt.Errorf("gh pr create: %v: %s", createErr, out)
		return "", err
	case "gitlab":
		args := []string{"mr", "create", "--repo", repo, "--source-branch", branch, "--target-branch", base, "--title", title, "--description", body, "--yes"}
		if c.Draft {
			args = append(args, "--draft")
		}
		out, createErr := run("glab", args...)
		if createErr == nil {
			opened := lastURL(out)
			return opened, nil
		}
		if strings.Contains(out, "already exists") {
			view, viewErr := run("glab", "mr", "view", branch, "--repo", repo)
			existing := lastURL(view)
			if viewErr == nil && existing != "" {
				return existing, nil
			}
		}
		err = fmt.Errorf("glab mr create: %v: %s", createErr, out)
		return "", err
	default:
		compare := fmt.Sprintf("https://%s/%s/compare/%s...%s", id.Host, id.FullName, base, branch)
		return compare, nil
	}
}

// forgeTokenVars are the variables gh and glab take a token from. When
// publishing gives them the repo's provider's token, the caller's are left
// out, so none of them can stand in for it.
var forgeTokenVars = []string{
	"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
	"GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN",
}

// forge names the kind of host a repo is on -- github, gitlab, or "" -- and
// the environment that gives gh or glab the token of the provider that acts
// for it (see config.ProviderFor), so the request is opened by the right
// account. Without a provider for the host, gh's or glab's own login is used,
// unless several accounts cover the host: it may not be the repo's.
func forge(cfg *config.Config, st *state.State, key string, id repourl.Identity) (string, []string, error) {
	rule := ""
	repo := st.Repos[key]
	if repo != nil {
		rule = repo.DiscoveredBy
	}
	provider, err := cfg.ProviderFor(key, rule)
	if err != nil {
		return "", nil, err
	}
	kind := ""
	switch {
	case provider != nil:
		kind = config.NormalizeProviderType(provider.Type)
	case id.Host == "github.com":
		kind = "github"
	case id.Host == "gitlab.com":
		kind = "gitlab"
	}
	if provider == nil && kind != "" {
		accounts := cfg.AccountsOn(id.Host)
		if accounts > 1 {
			cli := map[string]string{"github": "gh", "gitlab": "glab"}[kind]
			err = fmt.Errorf("%s: %d accounts cover %s and no provider acts for this repo's, so %s's own login may be another account's; add a provider for it", key, accounts, id.Host, cli)
			return "", nil, err
		}
	}
	token := ""
	if provider != nil {
		token, err = discovery.ResolveToken(*provider)
		if err != nil {
			err = fmt.Errorf("%s: the token of provider %s, which acts for it: %w", key, provider.Name, err)
			return "", nil, err
		}
	}
	env := config.Environ()
	if token != "" {
		isTokenVar := func(kv string) bool {
			name, _, _ := strings.Cut(kv, "=")
			named := slices.Contains(forgeTokenVars, name)
			return named
		}
		env = slices.DeleteFunc(env, isTokenVar)
	}
	switch kind {
	case "github":
		// gh reads GH_TOKEN for github.com and GHE.com, GH_ENTERPRISE_TOKEN
		// for GitHub Enterprise Server.
		if token != "" {
			name := "GH_ENTERPRISE_TOKEN"
			if id.Host == "github.com" || strings.HasSuffix(id.Host, ".ghe.com") {
				name = "GH_TOKEN"
			}
			env = append(env, name+"="+token)
		}
		if id.Host != "github.com" {
			env = append(env, "GH_HOST="+id.Host)
		}
	case "gitlab":
		if token != "" {
			env = append(env, "GITLAB_TOKEN="+token)
		}
		env = append(env, "GITLAB_HOST="+id.Host)
	}
	return kind, env, nil
}

// lastURL is the last http(s) URL in text.
func lastURL(text string) string {
	fields := strings.Fields(text)
	for i := len(fields) - 1; i >= 0; i-- {
		if strings.HasPrefix(fields[i], "https://") || strings.HasPrefix(fields[i], "http://") {
			url := strings.TrimRight(fields[i], ".,)")
			return url
		}
	}
	return ""
}

// agentsStop ends the agent's runs, if it is running.
func agentsStop(ctx context.Context, stateDir, workspace, agent string, timeout time.Duration) (bool, error) {
	ended, err := agents.StopAll(ctx, agents.LeasePath(stateDir, workspace, agent), timeout, false)
	if err == nil && !ended {
		err = fmt.Errorf("%s/%s is still running after %s; gitstead ws stop --kill ends it", workspace, agent, timeout)
	}
	return ended, err
}
