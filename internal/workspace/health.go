package workspace

import (
	"context"
	"fmt"
	"slices"

	"golang.org/x/sync/errgroup"

	"github.com/ashtonian/gitstead/internal/gitops"
)

// Targets lists what commands act on in a workspace: every copy, or with
// shared isolation the shared folder, once.
func (s *Spec) Targets() []Located {
	if !s.Shared() {
		copies := s.Copies()
		return copies
	}
	var out []Located
	seen := map[string]bool{}
	for _, r := range s.Replicas {
		if !seen[r.Path] {
			seen[r.Path] = true
			out = append(out, Located{Workspace: s.Name, Copy: Copy{Path: r.Path}})
		}
	}
	return out
}

// CopyHealth is what a copy's working tree looks like now.
type CopyHealth struct {
	Located
	Present   bool
	Branch    string
	Dirty     bool   // tracked changes, staged or not
	Untracked bool   // untracked files
	Locked    bool   // a git lock file is present
	Stuck     string // rebase, merge or cherry-pick under way
	Upstream  string
	Ahead     int
	Behind    int
	// Issues are what a person should look at: a copy missing, a git lock,
	// a rebase, merge or cherry-pick under way, something unreadable.
	Issues []string
	// Notes are how the copy differs from one just set up and brought up
	// to date, as work in it makes it: on another branch than its agent's,
	// behind what it is compared with.
	Notes []string
}

// Remarks are everything said of the copy: its issues, then its notes.
func (h CopyHealth) Remarks() []string {
	remarks := slices.Concat(h.Issues, h.Notes)
	return remarks
}

// State is the copy's state in a word: missing, rebase, merge, cherry-pick,
// dirty, untracked or clean.
func (h CopyHealth) State() string {
	switch {
	case !h.Present:
		return "missing"
	case h.Stuck != "":
		return h.Stuck
	case h.Dirty:
		return "dirty"
	case h.Untracked:
		return "untracked"
	default:
		return "clean"
	}
}

// OK reports whether every copy is set up and up to date: nothing is
// remarked of any.
func OK(hs []CopyHealth) bool {
	ok := Remarked(hs) == 0
	return ok
}

// Flagged counts the copies with issues: those a person should look at.
func Flagged(hs []CopyHealth) int {
	n := 0
	for _, h := range hs {
		if len(h.Issues) > 0 {
			n++
		}
	}
	return n
}

// Remarked counts the copies with an issue or a note: those not as they
// were set up, or not up to date.
func Remarked(hs []CopyHealth) int {
	n := 0
	for _, h := range hs {
		if len(h.Issues) > 0 || len(h.Notes) > 0 {
			n++
		}
	}
	return n
}

// Health inspects targets, locally: it reads only what was last fetched.
// Several are inspected at once (gitops.ScanConcurrency); out[i] is
// targets[i]'s.
func Health(ctx context.Context, spec *Spec, targets []Located) []CopyHealth {
	out := make([]CopyHealth, len(targets))
	var g errgroup.Group
	limit := gitops.ScanConcurrency(spec.Concurrency)
	g.SetLimit(limit)
	for i, t := range targets {
		g.Go(func() error {
			out[i] = copyHealth(ctx, spec, t)
			return nil
		})
	}
	_ = g.Wait()
	return out
}

func copyHealth(ctx context.Context, spec *Spec, t Located) CopyHealth {
	h := CopyHealth{Located: t}
	isRepo := gitops.HasGitDir(t.Path)
	if spec.Shared() {
		h.Present = exists(t.Path)
		if !h.Present {
			h.Issues = append(h.Issues, "missing")
		}
		if !isRepo {
			return h
		}
	}
	if !isRepo {
		h.Issues = append(h.Issues, "missing (not created)")
		return h
	}
	h.Present = true

	locked, _ := gitops.IsLocked(ctx, t.Path)
	if locked {
		h.Locked = true
		h.Issues = append(h.Issues, "git lock present")
	}
	rs, err := gitops.GetStatus(ctx, t.Path)
	if err != nil {
		h.Issues = append(h.Issues, "status error: "+err.Error())
		return h
	}
	h.Branch = rs.CurrentBranch
	h.Dirty = rs.HasStaged || rs.HasUnstaged
	h.Untracked = rs.HasUntracked
	switch {
	case rs.InRebase:
		h.Stuck = "rebase"
	case rs.InMerge:
		h.Stuck = "merge"
	case rs.InCherryPick:
		h.Stuck = "cherry-pick"
	}
	if h.Stuck != "" {
		h.Issues = append(h.Issues, h.Stuck+" in progress")
	}
	if t.Branch != "" && rs.CurrentBranch != t.Branch {
		h.Notes = append(h.Notes, fmt.Sprintf("on branch %q, not %q", rs.CurrentBranch, t.Branch))
	}
	if rs.Unborn {
		// Nothing to compare with a base until the branch has a commit.
		h.Notes = append(h.Notes, "no commits yet")
		return h
	}

	b := spec.baselineOf(ctx, t, rs.Upstream)
	h.Upstream = b.Upstream
	if b.Ref == "" {
		return h
	}
	// The status already counted against the branch's upstream.
	ahead, behind := rs.Ahead, rs.Behind
	if b.Ref != rs.Upstream {
		ahead, behind, err = gitops.AheadBehind(ctx, t.Path, b.Ref)
	}
	switch {
	case err != nil:
		h.Issues = append(h.Issues, fmt.Sprintf("can't compare with %s: %v", b.Ref, err))
	case behind > 0:
		h.Notes = append(h.Notes, fmt.Sprintf("behind %s by %d", b.Ref, behind))
	}
	h.Ahead, h.Behind = ahead, behind
	return h
}
