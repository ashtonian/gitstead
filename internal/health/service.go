package health

import (
	"time"

	"github.com/ashtonian/gitstead/internal/archives"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/schedules"
	"github.com/ashtonian/gitstead/internal/setup"
	"github.com/ashtonian/gitstead/internal/state"
)

// Login is what gitstead's environment says of whoever runs it: what a
// schedule of theirs starts with besides what it captured.
type Login struct {
	// Home is the home directory; paths in it are shown shortened.
	Home string
	// User and Logname are $USER and $LOGNAME.
	User, Logname string
	// SSHAuthSock is $SSH_AUTH_SOCK, the session's ssh agent.
	SSHAuthSock string
}

// Service checks the health of what cfg and st describe.
type Service struct {
	cfg       *config.Config
	file      config.File
	st        *state.State
	schedules func() (*schedules.Service, error)
	archives  *archives.Service
	login     Login
	now       func() time.Time
}

// New returns a Service for cfg, which file loaded, and st. machine opens
// this machine's schedules; that it can't is a finding, not a failure.
// catalog is the archives of cfg and st.
func New(
	cfg *config.Config,
	file config.File,
	st *state.State,
	machine func() (*schedules.Service, error),
	catalog *archives.Service,
	login Login,
	now func() time.Time,
) *Service {
	service := &Service{cfg: cfg, file: file, st: st, schedules: machine, archives: catalog, login: login, now: now}
	return service
}

// Reporter hears each check as it is made.
type Reporter interface {
	Checked(check setup.Check)
}

// Report is what a checkup found.
type Report struct {
	Checks []setup.Check
	// Problems counts the checks that failed, Warnings those that need a
	// look.
	Problems, Warnings int
}

// findings collects a checkup's checks, telling report of each.
type findings struct {
	Report
	report Reporter
}

func (f *findings) add(status setup.Status, message string) {
	check := setup.Check{Status: status, Message: message}
	switch status {
	case setup.Fail:
		f.Problems++
	case setup.Warn:
		f.Warnings++
	}
	f.Checks = append(f.Checks, check)
	f.report.Checked(check)
}

func (f *findings) ok(message string)   { f.add(setup.Pass, message) }
func (f *findings) info(message string) { f.add(setup.Info, message) }
func (f *findings) warn(message string) { f.add(setup.Warn, message) }
func (f *findings) fail(message string) { f.add(setup.Fail, message) }
