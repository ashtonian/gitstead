package schedules

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/state"
)

// Service manages the background schedules of one machine. Only installing
// and removing them takes a config: setup and bootstrap look at what is
// installed before there is one.
type Service struct {
	host scheduler.Host
	st   *state.State
	now  func() time.Time
}

// New returns a Service for the schedules of host, those gitstead installed
// recorded in st.
func New(host scheduler.Host, st *state.State, now func() time.Time) *Service {
	service := &Service{host: host, st: st, now: now}
	return service
}

// ThisMachine is the scheduler host gitstead runs on. backupDir receives a
// copy of the crontab before it is changed.
func ThisMachine(backupDir string, now func() time.Time) (scheduler.Host, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return scheduler.Host{}, err
	}
	host := scheduler.Host{Home: home, UID: os.Getuid(), Run: run, BackupDir: backupDir, Now: now}
	return host, nil
}

// run runs a scheduler tool (launchctl, systemctl, crontab, sudo). sudo asks
// for a password on the terminal itself.
func run(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) || stderr.Len() > 0 {
			err = fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
			return out, err
		}
		err = fmt.Errorf("%s: %w", name, err)
		return out, err
	}
	return out, nil
}

// Installed reports whether s's definition is still in place.
func (s *Service) Installed(ctx context.Context, schedule scheduler.Schedule) (bool, error) {
	installed, err := s.host.Installed(ctx, schedule)
	return installed, err
}

// Lingering reports whether systemd keeps username's timers running while
// they are logged out.
func (s *Service) Lingering(ctx context.Context, username string) (bool, error) {
	lingering, err := s.host.Lingering(ctx, username)
	return lingering, err
}

// binary is the gitstead a schedule that names none runs: this one, by its
// path on PATH when it has one.
func binary() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		err = fmt.Errorf("finding the gitstead binary: %w", err)
		return "", err
	}
	path, err := scheduler.StableBinary(exe, exec.LookPath, scheduler.SameFile)
	return path, err
}
