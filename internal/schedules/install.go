package schedules

import (
	"context"
	"fmt"
	"os/user"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/state"
)

// Options are how a schedule is installed or removed.
type Options struct {
	// DryRun changes nothing: the result is what would be done.
	DryRun bool
	// Force replaces or removes a schedule another tool installed, which is
	// otherwise an UnmanagedError.
	Force bool
	// Linger lets systemd run the schedule while its user is logged out.
	Linger bool
}

// Change is what a Step does.
type Change int

const (
	// Added is the schedule asked for, installed.
	Added Change = iota
	// Removed is the schedule asked for, removed.
	Removed
	// Moved is gitstead's schedule of the name removed from the backend it
	// was installed in, for one in another.
	Moved
	// Displaced is another tool's schedule of the name removed.
	Displaced
)

// Step is one change to the machine's schedules, made or, in a dry run,
// planned.
type Step struct {
	Change   Change
	Schedule scheduler.Schedule
	// Actions are the commands and files it takes.
	Actions []string
	Err     error
}

// Result is what installing or removing a schedule did, as far as it got.
type Result struct {
	// Schedule is the one installed or removed; the zero Schedule when it
	// was refused before it was known.
	Schedule scheduler.Schedule
	Steps    []Step
	// Notes say what else the schedule needs to run, or was given.
	Notes []string
}

// Install installs schedule, which syncs the repos sel covers, and records
// it. A schedule with no Bin runs this gitstead. One of the same name in
// another backend is removed first.
func (s *Service) Install(ctx context.Context, cfg *config.Config, schedule scheduler.Schedule, sel reconcile.Selection, opts Options) (Result, error) {
	_, err := sel.Predicate(cfg)
	if err != nil {
		return Result{}, err
	}
	if schedule.Bin == "" {
		schedule.Bin, err = binary()
		if err != nil {
			return Result{}, err
		}
	}
	result := Result{Schedule: schedule}
	err = schedule.Validate()
	if err != nil {
		return result, err
	}

	// Another tool's schedule of this name is left alone, or with Force
	// replaced: removed first unless this install writes over it.
	others, err := s.Unmanaged(ctx, schedule.Name)
	if err != nil {
		err = fmt.Errorf("looking for another tool's schedule %q: %w", schedule.Name, err)
		return result, err
	}
	if len(others) > 0 && !opts.Force {
		err = &UnmanagedError{Schedule: others[0], where: DefinitionsWhere(others, s.host.Home), force: "replaces"}
		return result, err
	}
	for _, other := range others {
		if sameBackend(other.Kind, other.Daemon, schedule) {
			continue
		}
		theirs := scheduler.Schedule{Name: other.Name, Kind: other.Kind, Daemon: other.Daemon}
		err = s.uninstall(ctx, &result, Displaced, theirs, opts.DryRun)
		if err != nil {
			err = fmt.Errorf("removing another tool's %s schedule %q: %w", other.Kind, other.Name, err)
			return result, err
		}
	}

	old := s.st.Schedules[schedule.Name]
	if old != nil && !sameBackend(scheduler.Kind(old.Kind), old.Daemon, schedule) {
		err = s.uninstall(ctx, &result, Moved, Recorded(old), opts.DryRun)
		if err != nil {
			err = fmt.Errorf("removing the %s schedule %q: %w", old.Kind, old.Name, err)
			return result, err
		}
	}
	// An interrupt from here would leave a schedule that is half installed and
	// not recorded, which the next install takes for another tool's.
	whole := context.WithoutCancel(ctx)
	actions, err := s.host.Install(whole, schedule, opts.DryRun)
	result.Steps = append(result.Steps, Step{Change: Added, Schedule: schedule, Actions: actions, Err: err})
	if opts.DryRun {
		return result, err
	}
	if err != nil {
		err = fmt.Errorf("installing the %s schedule %q: %w", schedule.Kind, schedule.Name, err)
		return result, err
	}

	err = s.st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
		st.Schedules[schedule.Name] = record(schedule, s.now())
		return nil
	})
	if err != nil {
		err = fmt.Errorf("recording the schedule: %w", err)
		return result, err
	}
	result.Notes = s.withoutLogin(whole, schedule, opts.Linger)
	return result, nil
}

// Uninstall removes the schedule named by schedule, and its record: the one
// recorded, else one of schedule's Kind and Daemon.
func (s *Service) Uninstall(ctx context.Context, cfg *config.Config, schedule scheduler.Schedule, opts Options) (Result, error) {
	name := schedule.Name
	recorded := s.st.Schedules[name]
	if recorded != nil {
		schedule = Recorded(recorded)
	} else if schedule.Kind == "" {
		schedule.Kind = scheduler.DefaultKind()
	}
	result := Result{Schedule: schedule}
	if !opts.Force {
		others, err := s.Unmanaged(ctx, name)
		if err != nil {
			err = fmt.Errorf("looking for another tool's schedule %q: %w", name, err)
			return result, err
		}
		others = slices.DeleteFunc(others, func(d scheduler.Definition) bool {
			elsewhere := !sameBackend(d.Kind, d.Daemon, schedule)
			return elsewhere
		})
		if len(others) > 0 {
			err = &UnmanagedError{Schedule: others[0], where: DefinitionsWhere(others, s.host.Home), force: "removes"}
			return result, err
		}
	}
	err := s.uninstall(ctx, &result, Removed, schedule, opts.DryRun)
	if opts.DryRun {
		return result, err
	}
	if err != nil {
		err = fmt.Errorf("removing the %s schedule %q: %w", schedule.Kind, schedule.Name, err)
		return result, err
	}
	err = s.st.Update(ctx, cfg.LockTimeout, func(st *state.State) error {
		delete(st.Schedules, name)
		return nil
	})
	return result, err
}

// uninstall removes schedule from its backend, as a step of result.
func (s *Service) uninstall(ctx context.Context, result *Result, change Change, schedule scheduler.Schedule, dryRun bool) error {
	actions, err := s.host.Uninstall(ctx, schedule, dryRun)
	result.Steps = append(result.Steps, Step{Change: change, Schedule: schedule, Actions: actions, Err: err})
	return err
}

// withoutLogin makes or suggests what lets the schedule run while nobody is
// logged in, and says which.
func (s *Service) withoutLogin(ctx context.Context, schedule scheduler.Schedule, linger bool) []string {
	switch {
	case schedule.Kind == scheduler.Systemd:
		u, err := user.Current()
		if err != nil {
			return nil
		}
		lingering, err := s.host.Lingering(ctx, u.Username)
		switch {
		case err != nil:
			notes := []string{fmt.Sprintf("couldn't check lingering (%v); without it the timer stops when you log out", err)}
			return notes
		case lingering:
			return nil
		case linger:
			err = s.host.EnableLingering(ctx, u.Username)
			if err != nil {
				notes := []string{fmt.Sprintf("enabling lingering failed (%v); run `loginctl enable-linger %s` (may need sudo)", err, u.Username)}
				return notes
			}
			notes := []string{"enabled lingering: the timer runs while you are logged out"}
			return notes
		default:
			notes := []string{"the timer stops when you log out; re-run with --linger (loginctl enable-linger) to keep it running"}
			return notes
		}
	case schedule.Kind == scheduler.Launchd && !schedule.Daemon:
		notes := []string{"a LaunchAgent runs only while you are logged in to the Mac; for a machine nobody logs in to, re-run with --daemon"}
		return notes
	}
	return nil
}

// Unmanaged are the schedules defined on this machine under gitstead's naming
// that state has no record of gitstead installing: another tool's, such as a
// dotfiles repo's or home-manager's. A name keeps only that schedule's; ""
// keeps all.
func (s *Service) Unmanaged(ctx context.Context, name string) ([]scheduler.Definition, error) {
	defs, err := s.host.Definitions(ctx)
	defs = slices.DeleteFunc(defs, func(d scheduler.Definition) bool {
		recorded := s.st.Schedules[d.Name]
		ours := recorded != nil && sameBackend(d.Kind, d.Daemon, Recorded(recorded))
		skip := ours || name != "" && d.Name != name
		return skip
	})
	return defs, err
}

// sameBackend reports whether schedule is installed where kind and daemon say.
func sameBackend(kind scheduler.Kind, daemon bool, schedule scheduler.Schedule) bool {
	same := schedule.Kind == kind && schedule.Daemon == daemon
	return same
}

// UnmanagedError is a schedule left alone: another tool installed one of the
// name, and manages it.
type UnmanagedError struct {
	Schedule scheduler.Definition

	where string // where its definitions are, for the message
	force string // what --force does to it
}

func (e *UnmanagedError) Error() string {
	message := fmt.Sprintf("background sync %s is installed by another tool (%s), which manages it: gitstead has no record of installing it, so it leaves it alone; --force %s it",
		e.Schedule.Job(), e.where, e.force)
	return message
}

// DefinitionsWhere is where the definitions are, for a message, paths under
// home shortened.
func DefinitionsWhere(defs []scheduler.Definition, home string) string {
	var where []string
	for _, d := range defs {
		for _, w := range d.Where {
			where = append(where, human.Tildify(w, home))
		}
	}
	joined := strings.Join(where, ", ")
	return joined
}

// Recorded is the schedule state records as r.
func Recorded(r *state.ScheduleState) scheduler.Schedule {
	schedule := scheduler.Schedule{
		Name: r.Name, Kind: scheduler.Kind(r.Kind), Daemon: r.Daemon, Interval: r.Interval, Bin: r.Bin,
		Global: r.Global, Sync: r.Sync, Env: r.Env, LogPath: r.LogPath,
	}
	if r.Daemon {
		u, err := user.Current()
		if err == nil {
			schedule.User, schedule.Home = u.Username, u.HomeDir
		}
	}
	return schedule
}

// record is schedule as state records it, installed now.
func record(schedule scheduler.Schedule, now time.Time) *state.ScheduleState {
	recorded := &state.ScheduleState{
		Name: schedule.Name, Kind: string(schedule.Kind), Daemon: schedule.Daemon, Interval: schedule.Interval, Bin: schedule.Bin,
		Global: schedule.Global, Sync: schedule.Sync, Env: schedule.Env, LogPath: schedule.LogPath, Installed: now,
	}
	return recorded
}
