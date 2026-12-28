package copies

import (
	"errors"
	"strings"

	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
)

// StandingFailure is the first of a copy's recorded fetch, backup and
// offsite errors, on one line and saying which it is; "" when it has none.
func StandingFailure(fetch, backup, offsite string) string {
	kinds := []struct{ kind, err string }{{"fetch", fetch}, {"backup", backup}, {"offsite push", offsite}}
	for _, k := range kinds {
		if k.err != "" {
			standing := k.kind + ": " + human.FirstLine(k.err)
			return standing
		}
	}
	return ""
}

// failureSummary says on one line what failed in a run and why, for state
// to keep: the first of failures' first line and, when a git command
// failed, the line of git's output that says why. "" for no failures.
func failureSummary(failures []error) string {
	if len(failures) == 0 {
		return ""
	}
	first := failures[0]
	summary := human.FirstLine(first.Error())
	var gitErr *gitops.CommandError
	if !errors.As(first, &gitErr) {
		return summary
	}
	reason := gitErr.Reason()
	if reason == "" || strings.Contains(summary, reason) {
		return summary
	}
	summary += ": " + reason
	return summary
}
