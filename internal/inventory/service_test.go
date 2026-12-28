package inventory

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/ashtonian/gitstead/internal/archives"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/oplog"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// machine is a machine that tracks nothing yet, beside the bare repos remotes
// holds. It hears what the service reports.
type machine struct {
	*Service
	root  string
	heard []string
	// onTaken, unless nil, runs once a clone is taken away.
	onTaken func()
}

// newMachine returns a machine whose config file says what settings does,
// {root} being its directory.
func newMachine(t *testing.T, settings string) *machine {
	t.Helper()
	root := t.TempDir()
	m := &machine{root: root}
	m.configure(t, settings)
	return m
}

// configure writes the config file and starts the service again with it.
func (m *machine) configure(t *testing.T, settings string) {
	t.Helper()
	base := "base_dir: {root}/repos\nbackup: {archive_dir: \"{root}/archive\"}\n"
	path := filepath.Join(m.root, "config.yaml")
	write(t, path, strings.ReplaceAll(base+settings, "{root}", m.root))
	file := config.NewFile(path)
	cfg, err := file.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Load(filepath.Join(m.root, "state", "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	journal := oplog.NewJournal(filepath.Join(m.root, "events.jsonl"), true, logger, time.Now)
	m.Service = &Service{cfg: cfg, st: st}
	keep := cfg.KeepDirs(st.Dir())
	hooks := hook.Runner{LogDir: filepath.Join(m.root, "hooks"), Now: time.Now}
	repos := reconcile.NewPlanner(hooks, reconcile.Timeouts{}, keep)
	workspaces := workspace.NewPlanner(repos, st, m.update, workspace.PlannerOptions{
		KeepDirs: keep, ArchiveDir: cfg.Backup.ArchiveDir, IgnoredFor: cfg.IgnoredFor, Now: time.Now,
	})
	changes := converge.NewPlanner(cfg, st, m.update, workspaces, journal)
	archived := archives.New(cfg, st, journal, logger, time.Now)
	m.Service = New(cfg, file, st, repos, changes, archived, hooks, journal, time.Now)
}

// remote makes a bare repo with one commit and returns its URL; its key is
// local/remotes/<name>.
func (m *machine) remote(t *testing.T, name string) string {
	t.Helper()
	bare, seed := filepath.Join(m.root, "remotes", name+".git"), filepath.Join(m.root, "seeds", name)
	mustGit(t, m.root, "init", "-q", "--bare", "-b", "main", bare)
	mustGit(t, m.root, "init", "-q", "-b", "main", seed)
	mustGit(t, seed, "commit", "-q", "--allow-empty", "-m", "init")
	mustGit(t, seed, "push", "-q", bare, "main")
	return bare
}

// cloned tracks the repo at url and returns where its clone is.
func (m *machine) cloned(t *testing.T, url string) string {
	t.Helper()
	added, err := m.Clone(t.Context(), CloneRequest{URL: url}, m)
	err = errors.Join(err, added.ManifestErr)
	if err != nil {
		t.Fatal(err)
	}
	errs := added.Applied.Errors()
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	key := "local/remotes/" + strings.TrimSuffix(filepath.Base(url), ".git")
	path := m.st.Repos[key].LocalPath
	m.heard = nil
	return path
}

func (m *machine) hear(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	line = strings.ReplaceAll(line, m.root+"/", "")
	m.heard = append(m.heard, line)
}

func (m *machine) AlreadyTracked(key string)  { m.hear("tracked already: %s", key) }
func (m *machine) Previewed(p *plan.Plan)     { m.hear("previewed %d", len(p.Actions)) }
func (m *machine) Planned(p *plan.Plan)       { m.hear("planned %d", len(p.Actions)) }
func (m *machine) Applied(a converge.Applied) { m.hear("applied %d", len(a.Results)) }
func (m *machine) BindingKept(key string)     { m.hear("binding kept: %s", key) }
func (m *machine) ClonesFound(n int)          { m.hear("found %d", n) }
func (m *machine) CloneAdopted(a AdoptedClone) {
	m.hear("adopted %s: %v", a.Path, a.Err)
}
func (m *machine) CloneTaken(taken TakenClone) {
	m.hear("taken %s", taken.Repo)
	if m.onTaken != nil {
		m.onTaken()
	}
}
func (m *machine) RepoKept(kept KeptRepo)      { m.hear("kept %s", kept.Repo) }
func (m *machine) RepoRemoved(key string)      { m.hear("removed %s", key) }
func (m *machine) NotCloned(key, path string)  { m.hear("not cloned: %s at %s", key, path) }
func (m *machine) HooksStarting(target string) { m.hear("hooks of %s", target) }
func (m *machine) HooksRan(ran hook.Result)    { m.hear("ran %s: %t", ran.Target, ran.Err == nil) }
func (m *machine) Discovered(d Discovery) {
	m.hear("discovered %d new, %d existing, failed: %t", d.New, d.Existing, d.Err != nil)
}

// listed is what the config file lists under repos:.
func (m *machine) listed(t *testing.T, path string) []config.ManualRepo {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var manifest config.Manifest
	err = yaml.Unmarshal(data, &manifest)
	if err != nil {
		t.Fatal(err)
	}
	return manifest.Repos
}

// forge serves a Gitea where the organization acme has the machine's remotes
// named in repos, which the caller may change, and no other exists. It returns
// the config that names it.
func (m *machine) forge(t *testing.T, repos *[]string) string {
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
		case r.URL.Path != "/api/v1/orgs/acme/repos":
			http.Error(w, "{}", http.StatusNotFound)
		case r.URL.Query().Get("page") != "1":
			reply(w, []any{})
		default:
			found := []map[string]any{}
			for i, name := range *repos {
				url := filepath.Join(m.root, "remotes", name+".git")
				found = append(found, map[string]any{
					"id": i + 1, "name": name, "full_name": "acme/" + name, "owner": map[string]any{"login": "acme"},
					"clone_url": url, "ssh_url": url, "default_branch": "main",
				})
			}
			reply(w, found)
		}
	}))
	t.Cleanup(server.Close)
	settings := fmt.Sprintf("providers: [{name: forge, type: gitea, url: %q, token: t}]\n", server.URL)
	return settings
}
