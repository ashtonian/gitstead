package setup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/discovery"
)

// draftAnswers are answers that make a valid config with its repos in base.
func draftAnswers(base string) Answers {
	answers := Answers{BaseDir: base, Layout: "owner/name", ReconcileAuto: "safe", Cleanup: "mark_stale"}
	return answers
}

func TestExisting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg, err := Existing(t.Context(), path)
	if cfg != nil || err != nil {
		t.Errorf("without a file: %v, %v; want neither a config nor an error", cfg, err)
	}

	err = os.WriteFile(path, []byte("base_dir: /top\nmachine: here\nmachines: {here: {base_dir: /mine}}\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err = Existing(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BaseDir != "/top" {
		t.Errorf("base_dir = %s, want the top level's, which setup writes", cfg.BaseDir)
	}

	err = os.WriteFile(path, []byte("nonsense: 1\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Existing(t.Context(), path)
	if err == nil || !strings.HasPrefix(err.Error(), path+" is invalid; fix it or move it aside") {
		t.Errorf("err = %v, want what to do about the invalid file", err)
	}
}

// A draft changes nothing until it is written, and then loads as it said.
func TestDraft(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	before := []byte("# mine\nbase_dir: /old\n")
	err := os.WriteFile(path, before, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(t.TempDir(), "new")
	file := config.NewFile(path)

	draft, err := NewDraft(t.Context(), file, draftAnswers(base))

	if err != nil {
		t.Fatal(err)
	}
	if draft.Config.BaseDir != base {
		t.Errorf("it would load base_dir %s, want %s", draft.Config.BaseDir, base)
	}
	if !strings.Contains(draft.Diff, "-base_dir: /old\n") || !strings.Contains(draft.Diff, "+base_dir: "+base) {
		t.Errorf("diff = %s", draft.Diff)
	}
	now, err := os.ReadFile(path)
	if err != nil || !slices.Equal(now, before) {
		t.Fatalf("drafting changed the file: %s, %v", now, err)
	}

	cfg, err := draft.Write(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	now, err = os.ReadFile(path)
	if err != nil || !slices.Equal(now, draft.Text) {
		t.Errorf("the file isn't the draft's text: %s, %v", now, err)
	}
	if cfg.BaseDir != base {
		t.Errorf("the written config has base_dir %s, want %s", cfg.BaseDir, base)
	}

	again, err := NewDraft(t.Context(), file, draftAnswers(base))
	if err != nil || again.Diff != "" {
		t.Errorf("the same answers change the file again: %v\n%s", err, again.Diff)
	}
}

// Setup goes on to its question after an interrupt during a lookup: what it
// asks about must not read as no change at all.
func TestNewDraft_Interrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	path := filepath.Join(t.TempDir(), "config.yaml")

	draft, err := NewDraft(ctx, config.NewFile(path), draftAnswers("/repos"))

	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(draft.Diff, "+base_dir: /repos") {
		t.Errorf("diff = %q, want what the new file has", draft.Diff)
	}
}

// A diff that can't be made is not one that found no change.
func TestNewDraft_NoDiff(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	path := filepath.Join(t.TempDir(), "config.yaml")
	draft, err := NewDraft(t.Context(), config.NewFile(path), draftAnswers("/repos"))
	if err != nil {
		t.Fatal(err)
	}
	if draft.Diff != "" || draft.DiffErr == nil {
		t.Errorf("without git: diff = %q, %v; want why there is none", draft.Diff, draft.DiffErr)
	}
}

// Answers that don't fit what the file already has are refused before the
// file is touched.
func TestNewDraft_Refused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	before := []byte("nonsense: 1\n")
	err := os.WriteFile(path, before, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = NewDraft(t.Context(), config.NewFile(path), draftAnswers("/repos"))

	if err == nil || !strings.HasPrefix(err.Error(), "the answers make an invalid config: ") {
		t.Errorf("err = %v, want the config refused", err)
	}
	now, err := os.ReadFile(path)
	if err != nil || !slices.Equal(now, before) {
		t.Errorf("a refused draft changed the file: %s, %v", now, err)
	}
}

func TestAnswersFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "answers.yaml")
	answers := draftAnswers("/repos")
	answers.Accounts = []Account{{Name: "work", Type: "github", Host: "github.com", Protocol: "ssh", Track: []Track{{Owner: "acme", Kind: "org"}}}}
	err := WriteAnswers(path, answers)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v; want it readable by its owner alone", info.Mode(), err)
	}
	got, err := ReadAnswers(path)
	if err != nil || !reflect.DeepEqual(got, answers) {
		t.Errorf("read back %+v, %v; want %+v", got, err, answers)
	}

	err = os.WriteFile(path, []byte("base_dri: /x\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ReadAnswers(path)
	if err == nil || !strings.HasPrefix(err.Error(), "reading answers "+path+": ") {
		t.Errorf("err = %v, want the misspelled key refused", err)
	}
}

// newForge serves a Gitea where me belongs to acme, which has repos, and to
// closed, whose repos it doesn't list. It returns me's account there.
func newForge(t *testing.T, repos ...string) Account {
	t.Helper()
	reply := func(w http.ResponseWriter, doc any) {
		w.Header().Set("Content-Type", "application/json")
		err := json.NewEncoder(w).Encode(doc)
		if err != nil {
			t.Error(err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/version":
			reply(w, map[string]string{"version": "1.22.0"})
		case "/api/v1/user":
			reply(w, map[string]any{"id": 1, "login": "me"})
		case "/api/v1/user/orgs":
			reply(w, []any{map[string]any{"id": 2, "username": "acme", "name": "acme"}})
		case "/api/v1/orgs/acme/repos":
			found := []map[string]any{}
			if r.URL.Query().Get("page") == "1" {
				for i, name := range repos {
					url := "https://forge.example.com/acme/" + name + ".git"
					found = append(found, map[string]any{
						"id": i + 1, "name": name, "full_name": "acme/" + name, "owner": map[string]any{"login": "acme"},
						"clone_url": url, "ssh_url": url, "default_branch": "main",
					})
				}
			}
			reply(w, found)
		default:
			http.Error(w, "{}", http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("FORGE_TOKEN", "t")
	account := Account{Name: "work", Type: "gitea", Host: "forge.example.com", URL: server.URL, TokenEnv: "FORGE_TOKEN", Protocol: "https"}
	return account
}

func TestAccount_Lookup(t *testing.T) {
	account := newForge(t, "beta", "Alpha", "zeta-old")
	account.Track = []Track{
		{Owner: "acme", Kind: "org", Skip: []string{"zeta-old"}},
		{Owner: "closed", Kind: "org"},
	}

	found, err := account.Lookup(t.Context())

	if err != nil {
		t.Fatal(err)
	}
	if found.Total != 2 || len(found.Rules) != 2 {
		t.Fatalf("found = %+v, want 2 repos by 2 tracks", found)
	}
	acme, closed := found.Rules[0], found.Rules[1]
	if acme.Rule != "work/acme" || acme.Err != nil || !slices.Equal(acme.Names, []string{"Alpha", "beta"}) {
		t.Errorf("acme's track found %+v, want Alpha and beta", acme)
	}
	if closed.Rule != "work/closed" || closed.Err == nil || len(closed.Names) != 0 {
		t.Errorf("closed's track found %+v, want why it can't be listed", closed)
	}
}

func TestAccount_ListOwners(t *testing.T) {
	account := newForge(t)
	owners, err := account.ListOwners(t.Context())
	want := []discovery.Owner{{Login: "me", Kind: "self"}, {Login: "acme", Kind: "org"}}
	if err != nil || !slices.Equal(owners, want) {
		t.Errorf("owners = %+v, %v; want %+v", owners, err, want)
	}
}
