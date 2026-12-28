package cmd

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

	"charm.land/huh/v2"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// fullWorld is workspace app of three replicas, made by sync and ws ensure
// as they make one, max_agents three, each replica holding work its agent
// left: agent-1 two days ago, agent-2 five, agent-3 one. reclaim_after is 0,
// so no claim reclaims one on its own.
type fullWorld struct {
	rt     *Runtime
	config string
	root   string
	now    time.Time
	// asked records what each question put to the picker offered.
	asked [][]string
}

func newFullWorld(t *testing.T) *fullWorld {
	t.Helper()
	tmp := t.TempDir()
	w := &fullWorld{
		config: filepath.Join(tmp, "config.yaml"),
		root:   filepath.Join(tmp, "workspaces", "app"),
		now:    time.Now().Truncate(time.Second),
	}
	remote := filepath.Join(tmp, "remotes", "app.git")
	forge := filepath.Join(tmp, "forge")
	runGit(t, tmp, "init", "-q", "--bare", "-b", "main", remote)
	runGit(t, tmp, "clone", "-q", remote, forge)
	commitIn(t, forge, w.now.Add(-30*24*time.Hour), "README.md")
	runGit(t, forge, "push", "-q", "origin", "HEAD:main")
	cfg := fmt.Sprintf(`base_dir: %s
agents:
  - name: sh
    command: "true"
backup:
  archive_dir: %s
workspace_defaults:
  root: %s
  isolation: clone
  max_agents: 3 # the seats
  reclaim_after: 0s
repos:
  - url: %s
workspaces:
  - name: app
    repos: [local/remotes/app]
    agents: 3
`, filepath.Join(tmp, "repos"), filepath.Join(tmp, "archive"), filepath.Dir(w.root), remote)
	err := os.WriteFile(w.config, []byte(cfg), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time {
		return w.now
	}
	w.rt = testRuntime(t)
	w.rt.Config, w.rt.State = w.config, filepath.Join(tmp, "state.yaml")
	w.rt.Quiet, w.rt.Now = true, clock
	err = (&SyncCmd{NoBackup: true, NoMaintain: true}).Run(t.Context(), w.rt)
	if err != nil {
		t.Fatal(err)
	}
	err = (&WSEnsureCmd{}).Run(t.Context(), w.rt)
	if err != nil {
		t.Fatal(err)
	}
	for agent, daysAgo := range map[string]int{"agent-1": 2, "agent-2": 5, "agent-3": 1} {
		at := w.now.Add(-time.Duration(daysAgo) * 24 * time.Hour)
		w.leaveWork(t, agent, at)
	}
	return w
}

// leaveWork leaves agent's replica as an agent that stopped at at would: a
// commit and an untracked file of that time, and nothing newer in its
// reflogs.
func (w *fullWorld) leaveWork(t *testing.T, agent string, at time.Time) {
	t.Helper()
	replica := filepath.Join(w.root, agent)
	commitIn(t, replica, at, "work-"+agent+".txt")
	runGit(t, replica, "reflog", "expire", "--expire=all", "--all")
	w.touch(t, agent, "notes.txt", at)
}

// touch writes file in agent's replica, changed at at.
func (w *fullWorld) touch(t *testing.T, agent, file string, at time.Time) {
	t.Helper()
	path := filepath.Join(w.root, agent, file)
	err := os.WriteFile(path, []byte(file), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Chtimes(path, at, at)
	if err != nil {
		t.Fatal(err)
	}
}

// answer has the picker answer each question with the option the next of
// choose picks from what it offers, recording what each offered.
func (w *fullWorld) answer(t *testing.T, choose ...func(options []string) (int, error)) {
	t.Helper()
	w.rt.Pick = func(_ context.Context, _, _ string, options []string) (int, error) {
		w.asked = append(w.asked, options)
		n := len(w.asked)
		if n > len(choose) {
			t.Fatalf("asked %d times, with %v; want %d", n, options, len(choose))
		}
		i, err := choose[n-1](options)
		return i, err
	}
}

// claim claims a replica of app as ws run does, for this process.
func (w *fullWorld) claim(t *testing.T) (*workspace.Picked, error) {
	t.Helper()
	cfg, err := w.rt.LoadConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	st, err := w.rt.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	holder := agents.Holder{PID: os.Getpid(), Profile: "sh", Started: time.Now()}
	picked, _, err := claimOrAsk(t.Context(), w.rt, cfg, st, "app", holder)
	if picked != nil {
		t.Cleanup(picked.Release)
	}
	return picked, err
}

// exists reports whether file is in agent's replica.
func (w *fullWorld) exists(t *testing.T, agent, file string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(w.root, agent, file))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	found := err == nil
	return found
}

// option picks the one option starting with prefix.
func option(prefix string) func([]string) (int, error) {
	pick := func(options []string) (int, error) {
		i := slices.IndexFunc(options, func(o string) bool {
			starts := strings.HasPrefix(o, prefix)
			return starts
		})
		if i < 0 {
			err := fmt.Errorf("no option %q among %q", prefix, options)
			return 0, err
		}
		return i, nil
	}
	return pick
}

// With every replica holding work and no room for another, ws run asks:
// each held replica to reclaim, longest idle first, then raising
// max_agents, then quitting.
func TestClaimOrAskOffersTheWaysOut(t *testing.T) {
	w := newFullWorld(t)
	w.answer(t, option("Quit"))
	_, err := w.claim(t)
	var none *workspace.NoneFreeError
	if !errors.As(err, &none) {
		t.Fatalf("claim after quitting = %v; want the refusal", err)
	}
	offered := w.asked[0]
	want := []string{"Reclaim agent-2, last active 5d ago", "Reclaim agent-1, last active 2d ago", "Reclaim agent-3, last active 24h ago", "Raise max_agents to 4", "Quit"}
	if len(offered) != len(want) {
		t.Fatalf("offered %q; want %d options", offered, len(want))
	}
	for i, prefix := range want {
		if !strings.HasPrefix(offered[i], prefix) {
			t.Errorf("option %d = %q; want it to start %q", i, offered[i], prefix)
		}
	}
	if !strings.Contains(offered[0], "1 unpushed commit") {
		t.Errorf("option %q doesn't say what agent-2 holds", offered[0])
	}
	if !strings.Contains(offered[3], "workspace_defaults.max_agents") || !strings.Contains(offered[3], "every workspace without its own") {
		t.Errorf("option %q doesn't say where max_agents is raised, and that every workspace takes it", offered[3])
	}
	for _, agent := range []string{"agent-1", "agent-2", "agent-3"} {
		if !w.exists(t, agent, "notes.txt") {
			t.Errorf("%s lost its work when the claim was quit", agent)
		}
	}
}

// Reclaiming the replica chosen archives its work and starts it afresh at
// its base; the others keep theirs.
func TestClaimOrAskReclaimsTheReplicaChosen(t *testing.T) {
	w := newFullWorld(t)
	w.answer(t, option("Reclaim agent-1"))
	picked, err := w.claim(t)
	if err != nil {
		t.Fatal(err)
	}
	if picked.Agent != "agent-1" {
		t.Errorf("claimed %s; want agent-1, the one chosen", picked.Agent)
	}
	if w.exists(t, "agent-1", "notes.txt") || w.exists(t, "agent-1", "work-agent-1.txt") {
		t.Error("agent-1 still holds its last agent's work")
	}
	for _, agent := range []string{"agent-2", "agent-3"} {
		if !w.exists(t, agent, "notes.txt") {
			t.Errorf("%s lost its work, though agent-1 was chosen", agent)
		}
	}
	archives, err := os.ReadDir(filepath.Join(filepath.Dir(w.config), "archive"))
	if err != nil || len(archives) == 0 {
		t.Errorf("agent-1's work wasn't archived: %v %v", archives, err)
	}
}

// A replica that showed work after it was listed isn't reclaimed: the
// claim asks again.
func TestClaimOrAskKeepsAReplicaBusySinceListed(t *testing.T) {
	w := newFullWorld(t)
	busy := func(options []string) (int, error) {
		w.touch(t, "agent-2", "draft.txt", w.now)
		i, err := option("Reclaim agent-2")(options)
		return i, err
	}
	w.answer(t, busy, option("Quit"))
	_, err := w.claim(t)
	var none *workspace.NoneFreeError
	if !errors.As(err, &none) {
		t.Fatalf("claim = %v; want it to ask again and refuse on quitting", err)
	}
	if len(w.asked) != 2 {
		t.Errorf("asked %d times; want twice", len(w.asked))
	}
	if !w.exists(t, "agent-2", "draft.txt") || !w.exists(t, "agent-2", "notes.txt") {
		t.Error("agent-2 was reclaimed, though it showed work after it was listed")
	}
}

// Raising max_agents writes the setting where config has it, keeping the
// file's comments, and claims a new replica.
func TestClaimOrAskRaisesMaxAgents(t *testing.T) {
	w := newFullWorld(t)
	w.answer(t, option("Raise max_agents"))
	picked, err := w.claim(t)
	if err != nil {
		t.Fatal(err)
	}
	if picked.Agent != "agent-4" || !picked.New {
		t.Errorf("claimed %s (new %v); want a new agent-4", picked.Agent, picked.New)
	}
	data, err := os.ReadFile(w.config)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "  max_agents: 4 # the seats\n") {
		t.Errorf("config after the raise:\n%s", data)
	}
	for _, agent := range []string{"agent-1", "agent-2", "agent-3"} {
		if !w.exists(t, agent, "notes.txt") {
			t.Errorf("%s lost its work, though max_agents was raised", agent)
		}
	}
}

// Leaving the question unanswered refuses as a claim with no one to ask
// does.
func TestClaimOrAskAborted(t *testing.T) {
	w := newFullWorld(t)
	aborted := func([]string) (int, error) {
		return 0, huh.ErrUserAborted
	}
	w.answer(t, aborted)
	_, err := w.claim(t)
	var none *workspace.NoneFreeError
	if !errors.As(err, &none) {
		t.Fatalf("claim = %v; want the refusal", err)
	}
}

// runGit runs git in dir, failing the test on error.
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	full := append([]string{"-C", dir}, args...)
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(full, " "), err, out)
	}
}

// commitIn commits file, written in dir, dated at.
func commitIn(t *testing.T, dir string, at time.Time, file string) {
	t.Helper()
	err := os.WriteFile(filepath.Join(dir, file), []byte(file), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", file)
	date := fmt.Sprintf("@%d +0000", at.Unix())
	cmd := exec.Command("git", "-C", dir, "-c", "user.name=test", "-c", "user.email=test@test.local", "commit", "-q", "-m", file)
	cmd.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+date, "GIT_AUTHOR_DATE="+date)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git commit in %s: %v\n%s", dir, err, out)
	}
}
