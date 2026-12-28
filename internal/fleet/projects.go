package fleet

import (
	"context"
	"maps"
	"os"
	"slices"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/launch"
	"github.com/ashtonian/gitstead/internal/state"
)

// projectsLock is the run lock that keeps two commands from syncing Muxy
// projects at once.
const projectsLock = "muxy-projects"

// Projects keeps a project on this machine's Muxy server for every workspace
// here.
type Projects struct {
	cfg      *config.Config
	st       *state.State
	terminal Terminal
}

// NewProjects returns the Projects of the workspaces st records.
func NewProjects(cfg *config.Config, st *state.State, terminal Terminal) *Projects {
	projects := &Projects{cfg: cfg, st: st, terminal: terminal}
	return projects
}

// ProjectsSynced is what syncing Muxy's projects did.
type ProjectsSynced struct {
	Changes []launch.ProjectChange
	// InStep reports that there was nothing to change as far as state knows,
	// whether or not Muxy was asked.
	InStep bool
}

// ProjectsError is the step of a sync that failed, which leaves the projects
// for the next one.
type ProjectsError struct {
	Step string
	Err  error
}

func (e *ProjectsError) Error() string {
	text := e.Step + ": " + e.Err.Error()
	return text
}

func (e *ProjectsError) Unwrap() error { return e.Err }

// Sync brings Muxy's projects in step with the workspaces. When state agrees
// with the projects recorded, it neither reads state again nor calls muxy,
// unless verify is set: then it asks Muxy, so a project deleted there by hand
// comes back, and one kept for its terminals goes once they end. The error is
// a *ProjectsError, one of launch.ErrNoMuxyServer when no server runs here;
// the changes made before it come with it.
func (p *Projects) Sync(ctx context.Context, verify bool) (ProjectsSynced, error) {
	var synced ProjectsSynced
	want, active, _ := projectPlan(p.st)
	synced.InStep = launch.ProjectsInStep(want, active)
	if synced.InStep && !verify {
		return synced, nil
	}
	release, err := p.st.WaitRunLock(ctx, projectsLock, p.cfg.LockTimeout)
	if err != nil {
		err = &ProjectsError{Step: "waiting for another gitstead syncing them", Err: err}
		return synced, err
	}
	defer release()
	// The latest state, now that no other sync can change its projects.
	err = p.st.Reload()
	if err != nil {
		err = &ProjectsError{Step: "reading state", Err: err}
		return synced, err
	}
	var held []state.MuxyProject
	want, active, held = projectPlan(p.st)
	synced.InStep = launch.ProjectsInStep(want, active)
	if synced.InStep && !verify {
		// Another command synced them meanwhile.
		return synced, nil
	}
	muxy := &launch.Muxy{Opts: p.cfg.Launchers.Muxy, Env: p.terminal.env()}
	kept, changes, err := muxy.SyncProjects(ctx, want, active)
	if err != nil {
		err = &ProjectsError{Step: "reading Muxy's projects", Err: err}
		return synced, err
	}
	synced.Changes = changes
	kept = append(kept, held...)
	err = p.st.Update(ctx, p.cfg.LockTimeout, func(fresh *state.State) error {
		fresh.MuxyProjects = kept
		return nil
	})
	if err != nil {
		err = &ProjectsError{Step: "recording them", Err: err}
		return synced, err
	}
	return synced, nil
}

// projectPlan reads what SyncProjects works from out of st: the
// workspaces whose directories are here, which should have a project, and
// the projects recorded so far. A project whose workspace is still recorded
// but whose directory is missing, such as on a drive not mounted, is held
// as it is, neither replaced nor removed, so an unmounted drive never costs
// a workspace its project.
func projectPlan(st *state.State) (want []launch.ProjectWant, active, held []state.MuxyProject) {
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
