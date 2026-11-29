package launch

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/ashtonian/gitstead/internal/state"
)

// ErrNoMuxyServer is what SyncProjects returns when no Muxy server runs on
// this machine. It starts none: any other muxy command would, and a
// scheduled sync must not leave a server behind.
var ErrNoMuxyServer = errors.New("no Muxy server is running")

// ProjectWant is a workspace whose directory is here, so it should have a
// Muxy project.
type ProjectWant struct {
	Workspace string
	Dir       string
}

// ProjectAction is what SyncProjects did about one project.
type ProjectAction string

const (
	// ProjectAdded made a project for a workspace.
	ProjectAdded ProjectAction = "added"
	// ProjectFound recorded a project already at a workspace's directory.
	ProjectFound ProjectAction = "found"
	// ProjectRemoved deleted the project of a workspace that is gone or
	// moved. Its files stay.
	ProjectRemoved ProjectAction = "removed"
	// ProjectKept left such a project because terminals still run in it,
	// or other projects hang off it; it is removed once they are gone.
	ProjectKept ProjectAction = "kept"
	// ProjectReleased stopped keeping a project without deleting it: it was
	// already gone from Muxy, or is Muxy's home project.
	ProjectReleased ProjectAction = "released"
	// ProjectFailed is a muxy command that failed; the next sync retries.
	ProjectFailed ProjectAction = "failed"
)

// ProjectChange is one thing SyncProjects did or tried.
type ProjectChange struct {
	Action    ProjectAction
	Workspace string
	ID        string
	Dir       string
	// Detail says why, for kept, released and failed.
	Detail string
	// Repeat marks a project kept that was already pending: that it stays
	// was reported when it first did.
	Repeat bool
	Err    error
}

// ProjectsInStep reports whether have already holds a project for each
// workspace in want, and nothing else that should go. Projects waiting for
// their terminals to end don't count: only SyncProjects retries those.
func ProjectsInStep(want []ProjectWant, have []state.MuxyProject) bool {
	for _, w := range want {
		found := slices.ContainsFunc(have, func(p state.MuxyProject) bool {
			current := !p.Pending && keeps(p, w)
			return current
		})
		if !found {
			return false
		}
	}
	for _, p := range have {
		if p.Pending {
			continue
		}
		wanted := slices.ContainsFunc(want, func(w ProjectWant) bool {
			kept := keeps(p, w)
			return kept
		})
		if !wanted {
			return false
		}
	}
	return true
}

// keeps reports whether p is the project recorded for w where it is now.
func keeps(p state.MuxyProject, w ProjectWant) bool {
	same := p.Workspace == w.Workspace && p.Dir == w.Dir
	return same
}

// muxyProject is a project as muxy project list --json prints it.
type muxyProject struct {
	ID        string  `json:"id"`
	Directory string  `json:"directory"`
	Home      bool    `json:"home"`
	ParentID  *string `json:"parent_id"`
}

// muxySession is a live session as muxy session list --json prints it.
type muxySession struct {
	ProjectID string `json:"project_id"`
}

// muxyServer is what SyncProjects needs to know of this machine's server.
type muxyServer struct {
	projects map[string]muxyProject
	// children lists the projects that hang off each project.
	children map[string][]string
	// terminals counts each project's live sessions.
	terminals map[string]int
}

// SyncProjects keeps a project on this machine's Muxy server for each
// workspace in want, given have, the projects kept so far. It returns what
// to keep from now on and what it did.
//
// A workspace keeps its recorded project while that project exists;
// otherwise it gets the project at its directory, made if there is none
// (and colored by launchers.muxy.color). A recorded project no workspace
// keeps is deleted, unless terminals still run in it or other projects
// hang off it: then it stays recorded, pending, and a later sync tries
// again. Muxy's home project is never deleted. A failed muxy command is
// reported and retried by the next sync; it doesn't stop the others.
//
// It always talks to this machine's server: launchers.muxy.host is for
// fleets.
func (m *Muxy) SyncProjects(ctx context.Context, want []ProjectWant, have []state.MuxyProject) ([]state.MuxyProject, []ProjectChange, error) {
	srv, err := m.server(ctx)
	if err != nil {
		return nil, nil, err
	}

	var kept []state.MuxyProject
	var changes []ProjectChange
	keptIDs := map[string]bool{}
	used := make([]bool, len(have))
	for i, w := range want {
		at := slices.IndexFunc(have, func(p state.MuxyProject) bool {
			_, exists := srv.projects[p.ID]
			current := exists && keeps(p, w)
			return current
		})
		if at >= 0 {
			used[at] = true
			record := have[at]
			record.Pending = false
			kept = append(kept, record)
			keptIDs[record.ID] = true
			continue
		}
		record, change := m.addSyncedProject(ctx, srv, i, w)
		changes = append(changes, change)
		if record.ID == "" {
			continue
		}
		kept = append(kept, record)
		keptIDs[record.ID] = true
	}

	for i, p := range have {
		if used[i] || keptIDs[p.ID] {
			continue
		}
		record, change := m.retireSyncedProject(ctx, srv, p)
		changes = append(changes, change)
		if record.ID != "" {
			kept = append(kept, record)
		}
	}

	slices.SortFunc(kept, func(a, b state.MuxyProject) int {
		byWorkspace := cmp.Compare(a.Workspace, b.Workspace)
		if byWorkspace != 0 {
			return byWorkspace
		}
		byID := cmp.Compare(a.ID, b.ID)
		return byID
	})
	return kept, changes, nil
}

// server reads what SyncProjects needs from this machine's Muxy server,
// after making sure one runs.
func (m *Muxy) server(ctx context.Context) (muxyServer, error) {
	srv := muxyServer{projects: map[string]muxyProject{}, children: map[string][]string{}, terminals: map[string]int{}}
	_, err := m.run(ctx, "", "server", "status", "--json")
	if err != nil {
		err = fmt.Errorf("%w: %w", ErrNoMuxyServer, err)
		return srv, err
	}

	out, err := m.run(ctx, "", "project", "list", "--json")
	if err != nil {
		return srv, err
	}
	var projects []muxyProject
	err = json.Unmarshal(out, &projects)
	if err != nil {
		err = fmt.Errorf("reading muxy project list: %w", err)
		return srv, err
	}
	for _, p := range projects {
		srv.projects[p.ID] = p
		if p.ParentID != nil {
			srv.children[*p.ParentID] = append(srv.children[*p.ParentID], p.ID)
		}
	}

	out, err = m.run(ctx, "", "session", "list", "--json")
	if err != nil {
		return srv, err
	}
	var sessions []muxySession
	err = json.Unmarshal(out, &sessions)
	if err != nil {
		err = fmt.Errorf("reading muxy session list: %w", err)
		return srv, err
	}
	for _, s := range sessions {
		srv.terminals[s.ProjectID]++
	}
	return srv, nil
}

// addSyncedProject gives w a project: the one at its directory, or a new
// one. i is w's place among the workspaces, for color: auto. A failure
// returns a record with no ID.
func (m *Muxy) addSyncedProject(ctx context.Context, srv muxyServer, i int, w ProjectWant) (state.MuxyProject, ProjectChange) {
	change := ProjectChange{Action: ProjectFailed, Workspace: w.Workspace, Dir: w.Dir}
	id, err := m.addProject(ctx, "", "", w.Workspace, w.Dir)
	if err != nil {
		change.Detail, change.Err = "adding its project", err
		return state.MuxyProject{}, change
	}
	record := state.MuxyProject{Workspace: w.Workspace, ID: id, Dir: w.Dir}
	change.ID = id

	_, existed := srv.projects[id]
	if existed {
		change.Action = ProjectFound
		return record, change
	}
	change.Action = ProjectAdded
	color := m.color(i)
	if color == "" {
		return record, change
	}
	_, err = m.run(ctx, "", "project", "set-color", id, color)
	if err != nil {
		// The project is made and kept; only its color is missing.
		change.Action, change.Detail, change.Err = ProjectFailed, "coloring its project", err
	}
	return record, change
}

// retireSyncedProject deletes p, which no workspace keeps any more, unless
// it has to stay. It returns p, pending, while p stays; a record with no
// ID once p is gone.
func (m *Muxy) retireSyncedProject(ctx context.Context, srv muxyServer, p state.MuxyProject) (state.MuxyProject, ProjectChange) {
	change := ProjectChange{Workspace: p.Workspace, ID: p.ID, Dir: p.Dir}
	project, exists := srv.projects[p.ID]
	if !exists {
		change.Action, change.Detail = ProjectReleased, "already gone from Muxy"
		return state.MuxyProject{}, change
	}
	if project.Home {
		change.Action, change.Detail = ProjectReleased, "Muxy's home project is never removed"
		return state.MuxyProject{}, change
	}

	terminals := srv.terminals[p.ID]
	children := len(srv.children[p.ID])
	if terminals > 0 || children > 0 {
		change.Action, change.Repeat = ProjectKept, p.Pending
		change.Detail = keptReason(terminals, children)
		pending := p
		pending.Pending = true
		return pending, change
	}

	_, err := m.run(ctx, "", "project", "delete", p.ID, "--yes")
	if err != nil {
		change.Action, change.Detail, change.Err = ProjectFailed, "removing its project", err
		pending := p
		pending.Pending = true
		return pending, change
	}
	change.Action = ProjectRemoved
	return state.MuxyProject{}, change
}

// keptReason says why a project that should go stays.
func keptReason(terminals, children int) string {
	switch {
	case terminals == 1:
		return "a terminal still runs in it"
	case terminals > 1:
		reason := fmt.Sprintf("%d terminals still run in it", terminals)
		return reason
	case children == 1:
		return "another project hangs off it"
	default:
		reason := fmt.Sprintf("%d other projects hang off it", children)
		return reason
	}
}
