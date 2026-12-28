package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/state"
)

// levels are the checks' levels, in order.
func levels(d *doctorReport) []string {
	var got []string
	for _, c := range d.checks {
		got = append(got, c.Level)
	}
	return got
}

// A repo's failures add up run after run, a run that works ends them, and
// a run that only backs up doesn't hide a fetch that last failed.
func TestRecordCopies_CountsFailingRuns(t *testing.T) {
	first := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	second := first.Add(time.Hour)
	third := second.Add(time.Hour)
	st := &state.State{Repos: map[string]*state.RepoState{"h/o/r": {LocalPath: "/r"}}}
	repo := st.Repos["h/o/r"]
	job := copyJob{repoKey: "h/o/r", path: "/r"}
	gone := errors.New("fatal: repository not found")

	recordCopies(st, []copyOutcome{{job: job, fetched: true, fetchErr: gone, at: first}})
	recordCopies(st, []copyOutcome{{job: job, fetched: true, fetchErr: gone, at: second}})

	want := state.FailureStreak{FailedRuns: 2, FailingSince: first, LastFailure: "fatal: repository not found"}
	if repo.FailureStreak != want {
		t.Fatalf("after two failing runs: %+v, want %+v", repo.FailureStreak, want)
	}

	recordCopies(st, []copyOutcome{{job: job, at: third}})

	if repo.FailureStreak != want {
		t.Errorf("after a run that didn't fetch: %+v, want it kept: %+v", repo.FailureStreak, want)
	}

	recordCopies(st, []copyOutcome{{job: job, fetched: true, at: third}})

	if repo.Failing() {
		t.Errorf("after a fetch that worked: %+v, want no streak", repo.FailureStreak)
	}
}

// A fetch passed over for git's lock isn't a failure; one passed over for a
// lock no git command holds any more is, and counts toward the streak.
func TestAbandonedLockFailsTheCopy(t *testing.T) {
	repo := t.TempDir()
	runGit(t, repo, "init", "-q")
	lock := filepath.Join(repo, ".git", "index.lock")
	err := os.WriteFile(lock, nil, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	locked := fmt.Errorf("%w: index.lock", gitops.ErrLocked)
	job := copyJob{repoKey: "h/o/r", path: repo}
	job.sync.AbandonedLockAfter = time.Hour

	fresh := abandonedLock(context.Background(), job, locked)

	outcome := copyOutcome{job: job, fetched: true, fetchErr: fresh}
	if len(outcome.failed()) != 0 {
		t.Errorf("a lock written just now failed the copy: %v", outcome.failed())
	}

	old := time.Now().Add(-2 * time.Hour)
	err = os.Chtimes(lock, old, old)
	if err != nil {
		t.Fatal(err)
	}

	abandoned := abandonedLock(context.Background(), job, locked)

	if !errors.Is(abandoned, gitops.ErrLockAbandoned) {
		t.Fatalf("an old lock nothing holds: %v, want ErrLockAbandoned", abandoned)
	}
	outcome = copyOutcome{job: job, fetched: true, fetchErr: abandoned}
	if len(outcome.failed()) != 1 {
		t.Errorf("an abandoned lock didn't fail the copy: %v", outcome.failed())
	}
	other := errors.New("fatal: unable to access")
	kept := abandonedLock(context.Background(), job, other)
	if kept != other {
		t.Errorf("another fetch error was replaced: %v", kept)
	}
}

func TestCheckLastSync(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	hourly := map[string]*state.ScheduleState{"default": {Name: "default", Interval: time.Hour, LogPath: "/logs/sync.log"}}
	weekly := map[string]*state.ScheduleState{"default": {Name: "default", Interval: 7 * 24 * time.Hour}}
	tests := []struct {
		name       string
		schedules  map[string]*state.ScheduleState
		scheduled  bool
		lastSync   time.Time
		staleAfter time.Duration
		want       []string
		says       string
	}{
		{name: "no sync yet, none scheduled", want: nil},
		{name: "no sync yet, one scheduled", scheduled: true, want: []string{"warn"}, says: "no sync has run yet"},
		{name: "synced lately", schedules: hourly, scheduled: true, lastSync: now.Add(-2 * time.Hour), staleAfter: 24 * time.Hour, want: []string{"ok"}, says: "last sync 2h ago"},
		{name: "a schedule that stopped", schedules: hourly, scheduled: true, lastSync: now.Add(-72 * time.Hour), staleAfter: 24 * time.Hour, want: []string{"fail"}, says: "/logs/sync.log"},
		{name: "another tool's schedule that stopped", scheduled: true, lastSync: now.Add(-72 * time.Hour), staleAfter: 24 * time.Hour, want: []string{"fail"}, says: "it has stopped"},
		{name: "long ago, with nothing scheduled", lastSync: now.Add(-72 * time.Hour), staleAfter: 24 * time.Hour, want: []string{"ok"}},
		{name: "a weekly schedule between runs", schedules: weekly, scheduled: true, lastSync: now.Add(-72 * time.Hour), staleAfter: 24 * time.Hour, want: []string{"ok"}},
		{name: "a weekly schedule that stopped", schedules: weekly, scheduled: true, lastSync: now.Add(-15 * 24 * time.Hour), staleAfter: 24 * time.Hour, want: []string{"fail"}},
		{name: "the check turned off", schedules: hourly, scheduled: true, lastSync: now.Add(-72 * time.Hour), staleAfter: 0, want: []string{"ok"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Defaults()
			cfg.Sync.StaleAfter = tt.staleAfter
			st := &state.State{Schedules: tt.schedules, LastSync: tt.lastSync}
			d := &doctorReport{out: io.Discard}

			checkLastSync(cfg, st, tt.scheduled, now, d)

			got := levels(d)
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("levels = %v, want %v: %+v", got, tt.want, d.checks)
			}
			if tt.says != "" && !strings.Contains(d.checks[0].Message, tt.says) {
				t.Errorf("message %q doesn't say %q", d.checks[0].Message, tt.says)
			}
		})
	}
}

func TestCheckFailing(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	cfg := config.Defaults()
	cfg.Sync.StaleAfter = 24 * time.Hour
	long := state.FailureStreak{FailedRuns: 90, FailingSince: now.Add(-4 * 24 * time.Hour), LastFailure: "fatal: repository not found"}
	lately := state.FailureStreak{FailedRuns: 2, FailingSince: now.Add(-2 * time.Hour), LastFailure: "timeout"}

	t.Run("nothing failing", func(t *testing.T) {
		st := &state.State{LastSync: now, Repos: map[string]*state.RepoState{"h/o/fine": {}}}
		d := &doctorReport{out: io.Discard}
		checkFailing(cfg, st, now, d)
		if strings.Join(levels(d), ",") != "ok" {
			t.Errorf("checks = %+v, want one ok", d.checks)
		}
	})

	t.Run("the longest failing first, a problem once it has lasted", func(t *testing.T) {
		st := &state.State{
			LastSync: now,
			Repos: map[string]*state.RepoState{
				"h/o/fine":   {},
				"h/o/lately": {FailureStreak: lately},
				"h/o/gone":   {FailureStreak: long},
			},
			Workspaces: map[string]*state.WorkspaceState{
				"app": {Name: "app", Replicas: []state.ReplicaState{
					{Agent: "agent-1", Path: "/w/agent-1", Copies: []state.CopyState{
						{Path: "/w/agent-1", BackupStatus: state.BackupStatus{LastBackupError: "disk full"}},
					}},
				}},
			},
		}
		d := &doctorReport{out: io.Discard}

		checkFailing(cfg, st, now, d)

		if strings.Join(levels(d), ",") != "fail,warn,warn" {
			t.Fatalf("levels = %v, want fail,warn,warn: %+v", levels(d), d.checks)
		}
		gone := d.checks[0].Message
		for _, want := range []string{"h/o/gone", "failed 90 runs in a row", "(4d ago)", "fatal: repository not found", "gitstead sync --repos h/o/gone", "gitstead remove h/o/gone"} {
			if !strings.Contains(gone, want) {
				t.Errorf("the lasting failure's message lacks %q: %s", want, gone)
			}
		}
		if !strings.Contains(d.checks[1].Message, "h/o/lately") {
			t.Errorf("second is %q, want the repo failing since lately", d.checks[1].Message)
		}
		copyMsg := d.checks[2].Message
		if !strings.Contains(copyMsg, "backup: disk full") || !strings.Contains(copyMsg, "gitstead ws backup app") {
			t.Errorf("the copy's message: %s", copyMsg)
		}
	})

	t.Run("more than it names are counted", func(t *testing.T) {
		st := &state.State{LastSync: now, Repos: map[string]*state.RepoState{}}
		for i := range maxFailingShown + 5 {
			key := fmt.Sprintf("h/o/r%02d", i)
			st.Repos[key] = &state.RepoState{FailureStreak: lately}
		}
		d := &doctorReport{out: io.Discard}

		checkFailing(cfg, st, now, d)

		if len(d.checks) != maxFailingShown+1 {
			t.Fatalf("%d checks, want %d and a count of the rest", len(d.checks), maxFailingShown)
		}
		last := d.checks[len(d.checks)-1].Message
		if !strings.Contains(last, "5 more") {
			t.Errorf("the rest: %q, want 5 more", last)
		}
	})
}

func TestFailureNote(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	began := now.Add(-4 * 24 * time.Hour)
	since := began.Local().Format("2006-01-02")
	failing := []failingCopy{{Label: "h/o/gone", FailureStreak: state.FailureStreak{FailedRuns: 90, FailingSince: began}}}
	tests := []struct {
		name    string
		labels  []string
		failing []failingCopy
		want    string
	}{
		{"one, the first time", []string{"h/o/a"}, nil, "1 failed: h/o/a. `gitstead doctor` says what to do."},
		{"one named once for its two failures", []string{"h/o/a", "h/o/a"}, nil, "1 failed: h/o/a. `gitstead doctor` says what to do."},
		{"more than it names", []string{"h/o/d", "h/o/c", "h/o/b", "h/o/a"}, nil, "4 failed: h/o/a, h/o/b, h/o/c and 1 more. `gitstead doctor` says what to do."},
		{"with one failing run after run", []string{"h/o/gone"}, failing, "1 failed: h/o/gone. h/o/gone has failed 90 runs in a row, since " + since + ". `gitstead doctor` says what to do."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := failureNote(tt.labels, tt.failing)
			if got != tt.want {
				t.Errorf("note = %q\nwant   %q", got, tt.want)
			}
		})
	}
}

func TestFailureSummary(t *testing.T) {
	gitErr := &gitops.CommandError{
		Command: "git fetch --all",
		Err:     errors.New("exit status 128"),
		Stderr:  "Fetching origin\nfatal: repository 'https://example.com/o/r.git/' not found",
	}
	tests := []struct {
		name     string
		failures []error
		want     string
	}{
		{"nothing failed", nil, ""},
		{"a plain error's first line", []error{errors.New("offsite push: no route\nmore")}, "offsite push: no route"},
		{"a git command, with git's reason", []error{gitErr}, "git fetch --all: exit status 128: fatal: repository 'https://example.com/o/r.git/' not found"},
		{"a git command wrapped with what was tried", []error{fmt.Errorf("fetch (3 attempts): %w", gitErr), errors.New("second")}, "fetch (3 attempts): git fetch --all: exit status 128: fatal: repository 'https://example.com/o/r.git/' not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := failureSummary(tt.failures)
			if got != tt.want {
				t.Errorf("summary = %q\nwant      %q", got, tt.want)
			}
		})
	}
}
