package inventory

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const appKey, libKey = "local/remotes/app", "local/remotes/lib"

// A repo cloned by hand is recorded in the shared manifest, and refused the
// second time, as is a URL holding a password.
func TestClone(t *testing.T) {
	m := newMachine(t, "manifest: \"{root}/shared.yaml\"\n")
	url := m.remote(t, "app")

	added, err := m.Clone(t.Context(), CloneRequest{URL: url, Tags: []string{"api"}}, m)

	if err != nil || added.ManifestErr != nil || len(added.Applied.Errors()) > 0 {
		t.Fatalf("Clone = %+v, %v", added, err)
	}
	if !exists(m.st.Repos[appKey].LocalPath) {
		t.Error("nothing was cloned")
	}
	listed := m.listed(t, filepath.Join(m.root, "shared.yaml"))
	if len(listed) != 1 || listed[0].URL != url || !slices.Equal(listed[0].Tags, []string{"api"}) {
		t.Errorf("the manifest lists %+v", listed)
	}
	for _, refused := range []struct{ url, want string }{
		{url, "already tracked"},
		{"https://me:secret@example.com/a/b.git", "embeds a credential"},
	} {
		_, err = m.Clone(t.Context(), CloneRequest{URL: refused.url}, m)
		if err == nil || !strings.Contains(err.Error(), refused.want) {
			t.Errorf("Clone(%s) = %v, want it refused: %s", refused.url, err, refused.want)
		}
	}
}

// Every clone under a directory is adopted where it is; one that can't be is
// said to be, and the rest go on. A clone still being made and one archived
// aren't looked at.
func TestAdoptAll(t *testing.T) {
	m := newMachine(t, "")
	found := filepath.Join(m.root, "found")
	mustGit(t, m.root, "clone", "-q", m.remote(t, "app"), filepath.Join(found, "app"))
	mustGit(t, m.root, "init", "-q", filepath.Join(found, "bare"))
	mustGit(t, m.root, "init", "-q", filepath.Join(found, ".gitstead-clone-1"))
	m.cfg.Backup.ArchiveDir = filepath.Join(found, "old")
	mustGit(t, m.root, "init", "-q", filepath.Join(found, "old", "gone"))

	clones, err := m.AdoptAll(t.Context(), found, AdoptOptions{DryRun: true}, m)
	if err != nil || len(clones) != 2 || m.st.Repos[appKey] != nil {
		t.Fatalf("a dry run: %+v, %v, tracking %v", clones, err, m.st.Repos)
	}
	if clones[0].Added.Preview == nil {
		t.Error("a dry run previewed nothing")
	}
	m.heard = nil
	clones, err = m.AdoptAll(t.Context(), found, AdoptOptions{}, m)
	if err != nil {
		t.Fatal(err)
	}

	if m.st.Repos[appKey] == nil || m.st.Repos[appKey].LocalPath != filepath.Join(found, "app") {
		t.Errorf("tracked: %+v, want app where it is", m.st.Repos)
	}
	if len(clones) != 2 || clones[0].Err != nil || clones[1].Err == nil {
		t.Errorf("adopted %+v, want app alone", clones)
	}
	if m.heard[0] != "found 2" || !slices.Contains(m.heard, "adopted found/app: <nil>") {
		t.Errorf("heard %q", m.heard)
	}
	_, err = m.Adopt(t.Context(), found, AdoptOptions{}, m)
	if err == nil || !strings.Contains(err.Error(), "is not a git repository") {
		t.Errorf("adopting a plain directory: %v", err)
	}
}

// An entry's account is kept in config's repos: before its clone is made, so
// the clone has that account's identity from the start. An entry that can't
// be imported doesn't stop the rest.
func TestImport_KeepsAnEntrysAccount(t *testing.T) {
	account := "accounts: [{name: work, hosts: [example.com], git: {email: me@work.test}}]\n"
	m := newMachine(t, account)
	path := filepath.Join(m.root, "in.yaml")
	manifest := "repos: [{url: URL1, account: nobody}, {url: URL2, account: work}, {url: URL2}]\n"
	manifest = strings.NewReplacer("URL1", m.remote(t, "lib"), "URL2", m.remote(t, "app")).Replace(manifest)
	write(t, path, manifest)
	configPath := m.file.Path()

	_, err := m.Import(t.Context(), path, ImportOptions{DryRun: true}, m)
	if err != nil || len(m.listed(t, configPath)) > 0 || len(m.st.Repos) > 0 {
		t.Fatalf("a dry run: %v, config lists %v, tracking %v", err, m.listed(t, configPath), m.st.Repos)
	}
	imported, err := m.Import(t.Context(), path, ImportOptions{}, m)
	if err != nil {
		t.Fatal(err)
	}

	if len(imported.Entries) != 2 || imported.Tracked != 1 {
		t.Fatalf("imported %+v, want two entries and one tracked already", imported)
	}
	if imported.Entries[0].Err == nil || !strings.Contains(imported.Entries[0].Err.Error(), `unknown account "nobody"`) {
		t.Errorf("the first entry: %v", imported.Entries[0].Err)
	}
	entry, ok := imported.Config.RepoEntry(appKey)
	if !ok || entry.Account != "work" {
		t.Errorf("config now has %+v for app", imported.Config.Repos)
	}
	gitConfig, err := os.ReadFile(filepath.Join(m.st.Repos[appKey].LocalPath, ".git", "config"))
	if err != nil || !strings.Contains(string(gitConfig), "me@work.test") {
		t.Errorf("the clone's identity: %v\n%s", err, gitConfig)
	}
}

// Repos tracked by hand that nothing lists are what saving a manifest adds.
func TestUnlisted(t *testing.T) {
	m := newMachine(t, "")
	app, lib := m.remote(t, "app"), m.remote(t, "lib")
	m.cloned(t, app)
	m.cloned(t, lib)
	m.configure(t, "manifest: \"{root}/shared.yaml\"\nrepos: [{url: \""+lib+"\"}]\n")

	entries := m.Unlisted()
	if len(entries) != 1 || entries[0].URL != app {
		t.Fatalf("unlisted: %+v, want app alone", entries)
	}
	err := m.SaveInManifest(t.Context(), entries)
	if err != nil {
		t.Fatal(err)
	}
	m.configure(t, "manifest: \"{root}/shared.yaml\"\nrepos: [{url: \""+lib+"\"}]\n")
	entries = m.Unlisted()
	if len(entries) > 0 {
		t.Errorf("still unlisted: %+v", entries)
	}
}
