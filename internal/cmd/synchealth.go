package cmd

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// maxFailingShown is how many failing repos and copies a report names; the
// rest are counted.
const maxFailingShown = 10

// failingCopy is a tracked repo or workspace copy that sync, backup or the
// offsite push last failed for.
type failingCopy struct {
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

// failingCopies lists the tracked repos and workspace copies st records a
// failure for, the longest failing first.
func failingCopies(st *state.State) []failingCopy {
	var failing []failingCopy
	for key, repo := range st.Repos {
		standing := standingFailure(repo.LastFetchError, repo.LastBackupError, repo.LastOffsiteError)
		if !repo.Failing() && standing == "" {
			continue
		}
		f := failingCopy{Label: key, Repo: key, FailureStreak: repo.FailureStreak, Standing: standing}
		failing = append(failing, f)
	}
	for name, ws := range st.Workspaces {
		for _, replica := range ws.Replicas {
			for _, c := range replica.Copies {
				standing := standingFailure("", c.LastBackupError, c.LastOffsiteError)
				if !c.Failing() && standing == "" {
					continue
				}
				label := workspace.LabelOf(ws, replica.Agent, c.Path)
				f := failingCopy{Label: label, Workspace: name, FailureStreak: c.FailureStreak, Standing: standing}
				failing = append(failing, f)
			}
		}
	}
	slices.SortFunc(failing, longestFailingFirst)
	return failing
}

// longestFailingFirst orders failing copies by when they began to fail, then
// by name; one with no streak on record comes after those with one.
func longestFailingFirst(a, b failingCopy) int {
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

// standingFailure is the first of a copy's recorded fetch, backup and
// offsite errors, on one line and saying which it is; "" when it has none.
func standingFailure(fetch, backup, offsite string) string {
	kinds := []struct{ kind, err string }{{"fetch", fetch}, {"backup", backup}, {"offsite push", offsite}}
	for _, k := range kinds {
		if k.err != "" {
			standing := k.kind + ": " + firstLineOf(k.err)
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
	summary := firstLineOf(first.Error())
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

// persistent reports whether the copy has been failing for staleAfter or
// longer; never when staleAfter is 0.
func (f failingCopy) persistent(staleAfter time.Duration, now time.Time) bool {
	if staleAfter <= 0 || f.FailingSince.IsZero() {
		return false
	}
	persistent := now.Sub(f.FailingSince) >= staleAfter
	return persistent
}

// describe says what is failing, how long it has been and why.
func (f failingCopy) describe(now time.Time) string {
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
	age := ago(now.Sub(f.FailingSince))
	described := fmt.Sprintf("%s: failed %d runs in a row, since %s (%s): %s", f.Label, f.FailedRuns, since, age, why)
	return described
}

// remedy is what to do about it.
func (f failingCopy) remedy() string {
	if f.Repo == "" {
		remedy := fmt.Sprintf("`gitstead ws backup %s` tries it again", f.Workspace)
		return remedy
	}
	remedy := fmt.Sprintf("`gitstead sync --repos %s` tries it again; if its upstream is gone, `gitstead remove %s` stops tracking it", f.Repo, f.Repo)
	return remedy
}

// syncStoppedAfter is how long without a sync, with a background schedule
// installed, means the schedule has stopped: sync.stale_after, or twice the
// interval of gitstead's schedule that runs most often when that is longer.
// 0 means it isn't judged.
func syncStoppedAfter(cfg *config.Config, st *state.State) time.Duration {
	limit := cfg.Sync.StaleAfter
	if limit <= 0 {
		return 0
	}
	var shortest time.Duration
	for _, s := range st.Schedules {
		if shortest == 0 || s.Interval < shortest {
			shortest = s.Interval
		}
	}
	limit = max(limit, 2*shortest)
	return limit
}

// syncStopped reports whether the background sync has stopped: a schedule
// is installed, a sync has run, and the last one was longer than limit ago.
func syncStopped(st *state.State, scheduled bool, limit time.Duration, now time.Time) bool {
	if !scheduled || limit <= 0 || st.LastSync.IsZero() {
		return false
	}
	stopped := now.Sub(st.LastSync) > limit
	return stopped
}

// syncScheduled reports whether a background sync is installed on this
// machine: one gitstead installed, or one another tool defined under
// gitstead's naming. When the machine's schedules can't be read, only
// gitstead's own count.
func syncScheduled(ctx *Context, st *state.State) bool {
	if len(st.Schedules) > 0 {
		return true
	}
	others, err := unmanagedHere(ctx, st, "")
	if err != nil {
		return false
	}
	scheduled := len(others) > 0
	return scheduled
}

// scheduleLogs are the files the background sync writes its output to:
// each of gitstead's schedules', and the default one, which a schedule
// another tool installed usually writes.
func scheduleLogs(st *state.State) []string {
	var logs []string
	for _, name := range slices.Sorted(maps.Keys(st.Schedules)) {
		path := st.Schedules[name].LogPath
		if path != "" && !slices.Contains(logs, path) {
			logs = append(logs, path)
		}
	}
	if len(logs) == 0 {
		logs = append(logs, config.DefaultScheduleLogPath())
	}
	return logs
}

// failureNote is the body of the notification of a sync that failed for
// failed targets, named by labels: the first few, and the copy that has
// been failing longest when it has failed more than once.
func failureNote(labels []string, failing []failingCopy) string {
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

// ago writes how long ago something was, to the largest whole unit.
func ago(d time.Duration) string {
	var text string
	switch {
	case d < time.Minute:
		text = fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		text = fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		text = fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		text = fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return text
}
