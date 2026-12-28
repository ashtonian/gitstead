package health

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// maxFailingShown is how many failing repos and copies a report names; the
// rest are counted.
const maxFailingShown = 10

// FailingCopy is a tracked repo or workspace copy that sync, backup or the
// offsite push last failed for.
type FailingCopy struct {
	// Label names it: a repo's key, or a copy's workspace, agent and path.
	Label string
	// Repo is the tracked repo's key, "" for a workspace copy; Workspace is
	// the copy's workspace, "" for a tracked repo.
	Repo, Workspace string
	state.FailureStreak
	// Standing is the failure state keeps for it apart from the streak: a
	// fetch, backup or offsite push that failed and hasn't succeeded since.
	Standing string
}

// FailingCopies lists the tracked repos and workspace copies st records a
// failure for, the longest failing first.
func FailingCopies(st *state.State) []FailingCopy {
	var failing []FailingCopy
	for key, repo := range st.Repos {
		standing := copies.StandingFailure(repo.LastFetchError, repo.LastBackupError, repo.LastOffsiteError)
		if !repo.Failing() && standing == "" {
			continue
		}
		f := FailingCopy{Label: key, Repo: key, FailureStreak: repo.FailureStreak, Standing: standing}
		failing = append(failing, f)
	}
	for name, ws := range st.Workspaces {
		for _, replica := range ws.Replicas {
			for _, c := range replica.Copies {
				standing := copies.StandingFailure("", c.LastBackupError, c.LastOffsiteError)
				if !c.Failing() && standing == "" {
					continue
				}
				label := workspace.LabelOf(ws, replica.Agent, c.Path)
				f := FailingCopy{Label: label, Workspace: name, FailureStreak: c.FailureStreak, Standing: standing}
				failing = append(failing, f)
			}
		}
	}
	slices.SortFunc(failing, longestFailingFirst)
	return failing
}

// longestFailingFirst orders failing copies by when they began to fail, then
// by name; one with no streak on record comes after those with one.
func longestFailingFirst(a, b FailingCopy) int {
	aKnown, bKnown := !a.FailingSince.IsZero(), !b.FailingSince.IsZero()
	if aKnown != bKnown {
		if aKnown {
			return -1
		}
		return 1
	}
	order := a.FailingSince.Compare(b.FailingSince)
	if order != 0 {
		return order
	}
	order = cmp.Compare(a.Label, b.Label)
	return order
}

// persistent reports whether the copy has been failing for staleAfter or
// longer; never when staleAfter is 0.
func (f FailingCopy) persistent(staleAfter time.Duration, now time.Time) bool {
	if staleAfter <= 0 || f.FailingSince.IsZero() {
		return false
	}
	persistent := now.Sub(f.FailingSince) >= staleAfter
	return persistent
}

// describe says what is failing, how long it has been and why.
func (f FailingCopy) describe(now time.Time) string {
	if !f.Failing() {
		described := fmt.Sprintf("%s: %s", f.Label, f.Standing)
		return described
	}
	why := f.LastFailure
	if why == "" {
		why = f.Standing
	}
	if f.FailedRuns == 1 {
		described := fmt.Sprintf("%s: the last run failed for it: %s", f.Label, why)
		return described
	}
	since := f.FailingSince.Local().Format("2006-01-02 15:04")
	age := human.Ago(now.Sub(f.FailingSince))
	described := fmt.Sprintf("%s: failed %d runs in a row, since %s (%s): %s", f.Label, f.FailedRuns, since, age, why)
	return described
}

// remedy is what to do about it.
func (f FailingCopy) remedy() string {
	if f.Repo == "" {
		remedy := fmt.Sprintf("`gitstead ws backup %s` tries it again", f.Workspace)
		return remedy
	}
	remedy := fmt.Sprintf("`gitstead sync --repos %s` tries it again; if its upstream is gone, `gitstead remove %s` stops tracking it", f.Repo, f.Repo)
	return remedy
}

// FailureNote is the body of the notification of a sync that failed for
// failed targets, named by labels: the first few, and the copy that has
// been failing longest when it has failed more than once.
func FailureNote(labels []string, failing []FailingCopy) string {
	labels = slices.Compact(slices.Sorted(slices.Values(labels)))
	named := labels
	if len(named) > 3 {
		named = named[:3]
	}
	note := fmt.Sprintf("%d failed: %s", len(labels), strings.Join(named, ", "))
	rest := len(labels) - len(named)
	if rest > 0 {
		note += fmt.Sprintf(" and %d more", rest)
	}
	if len(failing) > 0 && failing[0].FailedRuns > 1 {
		longest := failing[0]
		since := longest.FailingSince.Local().Format("2006-01-02")
		note += fmt.Sprintf(". %s has failed %d runs in a row, since %s", longest.Label, longest.FailedRuns, since)
	}
	note += ". `gitstead doctor` says what to do."
	return note
}
