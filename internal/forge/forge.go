// Package forge opens, reads and merges the requests -- pull requests, and
// GitLab's merge requests -- of a repository where it is hosted: through gh on
// GitHub, glab on GitLab, and the API of Gitea and Forgejo.
package forge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/state"
)

// Method is how a request is merged. The zero value is the repository's own
// default.
type Method string

const (
	MethodDefault Method = ""
	MethodMerge   Method = "merge"
	MethodSquash  Method = "squash"
	MethodRebase  Method = "rebase"
)

// New is a request to open.
type New struct {
	Branch, Base string
	Title, Body  string
	Draft        bool
}

// Request is a request as its forge has it.
type Request struct {
	URL string
	// Head is the commit its branch is at on the forge, and Base the branch
	// it is to be merged into.
	Head, Base string
	// FailedChecks names the checks that failed.
	FailedChecks []string
	// Behind is set when its branch lacks commits of its base that the
	// repository requires it to have, and its forge won't add them itself.
	Behind bool
	// RequiresChecks is set when the forge says its base branch requires
	// checks to pass.
	RequiresChecks bool
	// Held is what the forge says keeps it from being merged now, "" when it
	// says nothing.
	Held string
	// Settling is set while the forge still works out whether it can be
	// merged.
	Settling bool
	state.RequestStatus
}

// Reader reads requests.
type Reader interface {
	// Read reads the request at url.
	Read(ctx context.Context, url string) (Request, error)
}

// Merger merges requests.
type Merger interface {
	Reader
	// Merge merges r, which is open, by method, or has the forge merge it once
	// what holds it is done. It fails, changing nothing, when the request's
	// branch has moved from r.Head, and when the forge can do neither.
	Merge(ctx context.Context, r Request, method Method) error
}

// ErrNotRequest reports a URL that isn't one of a request.
var ErrNotRequest = errors.New("not the URL of a pull or merge request")

// ReadSettled reads the request at url once its forge has worked out whether
// it can be merged, asking again after each wait, up to five times.
func ReadSettled(ctx context.Context, f Reader, url string, wait time.Duration) (Request, error) {
	const again = 5
	r, err := f.Read(ctx, url)
	for range again {
		if err != nil || !r.Settling {
			return r, err
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			err = ctx.Err()
			return r, err
		case <-timer.C:
		}
		r, err = f.Read(ctx, url)
	}
	return r, err
}

// Land merges r by method, or has its forge merge it once its checks pass or
// it is approved, and returns it as it is then: merged, or Queued. Its forge
// decides, but for two things that hold a request whether the repository
// requires them or not: a check that failed, and being a draft.
func Land(ctx context.Context, f Merger, r Request, method Method) (Request, error) {
	switch {
	case r.State == state.RequestMerged:
		return r, nil
	case r.State != state.RequestOpen:
		err := fmt.Errorf("%s was closed without being merged", r.URL)
		return r, err
	case r.Draft:
		err := fmt.Errorf("%s is a draft", r.URL)
		return r, err
	case r.Conflict:
		err := fmt.Errorf("%s conflicts with %s", r.URL, r.Base)
		return r, err
	case r.Behind:
		err := fmt.Errorf("%s is behind %s, whose commits the repository requires it to have; bring the branch up to date and publish it", r.URL, r.Base)
		return r, err
	case r.Checks == state.ChecksFailed:
		err := fmt.Errorf("%s has failed checks%s", r.URL, named(r.FailedChecks))
		return r, err
	case r.Queued && method == MethodDefault:
		return r, nil
	}
	err := f.Merge(ctx, r, method)
	if err != nil {
		if r.Held != "" {
			err = fmt.Errorf("%s (%s): %w", r.URL, r.Held, err)
		} else {
			err = fmt.Errorf("%s: %w", r.URL, err)
		}
		after, readErr := f.Read(ctx, r.URL)
		if readErr != nil {
			return r, err
		}
		// A merge may be done though its answer was lost.
		if after.State == state.RequestMerged && after.Head == r.Head {
			return after, nil
		}
		return after, err
	}
	after, err := f.Read(ctx, r.URL)
	if err != nil {
		err = fmt.Errorf("%s was merged or is to be, but reading it since: %w", r.URL, err)
		return r, err
	}
	// What the forge took without merging it, it merges later; not every one
	// says so of the request.
	after.Queued = after.State == state.RequestOpen
	return after, nil
}

// named lists names in a clause, the first few of many.
func named(names []string) string {
	const shown = 4
	if len(names) == 0 {
		return ""
	}
	list := strings.Join(names[:min(shown, len(names))], ", ")
	if len(names) > shown {
		list += fmt.Sprintf(" and %d more", len(names)-shown)
	}
	clause := ": " + list
	return clause
}

// number is the number of the request at url, whose path ends in kind and it:
// ".../pull/7" for "pull".
func number(url, kind string) (int64, error) {
	_, rest, found := strings.Cut(url, "/"+kind+"/")
	digits, _, _ := strings.Cut(rest, "/")
	n, err := strconv.ParseInt(digits, 10, 64)
	if !found || err != nil {
		err = fmt.Errorf("%s: %w", url, ErrNotRequest)
		return 0, err
	}
	return n, nil
}

// checksOf sums up checks by how many failed and still run.
func checksOf(total, running int, failed []string) state.Checks {
	switch {
	case len(failed) > 0:
		return state.ChecksFailed
	case running > 0:
		return state.ChecksRunning
	case total > 0:
		return state.ChecksPassed
	}
	return state.ChecksNone
}

// allowed is method when it is one of those a repository allows, or without
// one, preferred if it is allowed, else the first that is.
func allowed(method, preferred Method, methods []Method) (Method, error) {
	if method != MethodDefault {
		if !slices.Contains(methods, method) {
			err := fmt.Errorf("the repository doesn't allow merging by %s", method)
			return "", err
		}
		return method, nil
	}
	if slices.Contains(methods, preferred) {
		return preferred, nil
	}
	if len(methods) == 0 {
		err := errors.New("the repository allows no way of merging")
		return "", err
	}
	return methods[0], nil
}
