package cmd

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/discovery"
	"github.com/ashtonian/gitstead/internal/forge"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

const (
	// requestTimeout bounds opening or reading one request, and landTimeout
	// everything it takes to land one.
	requestTimeout = 60 * time.Second
	landTimeout    = 3 * time.Minute
	// settleWait is how long to leave a forge that still works out whether a
	// request can be merged before asking it again.
	settleWait = time.Second
)

// requestForge is where a repo's requests are opened, read and merged.
type requestForge interface {
	forge.Merger
	Open(ctx context.Context, n forge.New) (string, error)
}

// errNoForge reports a host whose requests gitstead can't work with.
var errNoForge = errors.New("gitstead can't work with requests on its host")

// branchCopies are the copies of the agents named, or of every agent, in a
// workspace whose agents have branches of their own.
func branchCopies(spec *workspace.Spec, agents []string) ([]workspace.Located, error) {
	if spec.Shared() {
		err := fmt.Errorf("workspace %q is shared: its agents have no branches of their own", spec.Name)
		return nil, err
	}
	all := spec.Copies()
	if len(agents) == 0 {
		return all, nil
	}
	var chosen []workspace.Located
	for _, a := range agents {
		own := workspace.OfAgent(all, a)
		if len(own) == 0 {
			err := fmt.Errorf("no agent %q in workspace %q", a, spec.Name)
			return nil, err
		}
		chosen = append(chosen, own...)
	}
	return chosen, nil
}

// requestRepo is the repo a copy's requests are opened in: the one its origin
// is.
func requestRepo(ctx context.Context, st *state.State, l workspace.Located) (repourl.Identity, error) {
	id := copies.IdentityOf(st, state.CopyState{Repo: l.Repo, URL: l.URL})
	if id.Host != "" {
		return id, nil
	}
	parsed, err := gitops.ParseRemoteURL(ctx, l.Path)
	if err != nil || parsed.Host == "" {
		err = errors.New("its origin isn't a URL gitstead can open a request against")
		return repourl.Identity{}, err
	}
	return *parsed, nil
}

// defaultBranch is the branch the repo at path has on record as its origin's
// default.
func defaultBranch(ctx context.Context, path string) (string, error) {
	head, err := gitops.Git(ctx, path, "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err != nil {
		err = errors.New("the repo has no default branch on record (origin/HEAD)")
		return "", err
	}
	branch := strings.TrimPrefix(head, "origin/")
	return branch, nil
}

// forges finds the forge of each repo a command works on, resolving each
// provider's token once: its token_command may be slow, or ask.
type forges struct {
	cfg *config.Config
	st  *state.State

	mu     sync.Mutex
	tokens map[string]func() (string, error) // by provider
}

func newForges(cfg *config.Config, st *state.State) *forges {
	f := &forges{cfg: cfg, st: st, tokens: map[string]func() (string, error){}}
	return f
}

// token is provider's token, resolved under the context of whoever asks for
// it first.
func (f *forges) token(ctx context.Context, provider config.Provider) (string, error) {
	f.mu.Lock()
	resolve := f.tokens[provider.Name]
	if resolve == nil {
		resolve = sync.OnceValues(func() (string, error) {
			token, err := discovery.ResolveToken(ctx, provider)
			return token, err
		})
		f.tokens[provider.Name] = resolve
	}
	f.mu.Unlock()
	token, err := resolve()
	return token, err
}

// of returns the forge of the repo id, which l is a copy of, or errNoForge.
func (f *forges) of(ctx context.Context, l workspace.Located, id repourl.Identity) (requestForge, error) {
	login, err := f.login(ctx, l.Repo, id)
	if err != nil {
		return nil, err
	}
	cli := forge.CLI{Dir: l.Path, Env: login.env}
	switch login.kind {
	case "github":
		github := forge.NewGitHub(cli, id.Host, id.FullName)
		return github, nil
	case "gitlab":
		gitlab := forge.NewGitLab(cli, id.FullName)
		return gitlab, nil
	case "gitea":
		if login.token == "" {
			return nil, errNoForge
		}
		base, retrying, urlErr := discovery.GiteaAPI(*login.provider, f.cfg.Sync.APITimeout)
		if urlErr != nil {
			return nil, urlErr
		}
		server := forge.GiteaServer{URL: base, Token: login.token, Retrying: retrying, Merging: &http.Client{Timeout: requestTimeout}}
		gitea, clientErr := forge.NewGitea(server, id.Owner, id.Name)
		return gitea, clientErr
	}
	return nil, errNoForge
}

// forgeTokenVars are the variables gh and glab take a token from. When they
// are given the repo's provider's token, the caller's are left out, so none of
// them can stand in for it.
var forgeTokenVars = []string{
	"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
	"GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN",
}

// forgeLogin is how the forge of a repo is reached, and as whom.
type forgeLogin struct {
	kind string // github, gitlab, gitea, or "" for a host of no known kind
	// env is what gh or glab runs in to act as the provider's account.
	env      []string
	provider *config.Provider // nil when none serves the host
	token    string
}

// login is the login of the provider that acts for the repo key (see
// config.ProviderFor), so its requests are opened and merged by the right
// account. Without a provider for the host, gh's or glab's own login is used,
// unless several accounts cover the host: it may not be the repo's.
func (f *forges) login(ctx context.Context, key string, id repourl.Identity) (forgeLogin, error) {
	rule := ""
	repo := f.st.Repos[key]
	if repo != nil {
		rule = repo.DiscoveredBy
	}
	provider, err := f.cfg.ProviderFor(key, rule)
	if err != nil {
		return forgeLogin{}, err
	}
	login := forgeLogin{provider: provider}
	switch {
	case provider != nil:
		login.kind = config.NormalizeProviderType(provider.Type)
	case id.Host == "github.com":
		login.kind = "github"
	case id.Host == "gitlab.com":
		login.kind = "gitlab"
	}
	if provider == nil && login.kind != "" {
		accounts := f.cfg.AccountsOn(id.Host)
		if accounts > 1 {
			cli := map[string]string{"github": "gh", "gitlab": "glab"}[login.kind]
			err = fmt.Errorf("%s: %d accounts cover %s and no provider acts for this repo's, so %s's own login may be another account's; add a provider for it", key, accounts, id.Host, cli)
			return forgeLogin{}, err
		}
	}
	if provider != nil {
		login.token, err = f.token(ctx, *provider)
		if err != nil {
			err = fmt.Errorf("%s: the token of provider %s, which acts for it: %w", key, provider.Name, err)
			return forgeLogin{}, err
		}
	}
	login.env = config.Environ()
	if login.token != "" {
		isTokenVar := func(kv string) bool {
			name, _, _ := strings.Cut(kv, "=")
			named := slices.Contains(forgeTokenVars, name)
			return named
		}
		login.env = slices.DeleteFunc(login.env, isTokenVar)
	}
	switch login.kind {
	case "github":
		// gh reads GH_TOKEN for github.com and GHE.com, GH_ENTERPRISE_TOKEN
		// for GitHub Enterprise Server.
		if login.token != "" {
			name := "GH_ENTERPRISE_TOKEN"
			if id.Host == "github.com" || strings.HasSuffix(id.Host, ".ghe.com") {
				name = "GH_TOKEN"
			}
			login.env = append(login.env, name+"="+login.token)
		}
		if id.Host != "github.com" {
			login.env = append(login.env, "GH_HOST="+id.Host)
		}
	case "gitlab":
		if login.token != "" {
			login.env = append(login.env, "GITLAB_TOKEN="+login.token)
		}
		login.env = append(login.env, "GITLAB_HOST="+id.Host)
	}
	return login, nil
}

// requestRead is what the forge said of the request of a copy, or why it
// couldn't be read.
type requestRead struct {
	copy   workspace.Located
	label  string
	url    string
	status state.RequestStatus
	err    error
}

// publishedCopies are the copies of ws with a request that may have changed
// since it was read: one that is merged stays merged.
func publishedCopies(cfg *config.Config, st *state.State, ws *state.WorkspaceState) []requestRead {
	spec := workspace.FromState(cfg, st, ws)
	var published []requestRead
	for _, l := range spec.Copies() {
		cs := st.CopyAt(ws.Name, l.Agent, l.Path)
		if cs == nil || cs.PR == "" {
			continue
		}
		merged := cs.Request != nil && cs.Request.State == state.RequestMerged
		if !merged {
			published = append(published, requestRead{copy: l, label: l.Label(spec), url: cs.PR})
		}
	}
	return published
}

// requestsDue are the requests a sync reads: those of the copies the selection
// covers that weren't read within the least time between fetches.
func (c *SyncCmd) requestsDue(cfg *config.Config, st *state.State, pass func(string, *state.RepoState) bool, now time.Time) []requestRead {
	sel := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}
	all := sel.Empty()
	var due []requestRead
	for _, name := range slices.Sorted(maps.Keys(st.Workspaces)) {
		for _, r := range publishedCopies(cfg, st, st.Workspaces[name]) {
			repo := st.Repos[r.copy.Repo]
			if !all && (repo == nil || !pass(r.copy.Repo, repo)) {
				continue
			}
			last := st.CopyAt(name, r.copy.Agent, r.copy.Path).Request
			resolved := cfg.ResolveForRepo(r.copy.Repo)
			recent := last != nil && now.Sub(last.Read) < resolved.Sync.MinFetchInterval
			if c.Force || !recent {
				due = append(due, r)
			}
		}
	}
	return due
}

// readRequests reads the requests from their forges, several at once, leaving
// out those on hosts gitstead can't work with.
func readRequests(ctx context.Context, cfg *config.Config, st *state.State, requests []requestRead, now func() time.Time) []requestRead {
	hosts := newForges(cfg, st)
	var g errgroup.Group
	g.SetLimit(max(cfg.Concurrency, 1))
	for i := range requests {
		r := &requests[i]
		g.Go(func() error {
			r.status, r.err = readRequest(ctx, hosts, r.copy, r.url)
			r.status.Read = now()
			return nil
		})
	}
	_ = g.Wait()
	unknown := func(r requestRead) bool {
		is := errors.Is(r.err, errNoForge) || errors.Is(r.err, forge.ErrNotRequest)
		return is
	}
	read := slices.DeleteFunc(requests, unknown)
	return read
}

func readRequest(ctx context.Context, hosts *forges, l workspace.Located, url string) (state.RequestStatus, error) {
	id, err := requestRepo(ctx, hosts.st, l)
	if err != nil {
		return state.RequestStatus{}, err
	}
	host, err := hosts.of(ctx, l, id)
	if err != nil {
		return state.RequestStatus{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	r, err := forge.ReadSettled(ctx, host, url, settleWait)
	return r.RequestStatus, err
}

// refreshRequests reads the requests and records what their forges say.
func refreshRequests(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, requests []requestRead) ([]requestRead, error) {
	if len(requests) == 0 {
		return nil, nil
	}
	read := readRequests(ctx, cfg, st, requests, rt.Now)
	err := st.Update(ctx, cfg.LockTimeout, func(locked *state.State) error {
		recordRequests(locked, read)
		return nil
	})
	if err != nil {
		err = fmt.Errorf("recording the requests: %w", err)
	}
	return read, err
}

// recordRequests records what was read of each request whose copy still has it.
func recordRequests(st *state.State, read []requestRead) {
	for _, r := range read {
		cs := st.CopyAt(r.copy.Workspace, r.copy.Agent, r.copy.Path)
		if r.err != nil || cs == nil || cs.PR != r.url {
			continue
		}
		status := r.status
		cs.Request = &status
	}
}
