package discovery

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"code.gitea.io/sdk/gitea"
	"github.com/ashtonian/gitstead/internal/config"
)

// giteaPageSize is the per-page count for Gitea/Forgejo list endpoints.
const giteaPageSize = 50

// GiteaProvider discovers repos from a Gitea or Forgejo instance using the
// official code.gitea.io/sdk/gitea client. Unlike the GitHub providers it does
// not ride the go-github shim, so response shapes (topics, languages, the
// internal-visibility flag) map natively without hand-rolled requests.
type GiteaProvider struct {
	client *gitea.Client
	name   string
	host   string
}

// GiteaAPI returns the base URL of a Gitea or Forgejo provider and the client
// to call it with, which retries transient failures. The SDK appends /api/v1
// to the base URL itself, so a URL copied from the GitHub-shim style
// (".../api/v1/") is normalized back to it.
func GiteaAPI(cfg config.Provider, apiTimeout time.Duration) (string, *http.Client, error) {
	if cfg.URL == "" {
		err := fmt.Errorf("gitea provider %q requires 'url'", cfg.Name)
		return "", nil, err
	}
	base := strings.TrimRight(cfg.URL, "/")
	base = strings.TrimSuffix(base, "/api/v1")
	base = strings.TrimRight(base, "/")
	client := newRetryClient(apiTimeout)
	return base, client, nil
}

// NewGiteaProvider creates a Gitea/Forgejo provider.
func NewGiteaProvider(ctx context.Context, cfg config.Provider, apiTimeout time.Duration) (*GiteaProvider, error) {
	base, httpClient, err := GiteaAPI(cfg, apiTimeout)
	if err != nil {
		return nil, err
	}
	opts := []gitea.ClientOption{gitea.SetHTTPClient(httpClient)}
	tok, err := ResolveToken(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if tok != "" {
		opts = append(opts, gitea.SetToken(tok))
	}
	client, err := gitea.NewClient(base, opts...)
	if err != nil {
		err = fmt.Errorf("creating gitea client: %w", err)
		return nil, err
	}
	host := hostFromURL(cfg.URL, cfg.Name)
	provider := &GiteaProvider{client: client, name: cfg.Name, host: host}
	return provider, nil
}

func (g *GiteaProvider) Name() string { return g.name }

func (g *GiteaProvider) Discover(ctx context.Context, rule config.DiscoveryRule) (ProviderResult, error) {
	g.client.SetContext(ctx)
	scope := ruleScope(rule)

	var gRepos []*gitea.Repository
	var err error
	applied := FilterSet{}
	switch scope.Kind {
	case ScopeQuery:
		gRepos, err = g.search(scope.Value)
		applied = allFiltersApplied()
	case ScopeOrg:
		gRepos, err = g.listOrg(scope.Value)
	case ScopeUser:
		gRepos, err = g.listUser(scope.Value)
	default: // ScopeSelf
		gRepos, err = g.listSelf()
	}
	if err != nil {
		return ProviderResult{}, err
	}

	repos := make([]Repo, 0, len(gRepos))
	for _, r := range gRepos {
		repo := g.toRepo(r)
		repos = append(repos, repo)
	}
	result := ProviderResult{
		Repos:        repos,
		Applied:      applied,
		Capabilities: Capabilities{CanEnrichLanguages: true, CanEnrichTopics: true},
	}
	return result, nil
}

func (g *GiteaProvider) listOrg(org string) ([]*gitea.Repository, error) {
	var all []*gitea.Repository
	for page := 1; ; page++ {
		repos, _, err := g.client.ListOrgRepos(org, gitea.ListOrgReposOptions{
			ListOptions: gitea.ListOptions{Page: page, PageSize: giteaPageSize},
		})
		if err != nil {
			err = fmt.Errorf("listing repos for org %s: %w", org, err)
			return nil, err
		}
		if len(repos) == 0 {
			break
		}
		all = append(all, repos...)
	}
	return all, nil
}

func (g *GiteaProvider) listUser(user string) ([]*gitea.Repository, error) {
	var all []*gitea.Repository
	for page := 1; ; page++ {
		repos, _, err := g.client.ListUserRepos(user, gitea.ListReposOptions{
			ListOptions: gitea.ListOptions{Page: page, PageSize: giteaPageSize},
		})
		if err != nil {
			err = fmt.Errorf("listing repos for user %s: %w", user, err)
			return nil, err
		}
		if len(repos) == 0 {
			break
		}
		all = append(all, repos...)
	}
	return all, nil
}

func (g *GiteaProvider) listSelf() ([]*gitea.Repository, error) {
	var all []*gitea.Repository
	for page := 1; ; page++ {
		repos, _, err := g.client.ListMyRepos(gitea.ListReposOptions{
			ListOptions: gitea.ListOptions{Page: page, PageSize: giteaPageSize},
		})
		if err != nil {
			err = fmt.Errorf("listing repos for authenticated user: %w", err)
			return nil, err
		}
		if len(repos) == 0 {
			break
		}
		all = append(all, repos...)
	}
	return all, nil
}

// search runs a raw keyword search against the instance's /repos/search.
func (g *GiteaProvider) search(query string) ([]*gitea.Repository, error) {
	var all []*gitea.Repository
	for page := 1; ; page++ {
		repos, _, err := g.client.SearchRepos(gitea.SearchRepoOptions{
			ListOptions: gitea.ListOptions{Page: page, PageSize: giteaPageSize},
			Keyword:     query,
		})
		if err != nil {
			err = fmt.Errorf("searching repos: %w", err)
			return nil, err
		}
		if len(repos) == 0 {
			break
		}
		all = append(all, repos...)
	}
	return all, nil
}

func (g *GiteaProvider) toRepo(r *gitea.Repository) Repo {
	owner := ""
	if r.Owner != nil {
		owner = r.Owner.UserName
	}
	visibility := "public"
	switch {
	case r.Private:
		visibility = "private"
	case r.Internal:
		visibility = "internal"
	}
	repo := Repo{
		Host:          g.host,
		Owner:         owner,
		Name:          r.Name,
		FullName:      owner + "/" + r.Name,
		ProviderID:    strconv.FormatInt(r.ID, 10),
		SSHURL:        r.SSHURL,
		HTTPURL:       r.CloneURL,
		Description:   r.Description,
		Language:      r.Language,
		IsFork:        r.Fork,
		IsArchived:    r.Archived,
		Visibility:    visibility,
		DefaultBranch: r.DefaultBranch,
	}
	return repo
}

// EnrichLanguages fills Repo.Languages from Gitea's per-repo languages endpoint.
func (g *GiteaProvider) EnrichLanguages(ctx context.Context, repos []Repo, concurrency int) error {
	g.client.SetContext(ctx)
	err := enrichConcurrent(ctx, repos, concurrency, func(ctx context.Context, r *Repo) error {
		langs, _, err := g.client.GetRepoLanguages(r.Owner, r.Name)
		if err != nil {
			err = fmt.Errorf("listing languages: %w", err)
			return err
		}
		r.Languages = mapKeys(langs)
		return nil
	})
	return err
}

// EnrichTopics fills Repo.Topics from Gitea's per-repo topics endpoint.
func (g *GiteaProvider) EnrichTopics(ctx context.Context, repos []Repo, concurrency int) error {
	g.client.SetContext(ctx)
	err := enrichConcurrent(ctx, repos, concurrency, func(ctx context.Context, r *Repo) error {
		topics, _, err := g.client.ListRepoTopics(r.Owner, r.Name, gitea.ListRepoTopicsOptions{})
		if err != nil {
			err = fmt.Errorf("listing topics: %w", err)
			return err
		}
		r.Topics = topics
		return nil
	})
	return err
}
