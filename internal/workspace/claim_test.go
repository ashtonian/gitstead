package workspace_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/workspace"
)

func isVacant(t *testing.T, spec *workspace.Spec, agent string) bool {
	t.Helper()
	vacant, err := workspace.Vacant(context.Background(), spec, agent)
	if err != nil {
		t.Fatal(err)
	}
	return vacant
}

// A replica is handed on only when starting it afresh orphans nothing.
// Under worktree isolation a commit only the agent branch reaches isn't
// work removal would lose -- the branch stays in the repo -- but resetting
// the branch would, so Pick passes the replica over.
func TestPickPassesOverABranchOnlyItsAgentHas(t *testing.T) {
	for _, isolation := range []string{config.IsolationWorktree, config.IsolationClone} {
		t.Run(isolation, func(t *testing.T) {
			root := t.TempDir()
			remote := bareRemote(t, root, "app")
			w := newWorld(t, root)
			w.cfg.Repos = []config.ManualRepo{{URL: remote}}
			w.cfg.Workspaces = []config.Workspace{{
				Name: "app", Repos: []string{"local/remotes/app"}, Isolation: isolation, Agents: 1, MaxAgents: 2,
			}}
			w.converge()
			ws := w.st.Workspaces["app"]
			a1 := ws.Replica("agent-1").Path
			writeFile(t, filepath.Join(a1, "work.txt"), "unpushed\n")
			mustGit(t, a1, "add", ".")
			mustGit(t, a1, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "unpushed work")

			ctx := context.Background()
			spec := workspace.FromState(w.cfg, w.st, ws)
			if isVacant(t, spec, "agent-1") {
				t.Error("agent-1, with a commit only its branch has, counts as vacant")
			}
			picked, err := workspace.Pick(ctx, spec, ws, w.st.Dir(), agents.Holder{PID: os.Getpid(), Started: time.Now()}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer picked.Release()
			if picked.Agent != "agent-2" || !picked.New {
				t.Errorf("Pick = %s (new %v); want a new agent-2, agent-1 passed over", picked.Agent, picked.New)
			}

			// With agent-2 taken, the refusal says what holds agent-1, and that
			// a fetch may free it: a remote may have its commit by now.
			_, err = workspace.Pick(ctx, spec, ws, w.st.Dir(), agents.Holder{PID: os.Getpid(), Started: time.Now()}, nil, nil)
			var none *workspace.NoneFreeError
			if !errors.As(err, &none) {
				t.Fatalf("Pick with agent-2 taken = %v; want it to refuse", err)
			}
			if !slices.Equal(none.Freeable, []string{"agent-1"}) {
				t.Errorf("Freeable = %v; want agent-1, which commits alone hold", none.Freeable)
			}
			holds := strings.Join(none.Holds["agent-1"], "; ")
			if !strings.Contains(holds, "commit") {
				t.Errorf("agent-1 holds %q; want its commit named", holds)
			}
			// A draft holds it whatever a fetch shows.
			writeFile(t, filepath.Join(a1, "draft.txt"), "draft\n")
			_, err = workspace.Pick(ctx, spec, ws, w.st.Dir(), agents.Holder{PID: os.Getpid(), Started: time.Now()}, nil, nil)
			if !errors.As(err, &none) || len(none.Freeable) != 0 {
				t.Errorf("Pick with a draft in agent-1 = %v (freeable %v); want it held, with no fetch to free it", err, none.Freeable)
			}
			holds = strings.Join(none.Holds["agent-1"], "; ")
			if !strings.Contains(holds, "untracked file") {
				t.Errorf("agent-1 holds %q; want its draft named", holds)
			}
			err = os.Remove(filepath.Join(a1, "draft.txt"))
			if err != nil {
				t.Fatal(err)
			}
			// A pass after a fetch takes what no fetch frees from the pass before,
			// without looking again: agent-1 still holds its draft, as it said.
			withDraft := none
			_, err = workspace.Pick(ctx, spec, ws, w.st.Dir(), agents.Holder{PID: os.Getpid(), Started: time.Now()}, nil, withDraft)
			if !errors.As(err, &none) || !slices.Contains(none.Unfinished, "agent-1") || len(none.Freeable) != 0 {
				t.Errorf("Pick after the pass with the draft = %v (freeable %v); want agent-1 held as that pass found it", err, none.Freeable)
			}
			carried := strings.Join(none.Holds["agent-1"], "; ")
			if carried != holds {
				t.Errorf("agent-1 carried over holding %q; want %q, what the pass before found", carried, holds)
			}

			// Pushed, the commit is safe elsewhere and agent-1 can be handed on.
			mustGit(t, a1, "push", "-q", "origin", "HEAD:refs/heads/kept")
			mustGit(t, a1, "fetch", "-q", "origin")
			if !isVacant(t, spec, "agent-1") {
				t.Error("agent-1, whose commit a remote has, isn't vacant")
			}
		})
	}
}

// A pull request merged by squash, its branch then deleted, leaves the
// agent's commits on no remote though their work is on main. Such a replica
// is free: claimed once no untouched one is, it starts afresh, the old
// commits archived.
func TestPickTakesAReplicaWhoseWorkLanded(t *testing.T) {
	for _, isolation := range []string{config.IsolationWorktree, config.IsolationClone} {
		t.Run(isolation, func(t *testing.T) {
			root := t.TempDir()
			remote := bareRemote(t, root, "app")
			w := newWorld(t, root)
			w.cfg.Repos = []config.ManualRepo{{URL: remote}}
			w.cfg.Workspaces = []config.Workspace{{
				Name: "app", Repos: []string{"local/remotes/app"}, Isolation: isolation, Agents: 2, MaxAgents: 2,
			}}
			w.converge()
			ws := w.st.Workspaces["app"]
			a1 := ws.Replica("agent-1").Path
			commit := func(dir, file, message string) {
				t.Helper()
				writeFile(t, filepath.Join(dir, file), message+"\n")
				mustGit(t, dir, "add", ".")
				mustGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", message)
			}
			commit(a1, "one.txt", "first half")
			commit(a1, "two.txt", "second half")
			work := mustGit(t, a1, "rev-parse", "HEAD")
			mustGit(t, a1, "push", "-q", "origin", "HEAD:refs/heads/feature")

			ctx := context.Background()
			spec := workspace.FromState(w.cfg, w.st, ws)
			pick := func() (*workspace.Picked, error) {
				picked, err := workspace.Pick(ctx, spec, ws, w.st.Dir(), agents.Holder{PID: os.Getpid(), Started: time.Now()}, nil, nil)
				return picked, err
			}

			forge := filepath.Join(root, "forge")
			mustGit(t, root, "clone", "-q", remote, forge)
			commit(forge, "other.txt", "someone else's")
			mustGit(t, forge, "merge", "-q", "--squash", "origin/feature")
			mustGit(t, forge, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "both halves (#1)")
			mustGit(t, forge, "push", "-q", "origin", "HEAD:main", ":refs/heads/feature")
			mustGit(t, a1, "fetch", "-q", "--prune", "origin")
			if !isVacant(t, spec, "agent-1") {
				t.Fatal("agent-1, whose work was squashed onto main, isn't vacant")
			}

			untouched, err := pick()
			if err != nil {
				t.Fatal(err)
			}
			defer untouched.Release()
			if untouched.Agent != "agent-2" {
				t.Errorf("Pick = %s; want agent-2, which holds nothing, before agent-1", untouched.Agent)
			}

			// Work of any other kind still holds the replica.
			writeFile(t, filepath.Join(a1, "draft.txt"), "draft\n")
			_, err = pick()
			var none *workspace.NoneFreeError
			if !errors.As(err, &none) || len(none.Unfinished) != 1 || none.Unfinished[0] != "agent-1" {
				t.Fatalf("Pick with a draft in agent-1 = %v; want it to hold unfinished work", err)
			}
			if len(none.Freeable) != 0 {
				t.Errorf("a fetch is said to free %v; agent-1 holds a draft", none.Freeable)
			}
			err = os.Remove(filepath.Join(a1, "draft.txt"))
			if err != nil {
				t.Fatal(err)
			}

			mustGit(t, a1, "tag", "kept")
			picked, err := pick()
			if err != nil {
				t.Fatal(err)
			}
			defer picked.Release()
			if picked.Agent != "agent-1" || picked.New {
				t.Fatalf("Pick = %s (new %v); want agent-1 as it is", picked.Agent, picked.New)
			}
			archives, err := spec.StartAfresh(ctx, ws, "agent-1", t.TempDir(), true, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			// The tag keeps the commits here: nothing is dropped.
			if len(archives) != 0 {
				t.Errorf("archived %v, which the tag keeps", archives)
			}
			head := mustGit(t, a1, "rev-parse", "HEAD")
			main := mustGit(t, a1, "rev-parse", "origin/main")
			if head != main {
				t.Errorf("agent-1 starts at %s, not main's %s", head, main)
			}
			branch := mustGit(t, a1, "symbolic-ref", "--short", "HEAD")
			before := mustGit(t, a1, "rev-parse", branch+"@{1}")
			if before != work {
				t.Errorf("%s's reflog has %s before the fresh start, not the agent's %s", branch, before, work)
			}
			if !isVacant(t, spec, "agent-1") {
				t.Error("started afresh, agent-1 is held by the tag its last agent left on the landed work")
			}

			// Without the tag, only the archive has them.
			mustGit(t, a1, "tag", "-d", "kept")
			mustGit(t, a1, "reset", "-q", "--hard", work)
			archives, err = spec.StartAfresh(ctx, ws, "agent-1", t.TempDir(), true, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			if len(archives) != 1 || archives[0].Agent != "agent-1" || archives[0].Workspace != "app" || archives[0].ID == "" {
				t.Fatalf("archives = %+v, want agent-1's commits in one", archives)
			}
			heads := mustGit(t, a1, "bundle", "list-heads", archives[0].Path)
			if !strings.Contains(heads, work) {
				t.Errorf("the archive has %q, not the agent's commit %s", heads, work)
			}
		})
	}
}

// Interrupted, a claim fails as that: what it couldn't look at isn't reported
// as holding work, and no replica is made.
func TestPickInterrupted(t *testing.T) {
	root := t.TempDir()
	remote := bareRemote(t, root, "app")
	w := newWorld(t, root)
	w.cfg.Repos = []config.ManualRepo{{URL: remote}}
	w.cfg.Workspaces = []config.Workspace{{
		Name: "app", Repos: []string{"local/remotes/app"}, Isolation: config.IsolationClone, Agents: 1, MaxAgents: 2,
	}}
	w.converge()
	ws := w.st.Workspaces["app"]
	spec := workspace.FromState(w.cfg, w.st, ws)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	picked, err := workspace.Pick(ctx, spec, ws, w.st.Dir(), agents.Holder{PID: os.Getpid(), Started: time.Now()}, nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Pick = %+v, %v; want it canceled", picked, err)
	}
	_, err = workspace.Vacant(ctx, spec, "agent-1")
	if err == nil {
		t.Error("Vacant answered without looking")
	}
}

// A copy made from a repo with a tag on no branch, as a release cut from a
// deleted branch leaves, starts with that tag and is free all the same.
func TestPickTakesAReplicaWithTheReposTags(t *testing.T) {
	for _, isolation := range []string{config.IsolationWorktree, config.IsolationClone} {
		t.Run(isolation, func(t *testing.T) {
			root := t.TempDir()
			remote := bareRemote(t, root, "app")
			forge := filepath.Join(root, "forge")
			mustGit(t, root, "clone", "-q", remote, forge)
			mustGit(t, forge, "switch", "-q", "--detach")
			writeFile(t, filepath.Join(forge, "release.txt"), "v1\n")
			mustGit(t, forge, "add", ".")
			mustGit(t, forge, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "v1")
			mustGit(t, forge, "tag", "v1")
			mustGit(t, forge, "push", "-q", "origin", "v1")
			w := newWorld(t, root)
			w.cfg.Repos = []config.ManualRepo{{URL: remote}}
			w.cfg.Workspaces = []config.Workspace{{
				Name: "app", Repos: []string{"local/remotes/app"}, Isolation: isolation, Agents: 1, MaxAgents: 1,
			}}
			w.converge()
			ws := w.st.Workspaces["app"]
			spec := workspace.FromState(w.cfg, w.st, ws)
			a1 := ws.Replica("agent-1").Path
			mustGit(t, a1, "rev-parse", "--verify", "refs/tags/v1")

			holder := agents.Holder{PID: os.Getpid(), Started: time.Now()}
			picked, err := workspace.Pick(context.Background(), spec, ws, w.st.Dir(), holder, nil, nil)
			if err != nil {
				t.Fatalf("agent-1, holding only the repo's own tag, isn't free: %v", err)
			}
			picked.Release()
		})
	}
}
