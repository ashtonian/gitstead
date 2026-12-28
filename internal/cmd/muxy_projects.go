package cmd

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"

	"github.com/ashtonian/gitstead/internal/launch"
	"github.com/ashtonian/gitstead/internal/state"
)

// muxyProjectsLock is the run lock that keeps two commands from syncing
// Muxy projects at once.
const muxyProjectsLock = "muxy-projects"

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
func SyncMuxyProjects(c *Context) {
	if c.cfg == nil || c.st == nil || !c.cfg.Launchers.Muxy.SyncProjects {
		return
	}
	interrupted := c.GoCtx().Err()
	if interrupted != nil {
		return
	}
	cfg := c.cfg
	log := c.Logger()

	// The command recorded what it did through c.st, so it shows whether
	// the command changed any workspace; most didn't, and stop here.
	want, active, _ := muxyProjectPlan(c.st)
	inStep := launch.ProjectsInStep(want, active)
	if inStep && !c.verifyMuxyProjects {
		return
	}
	release, err := c.st.WaitRunLock(c.GoCtx(), muxyProjectsLock, cfg.LockTimeout)
	if err != nil {
		noteMuxyProjects(c, "waiting for another gitstead syncing them", err)
		return
	}
	defer release()
	// The latest state, now that no other sync can change its projects.
	err = c.st.Reload()
	if err != nil {
		noteMuxyProjects(c, "reading state", err)
		return
	}
	var held []state.MuxyProject
	want, active, held = muxyProjectPlan(c.st)
	inStep = launch.ProjectsInStep(want, active)
	if inStep && !c.verifyMuxyProjects {
		// Another command synced them meanwhile.
		return
	}
	m := &launch.Muxy{Opts: cfg.Launchers.Muxy, Env: launch.ProcessEnv(nil)}
	kept, changes, err := m.SyncProjects(c.GoCtx(), want, active)
	if errors.Is(err, launch.ErrNoMuxyServer) {
		log.Info("muxy projects not synced", slog.String("reason", "no muxy server runs here"), slog.Any("error", err))
		if !c.Quiet && !inStep {
			fmt.Fprintln(os.Stderr, "note: no Muxy server runs here, so workspace projects sync the next time one does.")
		}
		return
	}
	if err != nil {
		noteMuxyProjects(c, "reading Muxy's projects", err)
		return
	}

	kept = append(kept, held...)
	err = c.st.Update(c.GoCtx(), cfg.LockTimeout, func(st *state.State) error {
		st.MuxyProjects = kept
		return nil
	})
	if err != nil {
		noteMuxyProjects(c, "recording them", err)
	}
	reportMuxyProjects(c, changes)
}

// muxyProjectPlan reads what SyncProjects works from out of st: the
// workspaces whose directories are here, which should have a project, and
// the projects recorded so far. A project whose workspace is still recorded
// but whose directory is missing, such as on a drive not mounted, is held
// as it is, neither replaced nor removed, so an unmounted drive never costs
// a workspace its project.
func muxyProjectPlan(st *state.State) (want []launch.ProjectWant, active, held []state.MuxyProject) {
	present := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(st.Workspaces)) {
		dir := st.Workspaces[name].Dir
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		present[name] = true
		want = append(want, launch.ProjectWant{Workspace: name, Dir: dir})
	}
	for _, p := range st.MuxyProjects {
		_, recorded := st.Workspaces[p.Workspace]
		if recorded && !present[p.Workspace] {
			held = append(held, p)
			continue
		}
		active = append(active, p)
	}
	return want, active, held
}

// reportMuxyProjects logs each change SyncProjects made and prints those
// worth a line.
func reportMuxyProjects(c *Context, changes []launch.ProjectChange) {
	log := c.Logger()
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
			if !c.Quiet {
				fmt.Fprintf(os.Stderr, "note: Muxy project for %s: %s: %v\n", ch.Workspace, ch.Detail, ch.Err)
			}
			continue
		case ch.Action == launch.ProjectReleased, ch.Repeat:
			log.Debug("muxy project synced", attrs...)
			continue
		}
		log.Info("muxy project synced", attrs...)
		if c.Quiet {
			continue
		}
		line := muxyProjectLine(ch)
		fmt.Println(line)
	}
}

// muxyProjectLine is the line printed for a change people want to see.
func muxyProjectLine(ch launch.ProjectChange) string {
	dir := tildify(ch.Dir)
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
func noteMuxyProjects(c *Context, step string, err error) {
	c.Logger().Warn("syncing muxy projects", slog.String("step", step), slog.Any("error", err))
	if !c.Quiet {
		fmt.Fprintf(os.Stderr, "note: Muxy projects not synced: %s: %v\n", step, err)
	}
}
