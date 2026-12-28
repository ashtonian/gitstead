package state

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// WorkspaceState is a workspace gitstead created: one replica per agent, each
// holding the agent's copies of the workspace's repos. Like RepoState, each
// field's json tag mirrors its yaml tag.
type WorkspaceState struct {
	Name string `yaml:"name" json:"name"`
	// Dir is the workspace's directory, which replicas are made in; with
	// shared isolation, the folder every agent works in.
	Dir string `yaml:"dir" json:"dir"`
	// Isolation is how replicas were made: worktree, clone, reference-clone
	// or shared.
	Isolation string `yaml:"isolation" json:"isolation"`
	// BaseRef is what new agent branches start from; "" for the upstream's
	// default branch.
	BaseRef string `yaml:"base_ref,omitempty" json:"base_ref,omitempty"`
	// Declared marks a workspace created from a config declaration; removing
	// the declaration then means removing the workspace. Workspaces created
	// from flags or adopted are kept as recorded.
	Declared  bool           `yaml:"declared,omitempty" json:"declared,omitempty"`
	CreatedAt time.Time      `yaml:"created_at" json:"created_at"`
	Replicas  []ReplicaState `yaml:"replicas" json:"replicas"`
}

// ReplicaState is one agent's folder in a workspace.
type ReplicaState struct {
	Agent string `yaml:"agent" json:"agent"`
	// Path is the folder the agent works in: its only copy when the
	// workspace has one repo, the folder holding its copies when it has
	// several, the shared folder with shared isolation.
	Path   string      `yaml:"path" json:"path"`
	Copies []CopyState `yaml:"copies,omitempty" json:"copies,omitempty"`
	// Runs are the agent's latest run here of each profile, the latest
	// last; none before its first. Whether one is running now is its
	// lease's to say, not this record's.
	Runs []RunState `yaml:"runs,omitempty" json:"runs,omitempty"`
	// Retiring is when retiring the agent began; it stays set when retiring
	// was interrupted, until a retire finishes.
	Retiring time.Time `yaml:"retiring,omitempty" json:"retiring,omitzero"`
	// Port is the first of the Ports ports the agent was given, kept for
	// the replica's life; 0 before it needs them.
	Port  int `yaml:"port,omitempty"  json:"port,omitempty"`
	Ports int `yaml:"ports,omitempty" json:"ports,omitempty"`
}

// RunState is an agent's latest run of a profile in its replica.
type RunState struct {
	// Profile is the profile it ran; "" for a command run in its place.
	Profile  string `yaml:"profile,omitempty"  json:"profile,omitempty"`
	Command  string `yaml:"command"            json:"command"`
	PID      int    `yaml:"pid"                json:"pid"`
	Launcher string `yaml:"launcher,omitempty" json:"launcher,omitempty"`
	Session  string `yaml:"session,omitempty"  json:"session,omitempty"`
	// Socket is the tmux server a tmux run's pane is on.
	Socket  string    `yaml:"socket,omitempty"   json:"socket,omitempty"`
	Started time.Time `yaml:"started"            json:"started"`
	// StopRequested is when `ws stop` asked it to end.
	StopRequested time.Time `yaml:"stop_requested,omitempty" json:"stop_requested,omitzero"`
	Ended         time.Time `yaml:"ended,omitempty"          json:"ended,omitzero"`
	ExitCode      int       `yaml:"exit_code"                json:"exit_code"`
	// Waiting is when the agent was last seen waiting for you -- it said
	// so, or its pane went quiet after working -- and WaitingFor what it
	// said; zero once it works again.
	Waiting    time.Time `yaml:"waiting,omitempty"     json:"waiting,omitzero"`
	WaitingFor string    `yaml:"waiting_for,omitempty" json:"waiting_for,omitempty"`
}

// CopyState is one checkout of a repo in a replica.
type CopyState struct {
	// Repo is the tracked repo this is a copy of; "" for a copy of a repo
	// gitstead doesn't track, such as one adopted with its directory.
	Repo   string `yaml:"repo,omitempty" json:"repo,omitempty"`
	Path   string `yaml:"path" json:"path"`
	Branch string `yaml:"branch,omitempty" json:"branch,omitempty"`
	// URL is the origin URL gitstead set in a clone; worktrees share their
	// repo's.
	URL    string `yaml:"url,omitempty" json:"url,omitempty"`
	CopyID string `yaml:"copy_id,omitempty" json:"copy_id,omitempty"`
	// Pending marks a copy recorded before it is made -- a workspace made
	// from flags records the copies it wants first -- and not made yet. It
	// holds nothing of its repo's, so it doesn't keep the repo from being
	// removed.
	Pending bool `yaml:"pending,omitempty" json:"pending,omitempty"`
	// Published is when `ws publish` last pushed the branch; PR is the pull
	// or merge request it opened or found, and Request what its forge last
	// said of it, nil when it hasn't been read.
	Published time.Time      `yaml:"published,omitempty" json:"published,omitzero"`
	PR        string         `yaml:"pr,omitempty" json:"pr,omitempty"`
	Request   *RequestStatus `yaml:"request,omitempty" json:"request,omitempty"`
	// ManagedConfig holds the git config keys gitstead set in a clone, as
	// RepoState.ManagedConfig does for a repo. Worktrees share their repo's.
	ManagedConfig map[string]string `yaml:"managed_config,omitempty" json:"managed_config,omitempty"`
	BackupStatus  `yaml:",inline"`
	OffsiteStatus `yaml:",inline"`
	FailureStreak `yaml:",inline"`
}

// Replica returns the agent's replica, or nil.
func (ws *WorkspaceState) Replica(agent string) *ReplicaState {
	for i := range ws.Replicas {
		if ws.Replicas[i].Agent == agent {
			replica := &ws.Replicas[i]
			return replica
		}
	}
	return nil
}

// UpsertReplica returns the agent's replica, adding it at path, in its
// place in name order, if missing.
func (ws *WorkspaceState) UpsertReplica(agent, path string) *ReplicaState {
	r := ws.Replica(agent)
	if r != nil {
		return r
	}
	ws.Replicas = append(ws.Replicas, ReplicaState{Agent: agent, Path: path})
	ws.SortReplicas()
	added := ws.Replica(agent)
	return added
}

// DropReplica removes the agent's replica.
func (ws *WorkspaceState) DropReplica(agent string) {
	ws.Replicas = slices.DeleteFunc(ws.Replicas, func(r ReplicaState) bool {
		match := r.Agent == agent
		return match
	})
}

// LastRun returns the latest of the agent's runs here, or nil before its
// first.
func (r *ReplicaState) LastRun() *RunState {
	if len(r.Runs) == 0 {
		return nil
	}
	run := &r.Runs[len(r.Runs)-1]
	return run
}

// RunOf returns the agent's latest run here of profile ("" for a
// command's), or nil.
func (r *ReplicaState) RunOf(profile string) *RunState {
	for i := range r.Runs {
		if r.Runs[i].Profile == profile {
			run := &r.Runs[i]
			return run
		}
	}
	return nil
}

// RunAt returns the run that process pid started at started, or nil once
// a later run of its profile replaced it. A zero started matches any.
func (r *ReplicaState) RunAt(pid int, started time.Time) *RunState {
	for i := range r.Runs {
		run := &r.Runs[i]
		if run.PID == pid && (started.IsZero() || run.Started.Equal(started)) {
			return run
		}
	}
	return nil
}

// RecordRun records run as the agent's latest of its profile, and its
// latest here: one run is kept per profile.
func (r *ReplicaState) RecordRun(run RunState) {
	r.Runs = slices.DeleteFunc(r.Runs, func(old RunState) bool {
		same := old.Profile == run.Profile
		return same
	})
	r.Runs = append(r.Runs, run)
}

// CopyAt returns the replica's copy at path, or nil.
func (r *ReplicaState) CopyAt(path string) *CopyState {
	for i := range r.Copies {
		if r.Copies[i].Path == path {
			copyState := &r.Copies[i]
			return copyState
		}
	}
	return nil
}

// CopyOf returns the replica's copy of the tracked repo key, or nil.
func (r *ReplicaState) CopyOf(key string) *CopyState {
	for i := range r.Copies {
		if key != "" && r.Copies[i].Repo == key {
			copyState := &r.Copies[i]
			return copyState
		}
	}
	return nil
}

// UpsertCopy records c, replacing the replica's copy at the same path.
func (r *ReplicaState) UpsertCopy(c CopyState) {
	old := r.CopyAt(c.Path)
	if old != nil {
		*old = c
		return
	}
	r.Copies = append(r.Copies, c)
}

// DropCopy removes the replica's copy at path.
func (r *ReplicaState) DropCopy(path string) {
	r.Copies = slices.DeleteFunc(r.Copies, func(c CopyState) bool {
		match := c.Path == path
		return match
	})
}

// CopyAt returns the copy at path in a workspace's replica, or nil if it is
// no longer recorded there.
func (s *State) CopyAt(workspace, agent, path string) *CopyState {
	ws := s.Workspaces[workspace]
	if ws == nil {
		return nil
	}
	r := ws.Replica(agent)
	if r == nil {
		return nil
	}
	copyState := r.CopyAt(path)
	return copyState
}

// ErrHasCopies reports a tracked repo that workspace copies are made from:
// untracking or deleting it would leave them without their repo.
var ErrHasCopies = errors.New("workspace copies are made from it")

// CopiesOf names the workspace copies made from the tracked repo key, as
// workspace/agent, sorted.
func (s *State) CopiesOf(key string) []string {
	var out []string
	for name, ws := range s.Workspaces {
		for _, r := range ws.Replicas {
			for _, c := range r.Copies {
				if c.Repo == key && !c.Pending {
					out = append(out, name+"/"+r.Agent)
				}
			}
		}
	}
	slices.Sort(out)
	unique := slices.Compact(out)
	return unique
}

// CheckRemovable fails with ErrHasCopies, naming them, when workspace copies
// are made from the tracked repo key.
func (s *State) CheckRemovable(key string) error {
	copies := s.CopiesOf(key)
	if len(copies) > 0 {
		err := fmt.Errorf("%w (%s); remove them first with gitstead ws rm --delete, or drop the repo from their workspaces", ErrHasCopies, strings.Join(copies, ", "))
		return err
	}
	return nil
}

// RenameRepo moves the tracked repo from to key to, along with every
// workspace copy of it.
func (s *State) RenameRepo(from, to string) {
	r, ok := s.Repos[from]
	if !ok {
		return
	}
	delete(s.Repos, from)
	s.Repos[to] = r
	for _, ws := range s.Workspaces {
		for i := range ws.Replicas {
			for j := range ws.Replicas[i].Copies {
				c := &ws.Replicas[i].Copies[j]
				if c.Repo == from {
					c.Repo = to
				}
			}
		}
	}
}

// ArchiveEntry is an archive gitstead made before taking a copy or a repo
// away: a bundle of its unique work, or the whole clone, moved.
type ArchiveEntry struct {
	// ID is the archive's file name, without its extension.
	ID string `yaml:"id" json:"id"`
	// Path is the bundle, the description of an archive that only holds
	// submodules' bundles, or the archived clone's directory.
	Path string `yaml:"path" json:"path"`
	// Clone marks an archive of the whole clone, moved, rather than a bundle.
	Clone     bool      `yaml:"clone,omitempty" json:"clone,omitempty"`
	Repo      string    `yaml:"repo,omitempty" json:"repo,omitempty"`
	Workspace string    `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	Agent     string    `yaml:"agent,omitempty" json:"agent,omitempty"`
	Source    string    `yaml:"source" json:"source"` // where the deleted copy was
	Branch    string    `yaml:"branch,omitempty" json:"branch,omitempty"`
	CopyID    string    `yaml:"copy_id,omitempty" json:"copy_id,omitempty"`
	Work      string    `yaml:"work" json:"work"` // what was saved
	Created   time.Time `yaml:"created" json:"created"`
	// Uncatalogued marks an archive found in the archive directory but not
	// on record: one a run made and was interrupted before recording.
	Uncatalogued bool `yaml:"-" json:"uncatalogued,omitempty"`
}

// LeansOn reports whether an archive of a workspace copy of repo may need
// the repo's history to be restored: its bundle holds only what the repo
// lacked.
func (s *State) LeansOn(repo string) bool {
	for _, a := range s.Archives {
		if a.Repo == repo && a.Workspace != "" && !a.Clone {
			return true
		}
	}
	return false
}

// Tombstone records a workspace copy that was retired.
type Tombstone struct {
	Workspace string    `yaml:"workspace" json:"workspace"`
	Agent     string    `yaml:"agent" json:"agent"`
	Repo      string    `yaml:"repo,omitempty" json:"repo,omitempty"`
	Path      string    `yaml:"path" json:"path"`
	Branch    string    `yaml:"branch,omitempty" json:"branch,omitempty"`
	CopyID    string    `yaml:"copy_id,omitempty" json:"copy_id,omitempty"`
	PR        string    `yaml:"pr,omitempty" json:"pr,omitempty"`
	Retired   time.Time `yaml:"retired" json:"retired"`
	// Archive is the ID of the archive of its unique work; "" when it had
	// none.
	Archive string `yaml:"archive,omitempty" json:"archive,omitempty"`
}

// maxTombstones bounds the tombstones kept; the oldest go first.
const maxTombstones = 500

// Bury records retired copies' tombstones and their archives.
func (s *State) Bury(tombstones []Tombstone, archives []ArchiveEntry) {
	s.Archives = append(s.Archives, archives...)
	s.Tombstones = append(s.Tombstones, tombstones...)
	n := len(s.Tombstones) - maxTombstones
	if n > 0 {
		s.Tombstones = slices.Delete(s.Tombstones, 0, n)
	}
}

// MuxyProject is a Muxy project kept for a workspace: made for it, or found
// at its directory (launchers.muxy.sync_projects).
type MuxyProject struct {
	Workspace string `yaml:"workspace" json:"workspace"`
	ID        string `yaml:"id" json:"id"`
	Dir       string `yaml:"dir" json:"dir"`
	// Pending marks a project whose workspace is gone or moved, kept until
	// the terminals running in it end.
	Pending bool `yaml:"pending,omitempty" json:"pending,omitempty"`
}

// FleetState is what opening a fleet left that the next open needs.
type FleetState struct {
	Name     string    `yaml:"name"     json:"name"`
	Launcher string    `yaml:"launcher" json:"launcher"`
	Opened   time.Time `yaml:"opened"   json:"opened"`
	// MuxyProjects maps each workspace to the Muxy project made for it.
	MuxyProjects map[string]string `yaml:"muxy_projects,omitempty" json:"muxy_projects,omitempty"`
}

// workgroupV2 is a workgroup as state version 2 and earlier recorded it.
type workgroupV2 struct {
	Kind      string     `yaml:"kind"`
	Root      string     `yaml:"root"`
	Source    string     `yaml:"source"`
	BaseRef   string     `yaml:"base_ref"`
	Members   []memberV2 `yaml:"members"`
	Declared  bool       `yaml:"declared"`
	CreatedAt time.Time  `yaml:"created_at"`
}

type memberV2 struct {
	Name          string            `yaml:"name"`
	Path          string            `yaml:"path"`
	Branch        string            `yaml:"branch"`
	RepoURL       string            `yaml:"repo_url"`
	RepoKey       string            `yaml:"repo_key"`
	CopyID        string            `yaml:"copy_id"`
	ManagedConfig map[string]string `yaml:"managed_config"`
	BackupStatus  `yaml:",inline"`
	OffsiteStatus `yaml:",inline"`
}

// workspaceFromV2 turns a version 2 workgroup into a workspace: each member
// becomes an agent's replica holding one copy, of the tracked repo the member
// names or, for a worktree group, the tracked repo at its source.
func (s *State) workspaceFromV2(name string, wg workgroupV2) *WorkspaceState {
	ws := &WorkspaceState{
		Name: name, Dir: wg.Root, Isolation: "worktree", BaseRef: wg.BaseRef,
		Declared: wg.Declared, CreatedAt: wg.CreatedAt,
	}
	source := ""
	if wg.Kind == "clone" {
		ws.Isolation = "clone"
	} else {
		for key, r := range s.Repos {
			if wg.Source != "" && r.LocalPath == wg.Source {
				source = key
			}
		}
	}
	for _, m := range wg.Members {
		c := CopyState{
			Repo: m.RepoKey, Path: m.Path, Branch: m.Branch, CopyID: m.CopyID,
			ManagedConfig: m.ManagedConfig, BackupStatus: m.BackupStatus, OffsiteStatus: m.OffsiteStatus,
		}
		if wg.Kind == "clone" {
			c.URL = m.RepoURL
		} else if c.Repo == "" {
			c.Repo = source
		}
		ws.Replicas = append(ws.Replicas, ReplicaState{Agent: m.Name, Path: m.Path, Copies: []CopyState{c}})
	}
	return ws
}
