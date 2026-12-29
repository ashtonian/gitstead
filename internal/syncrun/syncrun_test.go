package syncrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/archives"
	"github.com/ashtonian/gitstead/internal/claims"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/inventory"
	"github.com/ashtonian/gitstead/internal/mirror"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/requests"
	"github.com/ashtonian/gitstead/internal/retirement"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/testenv"
	"github.com/ashtonian/gitstead/internal/workspace"
)

func TestMain(m *testing.M) {
	os.Exit(testenv.Main(m))
}

// machine syncs the repos app and lib, added by hand. It hears what a sync
// reports.
type machine struct {
	*Service
	changes *converge.Planner
	root    string
	clock   time.Time
	heard   []string
}

// newMachine returns a machine whose config has the further lines.
func newMachine(t *testing.T, lines ...string) *machine {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data")) // mirrors go under it
	m := &machine{root: root, clock: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	for _, name := range []string{"app", "lib"} {
		seed := filepath.Join(root, "seeds", name)
		mustGit(t, root, "init", "-q", "--bare", "-b", "main", m.remote(name))
		mustGit(t, root, "init", "-q", "-b", "main", seed)
		mustGit(t, seed, "commit", "-q", "--allow-empty", "-m", "first")
		mustGit(t, seed, "push", "-q", m.remote(name), "main")
	}
	m.reopen(t, append(lines, "repos: [{url: "+m.remote("app")+"}, {url: "+m.remote("lib")+"}]")...)
	return m
}

// reopen writes the config again, with the lines given, and builds the
// service from it and the recorded state, as the next command would.
func (m *machine) reopen(t *testing.T, lines ...string) {
	t.Helper()
	settings := []string{
		"base_dir: " + filepath.Join(m.root, "repos"),
		"lock_timeout: 200ms",
		"sync: {retries: 0}",
		"backup: {archive_dir: " + filepath.Join(m.root, "archive") + "}",
		"workspace_defaults: {root: " + filepath.Join(m.root, "ws") + ", isolation: clone}",
	}
	settings = append(settings, lines...)
	path := filepath.Join(m.root, "config.yaml")
	write(t, path, strings.Join(settings, "\n")+"\n")
	file := config.NewFile(path)
	cfg, err := file.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	st := m.recorded(t)
	now := func() time.Time { return m.clock }
	log := slog.New(slog.DiscardHandler)
	journal := oplog.NewJournal(m.journalPath(), true, log, now)
	update := func(ctx context.Context, change func(*state.State) error) error {
		updateErr := st.Update(ctx, cfg.LockTimeout, change)
		return updateErr
	}
	keep := cfg.KeepDirs(st.Dir())
	hooks := hook.Runner{LogDir: filepath.Join(m.root, "hooks"), Now: now}
	repos := reconcile.NewPlanner(hooks, reconcile.Timeouts{}, keep)
	planner := workspace.NewPlanner(repos, st, update, workspace.PlannerOptions{
		KeepDirs: keep, ArchiveDir: cfg.Backup.ArchiveDir, IgnoredFor: cfg.IgnoredFor, Now: now,
	})
	m.changes = converge.NewPlanner(cfg, st, update, planner, journal)
	workspaces := converge.NewWorkspaces(cfg, file, st, m.changes, hooks, journal, now)
	copied := copies.New(cfg, st, journal, log, now)
	archived := archives.New(cfg, st, journal, log, now)
	retired := retirement.New(cfg, st, copied, journal, log, now)
	m.Service = New(
		cfg, st,
		inventory.New(cfg, file, st, repos, m.changes, archived, hooks, journal, now), copied, archived,
		claims.New(cfg, file, st, copied, m.changes, workspaces, retired, journal, m.root, now),
		requests.New(cfg, st, journal, now), mirror.New(cfg, st, journal, now),
		hooks, journal, log, now,
	)
}

// workspaceOf declares the workspace w of clones of lib, with that many agents
// and room for two.
func workspaceOf(agents int) string {
	line := fmt.Sprintf("workspaces: [{name: w, repos: [local/remotes/lib], agents: %d, max_agents: 2, shrink_after: 1h}]", agents)
	return line
}

// apply makes everything config declares, as `gitstead apply` does.
func (m *machine) apply(t *testing.T) {
	t.Helper()
	planned, err := m.changes.Everything(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	applied := m.changes.Apply(t.Context(), planned, plan.All)
	if len(applied.Errors()) > 0 {
		t.Fatal(applied.Errors())
	}
}

func (m *machine) remote(name string) string {
	path := filepath.Join(m.root, "remotes", name+".git")
	return path
}

func (m *machine) journalPath() string {
	path := filepath.Join(m.root, "events.jsonl")
	return path
}

// recorded is the state as it is on disk.
func (m *machine) recorded(t *testing.T) *state.State {
	t.Helper()
	st, err := state.Load(filepath.Join(m.root, "state", "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// journaled are the details of the syncs in the journal.
func (m *machine) journaled(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(m.journalPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var details []string
	for line := range strings.Lines(string(data)) {
		var event oplog.Event
		err = json.Unmarshal([]byte(line), &event)
		if err != nil {
			t.Fatal(err)
		}
		if event.Action == "sync" {
			details = append(details, event.Detail)
		}
	}
	return details
}

// sync runs a sync that must not end early.
func (m *machine) sync(t *testing.T, opts Options) Report {
	t.Helper()
	m.heard = nil
	done, err := m.Run(t.Context(), opts, m)
	if err != nil {
		t.Fatal(err)
	}
	return done
}

func (m *machine) Discovering() { m.heard = append(m.heard, "discovering") }

func (m *machine) Applied(applied converge.Applied) {
	m.heard = append(m.heard, fmt.Sprintf("applied %d", len(applied.Results)))
}

func (m *machine) Retired(spec *workspace.Spec, _ workspace.Retired) {
	m.heard = append(m.heard, "retired from "+spec.Name)
}

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	identity := []string{"-c", "user.name=Test", "-c", "user.email=test@test.com"}
	err := os.MkdirAll(dir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	_, err = gitops.Git(t.Context(), dir, append(identity, args...)...)
	if err != nil {
		t.Fatalf("git %v in %s: %v", args, dir, err)
	}
}

func write(t *testing.T, path, text string) {
	t.Helper()
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(path, []byte(text), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// notified puts a stand-in for the desktop's notifier on PATH and returns
// what reads the notifications it was given.
func notified(t *testing.T) func() string {
	t.Helper()
	bin := t.TempDir()
	sent := filepath.Join(bin, "sent")
	for _, name := range []string{"osascript", "notify-send"} {
		script := "#!/bin/sh\necho \"$*\" >> '" + sent + "'\n"
		err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700)
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	read := func() string {
		data, err := os.ReadFile(sent)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		text := string(data)
		return text
	}
	return read
}

func TestRun(t *testing.T) {
	m := newMachine(t, "mirror: {enabled: true}")

	done := m.sync(t, Options{})

	if len(done.Failures) > 0 || len(done.Copies) != 2 {
		t.Fatalf("done = %+v, want app and lib synced", done)
	}
	if !slices.Equal(m.heard, []string{"discovering", "applied 2"}) {
		t.Errorf("heard %q, want both clones made after discovering", m.heard)
	}
	if done.Counts.Mirrored != 2 || done.Archives == nil {
		t.Errorf("mirrored %d, archives %+v; want 2 mirrors, and retention looked at", done.Counts.Mirrored, done.Archives)
	}
	if !m.recorded(t).LastSync.Equal(m.clock) {
		t.Errorf("last sync recorded as %v, want %v", m.recorded(t).LastSync, m.clock)
	}
	journaled := m.journaled(t)
	if len(journaled) != 1 || !strings.Contains(journaled[0], "mirrored=2 failed=0") {
		t.Errorf("journal = %q, want this sync", journaled)
	}

	// All of it is recent now, but for what force does again.
	done = m.sync(t, Options{NoDiscovery: true})
	if done.Counts.Fetched != 0 || done.Counts.SkippedRecent != 2 || done.Counts.Mirrored != 0 || slices.Contains(m.heard, "discovering") {
		t.Errorf("at once again: %+v, heard %q; want both skipped and no discovery", done.Counts, m.heard)
	}
	done = m.sync(t, Options{Force: true, Selection: reconcile.Selection{Repos: "*/app"}})
	if done.Counts.Fetched != 1 || done.Counts.Mirrored != 1 {
		t.Errorf("forced for app: %+v, want it alone fetched and mirrored", done.Counts)
	}
	done = m.sync(t, Options{Force: true, NoFetch: true})
	if done.Counts.Fetched != 0 || done.Counts.Mirrored != 0 || done.Mirrors != nil {
		t.Errorf("without fetching: %+v, want no fetch and no mirror", done.Counts)
	}
}

// What a sync does to each copy is summed up: work backed up, upkeep done, and
// a copy git holds a lock in, which is skipped without a failure.
func TestRun_Counts(t *testing.T) {
	m := newMachine(t)
	m.sync(t, Options{NoMaintain: true})
	app := m.recorded(t).Repos["local/remotes/app"].LocalPath
	lib := m.recorded(t).Repos["local/remotes/lib"].LocalPath
	write(t, filepath.Join(app, "work.txt"), "unsaved\n")
	m.clock = m.clock.AddDate(0, 1, 0)
	lock := filepath.Join(lib, ".git", "index.lock")
	write(t, lock, "")
	err := os.Chtimes(lock, m.clock, m.clock) // one much older is taken for left behind
	if err != nil {
		t.Fatal(err)
	}

	done := m.sync(t, Options{Force: true})

	if done.Counts.BackedUp != 1 || done.Counts.SkippedLocked != 1 || done.Counts.Fetched != 1 || done.Counts.Maintained != 1 {
		t.Errorf("counts = %+v, want app fetched, backed up and maintained, and lib skipped", done.Counts)
	}
	if len(done.Failures) > 0 {
		t.Errorf("failures = %+v, want none", done.Failures)
	}
}

// whileRunning looks at the machine once a sync is under way.
type whileRunning struct {
	*machine
	look func()
}

func (w whileRunning) Applied(applied converge.Applied) {
	w.look()
	w.machine.Applied(applied)
}

// Syncs don't overlap, and one that finds another running changes nothing.
func TestRun_AlreadyRunning(t *testing.T) {
	m := newMachine(t)
	release, err := m.recorded(t).RunLock(t.Context(), "sync")
	if err != nil {
		t.Fatal(err)
	}

	done := m.sync(t, Options{})

	if !done.AlreadyRunning || len(m.heard) > 0 || len(m.recorded(t).Repos) > 0 || len(m.journaled(t)) > 0 {
		t.Errorf("done = %+v, heard %q; want nothing done", done, m.heard)
	}
	release()
	var second Report
	inside := whileRunning{machine: m, look: func() {
		var secondErr error
		second, secondErr = m.Run(t.Context(), Options{}, m)
		if secondErr != nil {
			t.Error(secondErr)
		}
	}}
	done, err = m.Run(t.Context(), Options{}, inside)
	if err != nil || done.AlreadyRunning || len(done.Copies) != 2 {
		t.Errorf("after the other ended: %+v, %v; want a sync", done, err)
	}
	if !second.AlreadyRunning {
		t.Errorf("a second sync during it did %+v, want nothing", second)
	}
	// A sync that ended let go of the lock.
	release, err = m.recorded(t).RunLock(t.Context(), "sync")
	if err != nil {
		t.Fatal(err)
	}
	release()
}

// Notifications are off as a whole, whichever of them config asks for, or one
// kind at a time.
func TestRun_NotNotified(t *testing.T) {
	for _, tt := range []struct{ name, notify string }{
		{name: "none", notify: "notify: {enabled: false, on_completion: true}"},
		{name: "not of errors", notify: "notify: {enabled: true, on_error: false}"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sent := notified(t)
			m := newMachine(t, tt.notify)
			m.sync(t, Options{})
			err := os.RemoveAll(m.remote("app"))
			if err != nil {
				t.Fatal(err)
			}

			done := m.sync(t, Options{Force: true})

			if len(done.Failures) != 1 || sent() != "" {
				t.Errorf("failures %+v, notified %q; want app's failure and nothing sent", done.Failures, sent())
			}
		})
	}
}

func TestRun_BadSelection(t *testing.T) {
	m := newMachine(t)
	_, err := m.Run(t.Context(), Options{Selection: reconcile.Selection{Set: "nope"}}, m)
	if err == nil || len(m.heard) > 0 || len(m.recorded(t).Repos) > 0 {
		t.Errorf("err = %v, heard %q; want it refused before anything is done", err, m.heard)
	}
}

// A sync that can't record what it did ends there: nothing tells of it.
func TestRun_NotRecorded(t *testing.T) {
	sent := notified(t)
	m := newMachine(t, "notify: {enabled: true, on_completion: true}")
	m.sync(t, Options{})
	announced := sent()
	if !strings.Contains(announced, "0 failed") || strings.Contains(announced, "errors") {
		t.Fatalf("notified %q, want the sync's completion", announced)
	}
	other := m.recorded(t)
	err := other.Lock(t.Context(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer other.ReleaseLock()

	_, err = m.Run(t.Context(), Options{Force: true}, m)

	if err == nil || !strings.HasPrefix(err.Error(), "recording the sync: ") {
		t.Errorf("err = %v, want that the sync isn't recorded", err)
	}
	if len(m.journaled(t)) != 1 || sent() != announced {
		t.Errorf("journal %q, notified %q; want the first sync alone", m.journaled(t), sent())
	}
}

// What fails for one repo leaves the others synced. The copies' failures come
// last, and they alone name the tracked repo that state counts them for.
func TestRun_Failures(t *testing.T) {
	sent := notified(t)
	m := newMachine(t, "notify: {enabled: true}", "mirror: {enabled: true}")
	m.sync(t, Options{})
	err := os.RemoveAll(m.remote("app"))
	if err != nil {
		t.Fatal(err)
	}

	done := m.sync(t, Options{Force: true})

	const app = "local/remotes/app"
	if len(done.Failures) != 2 || done.Counts.Fetched != 1 || done.Counts.Mirrored != 1 {
		t.Fatalf("done = %+v, want lib synced and app's fetch and mirror failed", done)
	}
	first, last := done.Failures[0], done.Failures[1]
	if first.Target != app || !strings.HasPrefix(first.Err.Error(), "mirror: ") || first.Tracked != "" {
		t.Errorf("first failure = %+v, want app's mirror", first)
	}
	if last.Tracked != app || !strings.HasPrefix(last.Err.Error(), "git fetch ") {
		t.Errorf("last failure = %+v, want app's fetch, counted for it", last)
	}
	if len(done.Errors()) != 2 || done.Attempted() <= 2 {
		t.Errorf("%d errors of %d tried, want 2 of more", len(done.Errors()), done.Attempted())
	}
	if m.recorded(t).Repos[app].FailedRuns != 1 {
		t.Errorf("app is recorded with %d failed runs, want 1", m.recorded(t).Repos[app].FailedRuns)
	}
	if !strings.Contains(sent(), "gitstead sync errors") || !strings.Contains(sent(), app) || strings.Contains(sent(), "sync done") {
		t.Errorf("notified %q, want the errors alone, naming app", sent())
	}
}

// A repo that can't be cloned is the changes' failure, which the sync counts
// but doesn't list among its own.
func TestRun_ChangeFails(t *testing.T) {
	m := newMachine(t)
	err := os.RemoveAll(m.remote("app"))
	if err != nil {
		t.Fatal(err)
	}

	done := m.sync(t, Options{NoFetch: true, NoBackup: true, NoMaintain: true})

	if len(done.Errors()) != 1 || len(done.Failures) != 0 {
		t.Errorf("errors %v, failures %+v; want app's clone failed", done.Errors(), done.Failures)
	}
	if done.Attempted() != 3 {
		t.Errorf("attempted %d, want both clones and the stale cleanup", done.Attempted())
	}
}

// Archives past their retention go; one that can't be deleted is a failure
// under its own name.
func TestRun_PrunesArchives(t *testing.T) {
	m := newMachine(t)
	stray := filepath.Join(m.root, "archive", "stray")
	write(t, filepath.Join(stray, "file"), "not an archive\n")
	err := m.st.Update(t.Context(), time.Minute, func(st *state.State) error {
		old := m.clock.AddDate(-1, 0, 0)
		st.Archives = append(st.Archives,
			state.ArchiveEntry{ID: "gone", Path: filepath.Join(m.root, "archive", "gone.bundle"), Created: old},
			state.ArchiveEntry{ID: "stray", Path: stray, Clone: true, Created: old},
			state.ArchiveEntry{ID: "recent", Path: filepath.Join(m.root, "archive", "recent.bundle"), Created: m.clock.Add(-time.Hour)})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	done := m.sync(t, Options{NoFetch: true})

	if len(done.Archives.Deleted) != 1 || done.Archives.Deleted[0].ID != "gone" {
		t.Errorf("deleted %+v, want gone alone", done.Archives.Deleted)
	}
	if len(done.Failures) != 1 || done.Failures[0].Target != "stray" || !strings.HasPrefix(done.Failures[0].Err.Error(), "pruning archive: ") {
		t.Errorf("failures = %+v, want stray's", done.Failures)
	}
	if !strings.Contains(m.journaled(t)[0], "archives_pruned=1") {
		t.Errorf("journal = %q, want the pruned archive counted", m.journaled(t))
	}
}

// Shrinking waits for the fetch: a vacant replica made past agents goes once
// it has been idle for shrink_after, never in a sync that doesn't fetch.
func TestRun_Shrinks(t *testing.T) {
	m := newMachine(t, workspaceOf(2))
	m.apply(t)
	replica := filepath.Join(m.root, "ws", "w", "agent-2")
	mustGit(t, replica, "reflog", "expire", "--expire=all", "--all")
	m.reopen(t, "repos: [{url: "+m.remote("lib")+"}]", workspaceOf(1))
	m.clock = m.clock.AddDate(50, 0, 0)

	done := m.sync(t, Options{NoFetch: true})
	if len(done.RetiredReplicas) > 0 {
		t.Errorf("without fetching it retired %q", done.RetiredReplicas)
	}
	err := os.Rename(m.remote("lib"), m.remote("away"))
	if err != nil {
		t.Fatal(err)
	}
	done = m.sync(t, Options{})
	kept := done.Failures[0]
	if kept.Target != "w/agent-2" || !strings.HasPrefix(kept.Err.Error(), "retiring the idle replica: ") {
		t.Errorf("with no remote to ask: %+v, want why agent-2 stays", done.Failures)
	}
	err = os.Rename(m.remote("away"), m.remote("lib"))
	if err != nil {
		t.Fatal(err)
	}
	done = m.sync(t, Options{})
	if !slices.Equal(done.RetiredReplicas, []string{"w/agent-2"}) || len(done.Failures) > 0 {
		t.Errorf("retired %q, failures %+v; want agent-2 gone", done.RetiredReplicas, done.Failures)
	}
	_, err = os.Stat(replica)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("agent-2's folder: %v, want it gone", err)
	}
}

// A request its forge can't be asked about is reported, and no failure of the
// sync; one that doesn't fetch asks nothing.
func TestRun_ReadsRequests(t *testing.T) {
	m := newMachine(t, workspaceOf(1))
	m.apply(t)
	const url = "https://github.com/acme/lib/pull/1"
	err := m.st.Update(t.Context(), time.Minute, func(st *state.State) error {
		st.Repos["local/remotes/lib"].Host = "github.com"
		st.Workspaces["w"].Replicas[0].Copies[0].PR = url
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	err = os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\nexit 1\n"), 0o700)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	done := m.sync(t, Options{NoDiscovery: true, NoFetch: true})
	if len(done.Requests) != 0 {
		t.Errorf("without fetching it read %+v", done.Requests)
	}
	done = m.sync(t, Options{NoDiscovery: true})
	if len(done.Requests) != 1 || done.Requests[0].URL != url || done.Requests[0].Err == nil || len(done.Failures) > 0 {
		t.Errorf("requests %+v, failures %+v; want it unread and no failure", done.Requests, done.Failures)
	}
}

// forge serves a Gitea where the organization acme has the machine's remotes
// named in repos, which the caller may change; it finds none while *broken.
// It returns the config that looks there.
func (m *machine) forge(t *testing.T, repos *[]string, broken *bool) []string {
	t.Helper()
	reply := func(w http.ResponseWriter, doc any) {
		w.Header().Set("Content-Type", "application/json")
		err := json.NewEncoder(w).Encode(doc)
		if err != nil {
			t.Error(err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/version":
			reply(w, map[string]string{"version": "1.22.0"})
		case *broken || r.URL.Path != "/api/v1/orgs/acme/repos":
			http.Error(w, "{}", http.StatusNotFound)
		case r.URL.Query().Get("page") != "1":
			reply(w, []any{})
		default:
			found := []map[string]any{}
			for i, name := range *repos {
				found = append(found, map[string]any{
					"id": i + 1, "name": name, "full_name": "acme/" + name, "owner": map[string]any{"login": "acme"},
					"clone_url": m.remote(name), "ssh_url": m.remote(name), "default_branch": "main",
				})
			}
			reply(w, found)
		}
	}))
	t.Cleanup(server.Close)
	settings := []string{
		fmt.Sprintf("providers: [{name: forge, type: gitea, url: %q, token: t}]", server.URL),
		"discovery: [{name: acme, provider: forge, org: acme}]",
	}
	return settings
}

// A repo its rule no longer finds is stale, which a sync notifies of once;
// while a rule fails, nothing is judged.
func TestRun_Stale(t *testing.T) {
	sent := notified(t)
	m := newMachine(t)
	found, broken := []string{"app", "lib"}, false
	settings := append(m.forge(t, &found, &broken), "notify: {enabled: true}")
	m.reopen(t, settings...)
	done := m.sync(t, Options{})
	if len(done.Copies) != 2 || !done.Stale.Judged || done.Stale.NewlyStale != 0 {
		t.Fatalf("done = %+v, want both found repos synced", done)
	}

	found, broken = found[:1], true
	done = m.sync(t, Options{})
	if done.Stale.Judged || !done.Stale.RuleFailed {
		t.Errorf("with a failing rule: %+v, want nothing judged", done.Stale)
	}
	broken = false
	done = m.sync(t, Options{})
	if !done.Stale.Judged || done.Stale.NewlyStale != 1 || len(done.Failures) > 0 {
		t.Errorf("stale = %+v, failures %+v; want lib found gone", done.Stale, done.Failures)
	}
	m.sync(t, Options{})
	if strings.Count(sent(), "gone upstream") != 1 {
		t.Errorf("notified %q, want the stale repo once", sent())
	}

	found = nil
	settings[len(settings)-1] = "notify: {enabled: true, on_stale: false}"
	m.reopen(t, settings...)
	done = m.sync(t, Options{})
	if done.Stale.NewlyStale != 1 || strings.Count(sent(), "gone upstream") != 1 {
		t.Errorf("stale = %+v, notified %q; want app found gone and no word of it", done.Stale, sent())
	}
}

// A stale repo's clone stays while the work in it can't be archived, and the
// sync says why.
func TestRun_KeepsStaleWork(t *testing.T) {
	m := newMachine(t)
	found, broken := []string{"app", "lib"}, false
	settings := append(m.forge(t, &found, &broken), "cleanup: {policy: remove_and_delete, grace_period: 0s}")
	m.reopen(t, settings...)
	m.sync(t, Options{})
	var key, clone string
	for k, repo := range m.recorded(t).Repos {
		if repo.Name == "lib" {
			key, clone = k, repo.LocalPath
		}
	}
	write(t, filepath.Join(clone, "work.txt"), "unsaved\n")
	write(t, filepath.Join(m.root, "archive"), "in the way of the archives\n")
	found = found[:1]
	// Found gone by one sync, it is due for cleanup in the next.
	m.sync(t, Options{NoBackup: true})
	m.clock = m.clock.Add(time.Minute)

	done := m.sync(t, Options{NoBackup: true})

	if len(done.Failures) != 1 || done.Failures[0].Target != key || !strings.HasPrefix(done.Failures[0].Err.Error(), "stale cleanup kept its files: ") {
		t.Errorf("failures = %+v, want lib's clone kept", done.Failures)
	}
	_, err := os.Stat(filepath.Join(clone, "work.txt"))
	if err != nil {
		t.Errorf("the work in lib: %v", err)
	}
}

// Hook logs of checkouts nothing records go after a while; a recorded one's
// stays however old it is.
func TestRun_PrunesHookLogs(t *testing.T) {
	m := newMachine(t)
	m.sync(t, Options{})
	kept := filepath.Join(m.root, "hooks", "local_remotes_app.post_clone.log")
	orphan := filepath.Join(m.root, "hooks", "gone.post_clone.log")
	recent := filepath.Join(m.root, "hooks", "recent.post_clone.log")
	for path, age := range map[string]time.Duration{kept: 2, orphan: 2, recent: 0} {
		write(t, path, "log\n")
		at := m.clock.Add(-age * hook.OrphanRetention)
		err := os.Chtimes(path, at, at)
		if err != nil {
			t.Fatal(err)
		}
	}

	m.sync(t, Options{})

	for path, want := range map[string]bool{kept: true, orphan: false, recent: true} {
		_, err := os.Stat(path)
		if (err == nil) != want {
			t.Errorf("%s is there: %v, want %v", filepath.Base(path), err == nil, want)
		}
	}
}
