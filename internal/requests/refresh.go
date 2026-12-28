package requests

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"golang.org/x/sync/errgroup"

	"github.com/ashtonian/gitstead/internal/forge"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Reading is what the forge said of the request of a copy, or why it couldn't
// be read.
type Reading struct {
	Copy   workspace.Located
	Label  string
	URL    string
	Status state.RequestStatus
	Err    error
}

// Refresh reads the requests of the copies of workspace name from their
// forges and records what those say.
func (s *Service) Refresh(ctx context.Context, name string) ([]Reading, error) {
	ws := s.st.Workspaces[name]
	if ws == nil {
		err := fmt.Errorf("workspace %q is not created", name)
		return nil, err
	}
	published := s.published(ws)
	read, err := s.refresh(ctx, published)
	return read, err
}

// RefreshDue is Refresh for the copies of the repos sel covers, in every
// workspace, leaving out the requests read within sync.min_fetch_interval
// unless force is set.
func (s *Service) RefreshDue(ctx context.Context, sel reconcile.Selection, force bool) ([]Reading, error) {
	due, err := s.due(sel, force)
	if err != nil {
		return nil, err
	}
	read, err := s.refresh(ctx, due)
	return read, err
}

// published are the copies of ws with a request that may have changed since
// it was read: one that is merged stays merged.
func (s *Service) published(ws *state.WorkspaceState) []Reading {
	spec := workspace.FromState(s.cfg, s.st, ws)
	var published []Reading
	for _, l := range spec.Copies() {
		cs := s.st.CopyAt(ws.Name, l.Agent, l.Path)
		if cs == nil || cs.PR == "" {
			continue
		}
		merged := cs.Request != nil && cs.Request.State == state.RequestMerged
		if !merged {
			published = append(published, Reading{Copy: l, Label: l.Label(spec), URL: cs.PR})
		}
	}
	return published
}

func (s *Service) due(sel reconcile.Selection, force bool) ([]Reading, error) {
	covers, err := sel.Predicate(s.cfg)
	if err != nil {
		return nil, err
	}
	all := sel.Empty()
	now := s.now()
	var due []Reading
	for _, name := range slices.Sorted(maps.Keys(s.st.Workspaces)) {
		for _, r := range s.published(s.st.Workspaces[name]) {
			repo := s.st.Repos[r.Copy.Repo]
			if !all && (repo == nil || !covers(r.Copy.Repo, repo)) {
				continue
			}
			last := s.st.CopyAt(name, r.Copy.Agent, r.Copy.Path).Request
			resolved := s.cfg.ResolveForRepo(r.Copy.Repo)
			recent := last != nil && now.Sub(last.Read) < resolved.Sync.MinFetchInterval
			if force || !recent {
				due = append(due, r)
			}
		}
	}
	return due, nil
}

// refresh reads the requests and records what their forges say.
func (s *Service) refresh(ctx context.Context, requests []Reading) ([]Reading, error) {
	if len(requests) == 0 {
		return nil, nil
	}
	read := s.read(ctx, requests)
	err := s.record(ctx, read)
	return read, err
}

// read reads the requests from their forges, several at once, leaving out
// those on hosts gitstead can't work with.
func (s *Service) read(ctx context.Context, requests []Reading) []Reading {
	hosts := newForges(s.cfg, s.st)
	var g errgroup.Group
	limit := max(s.cfg.Concurrency, 1)
	g.SetLimit(limit)
	for i := range requests {
		r := &requests[i]
		g.Go(func() error {
			r.Status, r.Err = s.readOne(ctx, hosts, r.Copy, r.URL)
			r.Status.Read = s.now()
			return nil
		})
	}
	_ = g.Wait()
	unknown := func(r Reading) bool {
		is := errors.Is(r.Err, errNoForge) || errors.Is(r.Err, forge.ErrNotRequest)
		return is
	}
	read := slices.DeleteFunc(requests, unknown)
	return read
}

func (s *Service) readOne(ctx context.Context, hosts *forges, l workspace.Located, url string) (state.RequestStatus, error) {
	id, err := s.requestRepo(ctx, l)
	if err != nil {
		return state.RequestStatus{}, err
	}
	host, err := hosts.of(ctx, l, id)
	if err != nil {
		return state.RequestStatus{}, err
	}
	bounded, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	r, err := forge.ReadSettled(bounded, host, url, settleWait)
	return r.RequestStatus, err
}

// record records what was read of each request whose copy still has it.
func (s *Service) record(ctx context.Context, read []Reading) error {
	err := s.update(ctx, func(st *state.State) error {
		for _, r := range read {
			cs := st.CopyAt(r.Copy.Workspace, r.Copy.Agent, r.Copy.Path)
			if r.Err != nil || cs == nil || cs.PR != r.URL {
				continue
			}
			status := r.Status
			cs.Request = &status
		}
		return nil
	})
	if err != nil {
		err = fmt.Errorf("recording the requests: %w", err)
		return err
	}
	return nil
}
