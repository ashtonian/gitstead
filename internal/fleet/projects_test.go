package fleet

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ashtonian/gitstead/internal/launch"
	"github.com/ashtonian/gitstead/internal/state"
)

func TestProjectPlan(t *testing.T) {
	root := t.TempDir()
	here := filepath.Join(root, "app")
	err := os.Mkdir(here, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	unmounted := filepath.Join(root, "unmounted", "lib")
	st := &state.State{
		Workspaces: map[string]*state.WorkspaceState{
			"app": {Name: "app", Dir: here},
			"lib": {Name: "lib", Dir: unmounted},
		},
		MuxyProjects: []state.MuxyProject{
			{Workspace: "app", ID: "p1", Dir: here},
			{Workspace: "lib", ID: "p2", Dir: unmounted},
			{Workspace: "gone", ID: "p3", Dir: filepath.Join(root, "gone")},
		},
	}

	want, active, held := projectPlan(st)
	wantWant := []launch.ProjectWant{{Workspace: "app", Dir: here}}
	if !slices.Equal(want, wantWant) {
		t.Errorf("want = %+v, want %+v", want, wantWant)
	}
	wantActive := []state.MuxyProject{st.MuxyProjects[0], st.MuxyProjects[2]}
	if !slices.Equal(active, wantActive) {
		t.Errorf("active = %+v, want %+v", active, wantActive)
	}
	// lib's drive isn't mounted: its project is neither replaced nor removed.
	wantHeld := []state.MuxyProject{st.MuxyProjects[1]}
	if !slices.Equal(held, wantHeld) {
		t.Errorf("held = %+v, want %+v", held, wantHeld)
	}
}
