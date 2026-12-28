package e2e

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// landWorld is a workspace of one agent with a copy of each of some repos
// hosted on Forgejo, which it publishes to and whose requests it lands.
type landWorld struct {
	env   *testEnv
	token string
	agent string // the agent's replica
}

// landed is a copy as ws land --json has it, and requested as ws status --json
// does.
type landed struct {
	Path, PR, Result, Error string
	Request                 requestStatus
}

type requested struct {
	Path, PR string
	Request  requestStatus
}

type requestStatus struct {
	State, Checks, Review   string
	Conflict, Queued, Draft bool
}

func newLandWorld(t *testing.T, repos ...string) *landWorld {
	t.Helper()
	env := setupTestEnv(t)
	w := &landWorld{env: env, token: env.createToken(t)}
	root := filepath.Join(t.TempDir(), "workspaces")
	w.agent = filepath.Join(root, "ws", "agent-1")
	cfg := fmt.Sprintf(`base_dir: %s
clone_protocol: https
sync: {min_fetch_interval: 0s}
providers:
  - {name: forgejo, type: forgejo, url: %q, token: %s}
workspace_defaults: {root: %s}
repos:
`, env.baseDir, env.httpURL, w.token, root)
	var keys []string
	for _, repo := range repos {
		env.createRepo(t, w.token, repo, false)
		cfg += fmt.Sprintf("  - url: http://localhost:3000/%s/%s.git\n", env.username, repo)
		keys = append(keys, "localhost/"+env.username+"/"+repo)
	}
	cfg += fmt.Sprintf("workspaces:\n  - {name: ws, repos: [%s], agents: 1}\n", strings.Join(keys, ", "))
	err := os.WriteFile(env.configFile, []byte(cfg), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	// The container names itself by its internal URL; git is told where that
	// is mapped to, and as whom to push there.
	at, err := url.Parse(strings.TrimSuffix(env.httpURL, "/") + "/")
	if err != nil {
		t.Fatal(err)
	}
	at.User = url.UserPassword(env.username, env.password)
	env.extraEnv = []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=url." + at.String() + ".insteadOf",
		"GIT_CONFIG_VALUE_0=http://localhost:3000/",
	}
	w.run(t, "sync")
	w.run(t, "ws", "ensure")
	return w
}

func (w *landWorld) run(t *testing.T, args ...string) string {
	t.Helper()
	out, code := w.env.run(t, args...)
	if code != 0 {
		t.Fatalf("%v exit %d:\n%s", args, code, out)
	}
	return out
}

// commit writes text to a file of the agent's copy of repo and commits it.
func (w *landWorld) commit(t *testing.T, repo, file, text string) {
	t.Helper()
	dir := w.copyOf(t, repo)
	err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	gitCmd(t, dir, "add", ".")
	gitCmd(t, dir, "-c", "user.name=e2e", "-c", "user.email=e2e@test.local", "commit", "-qm", "change "+file)
}

// copyOf is the agent's copy of repo: its replica when it is the only one.
func (w *landWorld) copyOf(t *testing.T, repo string) string {
	t.Helper()
	dir := filepath.Join(w.agent, repo)
	if gitOK(filepath.Join(dir, ".git")) {
		return dir
	}
	return w.agent
}

// call makes an API call on repo, which must succeed, and decodes its answer
// into v unless that is nil.
func (w *landWorld) call(t *testing.T, method, repo, path string, body, v any) {
	t.Helper()
	resp := w.env.api(t, method, "/api/v1/repos/"+w.env.username+"/"+repo+path, body, w.token)
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("%s %s%s: status %d", method, repo, path, resp.StatusCode)
	}
	if v == nil {
		return
	}
	err := json.NewDecoder(resp.Body).Decode(v)
	if err != nil {
		t.Fatalf("%s %s%s: %v", method, repo, path, err)
	}
}

// check reports a check of the commit the agent's copy of repo is at.
func (w *landWorld) check(t *testing.T, repo, name, state string) {
	t.Helper()
	head := gitCmd(t, w.copyOf(t, repo), "rev-parse", "HEAD")
	w.call(t, http.MethodPost, repo, "/statuses/"+head, map[string]any{"context": name, "state": state}, nil)
}

// onMain says whether the repo's main branch has file.
func (w *landWorld) onMain(t *testing.T, repo, file string) bool {
	t.Helper()
	resp := w.env.api(t, http.MethodGet, "/api/v1/repos/"+w.env.username+"/"+repo+"/contents/"+file+"?ref=main", nil, w.token)
	defer resp.Body.Close()
	found := resp.StatusCode == http.StatusOK
	return found
}

// land runs ws land and returns the copies by their repo.
func (w *landWorld) land(t *testing.T, wantCode int, flags ...string) map[string]landed {
	t.Helper()
	var copies []landed
	args := append([]string{"ws", "land", "ws"}, flags...)
	stderr, code := w.env.runJSON(t, &copies, args...)
	if code != wantCode {
		t.Fatalf("ws land exit %d, want %d: %+v\n%s", code, wantCode, copies, stderr)
	}
	byRepo := map[string]landed{}
	for _, c := range copies {
		byRepo[filepath.Base(c.Path)] = c
	}
	return byRepo
}

func (w *landWorld) requests(t *testing.T, args ...string) map[string]requested {
	t.Helper()
	var copies []requested
	stderr, code := w.env.runJSON(t, &copies, args...)
	if code != 0 {
		t.Fatalf("%v exit %d:\n%s", args, code, stderr)
	}
	byRepo := map[string]requested{}
	for _, c := range copies {
		byRepo[filepath.Base(c.Path)] = c
	}
	return byRepo
}

// eventually waits for what the forge does on its own time.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("not within 30 seconds: %s", what)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestE2E_Land: one command merges the requests of a replica's repos where
// they are, status shows how they stand, and the replica is free again.
func TestE2E_Land(t *testing.T) {
	w := newLandWorld(t, "app", "lib")
	w.commit(t, "app", "feature.txt", "app")
	w.commit(t, "lib", "feature.txt", "lib")
	out := w.run(t, "ws", "publish", "ws", "--pr")
	if strings.Count(out, "/pulls/1") != 2 {
		t.Fatalf("publish opened no request in each repo:\n%s", out)
	}
	again := w.run(t, "ws", "publish", "ws", "--pr")
	if strings.Count(again, "/pulls/1") != 2 {
		t.Errorf("publishing again didn't find the open requests:\n%s", again)
	}

	w.check(t, "app", "ci", "success")
	w.run(t, "sync")
	shown := w.requests(t, "ws", "status", "ws")
	if shown["app"].Request.State != "open" || shown["app"].Request.Checks != "passed" || shown["lib"].Request.State != "open" {
		t.Errorf("after a sync, ws status has %+v", shown)
	}
	w.check(t, "app", "slow", "pending")
	shown = w.requests(t, "ws", "status", "ws", "--requests")
	if shown["app"].Request.Checks != "running" {
		t.Errorf("ws status --requests has %+v, want app's checks running", shown)
	}
	w.check(t, "app", "slow", "success")

	got := w.land(t, 0)
	for _, repo := range []string{"app", "lib"} {
		if got[repo].Result != "merged" || got[repo].Request.State != "merged" {
			t.Errorf("landing %s = %+v", repo, got[repo])
		}
		if !w.onMain(t, repo, "feature.txt") {
			t.Errorf("%s's request isn't merged on its forge", repo)
		}
	}
	overview := w.run(t, "ws", "overview")
	if strings.Count(overview, "/pulls/1 (merged)") != 2 {
		t.Errorf("ws overview doesn't say both are merged:\n%s", overview)
	}
	got = w.land(t, 0)
	if got["app"].Result != "already merged" {
		t.Errorf("landing again = %+v", got["app"])
	}

	w.run(t, "ws", "fetch", "ws")
	idle := w.run(t, "ws", "status", "ws", "--idle")
	if !strings.Contains(idle, "free") {
		t.Errorf("the landed replica isn't free:\n%s", idle)
	}
}

// TestE2E_LandRefused: a request that can't be merged is reported with why,
// and the others are merged all the same.
func TestE2E_LandRefused(t *testing.T) {
	w := newLandWorld(t, "conflict", "failing", "unpublished", "unasked", "review", "untouched", "fine")
	w.call(t, http.MethodPost, "review", "/branch_protections", map[string]any{"rule_name": "main", "branch_name": "main", "required_approvals": 1}, nil)
	for _, repo := range []string{"conflict", "failing", "unpublished", "review", "fine"} {
		w.commit(t, repo, "README.md", "from the agent\n")
	}
	// The other two have nothing to open a request for yet.
	out, code := w.env.run(t, "ws", "publish", "ws", "--pr")
	if code != 3 || strings.Count(out, "/pulls/1") != 5 {
		t.Fatalf("publish exit %d, want 3 and five requests:\n%s", code, out)
	}
	w.commit(t, "unpublished", "later.txt", "later")
	w.commit(t, "unasked", "README.md", "from the agent\n")
	w.check(t, "failing", "unit tests", "failure")
	var readme struct{ SHA string }
	w.call(t, http.MethodGet, "conflict", "/contents/README.md", nil, &readme)
	w.call(t, http.MethodPut, "conflict", "/contents/README.md", map[string]any{"sha": readme.SHA, "content": "ZWxzZXdoZXJlCg==", "message": "elsewhere"}, nil)

	got := w.land(t, 3)
	for repo, want := range map[string]string{
		"conflict":    "onflict",
		"failing":     "failed checks: unit tests",
		"unpublished": "lacks 1 commit of the branch",
		"unasked":     "has 1 commit and no request",
		"review":      "approvals",
	} {
		if got[repo].Result != "" || !strings.Contains(got[repo].Error, want) {
			t.Errorf("landing %s = %+v, want an error containing %q", repo, got[repo], want)
		}
	}
	if !strings.Contains(got["unpublished"].Error, "change later.txt") {
		t.Errorf("the error doesn't name the commit: %s", got["unpublished"].Error)
	}
	if got["review"].Request.Review != "review_required" {
		t.Errorf("review's request = %+v", got["review"].Request)
	}
	if got["untouched"].Result != "nothing to land" || got["fine"].Result != "merged" {
		t.Errorf("untouched = %+v, fine = %+v", got["untouched"], got["fine"])
	}
	// Forgejo looks for conflicts on its own time.
	eventually(t, "the conflict is shown", func() bool {
		shown := w.requests(t, "ws", "status", "ws", "--requests")
		return shown["conflict"].Request.Conflict
	})
}

// TestE2E_LandDraft: a request published as a draft is one on its forge, and
// isn't merged.
func TestE2E_LandDraft(t *testing.T) {
	w := newLandWorld(t, "app")
	w.commit(t, "app", "feature.txt", "app")
	w.run(t, "ws", "publish", "ws", "--pr", "--draft")
	got := slices.Collect(maps.Values(w.land(t, 1)))
	if len(got) != 1 || !got[0].Request.Draft || !strings.Contains(got[0].Error, "is a draft") {
		t.Errorf("landing = %+v, want it refused as a draft", got)
	}
	if w.onMain(t, "app", "feature.txt") {
		t.Error("a draft was merged")
	}
}

// TestE2E_LandQueued: a request whose checks run is merged by its forge once
// they pass, by the method asked for.
func TestE2E_LandQueued(t *testing.T) {
	w := newLandWorld(t, "app")
	w.call(t, http.MethodPost, "app", "/branch_protections",
		map[string]any{"rule_name": "main", "branch_name": "main", "enable_status_check": true, "status_check_contexts": []string{"ci"}}, nil)
	w.commit(t, "app", "one.txt", "1")
	w.commit(t, "app", "two.txt", "2")
	w.run(t, "ws", "publish", "ws", "--pr")

	// The check is required, and yet to start.
	for range 2 {
		got := slices.Collect(maps.Values(w.land(t, 0, "--squash")))
		if len(got) != 1 || got[0].Result != "queued" || !got[0].Request.Queued || got[0].Request.Checks != "running" {
			t.Fatalf("landing = %+v, want it queued", got)
		}
	}
	if w.onMain(t, "app", "one.txt") {
		t.Fatal("merged before the required check passed")
	}
	shown := w.run(t, "ws", "status", "ws")
	if !strings.Contains(shown, "to be merged by its forge") {
		t.Errorf("ws status doesn't say it is queued:\n%s", shown)
	}

	w.check(t, "app", "ci", "success")
	eventually(t, "the forge merges it once the check passed", func() bool {
		merged := w.onMain(t, "app", "one.txt")
		return merged
	})
	var commits []struct{ Parents []any }
	w.call(t, http.MethodGet, "app", "/commits?sha=main", nil, &commits)
	if len(commits) != 2 {
		t.Errorf("main has %d commits, want the first and one squashed", len(commits))
	}
	w.run(t, "sync")
	shown = w.run(t, "ws", "status", "ws")
	if !strings.Contains(shown, "(merged)") {
		t.Errorf("after a sync, ws status doesn't say it is merged:\n%s", shown)
	}
}
