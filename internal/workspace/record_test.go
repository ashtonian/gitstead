package workspace_test

import (
	"os"
	"path/filepath"
	"testing"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// What recording a retirement leaves of workspace app, whose agents a and b
// had one copy each.
func TestRecordRetired(t *testing.T) {
	tests := []struct {
		name      string
		isolation string
		removed   []string // agents whose copy was removed
		left      []string
		forget    bool
		want      []string // agents still recorded; nil for no workspace
	}{
		{name: "an agent without copies goes", isolation: config.IsolationClone, removed: []string{"a"}, want: []string{"b"}},
		{name: "an emptied workspace stays", isolation: config.IsolationClone, removed: []string{"a", "b"}, want: []string{}},
		{name: "an emptied workspace is forgotten when asked", isolation: config.IsolationClone, removed: []string{"a", "b"}, forget: true},
		{name: "one with an agent is not", isolation: config.IsolationClone, removed: []string{"a"}, forget: true, want: []string{"b"}},
		{name: "copies of a shared folder leave its agents", isolation: config.IsolationShared, removed: []string{"a"}, want: []string{"a", "b"}},
		{name: "a shared folder is forgotten when asked", isolation: config.IsolationShared, forget: true},
		{name: "an agent leaves a shared folder", isolation: config.IsolationShared, left: []string{"a"}, want: []string{"b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			st, err := state.Load(filepath.Join(root, "state.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			ws := &state.WorkspaceState{Name: "app", Isolation: tt.isolation}
			for _, agent := range []string{"a", "b"} {
				path := filepath.Join(root, "app", agent, "copy")
				ws.Replicas = append(ws.Replicas, state.ReplicaState{Agent: agent, Path: path, Copies: []state.CopyState{{Path: path}}})
				lease := agents.LeasePath(st.Dir(), "app", agent)
				writeLease(t, lease)
				err = os.MkdirAll(filepath.Dir(path), 0o755)
				if err != nil {
					t.Fatal(err)
				}
			}
			st.Workspaces["app"] = ws
			retired := map[string]workspace.Retired{}
			for _, agent := range tt.removed {
				gone := workspace.Located{Workspace: "app", Agent: agent, Copy: workspace.Copy{Path: ws.Replica(agent).Path}}
				tomb := state.Tombstone{Workspace: "app", Agent: agent, Path: gone.Path}
				retired[agent] = workspace.Retired{Removed: []workspace.Located{gone}, Tombstones: []state.Tombstone{tomb}}
			}
			retirement := workspace.Retirement{Workspace: "app", Copies: retired, Left: tt.left, Forget: tt.forget}

			record, tidy := workspace.RecordRetired(st, []string{root}, retirement)
			err = record(st)
			if err != nil {
				t.Fatal(err)
			}
			tidy()

			recorded := st.Workspaces["app"]
			if (recorded == nil) != (tt.want == nil) {
				t.Fatalf("recorded %+v, want agents %v", recorded, tt.want)
			}
			var still []string
			if recorded != nil {
				for _, r := range recorded.Replicas {
					still = append(still, r.Agent)
				}
			}
			if len(still) != len(tt.want) {
				t.Errorf("agents still recorded = %v, want %v", still, tt.want)
			}
			if len(st.Tombstones) != len(tt.removed) {
				t.Errorf("tombstones = %+v, want one for each of %v", st.Tombstones, tt.removed)
			}
			for _, agent := range tt.removed {
				folder := filepath.Join(root, "app", agent)
				if onDisk(folder) {
					t.Errorf("%s's emptied folder is still there", agent)
				}
			}
			gone := append(append([]string{}, tt.removed...), tt.left...)
			for _, agent := range gone {
				kept := recorded != nil && recorded.Replica(agent) != nil
				held := onDisk(agents.LeasePath(st.Dir(), "app", agent))
				if held != kept {
					t.Errorf("%s: lease there = %v, still recorded = %v", agent, held, kept)
				}
			}
		})
	}
}

// A plan's action must find its workspace; a command has nothing left to do.
func TestRecordRetired_NoLongerRecorded(t *testing.T) {
	st, err := state.Load(filepath.Join(t.TempDir(), "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, mustExist := range []bool{false, true} {
		record, tidy := workspace.RecordRetired(st, nil, workspace.Retirement{Workspace: "app", MustExist: mustExist})

		err = record(st)

		tidy()
		if (err != nil) != mustExist {
			t.Errorf("MustExist %v: %v", mustExist, err)
		}
	}
}

func onDisk(path string) bool {
	_, err := os.Stat(path)
	there := err == nil
	return there
}

// writeLease leaves the lease file of a run that has ended at path.
func writeLease(t *testing.T, path string) {
	t.Helper()
	lease, err := agents.Acquire(path, agents.Holder{PID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	if !onDisk(path) {
		t.Fatalf("no lease file at %s once released", path)
	}
}
