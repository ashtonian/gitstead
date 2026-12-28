package requests

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashtonian/gitstead/internal/forge"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// PublishOptions says what publishing a branch does beyond pushing it.
type PublishOptions struct {
	// Request opens a request for each copy's branch, or finds the open one;
	// the rest is about those.
	Request bool
	Draft   bool
	// Base is the branch requests target, "" for the repo's default branch.
	Base string
	// Title is a request's title, "" for the subject of the branch's last
	// commit.
	Title string
	// Body is a request's body, "" for the branch's commits, one per line.
	Body string
}

// Published is what publishing did to one copy.
type Published struct {
	Copy workspace.Located
	// Branch is "" for a copy that isn't on one.
	Branch string
	Pushed bool
	// URL is its request, or where to open one on a host gitstead can't.
	URL string
	// Err is why it wasn't pushed or, when it was, why it has no request.
	Err error
}

// ErrNoBranch is why a copy whose HEAD is detached isn't published.
var ErrNoBranch = errors.New("not on a branch")

// PublishReporter hears of each copy as Publish goes through them.
type PublishReporter interface {
	// Uncommitted hears of a copy with changes that aren't committed, which
	// aren't published.
	Uncommitted(target workspace.Located)
	// Published hears what became of a copy.
	Published(result Published)
}

// Publish pushes the branches of the copies of agents, or of every agent, and
// opens requests for them if opts say so. It returns what it did to each copy,
// having recorded and journaled those pushed.
func (s *Service) Publish(ctx context.Context, spec *workspace.Spec, agents []string, opts PublishOptions, report PublishReporter) ([]Published, error) {
	targets, err := branchCopies(spec, agents)
	if err != nil {
		return nil, err
	}
	hosts := newForges(s.cfg, s.st)
	results := make([]Published, 0, len(targets))
	pushed, failed := 0, 0
	for _, l := range targets {
		result := s.publish(ctx, hosts, l, opts, report)
		report.Published(result)
		if result.Pushed {
			pushed++
		}
		if result.Err != nil {
			failed++
		}
		results = append(results, result)
	}
	err = s.update(ctx, func(locked *state.State) error {
		s.recordPublished(locked, results)
		return nil
	})
	if err != nil {
		return results, err
	}
	summary := fmt.Sprintf("published=%d failed=%d", pushed, failed)
	s.journal.Record(ctx, "ws_publish", spec.Name, summary)
	return results, nil
}

func (s *Service) publish(ctx context.Context, hosts *forges, l workspace.Located, opts PublishOptions, report PublishReporter) Published {
	result := Published{Copy: l}
	branch, err := gitops.Git(ctx, l.Path, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		result.Err = ErrNoBranch
		return result
	}
	result.Branch = branch
	if uncommitted(ctx, l.Path) {
		report.Uncommitted(l)
	}
	_, err = gitops.Push(ctx, l.Path, l.SSHKey, true)
	if err != nil {
		result.Err = err
		return result
	}
	result.Pushed = true
	if opts.Request {
		result.URL, result.Err = s.open(ctx, hosts, l, branch, opts)
	}
	return result
}

// recordPublished records, in st, the copies pushed and their requests.
func (s *Service) recordPublished(st *state.State, results []Published) {
	for _, r := range results {
		if !r.Pushed {
			continue
		}
		cs := st.CopyAt(r.Copy.Workspace, r.Copy.Agent, r.Copy.Path)
		if cs == nil {
			continue
		}
		cs.Published = s.now()
		// What was read of its request was of the commits before.
		cs.Request = nil
		if r.URL != "" {
			cs.PR = r.URL
		}
	}
}

// open opens the request for a copy's branch as the account of the provider
// the repo comes from, or returns the open one. For a host gitstead can't open
// requests on it returns the URL of the page that does.
func (s *Service) open(ctx context.Context, hosts *forges, l workspace.Located, branch string, opts PublishOptions) (string, error) {
	id, err := s.requestRepo(ctx, l)
	if err != nil {
		return "", err
	}
	base := opts.Base
	if base == "" {
		base, err = defaultBranch(ctx, l.Path)
		if err != nil {
			err = fmt.Errorf("%w; give --base", err)
			return "", err
		}
	}
	title, body := opts.Title, opts.Body
	if title == "" {
		title, _ = gitops.Git(ctx, l.Path, "log", "-1", "--format=%s")
	}
	if body == "" {
		body, _ = gitops.Git(ctx, l.Path, "log", "--format=- %s", "origin/"+base+".."+branch)
	}
	host, err := hosts.of(ctx, l, id)
	if errors.Is(err, errNoForge) {
		compare := fmt.Sprintf("https://%s/%s/compare/%s...%s", id.Host, id.FullName, base, branch)
		return compare, nil
	}
	if err != nil {
		return "", err
	}
	// Some forges open a request with nothing in it. A base the copy hasn't
	// fetched is left to the forge to judge.
	commits, logErr := commitsPast(ctx, l.Path, "refs/remotes/origin/"+base)
	if logErr == nil && len(commits) == 0 {
		err = fmt.Errorf("it has no commits %s lacks to open a request for", base)
		return "", err
	}
	bounded, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	url, err := host.Open(bounded, forge.New{Branch: branch, Base: base, Title: title, Body: body, Draft: opts.Draft})
	if err != nil {
		return "", err
	}
	return url, nil
}
