package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"code.gitea.io/sdk/gitea"

	"github.com/ashtonian/gitstead/internal/state"
)

// GiteaServer is a Gitea or Forgejo instance and the account to act as there.
type GiteaServer struct {
	URL   string // without /api/v1
	Token string
	// Retrying makes every call but a merge, which Merging makes: a merge
	// whose answer was lost may be done.
	Retrying, Merging *http.Client
}

// Gitea is a repository on Gitea or Forgejo, reached through its API. One
// Gitea isn't for concurrent use.
type Gitea struct {
	server      GiteaServer
	client      *gitea.Client
	owner, name string
}

// NewGitea returns the repository owner/name on server.
func NewGitea(server GiteaServer, owner, name string) (*Gitea, error) {
	// An empty version skips asking the server for its own.
	client, err := gitea.NewClient(server.URL, gitea.SetHTTPClient(server.Retrying), gitea.SetToken(server.Token), gitea.SetGiteaVersion(""))
	if err != nil {
		err = fmt.Errorf("creating the client of %s: %w", server.URL, err)
		return nil, err
	}
	repo := &Gitea{server: server, client: client, owner: owner, name: name}
	return repo, nil
}

// Open opens a request, or returns the one open for the branch.
func (g *Gitea) Open(ctx context.Context, n New) (string, error) {
	g.client.SetContext(ctx)
	title := n.Title
	if n.Draft {
		title = "WIP: " + title // what makes a request a draft there
	}
	opened, resp, err := g.client.CreatePullRequest(g.owner, g.name, gitea.CreatePullRequestOption{Head: n.Branch, Base: n.Base, Title: title, Body: n.Body})
	if err == nil {
		return opened.HTMLURL, nil
	}
	if resp == nil || resp.StatusCode != http.StatusConflict {
		err = fmt.Errorf("opening a request: %w", err)
		return "", err
	}
	open, err := g.openFor(n.Branch, n.Base)
	return open, err
}

// openFor finds the open request to merge branch into base.
func (g *Gitea) openFor(branch, base string) (string, error) {
	opt := gitea.ListPullRequestsOptions{State: gitea.StateOpen, Sort: "recentupdate", ListOptions: gitea.ListOptions{Page: 1, PageSize: 50}}
	for {
		requests, _, err := g.client.ListRepoPullRequests(g.owner, g.name, opt)
		if err != nil {
			err = fmt.Errorf("finding the open request of %s: %w", branch, err)
			return "", err
		}
		if len(requests) == 0 {
			err = fmt.Errorf("a request to merge %s into %s exists already, but isn't among the open ones", branch, base)
			return "", err
		}
		for _, r := range requests {
			if r.Head == nil || r.Base == nil {
				continue
			}
			if r.Head.Ref == branch && r.Base.Ref == base && r.Head.RepoID == r.Base.RepoID {
				return r.HTMLURL, nil
			}
		}
		opt.Page++
	}
}

// Read reads the request at url.
func (g *Gitea) Read(ctx context.Context, url string) (Request, error) {
	id, err := number(url, "pulls")
	if err != nil {
		return Request{}, err
	}
	g.client.SetContext(ctx)
	got, _, err := g.client.GetPullRequest(g.owner, g.name, id)
	if err != nil {
		err = fmt.Errorf("reading %s: %w", url, err)
		return Request{}, err
	}
	if got.Head == nil || got.Base == nil {
		err = fmt.Errorf("reading %s: the answer names no branches", url)
		return Request{}, err
	}
	r := Request{URL: got.HTMLURL, Head: got.Head.Sha, Base: got.Base.Ref}
	r.Draft = got.Draft
	switch {
	case got.HasMerged:
		r.State = state.RequestMerged
		return r, nil
	case got.State != gitea.StateOpen:
		r.State = state.RequestClosed
		return r, nil
	}
	r.State = state.RequestOpen
	// One it still checks for conflicts isn't mergeable either.
	r.Conflict = !got.Mergeable
	r.Settling = !got.Mergeable && !got.Draft
	branch, _, err := g.client.GetRepoBranch(g.owner, g.name, r.Base)
	if err != nil {
		err = fmt.Errorf("reading what %s requires of %s: %w", r.Base, url, err)
		return Request{}, err
	}
	err = g.readChecks(&r, branch)
	if err != nil {
		return Request{}, err
	}
	err = g.readReviews(&r, id, branch)
	if err != nil {
		return Request{}, err
	}
	return r, nil
}

func (g *Gitea) readChecks(r *Request, base *gitea.Branch) error {
	combined, _, err := g.client.GetCombinedStatus(g.owner, g.name, r.Head)
	if err != nil {
		err = fmt.Errorf("reading the checks of %s: %w", r.URL, err)
		return err
	}
	r.RequiresChecks = base.EnableStatusCheck
	running := 0
	for _, s := range combined.Statuses {
		switch s.State {
		case gitea.StatusPending:
			running++
		case gitea.StatusFailure, gitea.StatusError:
			r.FailedChecks = append(r.FailedChecks, s.Context)
		}
	}
	total := len(combined.Statuses)
	if total == 0 && r.RequiresChecks {
		running = 1 // required, and yet to start
	}
	r.Checks = checksOf(total, running, r.FailedChecks)
	return nil
}

func (g *Gitea) readReviews(r *Request, id int64, base *gitea.Branch) error {
	// The last word of each reviewer whose review counts.
	last := map[int64]gitea.ReviewStateType{}
	opt := gitea.ListPullReviewsOptions{ListOptions: gitea.ListOptions{Page: 1, PageSize: 50}}
	for {
		reviews, _, err := g.client.ListPullReviews(g.owner, g.name, id, opt)
		if err != nil {
			err = fmt.Errorf("reading the reviews of %s: %w", r.URL, err)
			return err
		}
		if len(reviews) == 0 {
			break
		}
		for _, review := range reviews {
			decides := review.State == gitea.ReviewStateApproved || review.State == gitea.ReviewStateRequestChanges
			if review.Reviewer != nil && review.Official && !review.Dismissed && decides {
				last[review.Reviewer.ID] = review.State
			}
		}
		opt.Page++
	}
	approvals := int64(0)
	for _, said := range last {
		if said == gitea.ReviewStateRequestChanges {
			r.Review = state.ReviewChanges
			return nil
		}
		approvals++
	}
	switch {
	case approvals < base.RequiredApprovals:
		r.Review = state.ReviewRequired
	case approvals > 0:
		r.Review = state.ReviewApproved
	}
	return nil
}

// Merge merges r, or has the server merge it once its checks pass when they
// run or its base branch requires some. The server merges at once if the
// checks it requires have passed.
func (g *Gitea) Merge(ctx context.Context, r Request, method Method) error {
	id, err := number(r.URL, "pulls")
	if err != nil {
		return err
	}
	g.client.SetContext(ctx)
	style, err := g.style(method)
	if err != nil {
		return err
	}
	// The SDK's own call drops the reason a merge is refused for.
	body, err := json.Marshal(gitea.MergePullRequestOption{
		Style: style, HeadCommitId: r.Head,
		MergeWhenChecksSucceed: r.Checks == state.ChecksRunning || r.RequiresChecks,
	})
	if err != nil {
		err = fmt.Errorf("encoding the merge: %w", err)
		return err
	}
	endpoint := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls/%d/merge", g.server.URL, url.PathEscape(g.owner), url.PathEscape(g.name), id)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		err = fmt.Errorf("preparing the merge: %w", err)
		return err
	}
	req.Header.Set("Authorization", "token "+g.server.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.server.Merging.Do(req)
	if err != nil {
		err = fmt.Errorf("asking for the merge: %w", err)
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 == 2 {
		return nil
	}
	reason := refusal(resp)
	queued := resp.StatusCode == http.StatusConflict && strings.Contains(reason, "already scheduled")
	if queued {
		return nil
	}
	err = errors.New(reason)
	return err
}

// style is the server's name of method, or of the repository's default.
func (g *Gitea) style(method Method) (gitea.MergeStyle, error) {
	repo, _, err := g.client.GetRepo(g.owner, g.name)
	if err != nil {
		err = fmt.Errorf("asking how %s/%s merges: %w", g.owner, g.name, err)
		return "", err
	}
	if method == MethodDefault && repo.DefaultMergeStyle != "" {
		return repo.DefaultMergeStyle, nil
	}
	styles := map[Method]gitea.MergeStyle{}
	var methods []Method
	if repo.AllowMerge {
		methods = append(methods, MethodMerge)
		styles[MethodMerge] = gitea.MergeStyleMerge
	}
	if repo.AllowSquash {
		methods = append(methods, MethodSquash)
		styles[MethodSquash] = gitea.MergeStyleSquash
	}
	switch {
	case repo.AllowRebase:
		methods = append(methods, MethodRebase)
		styles[MethodRebase] = gitea.MergeStyleRebase
	case repo.AllowRebaseMerge:
		methods = append(methods, MethodRebase)
		styles[MethodRebase] = gitea.MergeStyleRebaseMerge
	}
	chosen, err := allowed(method, MethodMerge, methods)
	return styles[chosen], err
}

// refusal is why the server refused a merge: its message or, of a merge that
// git couldn't make, what git said.
func refusal(resp *http.Response) string {
	const most = 64 << 10
	var said struct {
		Message string `json:"message"`
		StdErr  string
		StdOut  string
	}
	err := json.NewDecoder(io.LimitReader(resp.Body, most)).Decode(&said)
	if err != nil {
		reason := "the merge was refused: " + resp.Status
		return reason
	}
	for _, text := range []string{said.Message, said.StdErr, said.StdOut} {
		words := strings.Fields(text)
		if len(words) > 0 {
			reason := strings.Join(words, " ")
			return reason
		}
	}
	reason := "the merge was refused: " + resp.Status
	return reason
}
