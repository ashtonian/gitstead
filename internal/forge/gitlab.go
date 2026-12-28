package forge

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/ashtonian/gitstead/internal/state"
)

// GitLab is a project on GitLab, reached through glab.
type GitLab struct {
	cli     CLI
	project string // its full path; glab takes the host from its environment
}

// NewGitLab returns the project at fullName on the host cli's environment
// names.
func NewGitLab(cli CLI, fullName string) *GitLab {
	gitlab := &GitLab{cli: cli, project: fullName}
	return gitlab
}

// Open opens a merge request, or returns the one open for the branch.
func (g *GitLab) Open(ctx context.Context, n New) (string, error) {
	args := []string{"mr", "create", "--repo", g.project, "--source-branch", n.Branch, "--target-branch", n.Base, "--title", n.Title, "--description", n.Body, "--yes"}
	if n.Draft {
		args = append(args, "--draft")
	}
	out, err := g.cli.run(ctx, "glab", args...)
	if err == nil {
		opened := lastURL(out)
		return opened, nil
	}
	_, exists := existing(err)
	if !exists {
		return "", err
	}
	var open glRequest
	viewErr := g.cli.runJSON(ctx, &open, "glab", "mr", "view", n.Branch, "--repo", g.project, "--output", "json")
	if viewErr != nil {
		return "", err
	}
	return open.WebURL, nil
}

type glRequest struct {
	WebURL       string `json:"web_url"`
	State        string `json:"state"`
	Draft        bool   `json:"draft"`
	SHA          string `json:"sha"`
	TargetBranch string `json:"target_branch"`
	Status       string `json:"detailed_merge_status"`
	HasConflicts bool   `json:"has_conflicts"`
	AutoMerge    bool   `json:"merge_when_pipeline_succeeds"`
	HeadPipeline *struct {
		Status string `json:"status"`
	} `json:"head_pipeline"`
}

// Read reads the merge request at url.
func (g *GitLab) Read(ctx context.Context, url string) (Request, error) {
	id, err := number(url, "merge_requests")
	if err != nil {
		return Request{}, err
	}
	var got glRequest
	err = g.cli.runJSON(ctx, &got, "glab", "mr", "view", strconv.FormatInt(id, 10), "--repo", g.project, "--output", "json")
	if err != nil {
		return Request{}, err
	}
	r := Request{URL: got.WebURL, Head: got.SHA, Base: got.TargetBranch}
	switch got.State {
	case "opened", "locked": // locked while it is being merged
		r.State = state.RequestOpen
	default:
		r.State = state.RequestState(got.State)
	}
	r.Draft = got.Draft
	r.Conflict = got.HasConflicts || got.Status == "conflict"
	open := r.State == state.RequestOpen
	r.Queued = open && got.AutoMerge // which one merged so keeps
	settling := []string{"checking", "unchecked", "preparing", "approvals_syncing"}
	r.Settling = open && slices.Contains(settling, got.Status)
	switch got.Status {
	case "not_approved":
		r.Review = state.ReviewRequired
	case "requested_changes":
		r.Review = state.ReviewChanges
	}
	if open && !r.Settling && got.Status != "mergeable" {
		r.Held = strings.ReplaceAll(got.Status, "_", " ")
	}
	if got.HeadPipeline == nil {
		return r, nil
	}
	switch got.HeadPipeline.Status {
	case "success", "skipped":
		r.Checks = state.ChecksPassed
	case "failed", "canceled":
		r.Checks = state.ChecksFailed
		r.FailedChecks = []string{"pipeline " + got.HeadPipeline.Status}
	default:
		r.Checks = state.ChecksRunning
	}
	return r, nil
}

// Merge merges r, or has GitLab merge it once its pipeline succeeds. The
// project's settings choose how, unless method does: GitLab has no way to ask
// for a merge commit where the project makes none.
func (g *GitLab) Merge(ctx context.Context, r Request, method Method) error {
	id, err := number(r.URL, "merge_requests")
	if err != nil {
		return err
	}
	args := []string{"mr", "merge", strconv.FormatInt(id, 10), "--repo", g.project, "--sha", r.Head, "--auto-merge", "--yes"}
	if method == MethodSquash || method == MethodRebase {
		args = append(args, "--"+string(method))
	}
	_, err = g.cli.run(ctx, "glab", args...)
	return err
}
