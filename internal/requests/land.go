package requests

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/forge"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Outcome is how landing a copy came out.
type Outcome string

const (
	Merged        Outcome = "merged"
	AlreadyMerged Outcome = "already merged"
	// Queued is a request its forge merges when it can.
	Queued Outcome = "queued"
	// Nothing is a copy with no request and no commits for one.
	Nothing Outcome = "nothing to land"
)

// Landed is what landing did to one copy.
type Landed struct {
	Copy workspace.Located
	// URL is its request, "" when it has none.
	URL string
	// Outcome is "" when Err is set.
	Outcome Outcome
	// Request is the request as it then is, nil when it wasn't read.
	Request *state.RequestStatus
	Err     error
}

// LandReporter hears of each copy as Land goes through them.
type LandReporter interface {
	// Uncommitted hears of a copy with changes that aren't committed, which
	// its request lacks.
	Uncommitted(target workspace.Located)
	// Landed hears what became of a copy.
	Landed(result Landed)
}

// Land has the forges merge the requests of the copies of agents, or of every
// agent, one after the other: merging a request may leave another of the same
// repo behind or in conflict, which its forge then says. It returns what
// became of each copy, having recorded and journaled it.
func (s *Service) Land(ctx context.Context, spec *workspace.Spec, agents []string, method forge.Method, report LandReporter) ([]Landed, error) {
	targets, err := branchCopies(spec, agents)
	if err != nil {
		return nil, err
	}
	hosts := newForges(s.cfg, s.st)
	results := make([]Landed, 0, len(targets))
	var read []Reading
	landed, failed := 0, 0
	for _, l := range targets {
		result := Landed{Copy: l}
		cs := s.st.CopyAt(spec.Name, l.Agent, l.Path)
		if cs != nil {
			result.URL = cs.PR
		}
		result.Outcome, result.Request, result.Err = s.land(ctx, hosts, spec, l, result.URL, method, report)
		if result.Request != nil {
			result.Request.Read = s.now()
			read = append(read, Reading{Copy: l, URL: result.URL, Status: *result.Request})
		}
		report.Landed(result)
		switch {
		case result.Err != nil:
			failed++
		case result.Outcome != Nothing:
			landed++
		}
		results = append(results, result)
	}
	err = s.record(ctx, read)
	if err != nil {
		return results, err
	}
	summary := fmt.Sprintf("landed=%d failed=%d", landed, failed)
	s.journal.Record(ctx, "ws_land", spec.Name, summary)
	return results, nil
}

// land has the forge merge the request at url, the one recorded for a copy,
// and returns how that came out and the request as it then is, nil when it
// wasn't read.
func (s *Service) land(ctx context.Context, hosts *forges, spec *workspace.Spec, l workspace.Located, url string, method forge.Method, report LandReporter) (Outcome, *state.RequestStatus, error) {
	if !gitops.HasGitDir(l.Path) {
		err := fmt.Errorf("its copy is missing; 'gitstead ws ensure %s' makes it again", spec.Name)
		return "", nil, err
	}
	bounded, cancel := context.WithTimeout(ctx, landTimeout)
	defer cancel()
	if url == "" {
		err := unpublished(bounded, spec, l)
		if err != nil {
			return "", nil, err
		}
		return Nothing, nil, nil
	}
	id, err := s.requestRepo(bounded, l)
	if err != nil {
		return "", nil, err
	}
	host, err := hosts.of(bounded, l, id)
	if err != nil {
		err = notMerged(err, url)
		return "", nil, err
	}
	r, err := forge.ReadSettled(bounded, host, url, settleWait)
	if err != nil {
		err = notMerged(err, url)
		return "", nil, err
	}
	commits, err := lackedCommits(bounded, spec, l, r)
	if err != nil {
		return "", &r.RequestStatus, err
	}
	if len(commits) > 0 {
		err = fmt.Errorf("%s (%s) lacks %d %s of the branch: %s; 'gitstead ws publish %s %s --pr' publishes them", url, r.State,
			len(commits), human.Plural(len(commits), "commit", "commits"), firstOf(commits), spec.Name, l.Agent)
		return "", &r.RequestStatus, err
	}
	if r.State == state.RequestMerged {
		return AlreadyMerged, &r.RequestStatus, nil
	}
	if uncommitted(bounded, l.Path) {
		report.Uncommitted(l)
	}
	after, err := forge.Land(bounded, host, r, method)
	if err != nil {
		return "", &after.RequestStatus, err
	}
	if after.Queued {
		return Queued, &after.RequestStatus, nil
	}
	return Merged, &after.RequestStatus, nil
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

// firstOf lists commits in a clause, the first few of many.
func firstOf(commits []string) string {
	const shown = 3
	list := strings.Join(commits[:min(shown, len(commits))], ", ")
	if len(commits) > shown {
		list += fmt.Sprintf(" and %d more", len(commits)-shown)
	}
	return list
}
