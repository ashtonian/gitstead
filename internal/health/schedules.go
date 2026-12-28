package health

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/schedules"
	"github.com/ashtonian/gitstead/internal/setup"
	"github.com/ashtonian/gitstead/internal/state"
)

// checkBackgroundSync checks this machine's schedules and that they still
// sync. With no way to read the machine's schedules, gitstead's own still say
// whether a sync is due.
func (s *Service) checkBackgroundSync(ctx context.Context, found *findings) {
	scheduled := len(s.st.Schedules) > 0
	service, err := s.schedules()
	if err != nil {
		found.warn(fmt.Sprintf("schedules: %v", err))
	} else {
		scheduled = s.checkSchedules(ctx, service, found)
	}
	s.checkLastSync(scheduled, found)
}

// checkSchedules checks each installed schedule is in place and that its
// environment -- PATH and agent captured at install, nothing else -- can do
// what a sync needs, by running doctor there. A schedule another tool
// installed under gitstead's naming is reported, not checked: what it runs,
// and in what environment, is that tool's. It returns whether any schedule
// is installed, gitstead's or another tool's.
func (s *Service) checkSchedules(ctx context.Context, service *schedules.Service, found *findings) bool {
	others, err := service.Unmanaged(ctx, "")
	if err != nil {
		found.warn(fmt.Sprintf("looking for schedules other tools installed: %v", err))
	}
	for _, other := range others {
		found.info(fmt.Sprintf("background sync %s is installed by another tool (%s); doctor does not check its environment",
			other.Job(), schedules.DefinitionsWhere([]scheduler.Definition{other}, s.login.Home)))
	}
	if len(s.st.Schedules) == 0 {
		if len(others) == 0 {
			found.info("no background schedule installed (`gitstead install-agent`)")
		}
		scheduled := len(others) > 0
		return scheduled
	}
	for _, name := range slices.Sorted(maps.Keys(s.st.Schedules)) {
		schedule := schedules.Recorded(s.st.Schedules[name])
		where := fmt.Sprintf("schedule %q (%s, every %s)", schedule.Name, schedule.Kind, schedule.Every())
		installed, installedErr := service.Installed(ctx, schedule)
		switch {
		case installedErr != nil:
			found.warn(fmt.Sprintf("%s: %v", where, installedErr))
			continue
		case !installed:
			found.fail(fmt.Sprintf("%s is recorded but no longer installed; `gitstead install-agent --name %s` puts it back", where, schedule.Name))
			continue
		}
		info, statErr := os.Stat(schedule.Bin)
		failed := statErr != nil || info.Mode()&0o111 == 0
		if failed {
			found.fail(fmt.Sprintf("%s runs %s, which is missing; `gitstead install-agent --name %s` again from the gitstead you use", where, schedule.Bin, schedule.Name))
			continue
		}
		if schedule.Kind == scheduler.Systemd {
			u, currentErr := user.Current()
			if currentErr == nil {
				lingering, lingeringErr := service.Lingering(ctx, u.Username)
				if lingeringErr == nil && !lingering {
					found.warn(fmt.Sprintf("%s stops when you log out; `loginctl enable-linger %s` keeps it running", where, u.Username))
				}
			}
		}
		fails, warns, runErr := s.asScheduled(ctx, schedule)
		switch {
		case runErr != nil:
			found.fail(fmt.Sprintf("%s: running doctor in its environment: %v", where, runErr))
		case len(fails) > 0:
			found.fail(fmt.Sprintf("%s would fail; in its environment: %s", where, strings.Join(fails, "; ")))
		case len(warns) > 0:
			found.warn(fmt.Sprintf("%s: in its environment: %s", where, strings.Join(warns, "; ")))
		default:
			found.ok(where + ": its environment passes doctor")
		}
	}
	return true
}

// checkLastSync reports when the last sync ran, and that the background
// sync has stopped when a schedule is installed and none has run for longer
// than a schedule leaves between runs (see stoppedAfter). Whatever
// stops a schedule before it reaches gitstead -- a wrapper that fails, a
// volume not mounted -- leaves no other trace here.
func (s *Service) checkLastSync(scheduled bool, found *findings) {
	if s.st.LastSync.IsZero() {
		if scheduled {
			found.warn("a background sync is installed, but no sync has run yet; `gitstead sync` runs one now")
		}
		return
	}
	now := s.now()
	last := fmt.Sprintf("last sync %s (%s)", human.Ago(now.Sub(s.st.LastSync)), s.st.LastSync.Local().Format("2006-01-02 15:04"))
	limit := stoppedAfter(s.cfg, s.st)
	if !stopped(s.st, scheduled, limit, now) {
		found.ok(last)
		return
	}
	logs := scheduleLogs(s.st)
	for i, path := range logs {
		logs[i] = human.Tildify(path, s.login.Home)
	}
	found.fail(fmt.Sprintf("%s, though a background sync is installed: it has stopped, or fails before it reaches gitstead, so nothing is fetched or backed up. `gitstead sync` shows whether a sync works from here; its schedule's output is in %s",
		last, strings.Join(logs, ", ")))
}

// scheduledReport is as much as is read of the document `doctor --json`
// prints.
type scheduledReport struct {
	Checks []struct {
		Level   setup.Status `json:"level"`
		Message string       `json:"message"`
	} `json:"checks"`
}

// asScheduled runs the schedule's binary as `doctor` with only the
// environment the scheduler gives it, and returns the problems it reports.
func (s *Service) asScheduled(ctx context.Context, schedule scheduler.Schedule) (fails, warns []string, err error) {
	runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	args := append(slices.Clone(schedule.Global), "doctor", "--scheduled", "--json")
	cmd := exec.CommandContext(runCtx, schedule.Bin, args...)
	env := map[string]string{"HOME": s.login.Home, "USER": s.login.User, "LOGNAME": s.login.Logname}
	maps.Copy(env, schedule.Env)
	// A LaunchAgent gets the login session's ssh agent from launchd.
	_, ok := env["SSH_AUTH_SOCK"]
	if !ok && schedule.Kind == scheduler.Launchd && !schedule.Daemon && s.login.SSHAuthSock != "" {
		env["SSH_AUTH_SOCK"] = s.login.SSHAuthSock
	}
	_, ok = env["PATH"]
	if !ok {
		env["PATH"] = "/usr/bin:/bin:/usr/sbin:/sbin" // what launchd, systemd and cron default to
	}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		cmd.Env = append(cmd.Env, k+"="+env[k])
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	var report scheduledReport
	unmarshalErr := json.Unmarshal(stdout.Bytes(), &report)
	if unmarshalErr != nil {
		// No report: it couldn't start, or its config didn't load.
		err = fmt.Errorf("%v: %s", errors.Join(runErr, unmarshalErr), strings.TrimSpace(stderr.String()))
		return nil, nil, err
	}
	for _, c := range report.Checks {
		switch c.Level {
		case setup.Fail:
			fails = append(fails, c.Message)
		case setup.Warn:
			warns = append(warns, c.Message)
		}
	}
	return fails, warns, nil
}

// SyncStopped reports whether the background sync has stopped: one is
// installed, and none has run for longer than its schedule leaves between
// runs.
func (s *Service) SyncStopped(ctx context.Context) bool {
	// Read first: looking for schedules can take a while, which must not make
	// the last sync look older.
	now := s.now()
	limit := stoppedAfter(s.cfg, s.st)
	scheduled := s.scheduled(ctx)
	overdue := stopped(s.st, scheduled, limit, now)
	return overdue
}

// stoppedAfter is how long without a sync, with a background schedule
// installed, means the schedule has stopped: sync.stale_after, or twice the
// interval of gitstead's schedule that runs most often when that is longer.
// 0 means it isn't judged.
func stoppedAfter(cfg *config.Config, st *state.State) time.Duration {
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

// stopped reports whether the background sync has stopped: a schedule
// is installed, a sync has run, and the last one was longer than limit ago.
func stopped(st *state.State, scheduled bool, limit time.Duration, now time.Time) bool {
	if !scheduled || limit <= 0 || st.LastSync.IsZero() {
		return false
	}
	overdue := now.Sub(st.LastSync) > limit
	return overdue
}

// scheduled reports whether a background sync is installed on this
// machine: one gitstead installed, or one another tool defined under
// gitstead's naming. When the machine's schedules can't be read, only
// gitstead's own count.
func (s *Service) scheduled(ctx context.Context) bool {
	if len(s.st.Schedules) > 0 {
		return true
	}
	service, err := s.schedules()
	if err != nil {
		return false
	}
	others, err := service.Unmanaged(ctx, "")
	if err != nil {
		return false
	}
	installed := len(others) > 0
	return installed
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
