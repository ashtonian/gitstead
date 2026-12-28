package schedules

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/testenv"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.Main(m))
}

// schedulerHost is a scheduler host in temporary directories whose commands
// only record what they were asked; its crontab is a string.
type schedulerHost struct {
	scheduler.Host
	calls   []string
	crontab string
	fails   string // the start of the command that fails
}

func newSchedulerHost(t *testing.T) *schedulerHost {
	t.Helper()
	h := &schedulerHost{}
	h.Host = scheduler.Host{
		Home: t.TempDir(), UID: 501, BackupDir: t.TempDir(), DaemonDir: t.TempDir(),
		Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			line := name + " " + strings.Join(args, " ")
			h.calls = append(h.calls, line)
			switch {
			case h.fails != "" && strings.HasPrefix(line, h.fails):
				err := errors.New(line + ": exit status 5")
				return nil, err
			case line == "crontab -l" && h.crontab == "":
				err := errors.New("crontab -l: exit status 1: crontab: no crontab for me")
				return nil, err
			case line == "crontab -l":
				crontab := []byte(h.crontab)
				return crontab, nil
			case name == "crontab":
				data, err := os.ReadFile(args[0])
				h.crontab = string(data)
				return nil, err
			}
			return nil, nil
		},
	}
	return h
}

// ran reports whether a command starting with prefix was run.
func (h *schedulerHost) ran(prefix string) bool {
	for _, c := range h.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

var installedAt = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

// newService returns a Service for h that has installed nothing yet.
func newService(t *testing.T, h *schedulerHost) *Service {
	t.Helper()
	st, err := state.Load(filepath.Join(t.TempDir(), "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	service := New(h.Host, st, func() time.Time { return installedAt })
	return service
}

// every15m is the schedule of the default name, in kind.
func every15m(kind scheduler.Kind) scheduler.Schedule {
	schedule := scheduler.Schedule{Name: scheduler.DefaultName, Kind: kind, Interval: 15 * time.Minute, Bin: "/usr/local/bin/gitstead"}
	return schedule
}

func writeJob(t *testing.T, path, content string) {
	t.Helper()
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(path, []byte(content), 0o644)
	if err != nil {
		t.Fatal(err)
	}
}

// A schedule another tool installed under gitstead's name -- a launchd agent,
// systemd units or a crontab line -- is left alone: Install refuses, naming
// where it is, writes nothing and records nothing, until Force replaces it.
// After that it is gitstead's, and reinstalls need no Force.
func TestInstall_LeavesAnotherToolsSchedule(t *testing.T) {
	const theirs = "# written by dotfiles\n"
	tests := []struct {
		kind  scheduler.Kind
		plant func(h *schedulerHost) string // where it is, in the message
	}{
		{scheduler.Launchd, func(h *schedulerHost) string {
			path := filepath.Join(h.Home, "Library", "LaunchAgents", "com.ashtonian.gitstead.plist")
			writeJob(t, path, theirs)
			return path
		}},
		{scheduler.Systemd, func(h *schedulerHost) string {
			path := filepath.Join(h.Home, ".config", "systemd", "user", "gitstead.timer")
			writeJob(t, path, theirs)
			return path
		}},
		{scheduler.Cron, func(h *schedulerHost) string {
			h.crontab = "*/15 * * * * flock -n /tmp/gitstead.lock gitstead sync --quiet  # com.ashtonian.gitstead\n"
			return "crontab"
		}},
	}
	for _, tt := range tests {
		t.Run(string(tt.kind), func(t *testing.T) {
			h := newSchedulerHost(t)
			where := tt.plant(h)
			crontab := h.crontab
			service, cfg := newService(t, h), config.Defaults()
			schedule := every15m(tt.kind)

			_, err := service.Install(t.Context(), cfg, schedule, reconcile.Selection{}, Options{})
			var refused *UnmanagedError
			shown := human.Tildify(where, h.Home)
			if !errors.As(err, &refused) || !strings.Contains(err.Error(), "("+shown+")") || !strings.Contains(err.Error(), "--force replaces it") {
				t.Fatalf("Install = %v, want it refused, naming %s", err, shown)
			}
			if h.ran("launchctl bootstrap") || h.ran("systemctl --user enable") || h.crontab != crontab {
				t.Errorf("a refused install ran %v", h.calls)
			}
			if where != "crontab" {
				data, _ := os.ReadFile(where)
				if string(data) != theirs {
					t.Errorf("a refused install wrote %s:\n%s", where, data)
				}
			}
			if len(service.st.Schedules) != 0 {
				t.Errorf("a refused install recorded %v", service.st.Schedules)
			}

			_, err = service.Install(t.Context(), cfg, schedule, reconcile.Selection{}, Options{DryRun: true})
			if !errors.As(err, &refused) {
				t.Errorf("a dry run = %v, want the same refusal", err)
			}
			_, err = service.Install(t.Context(), cfg, schedule, reconcile.Selection{}, Options{Force: true})
			if err != nil {
				t.Fatalf("with Force: %v", err)
			}
			recorded := service.st.Schedules[scheduler.DefaultName]
			if recorded == nil || !recorded.Installed.Equal(installedAt) {
				t.Fatalf("with Force recorded %+v, want it installed at %s", recorded, installedAt)
			}
			if where != "crontab" {
				data, _ := os.ReadFile(where)
				if string(data) == theirs {
					t.Errorf("with Force %s is left as it was", where)
				}
			} else if strings.Count(h.crontab, "# com.ashtonian.gitstead\n") != 1 || strings.Contains(h.crontab, "flock -n") {
				t.Errorf("with Force the crontab is:\n%s", h.crontab)
			}
			_, err = service.Install(t.Context(), cfg, schedule, reconcile.Selection{}, Options{})
			if err != nil {
				t.Errorf("reinstalling gitstead's own schedule: %v", err)
			}
		})
	}
}

// Force replaces another tool's schedule of the name, of whatever kind: one
// of another kind is removed, so the two don't both run.
func TestInstall_ForceRemovesAnotherKind(t *testing.T) {
	h := newSchedulerHost(t)
	h.crontab = "0 3 * * * backup.sh\n*/15 * * * * gitstead sync  # com.ashtonian.gitstead\n"
	service := newService(t, h)

	result, err := service.Install(t.Context(), config.Defaults(), every15m(scheduler.Launchd), reconcile.Selection{}, Options{Force: true})

	if err != nil {
		t.Fatal(err)
	}
	if h.crontab != "0 3 * * * backup.sh\n" {
		t.Errorf("crontab after replacing its line with a launchd agent:\n%s", h.crontab)
	}
	_, err = os.Stat(filepath.Join(h.Home, "Library", "LaunchAgents", "com.ashtonian.gitstead.plist"))
	if err != nil {
		t.Error(err)
	}
	if len(result.Steps) != 2 || result.Steps[0].Change != Displaced || result.Steps[1].Change != Added {
		t.Errorf("steps = %+v, want the crontab line displaced, then the agent added", result.Steps)
	}
}

// A schedule moved to another backend leaves the one it was in, so it runs
// once.
func TestInstall_MovesBetweenBackends(t *testing.T) {
	h := newSchedulerHost(t)
	service, cfg := newService(t, h), config.Defaults()
	_, err := service.Install(t.Context(), cfg, every15m(scheduler.Cron), reconcile.Selection{}, Options{})
	if err != nil {
		t.Fatal(err)
	}

	result, err := service.Install(t.Context(), cfg, every15m(scheduler.Launchd), reconcile.Selection{}, Options{})

	if err != nil {
		t.Fatal(err)
	}
	if h.crontab != "" {
		t.Errorf("the crontab still has it:\n%s", h.crontab)
	}
	if len(result.Steps) != 2 || result.Steps[0].Change != Moved || result.Steps[0].Schedule.Kind != scheduler.Cron {
		t.Errorf("steps = %+v, want it moved from cron, then added", result.Steps)
	}
	recorded := service.st.Schedules[scheduler.DefaultName]
	if recorded.Kind != string(scheduler.Launchd) {
		t.Errorf("recorded as %s", recorded.Kind)
	}
}

// What can't sync anything isn't scheduled.
func TestInstall_RefusesAnUnknownSet(t *testing.T) {
	h := newSchedulerHost(t)
	service := newService(t, h)

	result, err := service.Install(t.Context(), config.Defaults(), every15m(scheduler.Launchd), reconcile.Selection{Set: "nowhere"}, Options{})

	if err == nil || len(result.Steps) != 0 || len(h.calls) != 0 {
		t.Errorf("Install = %+v, %v after %v; want it refused before anything ran", result, err, h.calls)
	}
}

// A schedule the scheduler refuses isn't recorded as installed.
func TestInstall_RecordsOnlyWhatWasInstalled(t *testing.T) {
	h := newSchedulerHost(t)
	h.fails = "launchctl bootstrap"
	service := newService(t, h)

	result, err := service.Install(t.Context(), config.Defaults(), every15m(scheduler.Launchd), reconcile.Selection{}, Options{})

	if err == nil || len(result.Steps) != 1 || result.Steps[0].Err == nil {
		t.Errorf("Install = %+v, %v; want its one step failed", result, err)
	}
	if len(service.st.Schedules) != 0 {
		t.Errorf("recorded %v", service.st.Schedules)
	}
}

// An install that has begun finishes, whatever interrupts it: files it left
// unrecorded would pass for another tool's.
func TestInstall_FinishesWhenInterrupted(t *testing.T) {
	h := newSchedulerHost(t)
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	record := h.Run
	h.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "launchctl" {
			interrupt()
		}
		err := ctx.Err()
		if err != nil {
			return nil, err
		}
		out, err := record(ctx, name, args...)
		return out, err
	}
	service := newService(t, h)

	_, err := service.Install(ctx, config.Defaults(), every15m(scheduler.Launchd), reconcile.Selection{}, Options{})

	if err != nil || !h.ran("launchctl bootstrap") || service.st.Schedules[scheduler.DefaultName] == nil {
		t.Errorf("Install = %v after %q, recorded %v; want it finished and recorded", err, h.calls, service.st.Schedules)
	}
}

// Uninstall leaves another tool's schedule too, unless forced.
func TestUninstall_LeavesAnotherToolsSchedule(t *testing.T) {
	h := newSchedulerHost(t)
	path := filepath.Join(h.Home, "Library", "LaunchAgents", "com.ashtonian.gitstead.plist")
	writeJob(t, path, "theirs")
	service, cfg := newService(t, h), config.Defaults()
	named := scheduler.Schedule{Name: scheduler.DefaultName, Kind: scheduler.Launchd}

	_, err := service.Uninstall(t.Context(), cfg, named, Options{})
	var refused *UnmanagedError
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "--force removes it") {
		t.Fatalf("Uninstall = %v, want it refused", err)
	}
	_, err = os.Stat(path)
	if err != nil || h.ran("launchctl bootout") {
		t.Fatalf("a refused uninstall removed it: %v, %v", err, h.calls)
	}
	_, err = service.Uninstall(t.Context(), cfg, named, Options{Force: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = os.Stat(path)
	if !os.IsNotExist(err) {
		t.Errorf("Uninstall with Force left %s", path)
	}
}

// The schedule recorded is the one removed, whatever backend was asked for.
func TestUninstall_FollowsTheRecord(t *testing.T) {
	h := newSchedulerHost(t)
	service, cfg := newService(t, h), config.Defaults()
	_, err := service.Install(t.Context(), cfg, every15m(scheduler.Cron), reconcile.Selection{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	named := scheduler.Schedule{Name: scheduler.DefaultName, Kind: scheduler.Launchd}

	planned, err := service.Uninstall(t.Context(), cfg, named, Options{DryRun: true})
	if err != nil || planned.Schedule.Kind != scheduler.Cron || h.crontab == "" || len(service.st.Schedules) != 1 {
		t.Fatalf("a dry run = %+v, %v; want the crontab line's removal planned, not made", planned, err)
	}
	_, err = service.Uninstall(t.Context(), cfg, named, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if h.crontab != "" || len(service.st.Schedules) != 0 {
		t.Errorf("left the crontab %q and the record %v", h.crontab, service.st.Schedules)
	}
}

// A schedule state records is gitstead's; one of the same name in another
// backend, or of another name, is another tool's.
func TestUnmanaged(t *testing.T) {
	h := newSchedulerHost(t)
	agents := filepath.Join(h.Home, "Library", "LaunchAgents")
	writeJob(t, filepath.Join(agents, "com.ashtonian.gitstead.plist"), "ours")
	writeJob(t, filepath.Join(agents, "com.ashtonian.gitstead.work.plist"), "theirs")
	h.crontab = "*/15 * * * * gitstead sync  # com.ashtonian.gitstead\n"
	service := newService(t, h)
	service.st.Schedules[scheduler.DefaultName] = &state.ScheduleState{Name: scheduler.DefaultName, Kind: string(scheduler.Launchd)}

	others, err := service.Unmanaged(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range others {
		got = append(got, o.Name+" "+string(o.Kind))
	}
	if strings.Join(got, ", ") != "default cron, work launchd" {
		t.Errorf("unmanaged = %v, want the default's crontab line and the work agent", got)
	}
	others, _ = service.Unmanaged(t.Context(), "work")
	if len(others) != 1 || others[0].Name != "work" {
		t.Errorf("unmanaged work = %v", others)
	}
}
