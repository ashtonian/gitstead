package state

import (
	"strings"
	"time"
)

// maxFailureLen bounds what a streak keeps of an error: git's messages run
// to pages, and state is rewritten whole on every change.
const maxFailureLen = 300

// FailureStreak is how long sync has been failing for a working copy.
type FailureStreak struct {
	// FailedRuns counts the runs in a row that failed for the copy,
	// FailingSince is when the first of them ran, and LastFailure is what
	// the latest said, on one line. All are zero for a copy the last run
	// found nothing wrong with.
	FailedRuns   int       `yaml:"failed_runs,omitempty"   json:"failed_runs,omitempty"`
	FailingSince time.Time `yaml:"failing_since,omitempty" json:"failing_since,omitzero"`
	LastFailure  string    `yaml:"last_failure,omitempty"  json:"last_failure,omitempty"`
}

// RecordRun counts one run of sync, backup or the offsite push at now, in
// which failure says what failed for the copy; "" when nothing did. A run
// in which nothing did ends the streak, unless standing says a failure
// recorded earlier is unresolved: the run didn't try that part again.
func (f *FailureStreak) RecordRun(failure string, standing bool, now time.Time) {
	if failure == "" {
		if !standing {
			*f = FailureStreak{}
		}
		return
	}
	f.FailedRuns++
	if f.FailingSince.IsZero() {
		f.FailingSince = now
	}
	f.LastFailure = oneLine(failure)
}

// Failing reports whether the last sync run that tried failed for the copy.
func (f FailureStreak) Failing() bool {
	failing := f.FailedRuns > 0
	return failing
}

// oneLine is the first line of s, cut to maxFailureLen bytes at a rune
// boundary.
func oneLine(s string) string {
	trimmed := strings.TrimSpace(s)
	line, _, _ := strings.Cut(trimmed, "\n")
	if len(line) <= maxFailureLen {
		return line
	}
	cut := strings.ToValidUTF8(line[:maxFailureLen], "")
	return cut + "..."
}
