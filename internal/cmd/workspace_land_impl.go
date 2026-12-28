package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/forge"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// WSLandCmd merges the requests ws publish opened, where they are.
type WSLandCmd struct {
	Name   string   `arg:"" help:"Workspace name." predictor:"workspace"`
	Agents []string `arg:"" optional:"" help:"Agents whose requests to merge; every agent if omitted."`
	Merge  bool     `help:"Merge with a merge commit (default: what the repo prefers of the ways it allows)." xor:"method"`
	Squash bool     `help:"Squash the commits into one." xor:"method"`
	Rebase bool     `help:"Rebase the commits onto the base branch." xor:"method"`
}

func (c *WSLandCmd) method() forge.Method {
	switch {
	case c.Merge:
		return forge.MethodMerge
	case c.Squash:
		return forge.MethodSquash
	case c.Rebase:
		return forge.MethodRebase
	}
	return forge.MethodDefault
}

// How landing a copy came out.
const (
	landMerged  = "merged"
	landAlready = "already merged"
	landQueued  = "queued"
	landNothing = "nothing to land"
)

// landJSON is what landing did to one copy, as --json prints it.
type landJSON struct {
	Copy    string               `json:"copy"`
	Path    string               `json:"path"`
	PR      string               `json:"pr,omitempty"`
	Result  string               `json:"result,omitempty"`
	Request *state.RequestStatus `json:"request,omitempty"`
	Error   string               `json:"error,omitempty"`
}

func (c *WSLandCmd) Run(ctx context.Context, rt *Runtime) error {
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
	hosts := newForges(cfg, st)
	doc := []landJSON{}
	var read []requestRead
	landed, failed := 0, 0
	// One after the other: merging a request may leave another of the same
	// repo behind or in conflict, which its forge then says.
	for _, l := range targets {
		label := l.Label(spec)
		entry := landJSON{Copy: label, Path: l.Path}
		cs := st.CopyAt(spec.Name, l.Agent, l.Path)
		if cs != nil {
			entry.PR = cs.PR
		}
		result, status, landErr := c.land(ctx, rt.Err, hosts, spec, l, entry.PR)
		if status != nil {
			status.Read = rt.Now()
			entry.Request = status
			read = append(read, requestRead{copy: l, label: label, url: entry.PR, status: *status})
		}
		entry.Result = result
		switch {
		case landErr != nil:
			failed++
			entry.Error = landErr.Error()
			fmt.Fprintf(rt.Err, "  %s: %v\n", label, landErr)
		case result == landNothing:
			fmt.Fprintf(rt.Out, "  %s: %s\n", label, result)
		case result == landQueued:
			landed++
			fmt.Fprintf(rt.Out, "  %s: %s, its forge merges it when it can: %s (%s)\n", label, result, entry.PR, status.Text())
		default:
			landed++
			fmt.Fprintf(rt.Out, "  %s: %s: %s\n", label, result, entry.PR)
		}
		doc = append(doc, entry)
	}
	err = st.Update(ctx, cfg.LockTimeout, func(locked *state.State) error {
		recordRequests(locked, read)
		return nil
	})
	if err != nil {
		err = fmt.Errorf("recording the requests: %w", err)
		return err
	}
	summary := fmt.Sprintf("landed=%d failed=%d", landed, failed)
	rt.journal(ctx).Record(ctx, "ws_land", c.Name, summary)
	failure := outcome(failed, len(targets), "copies could not be landed")
	err = rt.finish(doc, failure)
	return err
}

// land has the forge merge the request at url, the one recorded for a copy,
// and returns how that came out and the request as it then is, nil when it
// wasn't read.
func (c *WSLandCmd) land(ctx context.Context, errOut io.Writer, hosts *forges, spec *workspace.Spec, l workspace.Located, url string) (string, *state.RequestStatus, error) {
	if !gitops.HasGitDir(l.Path) {
		err := fmt.Errorf("its copy is missing; 'gitstead ws ensure %s' makes it again", spec.Name)
		return "", nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, landTimeout)
	defer cancel()
	if url == "" {
		err := unpublished(ctx, spec, l)
		if err != nil {
			return "", nil, err
		}
		return landNothing, nil, nil
	}
	id, err := requestRepo(ctx, hosts.st, l)
	if err != nil {
		return "", nil, err
	}
	host, err := hosts.of(ctx, l, id)
	if err != nil {
		err = notMerged(err, url)
		return "", nil, err
	}
	r, err := forge.ReadSettled(ctx, host, url, settleWait)
	if err != nil {
		err = notMerged(err, url)
		return "", nil, err
	}
	commits, err := lackedCommits(ctx, spec, l, r)
	if err != nil {
		return "", &r.RequestStatus, err
	}
	if len(commits) > 0 {
		err = fmt.Errorf("%s (%s) lacks %d %s of the branch: %s; 'gitstead ws publish %s %s --pr' publishes them", url, r.State,
			len(commits), human.Plural(len(commits), "commit", "commits"), firstOf(commits), spec.Name, l.Agent)
		return "", &r.RequestStatus, err
	}
	if r.State == state.RequestMerged {
		return landAlready, &r.RequestStatus, nil
	}
	rs, statusErr := gitops.GetStatus(ctx, l.Path)
	if statusErr == nil && (rs.HasStaged || rs.HasUnstaged || rs.HasUntracked) {
		fmt.Fprintf(errOut, "  %s: has uncommitted changes, which its request lacks\n", l.Label(spec))
	}
	after, err := forge.Land(ctx, host, r, c.method())
	if err != nil {
		return "", &after.RequestStatus, err
	}
	if after.Queued {
		return landQueued, &after.RequestStatus, nil
	}
	return landMerged, &after.RequestStatus, nil
}

// notMerged adds to err, for a host gitstead can't merge on, where to.
func notMerged(err error, url string) error {
	if errors.Is(err, errNoForge) || errors.Is(err, forge.ErrNotRequest) {
		err = fmt.Errorf("gitstead can't merge on its host; do it at %s", url)
	}
	return err
}

// unpublished fails when a copy without a request has commits its repo's
// default branch lacks.
func unpublished(ctx context.Context, spec *workspace.Spec, l workspace.Located) error {
	base, err := defaultBranch(ctx, l.Path)
	if err != nil {
		return err
	}
	commits, err := commitsPast(ctx, l.Path, "refs/remotes/origin/"+base)
	if err != nil {
		return err
	}
	if len(commits) > 0 {
		err = fmt.Errorf("has %d %s and no request: %s; 'gitstead ws publish %s %s --pr' opens one",
			len(commits), human.Plural(len(commits), "commit", "commits"), firstOf(commits), spec.Name, l.Agent)
	}
	return err
}

// lackedCommits are the commits of a copy's branch that neither its request
// nor the branch that is to be merged into has.
func lackedCommits(ctx context.Context, spec *workspace.Spec, l workspace.Located, r forge.Request) ([]string, error) {
	has := func() bool {
		found := gitops.GitExitCode(ctx, l.Path, "cat-file", "-e", r.Head+"^{commit}") == 0
		return found
	}
	if !has() {
		err := copies.FetchPushedAt(ctx, spec, l.Path, l.SSHKey)
		if err != nil {
			err = fmt.Errorf("fetching the commit of %s: %w", r.URL, err)
			return nil, err
		}
		if !has() {
			err = fmt.Errorf("%s is at %.10s, a commit its origin doesn't give", r.URL, r.Head)
			return nil, err
		}
	}
	known := []string{r.Head}
	base := "refs/remotes/origin/" + r.Base
	if gitops.GitExitCode(ctx, l.Path, "rev-parse", "--verify", "--quiet", base) == 0 {
		known = append(known, base)
	}
	commits, err := commitsPast(ctx, l.Path, known...)
	return commits, err
}

// commitsPast lists the commits HEAD has and none of known does, newest first,
// each as its short ID and subject.
func commitsPast(ctx context.Context, path string, known ...string) ([]string, error) {
	args := []string{"log", "--format=%h %s", "HEAD", "--not"}
	args = append(args, known...)
	out, err := gitops.Git(ctx, path, args...)
	if err != nil {
		err = fmt.Errorf("listing the commits not published: %w", err)
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	commits := strings.Split(out, "\n")
	return commits, nil
}

// firstOf lists commits in a clause, the first few of many.
func firstOf(commits []string) string {
	const shown = 3
	list := strings.Join(commits[:min(shown, len(commits))], ", ")
	if len(commits) > shown {
		list += fmt.Sprintf(" and %d more", len(commits)-shown)
	}
	return list
}
