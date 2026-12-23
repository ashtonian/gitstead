package state_test

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ashtonian/gitstead/internal/state"
)

func TestFailureStreakRecordRun(t *testing.T) {
	began := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	now := began.Add(3 * time.Hour)
	failure := "fatal: repository not found\nPlease make sure you have the correct access rights"
	failing := state.FailureStreak{FailedRuns: 2, FailingSince: began, LastFailure: "timeout"}
	tests := []struct {
		name     string
		streak   state.FailureStreak
		failure  string
		standing bool
		want     state.FailureStreak
	}{
		{
			name:    "a first failure starts a streak",
			failure: failure,
			want:    state.FailureStreak{FailedRuns: 1, FailingSince: now, LastFailure: "fatal: repository not found"},
		},
		{
			name:     "another failure counts, and keeps when it began",
			streak:   failing,
			failure:  failure,
			standing: true,
			want:     state.FailureStreak{FailedRuns: 3, FailingSince: began, LastFailure: "fatal: repository not found"},
		},
		{
			name:   "a run with nothing wrong ends it",
			streak: failing,
			want:   state.FailureStreak{},
		},
		{
			name:     "a run that didn't try the failing part again keeps it",
			streak:   failing,
			standing: true,
			want:     failing,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			streak := tt.streak
			streak.RecordRun(tt.failure, tt.standing, now)
			if streak != tt.want {
				t.Errorf("streak = %+v, want %+v", streak, tt.want)
			}
			if streak.Failing() != (tt.want.FailedRuns > 0) {
				t.Errorf("Failing() = %v for %+v", streak.Failing(), streak)
			}
		})
	}
}

// What a streak keeps of an error is bounded: state is rewritten whole on
// every change, and git's messages run to pages.
func TestFailureStreakBoundsTheFailureKept(t *testing.T) {
	long := strings.Repeat("é", 400)
	var streak state.FailureStreak

	streak.RecordRun(long, false, time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC))

	kept := streak.LastFailure
	if len(kept) > 303 || !strings.HasSuffix(kept, "...") {
		t.Errorf("kept %d bytes ending %q, want at most 303 ending in an ellipsis", len(kept), kept[len(kept)-6:])
	}
	if !utf8.ValidString(kept) {
		t.Errorf("the failure kept was cut inside a character: %q", kept)
	}
}
