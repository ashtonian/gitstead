package health

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/archives"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/schedules"
	"github.com/ashtonian/gitstead/internal/setup"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/testenv"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.Main(m))
}

// unheard is a Reporter for a checkup whose findings are read afterwards.
type unheard struct{}

func (unheard) Checked(setup.Check) {}

// newService is a Service at now, on a machine without schedules.
func newService(cfg *config.Config, st *state.State, now time.Time) *Service {
	clock := func() time.Time { return now }
	unread := errors.New("no schedules here")
	machine := func() (*schedules.Service, error) { return nil, unread }
	catalog := archives.New(cfg, st, nil, nil, clock)
	login := Login{Home: "/home/me"}
	service := New(cfg, config.NewFile("/home/me/config.yaml"), st, machine, catalog, login, clock)
	return service
}

// levels are the checks' levels, in order.
func levels(found *findings) []string {
	var got []string
	for _, c := range found.Checks {
		got = append(got, string(c.Status))
	}
	return got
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
			found := &findings{report: unheard{}}

			service := newService(cfg, st, now)
			service.checkLastSync(tt.scheduled, found)

			got := levels(found)
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("levels = %v, want %v: %+v", got, tt.want, found.Checks)
			}
			if tt.says != "" && !strings.Contains(found.Checks[0].Message, tt.says) {
				t.Errorf("message %q doesn't say %q", found.Checks[0].Message, tt.says)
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
		found := &findings{report: unheard{}}
		service := newService(cfg, st, now)
		service.checkFailing(found)
		if strings.Join(levels(found), ",") != "ok" {
			t.Errorf("checks = %+v, want one ok", found.Checks)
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
		found := &findings{report: unheard{}}

		service := newService(cfg, st, now)
		service.checkFailing(found)

		if strings.Join(levels(found), ",") != "fail,warn,warn" {
			t.Fatalf("levels = %v, want fail,warn,warn: %+v", levels(found), found.Checks)
		}
		gone := found.Checks[0].Message
		for _, want := range []string{"h/o/gone", "failed 90 runs in a row", "(4d ago)", "fatal: repository not found", "gitstead sync --repos h/o/gone", "gitstead remove h/o/gone"} {
			if !strings.Contains(gone, want) {
				t.Errorf("the lasting failure's message lacks %q: %s", want, gone)
			}
		}
		if !strings.Contains(found.Checks[1].Message, "h/o/lately") {
			t.Errorf("second is %q, want the repo failing since lately", found.Checks[1].Message)
		}
		copyMsg := found.Checks[2].Message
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
		found := &findings{report: unheard{}}

		service := newService(cfg, st, now)
		service.checkFailing(found)

		if len(found.Checks) != maxFailingShown+1 {
			t.Fatalf("%d checks, want %d and a count of the rest", len(found.Checks), maxFailingShown)
		}
		last := found.Checks[len(found.Checks)-1].Message
		if !strings.Contains(last, "5 more") {
			t.Errorf("the rest: %q, want 5 more", last)
		}
	})
}

func TestFailureNote(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	began := now.Add(-4 * 24 * time.Hour)
	since := began.Local().Format("2006-01-02")
	failing := []FailingCopy{{Label: "h/o/gone", FailureStreak: state.FailureStreak{FailedRuns: 90, FailingSince: began}}}
	tests := []struct {
		name    string
		labels  []string
		failing []FailingCopy
		want    string
	}{
		{"one, the first time", []string{"h/o/a"}, nil, "1 failed: h/o/a. `gitstead doctor` says what to do."},
		{"one named once for its two failures", []string{"h/o/a", "h/o/a"}, nil, "1 failed: h/o/a. `gitstead doctor` says what to do."},
		{"more than it names", []string{"h/o/d", "h/o/c", "h/o/b", "h/o/a"}, nil, "4 failed: h/o/a, h/o/b, h/o/c and 1 more. `gitstead doctor` says what to do."},
		{"with one failing run after run", []string{"h/o/gone"}, failing, "1 failed: h/o/gone. h/o/gone has failed 90 runs in a row, since " + since + ". `gitstead doctor` says what to do."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FailureNote(tt.labels, tt.failing)
			if got != tt.want {
				t.Errorf("note = %q\nwant   %q", got, tt.want)
			}
		})
	}
}
