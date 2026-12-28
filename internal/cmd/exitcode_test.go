package cmd

import (
	"errors"
	"fmt"
	"testing"

	"github.com/ashtonian/gitstead/internal/filelock"
	"github.com/ashtonian/gitstead/internal/gitops"
)

func TestExitCodes(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"success", nil, 0},
		{"nothing failed", outcome(0, 5, "repos failed"), 0},
		{"some failed", outcome(2, 5, "repos failed"), exitPartial},
		{"all failed", outcome(5, 5, "repos failed"), exitFailed},
		{"a plain error", errors.New("config invalid"), exitFailed},
		{"another run holds the lock", fmt.Errorf("loading: %w", filelock.ErrLocked), exitBusy},
		{"a wrapped outcome keeps its code", fmt.Errorf("sync: %w", outcome(1, 3, "x")), exitPartial},
		{"a check that found nothing", problems(0, "x"), 0},
		{"a check that found problems", problems(2, "2 problems"), exitProblems},
		{"every target busy", outcomeOf([]error{gitops.ErrRepoInUse, fmt.Errorf("x: %w", filelock.ErrLocked)}, 2, "x"), exitBusy},
		{"some busy, the rest done", outcomeOf([]error{gitops.ErrRepoInUse}, 2, "x"), exitPartial},
		{"every target failed, not all busy", outcomeOf([]error{gitops.ErrRepoInUse, errors.New("no")}, 2, "x"), exitFailed},
		{"a busy repo", fmt.Errorf("removing: %w", gitops.ErrRepoInUse), exitBusy},
	}
	for _, tt := range tests {
		got := ExitCode(tt.err)
		if got != tt.want {
			t.Errorf("%s: ExitCode = %d, want %d", tt.name, got, tt.want)
		}
	}
	err := outcome(2, 5, "repos failed")
	if err.Error() != "2 of 5 repos failed" {
		t.Errorf("message = %q", err)
	}
}
