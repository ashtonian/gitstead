package health

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/schedules"
	"github.com/ashtonian/gitstead/internal/setup"
	"github.com/ashtonian/gitstead/internal/state"
)

// doctor reports a schedule another tool installed, and doesn't call the
// background sync missing; it checks nothing of it.
func TestDoctor_ReportsAnotherToolsSchedule(t *testing.T) {
	var calls []string
	host := scheduler.Host{
		Home: t.TempDir(), UID: 501, BackupDir: t.TempDir(), DaemonDir: t.TempDir(),
		Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return nil, exec.ErrNotFound
		},
	}
	st, err := state.Load(filepath.Join(t.TempDir(), "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	machine := schedules.New(host, st, time.Now)
	service := newService(config.Defaults(), st, time.Now())
	found := &findings{report: unheard{}}
	service.checkSchedules(t.Context(), machine, found)
	if len(found.Checks) != 1 || !strings.Contains(found.Checks[0].Message, "no background schedule installed") {
		t.Errorf("with no schedule anywhere: %+v", found.Checks)
	}

	path := filepath.Join(host.Home, "Library", "LaunchAgents", "com.ashtonian.gitstead.plist")
	err = os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(path, []byte("theirs"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	found = &findings{report: unheard{}}
	service.checkSchedules(t.Context(), machine, found)
	want := "background sync com.ashtonian.gitstead is installed by another tool (" + path + "); doctor does not check its environment"
	if len(found.Checks) != 1 || found.Checks[0].Status != setup.Info || found.Checks[0].Message != want || found.Problems+found.Warnings != 0 {
		t.Errorf("checks = %+v, want one info: %s", found.Checks, want)
	}
	for _, call := range calls {
		if call != "crontab -l" {
			t.Errorf("doctor ran %s", call)
		}
	}
}

// installed is a schedule in place on host that runs a stand-in for gitstead,
// which answers with script.
func installed(t *testing.T, host scheduler.Host, st *state.State, script string) *state.ScheduleState {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "gitstead")
	err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script+"\n"), 0o700)
	if err != nil {
		t.Fatal(err)
	}
	record := &state.ScheduleState{
		Name: "default", Kind: string(scheduler.Launchd), Interval: time.Hour, Bin: bin,
		Global: []string{"--config", "c.yaml"}, Env: map[string]string{"CAPTURED": "yes"},
	}
	st.Schedules = map[string]*state.ScheduleState{"default": record}
	for _, file := range host.Files(schedules.Recorded(record)) {
		err = os.MkdirAll(filepath.Dir(file), 0o755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(file, nil, 0o644)
		if err != nil {
			t.Fatal(err)
		}
	}
	return record
}

// newHost is a machine whose schedules are files under a temporary home.
func newHost(t *testing.T) scheduler.Host {
	t.Helper()
	host := scheduler.Host{
		Home: t.TempDir(), UID: 501, BackupDir: t.TempDir(), DaemonDir: t.TempDir(),
		Run: func(context.Context, string, ...string) ([]byte, error) { return nil, exec.ErrNotFound },
	}
	return host
}

func TestCheckSchedules_Findings(t *testing.T) {
	const where = `schedule "default" (launchd, every 1h)`
	reports := func(level, message string) string {
		script := `echo '{"checks":[{"level":"ok","message":"fine"},{"level":"` + level + `","message":"` + message + `"}]}'`
		return script
	}
	tests := []struct {
		name   string
		script string
		spoil  func(t *testing.T, host scheduler.Host, record *state.ScheduleState)
		status setup.Status
		says   string
	}{
		{name: "its environment is fine", script: reports("info", "hm"), status: setup.Pass, says: where + ": its environment passes doctor"},
		{name: "a check fails there", script: reports("fail", "no token") + "\nexit 2", status: setup.Fail, says: where + " would fail; in its environment: no token"},
		{name: "a check warns there", script: reports("warn", "old git"), status: setup.Warn, says: where + ": in its environment: old git"},
		{name: "no report", script: "echo no config >&2; exit 1", status: setup.Fail, says: "no config"},
		{
			name: "its binary is gone",
			spoil: func(t *testing.T, _ scheduler.Host, record *state.ScheduleState) {
				record.Bin = filepath.Join(t.TempDir(), "gone")
			},
			status: setup.Fail, says: "which is missing",
		},
		{
			name: "its definition is gone",
			spoil: func(t *testing.T, host scheduler.Host, record *state.ScheduleState) {
				err := os.Remove(host.Files(schedules.Recorded(record))[0])
				if err != nil {
					t.Fatal(err)
				}
			},
			status: setup.Fail, says: "is recorded but no longer installed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, st := newHost(t), &state.State{}
			record := installed(t, host, st, tt.script)
			if tt.spoil != nil {
				tt.spoil(t, host, record)
			}
			machine := schedules.New(host, st, time.Now)
			service := newService(config.Defaults(), st, time.Time{})
			found := &findings{report: unheard{}}

			scheduled := service.checkSchedules(t.Context(), machine, found)

			if !scheduled {
				t.Error("a schedule is installed, and it says none is")
			}
			if len(found.Checks) != 1 || found.Checks[0].Status != tt.status || !strings.Contains(found.Checks[0].Message, tt.says) {
				t.Errorf("checks = %+v, want one %s saying %q", found.Checks, tt.status, tt.says)
			}
		})
	}
}

// A schedule's doctor runs with what its scheduler gives it, and nothing of
// the environment this one runs in.
func TestAsScheduled_Environment(t *testing.T) {
	t.Setenv("LEAKED", "from this process")
	script := `echo "{\"checks\":[{\"level\":\"fail\",\"message\":\"$HOME $USER $LOGNAME [$SSH_AUTH_SOCK] $PATH $CAPTURED [$LEAKED] $*\"}]}"`
	const given = " /usr/bin:/bin:/usr/sbin:/sbin yes [] --config c.yaml doctor --scheduled --json"
	tests := []struct {
		name string
		set  func(record *state.ScheduleState)
		want string
	}{
		{"an agent has the login session's ssh agent", func(*state.ScheduleState) {}, "/home/me me login [/tmp/agent]" + given},
		{"a daemon doesn't", func(record *state.ScheduleState) { record.Daemon = true }, "/home/me me login []" + given},
		{"systemd has none", func(record *state.ScheduleState) { record.Kind = string(scheduler.Systemd) }, "/home/me me login []" + given},
		{"what it captured comes first", func(record *state.ScheduleState) {
			record.Env = map[string]string{"HOME": "/other", "PATH": "/usr/bin:/bin", "SSH_AUTH_SOCK": "/tmp/mine"}
		}, "/other me login [/tmp/mine] /usr/bin:/bin  [] --config c.yaml doctor --scheduled --json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &state.State{}
			record := installed(t, newHost(t), st, script)
			tt.set(record)
			service := newService(config.Defaults(), st, time.Time{})
			service.login = Login{Home: "/home/me", User: "me", Logname: "login", SSHAuthSock: "/tmp/agent"}

			fails, warns, err := service.asScheduled(t.Context(), schedules.Recorded(record))

			if err != nil || len(warns) != 0 {
				t.Fatalf("warns = %v, err = %v", warns, err)
			}
			if len(fails) != 1 || fails[0] != tt.want {
				t.Errorf("it ran with\n%q, want\n%q", fails, tt.want)
			}
		})
	}
}

func TestSyncStopped(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	long, lately := now.Add(-72*time.Hour), now.Add(-time.Hour)
	almost := now.Add(-24*time.Hour + time.Minute)
	own := map[string]*state.ScheduleState{"default": {Name: "default", Interval: time.Hour}}
	tests := []struct {
		name     string
		own      map[string]*state.ScheduleState
		theirs   bool
		unread   bool
		lastSync time.Time
		want     bool
	}{
		{name: "gitstead's schedule, long ago", own: own, lastSync: long, want: true},
		{name: "gitstead's schedule, lately", own: own, lastSync: lately, want: false},
		{name: "another tool's schedule, long ago", theirs: true, lastSync: long, want: true},
		{name: "another tool's schedule, found an hour later", theirs: true, lastSync: almost, want: false},
		{name: "nothing scheduled", lastSync: long, want: false},
		{name: "gitstead's, on a machine whose schedules can't be read", own: own, unread: true, lastSync: long, want: true},
		{name: "a machine whose schedules can't be read", theirs: true, unread: true, lastSync: long, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &state.State{Schedules: tt.own, LastSync: tt.lastSync}
			host := newHost(t)
			if tt.theirs {
				path := filepath.Join(host.Home, "Library", "LaunchAgents", "com.ashtonian.gitstead.plist")
				err := os.MkdirAll(filepath.Dir(path), 0o755)
				if err != nil {
					t.Fatal(err)
				}
				err = os.WriteFile(path, []byte("theirs"), 0o644)
				if err != nil {
					t.Fatal(err)
				}
			}
			cfg := config.Defaults()
			cfg.Sync.StaleAfter = 24 * time.Hour
			clock := now
			service := newService(cfg, st, now)
			service.now = func() time.Time { return clock }
			if !tt.unread {
				machine := schedules.New(host, st, time.Now)
				service.schedules = func() (*schedules.Service, error) {
					clock = clock.Add(time.Hour)
					return machine, nil
				}
			}

			got := service.SyncStopped(t.Context())

			if got != tt.want {
				t.Errorf("stopped = %v, want %v", got, tt.want)
			}
		})
	}
}
