package cmd

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/kong"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/testenv"
)

// TestSyncMuxyProjects runs the post-command sync against a real Muxy
// server: a command that changes workspaces gets their projects synced, one
// that changes nothing calls no muxy, and sync repairs what was changed in
// Muxy by hand.
func TestSyncMuxyProjects(t *testing.T) {
	cli := testenv.Muxy(t)
	root := filepath.Dir(os.Getenv("MUXY_DIR"))
	muxy := func(args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, cli, args...).Output()
		if err != nil {
			t.Fatalf("muxy %v: %v", args, err)
		}
		trimmed := strings.TrimSpace(string(out))
		return trimmed
	}
	muxy("project", "list", "--json") // starts this profile's server
	appDir := filepath.Join(root, "app")
	err := os.Mkdir(appDir, 0o755)
	if err != nil {
		t.Fatal(err)
	}

	statePath := filepath.Join(t.TempDir(), "state.yaml")
	command := func() *Runtime {
		rt := testRuntime(t)
		rt.State, rt.Quiet = statePath, true
		s := rt.ownSession()
		s.log = slog.New(slog.DiscardHandler)
		s.cfg = &config.Config{LockTimeout: time.Second, Launchers: config.LaunchersConfig{
			Muxy: config.MuxyConfig{ProjectName: "{{.Workspace}}", Color: "none", SyncProjects: true, Command: cli},
		}}
		_, loadErr := openState(rt)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		return rt
	}
	recorded := func() []state.MuxyProject {
		t.Helper()
		st, loadErr := state.Load(statePath)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		return st.MuxyProjects
	}

	// A command creates app.
	rt := command()
	err = rt.session.st.Update(t.Context(), time.Second, func(st *state.State) error {
		st.Workspaces = map[string]*state.WorkspaceState{"app": {Name: "app", Dir: appDir}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	SyncMuxyProjects(t.Context(), rt, false)
	projects := recorded()
	if len(projects) != 1 || projects[0].Workspace != "app" || projects[0].ID == "" {
		t.Fatalf("after creating app: %+v", projects)
	}
	first := projects[0].ID

	// Deleted in Muxy by hand: a command that changes no workspace leaves it,
	// as it asks Muxy nothing; sync brings it back.
	muxy("project", "delete", first, "--yes")
	SyncMuxyProjects(t.Context(), command(), false)
	projects = recorded()
	if len(projects) != 1 || projects[0].ID != first {
		t.Fatalf("an unrelated command changed the projects: %+v", projects)
	}
	SyncMuxyProjects(t.Context(), command(), true)
	projects = recorded()
	if len(projects) != 1 || projects[0].ID == first {
		t.Fatalf("sync didn't bring app's project back: %+v", projects)
	}
	second := projects[0].ID

	// A command removes app.
	rt = command()
	err = rt.session.st.Update(t.Context(), time.Second, func(st *state.State) error {
		delete(st.Workspaces, "app")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	SyncMuxyProjects(t.Context(), rt, false)
	projects = recorded()
	if len(projects) != 0 {
		t.Errorf("after removing app: %+v", projects)
	}
	list := muxy("project", "list", "--json")
	if strings.Contains(list, second) {
		t.Errorf("app's project is still in Muxy: %s", list)
	}
}

// Muxy is asked about its projects after the commands that sync, as Kong
// names them, whatever flags they were given.
func TestSyncs(t *testing.T) {
	tests := []struct {
		args []string
		want bool
	}{
		{args: []string{"sync"}, want: true},
		{args: []string{"sync", "--force", "--repos", "acme/*"}, want: true},
		{args: []string{"bootstrap", "--no-agent"}, want: true},
		{args: []string{"status"}},
		{args: []string{"remote-sync"}},
		{args: []string{"ws", "ensure"}},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			parser, err := kong.New(&CLI{}, kong.Vars{"version": "test"})
			if err != nil {
				t.Fatal(err)
			}
			kctx, err := parser.Parse(tt.args)
			if err != nil {
				t.Fatal(err)
			}
			got := Syncs(kctx.Command())
			if got != tt.want {
				t.Errorf("Syncs(%q) = %v, want %v", kctx.Command(), got, tt.want)
			}
		})
	}
}
