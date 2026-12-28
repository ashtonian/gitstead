package requests

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

const (
	// requestTimeout bounds opening or reading one request, and landTimeout
	// everything it takes to land one.
	requestTimeout = 60 * time.Second
	landTimeout    = 3 * time.Minute
	// settleWait is how long to leave a forge that still works out whether a
	// request can be merged before asking it again.
	settleWait = time.Second
)

// Service works with the requests of the workspace copies st records. Git and
// the forges are asked without the state lock, which is taken only to record
// what they said.
type Service struct {
	cfg     *config.Config
	st      *state.State
	journal *oplog.Journal
	now     func() time.Time
}

// New returns a Service for the workspaces of cfg and st. What is published
// and landed goes in journal; now is the time it is recorded at.
func New(cfg *config.Config, st *state.State, journal *oplog.Journal, now func() time.Time) *Service {
	service := &Service{cfg: cfg, st: st, journal: journal, now: now}
	return service
}

// update applies change to the state under its lock and saves it.
func (s *Service) update(ctx context.Context, change func(*state.State) error) error {
	err := s.st.Update(ctx, s.cfg.LockTimeout, change)
	return err
}

// branchCopies are the copies of the agents named, or of every agent, in a
// workspace whose agents have branches of their own.
func branchCopies(spec *workspace.Spec, agents []string) ([]workspace.Located, error) {
	if spec.Shared() {
		err := fmt.Errorf("workspace %q is shared: its agents have no branches of their own", spec.Name)
		return nil, err
	}
	all := spec.Copies()
	if len(agents) == 0 {
		return all, nil
	}
	var chosen []workspace.Located
	for _, a := range agents {
		own := workspace.OfAgent(all, a)
		if len(own) == 0 {
			err := fmt.Errorf("no agent %q in workspace %q", a, spec.Name)
			return nil, err
		}
		chosen = append(chosen, own...)
	}
	return chosen, nil
}

// requestRepo is the repo a copy's requests are opened in: the one its origin
// is.
func (s *Service) requestRepo(ctx context.Context, l workspace.Located) (repourl.Identity, error) {
	id := copies.IdentityOf(s.st, state.CopyState{Repo: l.Repo, URL: l.URL})
	if id.Host != "" {
		return id, nil
	}
	parsed, err := gitops.ParseRemoteURL(ctx, l.Path)
	if err != nil || parsed.Host == "" {
		err = errors.New("its origin isn't a URL gitstead can open a request against")
		return repourl.Identity{}, err
	}
	return *parsed, nil
}

// defaultBranch is the branch the repo at path has on record as its origin's
// default.
func defaultBranch(ctx context.Context, path string) (string, error) {
	head, err := gitops.Git(ctx, path, "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err != nil {
		err = errors.New("the repo has no default branch on record (origin/HEAD)")
		return "", err
	}
	branch := strings.TrimPrefix(head, "origin/")
	return branch, nil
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

// uncommitted reports whether the copy at path has changes its branch lacks.
func uncommitted(ctx context.Context, path string) bool {
	rs, err := gitops.GetStatus(ctx, path)
	found := err == nil && (rs.HasStaged || rs.HasUnstaged || rs.HasUntracked)
	return found
}
