package discovery

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	gitlab "gitlab.com/gitlab-org/api/client-go"
)

// GitLabProvider discovers repos from GitLab or self-hosted GitLab.
type GitLabProvider struct {
	cfg    config.Provider
	client *gitlab.Client
	host   string
}

// NewGitLabProvider creates a GitLab provider from config.
func NewGitLabProvider(ctx context.Context, cfg config.Provider, apiTimeout time.Duration) (*GitLabProvider, error) {
	baseURL := cfg.URL
	if baseURL == "" {
		baseURL = "https://gitlab.com"
	}
	tok, err := ResolveToken(ctx, cfg)
	if err != nil {
		return nil, err
	}
	client, err := gitlab.NewClient(tok, gitlab.WithBaseURL(baseURL), gitlab.WithHTTPClient(&http.Client{Timeout: apiTimeout}))
	if err != nil {
		err = fmt.Errorf("creating GitLab client: %w", err)
		return nil, err
	}
	provider := &GitLabProvider{cfg: cfg, client: client, host: hostFromURL(baseURL, "gitlab.com")}
	return provider, nil
}

func (g *GitLabProvider) Name() string { return g.cfg.Name }

func (g *GitLabProvider) Discover(ctx context.Context, rule config.DiscoveryRule) (ProviderResult, error) {
	scope := ruleScope(rule)
	applied := FilterSet{}
	var repos []Repo
	var err error
	switch scope.Kind {
	case ScopeQuery:
		repos, err = g.search(ctx, scope.Value)
		applied = allFiltersApplied()
	case ScopeGroup:
		repos, err = g.listByGroup(ctx, scope.Value, rule, applied)
	case ScopeUser:
		repos, err = g.listByUser(ctx, scope.Value, rule, applied)
	default: // ScopeSelf — everything the token is a member of.
		repos, err = g.listMembership(ctx, rule, applied)
	}
	if err != nil {
		return ProviderResult{}, err
	}
	result := ProviderResult{
		Repos:        repos,
		Applied:      applied,
		Capabilities: Capabilities{CanEnrichLanguages: true},
	}
	return result, nil
}

// glVisibility maps a rule visibility to a GitLab visibility pointer, or nil.
func glVisibility(v string) *gitlab.VisibilityValue {
	switch v {
	case "public":
		visibility := gitlab.Ptr(gitlab.PublicVisibility)
		return visibility
	case "internal":
		visibility := gitlab.Ptr(gitlab.InternalVisibility)
		return visibility
	case "private":
		visibility := gitlab.Ptr(gitlab.PrivateVisibility)
		return visibility
	}
	return nil
}

// commonProjectFilters sets the project-list filters supported by both the
// /projects and group endpoints, recording them in applied. Topics are pushed
// one value server-side to narrow results; only marked applied when a single
// topic is requested (multiple require a client-side ALL-of check on the inline
// topics list).
func commonProjectFilters(rule config.DiscoveryRule, applied FilterSet) (vis *gitlab.VisibilityValue, archived *bool, topic *string) {
	v := glVisibility(rule.Visibility)
	if v != nil {
		vis = v
		applied[FilterVisibility] = true
	}
	if !rule.IncludeArchived {
		archived = gitlab.Ptr(false)
		applied[FilterArchived] = true
	}
	if len(rule.Topics) > 0 {
		// GitLab's topic param is a comma-separated AND list, so all requested
		// topics can be pushed server-side.
		topic = gitlab.Ptr(strings.Join(rule.Topics, ","))
		applied[FilterTopics] = true
	}
	return vis, archived, topic
}

func (g *GitLabProvider) listByGroup(ctx context.Context, group string, rule config.DiscoveryRule, applied FilterSet) ([]Repo, error) {
	vis, archived, topic := commonProjectFilters(rule, applied)
	opts := &gitlab.ListGroupProjectsOptions{
		ListOptions:      gitlab.ListOptions{PerPage: 100},
		IncludeSubGroups: gitlab.Ptr(true),
		Visibility:       vis,
		Archived:         archived,
		Topic:            topic,
	}
	// The group projects endpoint has no programming-language filter; language
	// is handled via enrichment (CanEnrichLanguages).
	var all []Repo
	for {
		projects, resp, err := g.client.Groups.ListGroupProjects(group, opts, gitlab.WithContext(ctx))
		if err != nil {
			err = fmt.Errorf("listing group %s projects: %w", group, err)
			return nil, err
		}
		for _, p := range projects {
			all = append(all, g.toRepo(p))
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return all, nil
}

func (g *GitLabProvider) listByUser(ctx context.Context, user string, rule config.DiscoveryRule, applied FilterSet) ([]Repo, error) {
	vis, archived, topic := commonProjectFilters(rule, applied)
	opts := &gitlab.ListProjectsOptions{
		ListOptions: gitlab.ListOptions{PerPage: 100},
		Visibility:  vis,
		Archived:    archived,
		Topic:       topic,
	}
	// /users/:user/projects honors with_programming_language; push a single
	// requested language server-side (multiple need client-side any-match).
	if len(rule.Languages) == 1 {
		opts.WithProgrammingLanguage = gitlab.Ptr(rule.Languages[0])
		applied[FilterLanguage] = true
	}
	var all []Repo
	for {
		projects, resp, err := g.client.Projects.ListUserProjects(user, opts, gitlab.WithContext(ctx))
		if err != nil {
			err = fmt.Errorf("listing user %s projects: %w", user, err)
			return nil, err
		}
		for _, p := range projects {
			all = append(all, g.toRepo(p))
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return all, nil
}

func (g *GitLabProvider) listMembership(ctx context.Context, rule config.DiscoveryRule, applied FilterSet) ([]Repo, error) {
	vis, archived, topic := commonProjectFilters(rule, applied)
	opts := &gitlab.ListProjectsOptions{
		ListOptions: gitlab.ListOptions{PerPage: 100},
		Membership:  gitlab.Ptr(true),
		Visibility:  vis,
		Archived:    archived,
		Topic:       topic,
	}
	// The /projects endpoint honors with_programming_language; push a single
	// requested language server-side (multiple require client-side any-match).
	if len(rule.Languages) == 1 {
		opts.WithProgrammingLanguage = gitlab.Ptr(rule.Languages[0])
		applied[FilterLanguage] = true
	}
	var all []Repo
	for {
		projects, resp, err := g.client.Projects.ListProjects(opts, gitlab.WithContext(ctx))
		if err != nil {
			err = fmt.Errorf("listing membership projects: %w", err)
			return nil, err
		}
		for _, p := range projects {
			all = append(all, g.toRepo(p))
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return all, nil
}

func (g *GitLabProvider) toRepo(p *gitlab.Project) Repo {
	owner := ""
	if p.Namespace != nil {
		owner = p.Namespace.FullPath
	}

	visibility := "private"
	if p.Visibility == gitlab.PublicVisibility {
		visibility = "public"
	} else if p.Visibility == gitlab.InternalVisibility {
		visibility = "internal"
	}

	repo := Repo{
		Host:          g.host,
		Owner:         owner,
		Name:          p.Path,
		FullName:      owner + "/" + p.Path,
		ProviderID:    strconv.FormatInt(int64(p.ID), 10),
		SSHURL:        p.SSHURLToRepo,
		HTTPURL:       p.HTTPURLToRepo,
		Description:   p.Description,
		Language:      "", // GitLab doesn't expose a primary language in the list
		Topics:        p.Topics,
		IsFork:        p.ForkedFromProject != nil,
		IsArchived:    p.Archived,
		Visibility:    visibility,
		DefaultBranch: p.DefaultBranch,
	}
	return repo
}

// search runs a raw GitLab project search across everything the token can see.
func (g *GitLabProvider) search(ctx context.Context, query string) ([]Repo, error) {
	var all []Repo
	opts := &gitlab.SearchOptions{ListOptions: gitlab.ListOptions{PerPage: 100}}
	for {
		projects, resp, err := g.client.Search.Projects(query, opts, gitlab.WithContext(ctx))
		if err != nil {
			err = fmt.Errorf("searching projects: %w", err)
			return nil, err
		}
		for _, p := range projects {
			all = append(all, g.toRepo(p))
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return all, nil
}

// EnrichLanguages fills Repo.Languages via the per-project languages endpoint,
// concurrently and best-effort.
func (g *GitLabProvider) EnrichLanguages(ctx context.Context, repos []Repo, concurrency int) error {
	err := enrichConcurrent(ctx, repos, concurrency, func(ctx context.Context, r *Repo) error {
		langs, _, err := g.client.Projects.GetProjectLanguages(r.FullName, gitlab.WithContext(ctx))
		if err != nil {
			err = fmt.Errorf("listing languages: %w", err)
			return err
		}
		r.Languages = mapKeys(*langs)
		return nil
	})
	return err
}

// EnrichTopics is a no-op for GitLab; topics are returned inline.
func (g *GitLabProvider) EnrichTopics(ctx context.Context, repos []Repo, concurrency int) error {
	return nil
}
