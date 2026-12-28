package converge

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/workspace"
)

var adoptedAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// newWorkspaces returns the Workspaces of newPlanner's machine once it tracks
// its repo. Its config file declares that repo and no workspace.
func newWorkspaces(t *testing.T) *Workspaces {
	t.Helper()
	p := newPlanner(t)
	path := filepath.Join(filepath.Dir(p.cfg.BaseDir), "config.yaml")
	err := os.WriteFile(path, []byte("base_dir: "+p.cfg.BaseDir+"\nrepos: [{url: "+p.cfg.Repos[0].URL+"}]\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	everything, err := p.Everything(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	repos, _ := everything.Plan.Split()
	errs := p.Apply(t.Context(), RepoPlan(repos), plan.All).Errors()
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	hooks := hook.Runner{LogDir: t.TempDir(), Now: time.Now}
	now := func() time.Time { return adoptedAt }
	workspaces := NewWorkspaces(p.cfg, config.NewFile(path), p.st, p, hooks, p.journal, now)
	return workspaces
}

// A saved workspace is declared in the config that comes back, and one of its
// name isn't replaced unasked.
func TestDeclare(t *testing.T) {
	w := newWorkspaces(t)
	decl := config.Workspace{Name: "api", Repos: []string{"local/remotes/app"}, Agents: 2}

	cfg, err := w.Declare(t.Context(), decl, false)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FindWorkspace("api") == nil || w.st.Workspaces["api"] != nil {
		t.Errorf("declared %+v, recorded %+v", cfg.Workspaces, w.st.Workspaces)
	}
	decl.Agents = 3
	_, err = w.Declare(t.Context(), decl, false)
	if !errors.Is(err, config.ErrWorkspaceExists) {
		t.Errorf("saving it again: %v", err)
	}
	cfg, err = w.Declare(t.Context(), decl, true)
	if err != nil || cfg.FindWorkspace("api").Agents != 3 {
		t.Errorf("replacing it: %v, %+v", err, cfg)
	}
	got := journaled(t, w.changes)
	if !slices.Equal(got[1:], []string{"ws_create api", "ws_create api"}) {
		t.Errorf("journaled %q, want the two saves", got)
	}
}

// Creating makes the workspace it is given alone; ensuring, the ones named.
func TestCreateAndEnsure(t *testing.T) {
	w := newWorkspaces(t)
	decl := config.Workspace{Name: "api", Repos: []string{"local/remotes/app"}, Agents: 1}

	created := w.Create(t.Context(), decl)

	errs := created.Errors()
	if len(errs) > 0 || w.st.Workspaces["api"] == nil || w.st.Workspaces["app"] != nil {
		t.Fatalf("Create = %v, recorded %+v, want api alone", errs, w.st.Workspaces)
	}
	got := journaled(t, w.changes)
	if len(got) < 2 || got[1] != "ws_create api" {
		t.Errorf("journaled %q", got)
	}
	w.cfg.Workspaces = append(w.cfg.Workspaces, config.Workspace{Name: "other", Repos: decl.Repos, Agents: 1})
	ensured := w.Ensure(t.Context(), "app")
	errs = ensured.Errors()
	if len(errs) > 0 || w.st.Workspaces["app"] == nil || w.st.Workspaces["other"] != nil {
		t.Errorf("Ensure = %v, recorded %+v", errs, w.st.Workspaces)
	}
	w.Ensure(t.Context(), "")
	if w.st.Workspaces["other"] == nil {
		t.Error("ensuring every workspace left one out")
	}
	again := w.Ensure(t.Context(), "")
	if !again.Plan.Empty() {
		t.Errorf("ensuring them again plans %+v", again.Plan)
	}
}

// Each checkout in a folder becomes an agent's copy, recorded as it is: of a
// repo that is tracked, and without a URL that holds a credential.
func TestAdopt(t *testing.T) {
	w := newWorkspaces(t)
	url := w.cfg.Repos[0].URL
	dir := t.TempDir()
	one, two := filepath.Join(dir, "one"), filepath.Join(dir, "two")
	mustGit(t, dir, "clone", "-q", url, one)
	mustGit(t, dir, "clone", "-q", url, two)
	mustGit(t, two, "remote", "set-url", "origin", "https://me:secret@example.com/a/b.git")
	err := os.Mkdir(filepath.Join(dir, "not-a-repo"), 0o755)
	if err != nil {
		t.Fatal(err)
	}

	adopted, err := w.Adopt(t.Context(), "mine", dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(adopted.Replicas) != 2 || adopted.Isolation != config.IsolationClone || !adopted.CreatedAt.Equal(adoptedAt) {
		t.Fatalf("adopted %+v", adopted)
	}
	first, second := adopted.Replicas[0].Copies[0], adopted.Replicas[1].Copies[0]
	if first.Repo != "local/remotes/app" || first.URL != url || first.Branch != "main" {
		t.Errorf("one = %+v", first)
	}
	if second.Repo != "" || second.URL != "" {
		t.Errorf("two = %+v, want neither repo nor URL", second)
	}
	_, err = w.Adopt(t.Context(), "mine", dir)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("adopting it again: %v", err)
	}
	_, err = w.Adopt(t.Context(), "none", t.TempDir())
	if err == nil || w.st.Workspaces["none"] != nil {
		t.Errorf("adopting an empty folder: %v", err)
	}
}

// Linked worktrees share their repo's URL, so theirs isn't recorded.
func TestAdopt_Worktrees(t *testing.T) {
	w := newWorkspaces(t)
	dir := t.TempDir()
	clone := filepath.Join(t.TempDir(), "clone")
	mustGit(t, dir, "clone", "-q", w.cfg.Repos[0].URL, clone)
	mustGit(t, clone, "worktree", "add", "-q", "-b", "work", filepath.Join(dir, "agent-1"))

	adopted, err := w.Adopt(t.Context(), "mine", dir)

	if err != nil || adopted.Isolation != config.IsolationWorktree {
		t.Fatalf("Adopt = %+v, %v", adopted, err)
	}
	checkout := adopted.Replicas[0].Copies[0]
	if checkout.URL != "" || checkout.Branch != "work" {
		t.Errorf("agent-1 = %+v", checkout)
	}
}

// heard notes what a HookReporter is told.
type heard struct{ lines []string }

func (h *heard) NoCopy(label, _ string)      { h.lines = append(h.lines, "no copy: "+label) }
func (h *heard) HooksStarting(target string) { h.lines = append(h.lines, "starting "+target) }
func (h *heard) HooksRan(ran hook.Result) {
	outcome := "ok"
	if ran.Err != nil {
		outcome = "failed"
	}
	h.lines = append(h.lines, outcome+" "+ran.Target)
}

// Hooks run again in the copies asked for, with their agent's environment; a
// copy that is gone is passed over, and a failure doesn't stop the rest.
func TestRunPostCreate(t *testing.T) {
	w := newWorkspaces(t)
	w.cfg.Workspaces[0].Agents = 4
	w.Ensure(t.Context(), "app")
	w.cfg.Hooks.PostCreate = []string{`echo "hello $GITSTEAD_AGENT"; test "$GITSTEAD_AGENT" != agent-1`}
	replicas := w.st.Workspaces["app"].Replicas
	err := os.RemoveAll(replicas[1].Path)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	report := &heard{}

	results, err := w.RunPostCreate(t.Context(), "app", []string{"agent-1", "agent-2", "agent-3"}, &out, report)

	if err != nil || len(results) != 2 || results[0].Err == nil || results[1].Err != nil {
		t.Fatalf("RunPostCreate = %+v, %v", results, err)
	}
	want := []string{"starting app/agent-1", "failed app/agent-1", "no copy: app/agent-2", "starting app/agent-3", "ok app/agent-3"}
	if !slices.Equal(report.lines, want) {
		t.Errorf("heard %q, want %q", report.lines, want)
	}
	if !strings.Contains(out.String(), "hello agent-1") || strings.Contains(out.String(), "agent-4") {
		t.Errorf("wrote %q", out.String())
	}
	_, err = w.RunPostCreate(t.Context(), "nope", nil, &out, report)
	if err == nil {
		t.Error("an unknown workspace is no error")
	}
}

// Only the copies starting afresh cleaned get their hooks again.
func TestRerunPostCreate(t *testing.T) {
	w := newWorkspaces(t)
	w.Ensure(t.Context(), "app")
	w.cfg.Hooks.PostCreate = []string{"touch hooked; exit 3"}
	spec := workspace.FromState(w.cfg, w.st, w.st.Workspaces["app"])
	hooked := filepath.Join(w.st.Workspaces["app"].Replicas[0].Path, "hooked")

	err := w.RerunPostCreate(t.Context(), spec, "agent-1")
	_, statErr := os.Stat(hooked)
	if err != nil || statErr == nil {
		t.Errorf("not cleaned: %v, hooks ran: %t", err, statErr == nil)
	}

	for i := range spec.Replicas {
		for j := range spec.Replicas[i].Copies {
			spec.Replicas[i].Copies[j].Ignored.Clean = true
		}
	}
	err = w.RerunPostCreate(t.Context(), spec, "agent-1")
	_, statErr = os.Stat(hooked)
	if err == nil || !strings.Contains(err.Error(), "app/agent-1 was cleaned, but ") || statErr != nil {
		t.Errorf("cleaned: %v, hooks ran: %t", err, statErr == nil)
	}
}
