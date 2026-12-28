package workspace_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// gitAt runs git in dir as if at at: the commits and reflog entries it
// writes carry that time.
func gitAt(t *testing.T, dir string, at time.Time, args ...string) {
	t.Helper()
	date := fmt.Sprintf("@%d +0000", at.Unix())
	full := append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+date, "GIT_AUTHOR_DATE="+date)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// heldWorld is a converged workspace app of one repo with agents agent-1 and
// agent-2 under isolation.
func heldWorld(t *testing.T, isolation string) *world {
	t.Helper()
	root := t.TempDir()
	w := newWorld(t, root)
	w.cfg.Repos = []config.ManualRepo{{URL: bareRemote(t, root, "app")}}
	w.cfg.Workspaces = []config.Workspace{{Name: "app", Repos: []string{"local/remotes/app"}, Isolation: isolation, Agents: 2}}
	w.converge()
	return w
}

func (w *world) updateReplica(agent string, change func(*state.ReplicaState)) {
	w.t.Helper()
	err := w.st.Update(w.t.Context(), time.Second, func(st *state.State) error {
		change(st.Workspaces["app"].Replica(agent))
		return nil
	})
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) inspect(agent string) workspace.HeldReplica {
	w.t.Helper()
	ws := w.st.Workspaces["app"]
	spec := workspace.FromState(w.cfg, w.st, ws)
	held := spec.InspectHeld(context.Background(), ws, []string{agent})
	return held[0]
}

// A replica was last active at the latest of its runs' times, its copies'
// publishing, its own reflogs' entries and its changed files' times.
func TestInspectHeldSignsOfWork(t *testing.T) {
	later := time.Now().Add(72 * time.Hour).Truncate(time.Second)
	tests := []struct {
		name   string
		signal func(w *world, copyPath string)
	}{
		{"a run ending", func(w *world, _ string) {
			w.updateReplica("agent-1", func(r *state.ReplicaState) {
				r.RecordRun(state.RunState{Command: "agent", Started: later.Add(-time.Hour), Ended: later})
			})
		}},
		{"a run waiting", func(w *world, _ string) {
			w.updateReplica("agent-1", func(r *state.ReplicaState) {
				r.RecordRun(state.RunState{Command: "agent", Started: later.Add(-time.Hour), Waiting: later})
			})
		}},
		{"a copy published", func(w *world, _ string) {
			w.updateReplica("agent-1", func(r *state.ReplicaState) {
				r.Copies[0].Published = later
			})
		}},
		{"a commit", func(w *world, copyPath string) {
			gitAt(w.t, copyPath, later, "commit", "-q", "--allow-empty", "-m", "work")
		}},
		{"a stash", func(w *world, copyPath string) {
			writeFile(w.t, filepath.Join(copyPath, "README"), "changed\n")
			gitAt(w.t, copyPath, later, "stash", "-q")
		}},
		{"a changed file", func(w *world, copyPath string) {
			readme := filepath.Join(copyPath, "README")
			writeFile(w.t, readme, "changed\n")
			err := os.Chtimes(readme, later, later)
			if err != nil {
				w.t.Fatal(err)
			}
		}},
		{"an untracked file", func(w *world, copyPath string) {
			notes := filepath.Join(copyPath, "notes.txt")
			writeFile(w.t, notes, "new\n")
			err := os.Chtimes(notes, later, later)
			if err != nil {
				w.t.Fatal(err)
			}
		}},
	}
	for _, isolation := range []string{config.IsolationWorktree, config.IsolationClone} {
		for _, tt := range tests {
			t.Run(isolation+"/"+tt.name, func(t *testing.T) {
				w := heldWorld(t, isolation)
				copyPath := w.st.Workspaces["app"].Replica("agent-1").Copies[0].Path
				before := w.inspect("agent-1")
				if before.Err != nil || before.LastActive.IsZero() || before.LastActive.After(time.Now()) {
					t.Fatalf("a replica just made: %+v, want it last active when made", before)
				}
				tt.signal(w, copyPath)
				got := w.inspect("agent-1")
				if got.Err != nil || !got.LastActive.Equal(later) {
					t.Errorf("after %s: last active %v (%v), want %v", tt.name, got.LastActive, got.Err, later)
				}
				// Another replica's work is no sign of this one's.
				other := w.inspect("agent-2")
				if !other.LastActive.Before(later) {
					t.Errorf("agent-2 last active %v, from agent-1's work", other.LastActive)
				}
			})
		}
	}
}

// Reflog entries that git gc expired leave a replica dated by its commits,
// so it doesn't go untold, and held for good, once it has been idle long.
func TestInspectHeldCommitsOutlastReflogs(t *testing.T) {
	w := heldWorld(t, config.IsolationClone)
	path := w.st.Workspaces["app"].Replica("agent-1").Copies[0].Path
	committed := time.Now().Add(-30 * 24 * time.Hour).Truncate(time.Second)
	gitAt(t, path, committed, "commit", "-q", "--allow-empty", "-m", "work")
	err := os.RemoveAll(filepath.Join(path, ".git", "logs"))
	if err != nil {
		t.Fatal(err)
	}
	got := w.inspect("agent-1")
	if got.Err != nil {
		t.Fatalf("inspected = %+v, want it dated by its commits", got)
	}
	// The base it was made at may be newer than the work: the latest counts.
	if got.LastActive.Before(committed) {
		t.Errorf("last active %v, want %v or later", got.LastActive, committed)
	}
}

// Without a reading of every copy how long a replica has been idle can't be
// told, and a claim leaves it be; one being retired is ws retire's to
// finish.
func TestInspectHeldCantTell(t *testing.T) {
	t.Run("a copy missing", func(t *testing.T) {
		w := heldWorld(t, config.IsolationClone)
		path := w.st.Workspaces["app"].Replica("agent-1").Copies[0].Path
		err := os.RemoveAll(path)
		if err != nil {
			t.Fatal(err)
		}
		got := w.inspect("agent-1")
		if got.Err == nil || !strings.Contains(got.Err.Error(), "missing") {
			t.Errorf("inspected = %+v, want its copy missing", got)
		}
	})
	t.Run("being retired", func(t *testing.T) {
		w := heldWorld(t, config.IsolationClone)
		since := time.Now().Add(-time.Hour)
		w.updateReplica("agent-1", func(r *state.ReplicaState) { r.Retiring = since })
		got := w.inspect("agent-1")
		if !got.Retiring.Equal(since) {
			t.Errorf("inspected = %+v, want it retiring since %v", got, since)
		}
	})
}

// Retiring a replica removes the linked worktrees a clone of its own has,
// wherever they are, and under worktree isolation those made inside its
// folder: those are what a claim won't reclaim it over. Its copies, and
// the repo's other worktrees, aren't among them.
func TestInspectHeldLinkedWorktrees(t *testing.T) {
	t.Run(config.IsolationClone, func(t *testing.T) {
		w := heldWorld(t, config.IsolationClone)
		path := w.st.Workspaces["app"].Replica("agent-1").Copies[0].Path
		elsewhere := filepath.Join(t.TempDir(), "scratch")
		mustGit(t, path, "worktree", "add", "-q", "-b", "scratch", elsewhere)
		got := w.inspect("agent-1")
		if got.Err != nil || len(got.Worktrees) != 1 || !samePath(got.Worktrees[0], elsewhere) {
			t.Errorf("worktrees = %v (%v), want %s", got.Worktrees, got.Err, elsewhere)
		}
		other := w.inspect("agent-2")
		if len(other.Worktrees) != 0 {
			t.Errorf("agent-2's worktrees = %v, want none", other.Worktrees)
		}
	})
	t.Run(config.IsolationWorktree, func(t *testing.T) {
		w := heldWorld(t, config.IsolationWorktree)
		ws := w.st.Workspaces["app"]
		replica := ws.Replica("agent-1")
		clone := w.st.Repos["local/remotes/app"].LocalPath
		inside := filepath.Join(replica.Path, "nested")
		mustGit(t, clone, "worktree", "add", "-q", "-b", "nested", inside)
		outside := filepath.Join(t.TempDir(), "outside")
		mustGit(t, clone, "worktree", "add", "-q", "-b", "outside", outside)
		got := w.inspect("agent-1")
		if got.Err != nil || len(got.Worktrees) != 1 || !samePath(got.Worktrees[0], inside) {
			t.Errorf("worktrees = %v (%v), want only %s", got.Worktrees, got.Err, inside)
		}
		other := w.inspect("agent-2")
		if len(other.Worktrees) != 0 {
			t.Errorf("agent-2's worktrees = %v, want none", other.Worktrees)
		}
	})
}

func samePath(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	same := errA == nil && errB == nil && ra == rb
	return same
}

// A claim may reclaim the held replicas idle for reclaim_after at least,
// longest idle first, and none whose idle time is unknown, that has a
// linked worktree or that is being retired; with reclaim_after 0, none.
func TestReclaimable(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	idle := func(agent string, d time.Duration) workspace.HeldReplica {
		h := workspace.HeldReplica{Agent: agent, LastActive: now.Add(-d)}
		return h
	}
	withWorktree := idle("agent-4", 30*day)
	withWorktree.Worktrees = []string{"/ws/app/agent-4/scratch"}
	unknown := workspace.HeldReplica{Agent: "agent-5", Err: errors.New("it shows no sign of work")}
	unreadable := idle("agent-6", 30*day)
	unreadable.Err = errors.New("listing the worktrees")
	retiring := idle("agent-7", 30*day)
	retiring.Retiring = now.Add(-day)
	held := []workspace.HeldReplica{
		idle("agent-1", 8*day), idle("agent-2", 20*day), idle("agent-3", 6*day),
		withWorktree, unknown, unreadable, retiring, idle("agent-8", 7*day),
	}
	tests := []struct {
		name  string
		after time.Duration
		want  []string
	}{
		{"past a week, longest idle first", 7 * day, []string{"agent-2", "agent-1", "agent-8"}},
		{"none idle that long", 60 * day, nil},
		{"reclaim_after 0", 0, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, h := range workspace.Reclaimable(held, tt.after, now) {
				got = append(got, h.Agent)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("Reclaimable = %v, want %v", got, tt.want)
			}
		})
	}
}

// A claim takes a held replica's lease before it reclaims it, so a run in it
// keeps it, and a run can't start in it while the claim holds it.
func TestTakeHeld(t *testing.T) {
	w := heldWorld(t, config.IsolationClone)
	spec := workspace.FromState(w.cfg, w.st, w.st.Workspaces["app"])
	run := agents.Holder{PID: os.Getpid(), Command: "agent", Started: time.Now()}
	lease, err := workspace.TakeRun(w.st.Dir(), spec, "agent-1", run)
	if err != nil {
		t.Fatal(err)
	}
	claim := agents.Holder{PID: os.Getpid(), Command: "gitstead ws run", Started: time.Now()}
	_, err = workspace.TakeHeld(spec, w.st.Dir(), "agent-1", claim)
	if !errors.Is(err, agents.ErrRunning) {
		t.Errorf("TakeHeld beside a run = %v, want ErrRunning", err)
	}
	lease.Release()

	picked, err := workspace.TakeHeld(spec, w.st.Dir(), "agent-1", claim)
	if err != nil {
		t.Fatal(err)
	}
	defer picked.Release()
	_, err = workspace.TakeRun(w.st.Dir(), spec, "agent-1", run)
	if !errors.Is(err, agents.ErrRunning) {
		t.Errorf("a run beside the claim = %v, want ErrRunning", err)
	}
}

// Of the replicas no run or claim is in, one holding nothing is free, one
// holding work says what and since when, and one being retired says so.
func TestInspectIdle(t *testing.T) {
	for _, isolation := range []string{config.IsolationWorktree, config.IsolationClone} {
		t.Run(isolation, func(t *testing.T) {
			w := heldWorld(t, isolation)
			worked := time.Now().Add(-72 * time.Hour).Truncate(time.Second)
			copyPath := w.st.Workspaces["app"].Replica("agent-2").Copies[0].Path
			gitAt(t, copyPath, worked, "commit", "-q", "--allow-empty", "-m", "work")
			ws := w.st.Workspaces["app"]
			spec := workspace.FromState(w.cfg, w.st, ws)

			idle := spec.InspectIdle(context.Background(), ws, []string{"agent-1", "agent-2", "agent-9"})

			free, held, unknown := idle[0], idle[1], idle[2]
			if !free.Free || free.Agent != "agent-1" || len(free.Holds) != 0 {
				t.Errorf("a replica just made: %+v, want it free", free)
			}
			if held.Free || held.Agent != "agent-2" || len(held.Holds) == 0 || held.Err != nil {
				t.Fatalf("a replica with a commit of its own: %+v, want it holding work", held)
			}
			if !strings.Contains(strings.Join(held.Holds, "; "), "commit") {
				t.Errorf("what it holds: %v, want its commit", held.Holds)
			}
			if held.LastActive.IsZero() {
				t.Errorf("a replica holding work: last active unknown: %+v", held)
			}
			if unknown.Free || unknown.Err == nil {
				t.Errorf("a replica that isn't recorded: %+v, want an error", unknown)
			}

			retiring := time.Now().Truncate(time.Second)
			w.updateReplica("agent-1", func(r *state.ReplicaState) {
				r.Retiring = retiring
			})
			ws = w.st.Workspaces["app"]

			idle = spec.InspectIdle(context.Background(), ws, []string{"agent-1"})

			if idle[0].Free || !idle[0].Retiring.Equal(retiring) {
				t.Errorf("a replica being retired: %+v, want it neither free nor reclaimable", idle[0])
			}
		})
	}
}

func TestReclaimableAt(t *testing.T) {
	last := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour
	held := workspace.HeldReplica{Agent: "agent-1", LastActive: last}
	withWorktree := held
	withWorktree.Worktrees = []string{"/ws/app/agent-1/scratch"}
	tests := []struct {
		name  string
		held  workspace.HeldReplica
		after time.Duration
		want  time.Time
		can   bool
	}{
		{"idle for reclaim_after", held, week, last.Add(week), true},
		{"reclaim_after 0", held, 0, time.Time{}, false},
		{"a linked worktree depends on it", withWorktree, week, time.Time{}, false},
		{"last active unknown", workspace.HeldReplica{Agent: "agent-1"}, week, time.Time{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			at, can := tt.held.ReclaimableAt(tt.after)
			if can != tt.can || !at.Equal(tt.want) {
				t.Errorf("ReclaimableAt = %v, %v; want %v, %v", at, can, tt.want, tt.can)
			}
		})
	}
}
