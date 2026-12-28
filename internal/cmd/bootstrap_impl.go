package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/schedules"
)

// Run sets up a fresh machine end to end by orchestrating the existing commands
// on the shared context: setup (only if there is no config file or fragment; it asks on a
// terminal and takes the recommended answers otherwise) -> doctor (report,
// continue) -> discover --apply -> sync -> install-agent (unless --no-agent,
// or another tool installed the schedule).
// Each step takes/releases the state lock independently, so sequential reuse is
// safe. --profile scopes discovery rules and sync to a tag.
func (c *BootstrapCmd) Run(ctx context.Context, rt *Runtime) error {
	files, err := config.FilesFor(rt.ConfigPath())
	if err != nil {
		return err
	}
	needSetup := len(files) == 0

	if c.DryRun {
		var steps []string
		if needSetup {
			steps = append(steps, "setup")
		}
		steps = append(steps, "doctor", "discover --apply"+tagSuffix(c.Profile), "sync"+tagSuffix(c.Profile))
		if !c.NoAgent {
			st, err := rt.LoadState()
			if err != nil {
				return err
			}
			service, err := rt.schedules(st)
			if err != nil {
				err = fmt.Errorf("looking for a background sync another tool installed: %w", err)
				return err
			}
			others, err := service.Unmanaged(ctx, c.scheduleName())
			switch {
			case err != nil:
				err = fmt.Errorf("looking for a background sync another tool installed: %w", err)
				return err
			case len(others) > 0:
				steps = append(steps, fmt.Sprintf("leave the background sync %s alone: another tool installed it (%s)", others[0].Job(), schedules.DefinitionsWhere(others, rt.home())))
			default:
				steps = append(steps, fmt.Sprintf("install-agent --interval %s%s", c.Interval, c.scheduleFlags()))
			}
		}
		for _, s := range steps {
			fmt.Fprintln(rt.Out, "would: "+s)
		}
		err = rt.finish(map[string][]string{"would": steps}, nil)
		return err
	}

	// Each step's result, under --json: one document of them all.
	steps := map[string]json.RawMessage{}
	step := func(name string, run func(context.Context, *Runtime) error) error {
		fmt.Fprintf(rt.Out, "\n==> %s\n", name)
		doc, err := rt.captured(ctx, run)
		if len(doc) > 0 {
			steps[name] = doc
		}
		return err
	}
	finish := func(err error) error {
		err = rt.finish(steps, err)
		return err
	}

	if needSetup {
		// Repos are cloned and the agent installed below, with bootstrap's
		// own profile and interval.
		s := &SetupCmd{Yes: rt.JSON || !isTerminal(rt.In), noSchedule: true, noClone: true}
		err = step("setup", s.Run)
		if err != nil {
			err = finish(fmt.Errorf("setup: %w", err))
			return err
		}
	}

	// doctor failures are worth surfacing, but bootstrap should still try to make
	// progress (e.g. an unreachable provider shouldn't block local setup).
	err = step("doctor", (&DoctorCmd{}).Run)
	if err != nil {
		fmt.Fprintf(rt.Err, "doctor reported issues (continuing): %v\n", err)
	}
	err = step("discover", (&DiscoverCmd{Apply: true, Tag: c.Profile}).Run)
	if err != nil {
		err = finish(fmt.Errorf("discover: %w", err))
		return err
	}
	err = step("sync", (&SyncCmd{Tag: c.Profile}).Run)
	if err != nil {
		err = finish(fmt.Errorf("sync: %w", err))
		return err
	}
	// What's left undone after this point is reported, and the run exits 3,
	// rather than stopping a setup that has already cloned and synced.
	var unfinished error
	if !c.NoAgent {
		// A profile gets a schedule of its own that syncs just its repos, so
		// bootstrapping a second profile doesn't replace the first.
		// One another tool installed is that tool's to manage: left alone.
		agent := &InstallAgentCmd{Name: c.scheduleName(), Tag: c.Profile, Interval: c.Interval}
		var theirs *schedules.UnmanagedError
		err = step("install-agent", agent.Run)
		switch {
		case errors.As(err, &theirs):
			fmt.Fprintf(rt.Out, "  left alone: %v\n", err)
		case err != nil:
			fmt.Fprintf(rt.Err, "install-agent failed (run it later): %v\n", err)
			unfinished = &exitError{exitPartial, fmt.Errorf("bootstrapped, but installing the background sync failed: %w; run gitstead install-agent%s", err, c.scheduleFlags())}
		}
	}

	// Nudge when there's nothing to manage yet (e.g. a freshly init'd config).
	cfg, cerr := rt.LoadConfig(ctx)
	if cerr == nil && len(cfg.Providers) == 0 {
		fmt.Fprintf(rt.Out, "\nNo providers configured yet — add providers + discovery rules to %s, then re-run bootstrap.\n", rt.ConfigPath())
	}

	if unfinished != nil {
		err = finish(unfinished)
		return err
	}
	fmt.Fprintln(rt.Out, "\nBootstrap complete.")
	err = finish(nil)
	return err
}

func tagSuffix(tag string) string {
	if tag == "" {
		return ""
	}
	suffix := " --tag " + tag
	return suffix
}

// scheduleName is the schedule bootstrap installs: the profile's, else the
// default.
func (c *BootstrapCmd) scheduleName() string {
	if c.Profile == "" {
		return scheduler.DefaultName
	}
	return c.Profile
}

func (c *BootstrapCmd) scheduleFlags() string {
	if c.Profile == "" {
		return ""
	}
	flags := fmt.Sprintf(" --name %s --tag %s", c.Profile, c.Profile)
	return flags
}
