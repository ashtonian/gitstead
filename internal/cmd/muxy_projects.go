package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/ashtonian/gitstead/internal/fleet"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/launch"
)

// SyncMuxyProjects keeps a project on this machine's Muxy server for every
// workspace here when launchers.muxy.sync_projects is on. main runs it after
// every command, so whatever a command did to workspaces (create, adopt,
// apply, rm, retire, prune) Muxy follows, with no command left to remember
// it. A command that loaded no config or state changed no workspaces, and
// one that leaves state agreeing with the projects recorded neither reads
// state again nor calls muxy. sync always asks Muxy: a project deleted there
// by hand comes back, and one kept for its terminals goes once they end.
//
// It never fails the command. What goes wrong is logged, noted on stderr
// unless --quiet, and tried again by the next command.
func SyncMuxyProjects(ctx context.Context, rt *Runtime) {
	s := rt.openedSession()
	if s == nil || !s.cfg.Launchers.Muxy.SyncProjects {
		return
	}
	interrupted := ctx.Err()
	if interrupted != nil {
		return
	}
	terminal := rt.terminal()
	terminal.Confirm = nil // the command has ended: no question belongs here
	synced, err := fleet.NewProjects(s.cfg, s.st, terminal).Sync(ctx, rt.verifyMuxyProjects)
	var failed *fleet.ProjectsError
	if errors.As(err, &failed) {
		if errors.Is(failed, launch.ErrNoMuxyServer) {
			s.log.Info("muxy projects not synced", slog.String("reason", "no muxy server runs here"), slog.Any("error", failed.Err))
			if !rt.Quiet && !synced.InStep {
				fmt.Fprintln(rt.Err, "note: no Muxy server runs here, so workspace projects sync the next time one does.")
			}
			return
		}
		noteMuxyProjects(ctx, rt, failed)
	}
	reportMuxyProjects(ctx, rt, synced.Changes)
}

// reportMuxyProjects logs each change SyncProjects made and prints those
// worth a line.
func reportMuxyProjects(ctx context.Context, rt *Runtime, changes []launch.ProjectChange) {
	log := rt.Logger(ctx)
	for _, ch := range changes {
		attrs := []any{
			slog.String("action", string(ch.Action)),
			slog.String("workspace", ch.Workspace),
			slog.String("project_id", ch.ID),
			slog.String("dir", ch.Dir),
		}
		if ch.Detail != "" {
			attrs = append(attrs, slog.String("detail", ch.Detail))
		}
		switch {
		case ch.Action == launch.ProjectFailed:
			attrs = append(attrs, slog.Any("error", ch.Err))
			log.Warn("syncing muxy project", attrs...)
			if !rt.Quiet {
				fmt.Fprintf(rt.Err, "note: Muxy project for %s: %s: %v\n", ch.Workspace, ch.Detail, ch.Err)
			}
			continue
		case ch.Action == launch.ProjectReleased, ch.Repeat:
			log.Debug("muxy project synced", attrs...)
			continue
		}
		log.Info("muxy project synced", attrs...)
		if rt.Quiet {
			continue
		}
		line := muxyProjectLine(ch, rt.home())
		fmt.Fprintln(rt.Out, line)
	}
}

// muxyProjectLine is the line printed for a change people want to see.
func muxyProjectLine(ch launch.ProjectChange, home string) string {
	dir := human.Tildify(ch.Dir, home)
	switch ch.Action {
	case launch.ProjectAdded:
		line := fmt.Sprintf("Muxy project for %s added (%s)", ch.Workspace, dir)
		return line
	case launch.ProjectFound:
		line := fmt.Sprintf("Muxy project for %s found at %s", ch.Workspace, dir)
		return line
	case launch.ProjectRemoved:
		line := fmt.Sprintf("Muxy project for %s removed (%s; its files stay)", ch.Workspace, dir)
		return line
	default:
		line := fmt.Sprintf("Muxy project for %s not removed yet: %s (the next sync tries again)", ch.Workspace, ch.Detail)
		return line
	}
}

// noteMuxyProjects reports a step of SyncMuxyProjects that failed, which
// leaves Muxy's projects as they were.
func noteMuxyProjects(ctx context.Context, rt *Runtime, failed *fleet.ProjectsError) {
	rt.Logger(ctx).Warn("syncing muxy projects", slog.String("step", failed.Step), slog.Any("error", failed.Err))
	if !rt.Quiet {
		fmt.Fprintf(rt.Err, "note: Muxy projects not synced: %v\n", failed)
	}
}
