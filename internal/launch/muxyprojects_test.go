package launch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/testenv"
)

func TestProjectsInStep(t *testing.T) {
	app := ProjectWant{Workspace: "app", Dir: "/ws/app"}
	appProject := state.MuxyProject{Workspace: "app", ID: "p1", Dir: "/ws/app"}
	tests := []struct {
		name string
		want []ProjectWant
		have []state.MuxyProject
		in   bool
	}{
		{name: "nothing wanted, nothing kept", in: true},
		{name: "a workspace without a project", want: []ProjectWant{app}},
		{name: "each workspace with its project", want: []ProjectWant{app}, have: []state.MuxyProject{appProject}, in: true},
		{name: "a moved workspace", want: []ProjectWant{{Workspace: "app", Dir: "/new/app"}}, have: []state.MuxyProject{appProject}},
		{name: "a project whose workspace is gone", have: []state.MuxyProject{appProject}},
		{name: "a pending project waits for sync", have: []state.MuxyProject{{Workspace: "gone", ID: "p2", Dir: "/ws/gone", Pending: true}}, in: true},
		{name: "a pending project doesn't count as kept", want: []ProjectWant{app}, have: []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app", Pending: true}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ProjectsInStep(tt.want, tt.have)
			if got != tt.in {
				t.Errorf("ProjectsInStep = %t, want %t", got, tt.in)
			}
		})
	}
}

func TestMuxy_SyncProjects(t *testing.T) {
	app := ProjectWant{Workspace: "app", Dir: "/ws/app"}
	lib := ProjectWant{Workspace: "lib", Dir: "/ws/lib"}
	tests := []struct {
		name string
		fake fakeMuxy
		want []ProjectWant
		have []state.MuxyProject
		// kept is what SyncProjects returns to record; changes are its
		// changes as "action workspace", plus "(again)" on a repeat.
		kept    []state.MuxyProject
		changes []string
		// calls must each be made, and never must not be.
		calls []string
		never []string
	}{
		{
			name:    "a new workspace gets a project, colored",
			want:    []ProjectWant{app},
			kept:    []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app"}},
			changes: []string{"added app"},
			calls:   []string{"project add /ws/app --name app --reuse --json", "project set-color p1 #4F8EF7"},
		},
		{
			name:    "the project already at a workspace's directory is recorded, not recolored",
			fake:    fakeMuxy{projects: map[string]string{"/ws/app": "p7"}},
			want:    []ProjectWant{app},
			kept:    []state.MuxyProject{{Workspace: "app", ID: "p7", Dir: "/ws/app"}},
			changes: []string{"found app"},
			never:   []string{"project set-color"},
		},
		{
			name:  "a workspace in step only reads",
			fake:  fakeMuxy{projects: map[string]string{"/ws/app": "p1"}},
			want:  []ProjectWant{app},
			have:  []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app"}},
			kept:  []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app"}},
			never: []string{"project add", "project delete"},
		},
		{
			name:    "a project deleted in Muxy by hand comes back",
			want:    []ProjectWant{app},
			have:    []state.MuxyProject{{Workspace: "app", ID: "p9", Dir: "/ws/app"}},
			kept:    []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app"}},
			changes: []string{"added app", "released app"},
			never:   []string{"project delete"},
		},
		{
			name:    "a moved workspace gets a project where it is now, and the old one goes",
			fake:    fakeMuxy{projects: map[string]string{"/old/app": "p1"}},
			want:    []ProjectWant{app},
			have:    []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/old/app"}},
			kept:    []state.MuxyProject{{Workspace: "app", ID: "p2", Dir: "/ws/app"}},
			changes: []string{"added app", "removed app"},
			calls:   []string{"project delete p1 --yes"},
		},
		{
			name:    "a renamed workspace takes over its project",
			fake:    fakeMuxy{projects: map[string]string{"/ws/app": "p1"}},
			want:    []ProjectWant{{Workspace: "service", Dir: "/ws/app"}},
			have:    []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app"}},
			kept:    []state.MuxyProject{{Workspace: "service", ID: "p1", Dir: "/ws/app"}},
			changes: []string{"found service"},
			never:   []string{"project delete"},
		},
		{
			name:    "a project with terminals stays, pending",
			fake:    fakeMuxy{projects: map[string]string{"/ws/app": "p1"}, terminals: map[string]int{"p1": 2}},
			have:    []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app"}},
			kept:    []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app", Pending: true}},
			changes: []string{"kept app"},
			never:   []string{"project delete"},
		},
		{
			name:    "a pending project that still has terminals isn't reported again",
			fake:    fakeMuxy{projects: map[string]string{"/ws/app": "p1"}, terminals: map[string]int{"p1": 1}},
			have:    []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app", Pending: true}},
			kept:    []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app", Pending: true}},
			changes: []string{"kept app (again)"},
			never:   []string{"project delete"},
		},
		{
			name:    "a pending project goes once its terminals end",
			fake:    fakeMuxy{projects: map[string]string{"/ws/app": "p1"}},
			have:    []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app", Pending: true}},
			changes: []string{"removed app"},
			calls:   []string{"project delete p1 --yes"},
		},
		{
			name:  "a workspace back at its pending project's directory takes it back",
			fake:  fakeMuxy{projects: map[string]string{"/ws/app": "p1"}, terminals: map[string]int{"p1": 1}},
			want:  []ProjectWant{app},
			have:  []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app", Pending: true}},
			kept:  []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app"}},
			never: []string{"project add", "project delete"},
		},
		{
			name:    "a project other projects hang off stays",
			fake:    fakeMuxy{projects: map[string]string{"/ws/app": "p1", "/ws/app-wt": "p2"}, parents: map[string]string{"p2": "p1"}},
			have:    []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app"}},
			kept:    []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app", Pending: true}},
			changes: []string{"kept app"},
			never:   []string{"project delete"},
		},
		{
			name:    "Muxy's home project is released, never deleted",
			fake:    fakeMuxy{projects: map[string]string{"/home": "h"}, home: "h"},
			have:    []state.MuxyProject{{Workspace: "home", ID: "h", Dir: "/home"}},
			changes: []string{"released home"},
			never:   []string{"project delete"},
		},
		{
			name:    "a failed removal stays pending for the next sync",
			fake:    fakeMuxy{projects: map[string]string{"/ws/app": "p1"}, failing: []string{"project delete p1"}},
			have:    []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app"}},
			kept:    []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app", Pending: true}},
			changes: []string{"failed app"},
		},
		{
			name:    "a failed add is reported and the other workspaces go on",
			fake:    fakeMuxy{failing: []string{"project add /ws/app"}},
			want:    []ProjectWant{app, lib},
			kept:    []state.MuxyProject{{Workspace: "lib", ID: "p1", Dir: "/ws/lib"}},
			changes: []string{"failed app", "added lib"},
		},
		{
			name:    "a failed color keeps the project",
			fake:    fakeMuxy{failing: []string{"project set-color"}},
			want:    []ProjectWant{app},
			kept:    []state.MuxyProject{{Workspace: "app", ID: "p1", Dir: "/ws/app"}},
			changes: []string{"failed app"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := tt.fake
			if fake.projects == nil {
				fake.projects = map[string]string{}
			}
			m := &Muxy{Opts: launchers().Muxy, cli: fake.cli}
			m.Opts.SyncProjects = true

			kept, changes, err := m.SyncProjects(context.Background(), tt.want, tt.have)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(kept, tt.kept) {
				t.Errorf("kept = %+v, want %+v", kept, tt.kept)
			}
			var got []string
			for _, ch := range changes {
				line := string(ch.Action) + " " + ch.Workspace
				if ch.Repeat {
					line += " (again)"
				}
				got = append(got, line)
			}
			if !slices.Equal(got, tt.changes) {
				t.Errorf("changes = %q, want %q", got, tt.changes)
			}
			for _, call := range tt.calls {
				made := fake.find(call)
				if len(made) != 1 {
					t.Errorf("%q made %d times; calls: %v", call, len(made), fake.calls)
				}
			}
			for _, call := range tt.never {
				made := fake.find(call)
				if len(made) != 0 {
					t.Errorf("%q made; calls: %v", call, fake.calls)
				}
			}
			hosted := fake.find("--host")
			if len(hosted) != 0 {
				t.Errorf("SyncProjects went to another host: %v", hosted)
			}
		})
	}
}

func TestMuxy_OpenLeavesPruningToSyncProjects(t *testing.T) {
	tests := []struct {
		name   string
		host   string
		prunes bool
	}{
		{name: "on this machine, sync_projects removes projects with their workspaces"},
		{name: "on another host, the fleet still prunes", host: "me@buildbox", prunes: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeMuxy{projects: map[string]string{}}
			var out bytes.Buffer
			m := &Muxy{Opts: launchers().Muxy, cli: fake.cli, Env: Env{Stdout: &out}, Recorded: map[string]string{"other": "p9"}}
			m.Opts.Host, m.Opts.PruneProjects, m.Opts.SyncProjects = tt.host, true, true

			err := m.Open(context.Background(), testPlan())
			if err != nil {
				t.Fatal(err)
			}
			pruned := fake.find("project delete p9 --yes")
			if len(pruned) == 1 != tt.prunes {
				t.Errorf("pruned = %v, want %t", pruned, tt.prunes)
			}
		})
	}
}

func TestMuxy_SyncProjectsWithoutAServerStartsNone(t *testing.T) {
	fake := &fakeMuxy{projects: map[string]string{}, down: true}
	m := &Muxy{Opts: launchers().Muxy, cli: fake.cli}

	_, _, err := m.SyncProjects(context.Background(), []ProjectWant{{Workspace: "app", Dir: "/ws/app"}}, nil)
	if !errors.Is(err, ErrNoMuxyServer) {
		t.Fatalf("err = %v, want ErrNoMuxyServer", err)
	}
	if len(fake.calls) != 1 {
		t.Errorf("calls after server status: %v", fake.calls)
	}
}

// TestMuxy_SyncProjectsAgainstMuxy runs a workspace's project through its
// life against a real Muxy server: made, kept while a terminal runs in it
// after its workspace goes, then removed.
func TestMuxy_SyncProjectsAgainstMuxy(t *testing.T) {
	cli := testenv.Muxy(t)
	root := filepath.Dir(os.Getenv("MUXY_DIR"))
	app := ProjectWant{Workspace: "app", Dir: filepath.Join(root, "app")}
	lib := ProjectWant{Workspace: "lib", Dir: filepath.Join(root, "lib")}
	for _, w := range []ProjectWant{app, lib} {
		err := os.Mkdir(w.Dir, 0o755)
		if err != nil {
			t.Fatal(err)
		}
	}
	m := &Muxy{Opts: launchers().Muxy, Env: ProcessEnv(os.Getenv, strings.NewReader(""), io.Discard, io.Discard, nil)}
	m.Opts.Command, m.Opts.Color, m.Opts.SyncProjects = cli, "none", true
	ctx := t.Context()
	muxy := func(args ...string) []byte {
		t.Helper()
		out, err := m.run(ctx, "", args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	_, _, err := m.SyncProjects(ctx, []ProjectWant{app}, nil)
	if !errors.Is(err, ErrNoMuxyServer) {
		t.Fatalf("with no server: err = %v, want ErrNoMuxyServer", err)
	}
	_, err = m.run(ctx, "", "server", "status", "--json")
	if err == nil {
		t.Fatal("SyncProjects started a server")
	}

	muxy("project", "list", "--json") // starts this profile's server
	kept, changes, err := m.SyncProjects(ctx, []ProjectWant{app, lib}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 2 || len(changes) != 2 || changes[0].Action != ProjectAdded || changes[1].Action != ProjectAdded {
		t.Fatalf("first sync: kept %+v, changes %+v", kept, changes)
	}
	appID := kept[0].ID

	// app goes while a terminal runs in its project.
	out := muxy("session", "create", appID, "--", "/bin/sleep", "300")
	session := strings.TrimSpace(string(out))
	kept, changes, err = m.SyncProjects(ctx, []ProjectWant{lib}, kept)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Action != ProjectKept || !kept[0].Pending || kept[0].ID != appID {
		t.Fatalf("with a terminal: kept %+v, changes %+v", kept, changes)
	}

	muxy("session", "end", session, "--yes")
	muxy("session", "wait", session, "--exit", "--timeout-ms", "10000")
	kept, changes, err = m.SyncProjects(ctx, []ProjectWant{lib}, kept)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Action != ProjectRemoved || len(kept) != 1 || kept[0].Workspace != "lib" {
		t.Fatalf("after the terminal ended: kept %+v, changes %+v", kept, changes)
	}
	var projects []muxyProject
	out = muxy("project", "list", "--json")
	err = json.Unmarshal(out, &projects)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range projects {
		if p.ID == appID {
			t.Errorf("app's project is still in Muxy: %+v", p)
		}
	}
}
