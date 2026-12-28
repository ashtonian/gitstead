package discovery

import (
	"context"
	"fmt"
	"time"

	"code.gitea.io/sdk/gitea"
	"github.com/google/go-github/v88/github"
	gitlab "gitlab.com/gitlab-org/api/client-go"

	"github.com/ashtonian/gitstead/internal/config"
)

// Owner is an account or organization whose repos a rule can track.
type Owner struct {
	Login string
	Kind  string // "self" for the token's own account, else "org" (GitLab: "group")
}

// ListOwners returns the token's own login, then the organizations it belongs
// to (top-level groups on GitLab), for choosing what to track. apiTimeout
// bounds each API request.
func ListOwners(ctx context.Context, p config.Provider, apiTimeout time.Duration) ([]Owner, error) {
	switch config.NormalizeProviderType(p.Type) {
	case "github":
		gp, err := NewGitHubProvider(p, apiTimeout)
		if err != nil {
			return nil, err
		}
		owners, err := githubOwners(ctx, gp.core.client)
		return owners, err
	case "gitlab":
		gp, err := NewGitLabProvider(p, apiTimeout)
		if err != nil {
			return nil, err
		}
		owners, err := gitlabOwners(ctx, gp.client)
		return owners, err
	case "gitea":
		gp, err := NewGiteaProvider(p, apiTimeout)
		if err != nil {
			return nil, err
		}
		owners, err := giteaOwners(gp.client)
		return owners, err
	}
	err := fmt.Errorf("provider %q: unknown type %q", p.Name, p.Type)
	return nil, err
}

func githubOwners(ctx context.Context, c *github.Client) ([]Owner, error) {
	me, _, err := c.Users.Get(ctx, "")
	if err != nil {
		err = fmt.Errorf("reading the token's account: %w", err)
		return nil, err
	}
	owners := []Owner{{Login: me.GetLogin(), Kind: "self"}}
	opts := &github.ListOptions{PerPage: 100}
	for {
		orgs, resp, err := c.Organizations.List(ctx, "", opts)
		if err != nil {
			err = fmt.Errorf("listing organizations: %w", err)
			return owners, err
		}
		for _, o := range orgs {
			owners = append(owners, Owner{Login: o.GetLogin(), Kind: "org"})
		}
		if resp.NextPage == 0 {
			return owners, nil
		}
		opts.Page = resp.NextPage
	}
}

func gitlabOwners(ctx context.Context, c *gitlab.Client) ([]Owner, error) {
	me, _, err := c.Users.CurrentUser(gitlab.WithContext(ctx))
	if err != nil {
		err = fmt.Errorf("reading the token's account: %w", err)
		return nil, err
	}
	owners := []Owner{{Login: me.Username, Kind: "self"}}
	opts := &gitlab.ListGroupsOptions{ListOptions: gitlab.ListOptions{PerPage: 100}, TopLevelOnly: gitlab.Ptr(true)}
	for {
		groups, resp, err := c.Groups.ListGroups(opts, gitlab.WithContext(ctx))
		if err != nil {
			err = fmt.Errorf("listing groups: %w", err)
			return owners, err
		}
		for _, g := range groups {
			owners = append(owners, Owner{Login: g.FullPath, Kind: "group"})
		}
		if resp.NextPage == 0 {
			return owners, nil
		}
		opts.Page = resp.NextPage
	}
}

func giteaOwners(c *gitea.Client) ([]Owner, error) {
	me, _, err := c.GetMyUserInfo()
	if err != nil {
		err = fmt.Errorf("reading the token's account: %w", err)
		return nil, err
	}
	owners := []Owner{{Login: me.UserName, Kind: "self"}}
	for page := 1; ; page++ {
		orgs, _, err := c.ListMyOrgs(gitea.ListOrgsOptions{ListOptions: gitea.ListOptions{Page: page, PageSize: 50}})
		if err != nil {
			err = fmt.Errorf("listing organizations: %w", err)
			return owners, err
		}
		for _, o := range orgs {
			owners = append(owners, Owner{Login: o.Name, Kind: "org"})
		}
		if len(orgs) < 50 {
			return owners, nil
		}
	}
}
