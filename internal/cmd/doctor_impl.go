package cmd

import (
	"context"
	"fmt"
	"io"

	"github.com/ashtonian/gitstead/internal/health"
	"github.com/ashtonian/gitstead/internal/setup"
)

// DoctorCmd diagnoses the health of the gitstead setup: tooling, auth, config,
// and whether tracked repos still exist on disk and point where state says.
// It is offline (no provider API calls), changes nothing, and exits non-zero
// if any check fails. `gitstead plan` and `apply` fix what config can.
type DoctorCmd struct {
	// Scheduled is set when doctor checks a schedule's environment from
	// inside it; the schedules aren't checked again from there.
	Scheduled bool `hidden:"" help:"Run as a schedule's environment check."`
}

// checkJSON is one check as --json prints it: its level -- ok, info, warn or
// fail -- and what it found.
type checkJSON struct {
	Level   string `json:"level"`
	Message string `json:"message"`
}

// newChecksJSON is checks as --json prints them.
func newChecksJSON(checks []setup.Check) []checkJSON {
	docs := make([]checkJSON, 0, len(checks))
	for _, c := range checks {
		level := string(c.Status)
		docs = append(docs, checkJSON{Level: level, Message: c.Message})
	}
	return docs
}

// doctorJSON is what doctor --json prints. A schedule's doctor is read back
// by the one checking it (internal/health).
type doctorJSON struct {
	Checks   []checkJSON `json:"checks"`
	Problems int         `json:"problems"`
	Warnings int         `json:"warnings"`
}

// checkTags are what a check's status is printed as.
var checkTags = map[setup.Status]string{
	setup.Pass: "ok  ",
	setup.Info: "--  ",
	setup.Warn: "WARN",
	setup.Fail: "FAIL",
}

// checkPrinter prints each check as it is made.
type checkPrinter struct {
	out io.Writer
}

func (p checkPrinter) Checked(check setup.Check) {
	fmt.Fprintf(p.out, "  %s %s\n", checkTags[check.Status], check.Message)
}

func (c *DoctorCmd) Run(ctx context.Context, rt *Runtime) error {
	printer := checkPrinter{out: rt.Out}
	s, err := open(ctx, rt)
	if s.cfg == nil {
		unread := setup.Check{Status: setup.Fail, Message: fmt.Sprintf("config: %v", err)}
		printer.Checked(unread)
		checks := newChecksJSON([]setup.Check{unread})
		err = rt.finish(doctorJSON{Checks: checks, Problems: 1}, problems(1, "config invalid"))
		return err
	}
	if err != nil {
		return err
	}
	checkup := rt.health(ctx, s.cfg, s.st)
	report := checkup.Checkup(ctx, health.Options{Scheduled: c.Scheduled}, printer)
	fmt.Fprintf(rt.Out, "\n%d problem(s), %d warning(s)\n", report.Problems, report.Warnings)
	checks := newChecksJSON(report.Checks)
	err = rt.finish(doctorJSON{Checks: checks, Problems: report.Problems, Warnings: report.Warnings},
		problems(report.Problems, "doctor found %d problem(s)", report.Problems))
	return err
}
