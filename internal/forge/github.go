package forge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/state"
)

// GitHub is a repository on GitHub or GitHub Enterprise, reached through gh.
type GitHub struct {
	cli CLI
	// repo is OWNER/NAME, after HOST/ when it isn't on github.com.
	repo string
}

// NewGitHub returns the repository fullName on host.
func NewGitHub(cli CLI, host, fullName string) *GitHub {
	repo := fullName
	if host != "github.com" {
		repo = host + "/" + fullName
	}
	github := &GitHub{cli: cli, repo: repo}
	return github
}

// Open opens a request, or returns the one open for the branch.
func (g *GitHub) Open(ctx context.Context, n New) (string, error) {
	args := []string{"pr", "create", "--repo", g.repo, "--head", n.Branch, "--base", n.Base, "--title", n.Title, "--body", n.Body}
	if n.Draft {
		args = append(args, "--draft")
	}
	out, err := g.cli.run(ctx, "gh", args...)
	if err == nil {
		opened := lastURL(out)
		return opened, nil
	}
	url, exists := existing(err)
	if !exists || url != "" {
		if exists {
			err = nil
		}
		return url, err
	}
	viewed, err := g.cli.run(ctx, "gh", "pr", "view", n.Branch, "--repo", g.repo, "--json", "url", "--jq", ".url")
	return viewed, err
}

type ghRequest struct {
	URL               string    `json:"url"`
	State             string    `json:"state"`
	IsDraft           bool      `json:"isDraft"`
	HeadRefOid        string    `json:"headRefOid"`
	BaseRefName       string    `json:"baseRefName"`
	Mergeable         string    `json:"mergeable"`
	MergeStateStatus  string    `json:"mergeStateStatus"`
	ReviewDecision    string    `json:"reviewDecision"`
	AutoMergeRequest  *struct{} `json:"autoMergeRequest"`
	StatusCheckRollup []ghCheck `json:"statusCheckRollup"`
}

// ghCheck is a check run, or a commit status, which has a Context and a State
// instead of the rest.
type ghCheck struct {
	Name         string    `json:"name"`
	WorkflowName string    `json:"workflowName"`
	Status       string    `json:"status"`
	Conclusion   string    `json:"conclusion"`
	StartedAt    time.Time `json:"startedAt"`
	Context      string    `json:"context"`
	State        string    `json:"state"`
}

func (c ghCheck) label() string {
	if c.Context != "" {
		return c.Context
	}
	return c.Name
}

func (c ghCheck) running() bool {
	if c.Context != "" {
		pending := c.State == "PENDING" || c.State == "EXPECTED"
		return pending
	}
	unfinished := c.Status != "COMPLETED"
	return unfinished
}

func (c ghCheck) passed() bool {
	if c.Context != "" {
		succeeded := c.State == "SUCCESS"
		return succeeded
	}
	fine := slices.Contains([]string{"SUCCESS", "NEUTRAL", "SKIPPED"}, c.Conclusion)
	return fine
}

// Read reads the request at url.
func (g *GitHub) Read(ctx context.Context, url string) (Request, error) {
	_, err := number(url, "pull")
	if err != nil {
		return Request{}, err
	}
	var got ghRequest
	const fields = "url,state,isDraft,headRefOid,baseRefName,mergeable,mergeStateStatus,reviewDecision,autoMergeRequest,statusCheckRollup"
	err = g.cli.runJSON(ctx, &got, "gh", "pr", "view", url, "--json", fields)
	if err != nil {
		return Request{}, err
	}
	r := Request{URL: got.URL, Head: got.HeadRefOid, Base: got.BaseRefName}
	r.State = state.RequestState(strings.ToLower(got.State))
	r.Draft = got.IsDraft
	r.Conflict = got.Mergeable == "CONFLICTING"
	r.Queued = got.AutoMergeRequest != nil
	r.Settling = r.State == state.RequestOpen && got.Mergeable == "UNKNOWN"
	switch got.ReviewDecision {
	case "APPROVED":
		r.Review = state.ReviewApproved
	case "CHANGES_REQUESTED":
		r.Review = state.ReviewChanges
	case "REVIEW_REQUIRED":
		r.Review = state.ReviewRequired
	}
	switch got.MergeStateStatus {
	case "BLOCKED":
		r.Held = "the repository's rules hold it"
		if r.Review == state.ReviewRequired || r.Review == state.ReviewChanges {
			r.Held = r.Review.Text()
		}
	case "BEHIND":
		r.Behind = true
	}
	checks := latestChecks(got.StatusCheckRollup)
	running := 0
	for _, c := range checks {
		switch {
		case c.running():
			running++
		case !c.passed():
			r.FailedChecks = append(r.FailedChecks, c.label())
		}
	}
	r.Checks = checksOf(len(checks), running, r.FailedChecks)
	return r, nil
}

// latestChecks leaves out the runs of a check that a later run of it replaced.
func latestChecks(all []ghCheck) []ghCheck {
	var latest []ghCheck
	for _, c := range all {
		same := func(o ghCheck) bool {
			matches := o.label() == c.label() && o.WorkflowName == c.WorkflowName
			return matches
		}
		i := slices.IndexFunc(latest, same)
		if i < 0 {
			latest = append(latest, c)
			continue
		}
		if c.StartedAt.After(latest[i].StartedAt) {
			latest[i] = c
		}
	}
	return latest
}

// Merge merges r, or enables auto-merge when the repository's rules hold it.
// GitHub waits only for what those rules require, and merges a request at once
// while other checks run, so one whose checks run and that nothing holds is
// refused.
func (g *GitHub) Merge(ctx context.Context, r Request, method Method) error {
	if r.Held == "" && r.Checks == state.ChecksRunning {
		err := errors.New("its checks still run, and GitHub waits only for checks the repository requires; land it once they pass")
		return err
	}
	method, err := g.method(ctx, method)
	if err != nil {
		return err
	}
	args := []string{"pr", "merge", r.URL, "--" + string(method), "--match-head-commit", r.Head}
	if r.Held != "" {
		args = append(args, "--auto")
	}
	_, err = g.cli.run(ctx, "gh", args...)
	return err
}

func (g *GitHub) method(ctx context.Context, method Method) (Method, error) {
	var repo struct {
		Merge   bool   `json:"mergeCommitAllowed"`
		Squash  bool   `json:"squashMergeAllowed"`
		Rebase  bool   `json:"rebaseMergeAllowed"`
		Default string `json:"viewerDefaultMergeMethod"`
	}
	err := g.cli.runJSON(ctx, &repo, "gh", "repo", "view", g.repo, "--json", "mergeCommitAllowed,squashMergeAllowed,rebaseMergeAllowed,viewerDefaultMergeMethod")
	if err != nil {
		err = fmt.Errorf("asking how %s merges: %w", g.repo, err)
		return "", err
	}
	var methods []Method
	if repo.Merge {
		methods = append(methods, MethodMerge)
	}
	if repo.Squash {
		methods = append(methods, MethodSquash)
	}
	if repo.Rebase {
		methods = append(methods, MethodRebase)
	}
	preferred := Method(strings.ToLower(repo.Default))
	chosen, err := allowed(method, preferred, methods)
	return chosen, err
}
