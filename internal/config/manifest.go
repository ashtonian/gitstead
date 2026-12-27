package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/repourl"
)

// Manifest is a portable list of repos: what `manifest export` writes and
// `manifest import` reads, and the shared file `manifest:` names, which every
// machine reads as more `repos:` entries and gitstead keeps up to date as
// repos are added and removed by hand.
type Manifest struct {
	Repos []ManualRepo `yaml:"repos"`
}

// manifestHeader starts every manifest gitstead writes.
const manifestHeader = "# Repos tracked by hand, on any machine that reads this file. gitstead keeps it up to date:\n# clone, adopt and manifest import add to it, remove takes from it.\n"

// manifestLockWait bounds how long a write waits for another gitstead's.
const manifestLockWait = 30 * time.Second

// ReadManifest reads the manifest at path. A missing file is an empty
// manifest; a malformed one is an error.
func ReadManifest(path string) (Manifest, error) {
	var m Manifest
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		err = fmt.Errorf("reading manifest %s: %w", path, err)
		return m, err
	}
	err = yaml.Unmarshal(data, &m)
	if err != nil {
		err = fmt.Errorf("manifest %s: %w", path, err)
		return m, err
	}
	for i, r := range m.Repos {
		err = checkManualRepo(i+1, r)
		if err != nil {
			err = fmt.Errorf("manifest %s: %w", path, err)
			return m, err
		}
	}
	return m, nil
}

// UpdateManifest applies change to the manifest at path and writes it, under
// a lock other gitstead runs on this machine take too, and atomically, so a
// reader -- or a sync tool copying it to another machine -- never sees half
// a file.
func UpdateManifest(path string, change func(*Manifest) error) error {
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		return err
	}
	lock, err := manifestLock(path)
	if err != nil {
		return err
	}
	unlock, err := lockFile(lock, manifestLockWait)
	if err != nil {
		err = fmt.Errorf("locking manifest %s: %w", path, err)
		return err
	}
	defer unlock()
	m, err := ReadManifest(path)
	if err != nil {
		return err
	}
	err = change(&m)
	if err != nil {
		return err
	}
	var b bytes.Buffer
	b.WriteString(manifestHeader)
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	err = enc.Encode(m)
	if err != nil {
		return err
	}
	err = pathutil.WriteFileAtomic(path, b.Bytes(), 0o644)
	return err
}

// Upsert adds r, or replaces the entry for the same repo.
func (m *Manifest) Upsert(r ManualRepo) {
	key := manualKey(r)
	i := slices.IndexFunc(m.Repos, func(e ManualRepo) bool {
		same := manualKey(e) == key
		return same
	})
	if i >= 0 {
		m.Repos[i] = r.namedAs(m.Repos[i])
		return
	}
	m.Repos = append(m.Repos, r)
}

// Remove drops the entry for repo key, reporting whether there was one.
func (m *Manifest) Remove(key string) bool {
	n := len(m.Repos)
	m.Repos = slices.DeleteFunc(m.Repos, func(e ManualRepo) bool {
		same := manualKey(e) == key
		return same
	})
	removed := len(m.Repos) < n
	return removed
}

// Has reports whether the manifest has an entry for repo key.
func (m Manifest) Has(key string) bool {
	has := slices.ContainsFunc(m.Repos, func(e ManualRepo) bool {
		same := manualKey(e) == key
		return same
	})
	return has
}

// Identity is the repo the entry names: by its url, which keeps its own
// transport, or by its repo key, whose identity has no URL of its own.
func (r ManualRepo) Identity() (*repourl.Identity, error) {
	if r.Repo != "" {
		id, err := repourl.ParseKey(r.Repo)
		return id, err
	}
	id, err := repourl.Parse(r.URL)
	return id, err
}

// namedAs is r naming its repo the way have, the entry it updates, does: by
// url or by repo key. That is the entry's author's choice -- a repo key leaves
// the transport to each machine's clone_protocol -- so an update keeps it;
// the new url replaces an old one.
func (r ManualRepo) namedAs(have ManualRepo) ManualRepo {
	switch {
	case have.Repo != "":
		r.URL, r.Repo = "", have.Repo
	case r.Repo != "":
		r.URL, r.Repo = have.URL, ""
	}
	return r
}

// Ref is what the entry names its repo by, for messages: its url or its key.
func (r ManualRepo) Ref() string {
	if r.Repo != "" {
		return r.Repo
	}
	return r.URL
}

func manualKey(r ManualRepo) string {
	id, err := r.Identity()
	if err == nil {
		key := id.Key()
		return key
	}
	ref := r.Ref()
	return ref
}

// checkManualRepo checks a repos: or manifest entry, the nth: it names its
// repo by exactly one of url and repo.
func checkManualRepo(n int, r ManualRepo) error {
	switch {
	case r.URL == "" && r.Repo == "":
		err := fmt.Errorf("repos entry %d has neither url nor repo: give one", n)
		return err
	case r.URL != "" && r.Repo != "":
		err := fmt.Errorf("repos entry %s also sets repo %s: give url or repo, not both", r.URL, r.Repo)
		return err
	}
	err := repourl.CheckNoCredentials(r.URL)
	if err != nil {
		err = fmt.Errorf("repos entry %d: %w", n, err)
		return err
	}
	_, err = r.Identity()
	if err != nil {
		err = fmt.Errorf("repos entry %s: %w", r.Ref(), err)
		return err
	}
	return nil
}

// PortablePath is how a manifest says where a repo is: "" where config puts
// it anyway (templated), relative to its base_dir under that, ~-relative
// under your home, else absolute.
func PortablePath(local, templated, baseDir string) string {
	local = filepath.Clean(local)
	if local == filepath.Clean(templated) {
		return ""
	}
	rel, err := filepath.Rel(baseDir, local)
	if err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	home, err := os.UserHomeDir()
	if err == nil {
		rel, err = filepath.Rel(home, local)
		if err == nil && !strings.HasPrefix(rel, "..") {
			underHome := "~/" + filepath.ToSlash(rel)
			return underHome
		}
	}
	return local
}

// ManualPath is where a repos: or manifest entry's path puts repo key:
// absolute or ~-relative as given, otherwise under the repo's base_dir.
func (c *Config) ManualPath(key, path string) string {
	path = ExpandHome(path)
	if filepath.IsAbs(path) {
		cleaned := filepath.Clean(path)
		return cleaned
	}
	underBase := filepath.Join(ExpandHome(c.ResolveForRepo(key).BaseDir), path)
	return underBase
}

// loadManifest adds the shared manifest's repos to cfg.Repos, checked as
// repos: entries are: an account an entry names must be one of config's.
func loadManifest(_ context.Context, cfg *Config) error {
	if cfg.Manifest == "" {
		return nil
	}
	path := ExpandHome(cfg.Manifest)
	m, err := ReadManifest(path)
	if err != nil {
		err = &stepError{err}
		return err
	}
	for _, r := range m.Repos {
		if r.Account != "" && cfg.FindAccount(r.Account) == nil {
			err = &stepError{fmt.Errorf("manifest %s: repos entry %s names unknown account %q", path, r.Ref(), r.Account)}
			return err
		}
	}
	cfg.Repos = append(cfg.Repos, m.Repos...)
	return nil
}

// RepoEntry returns the repos: or shared-manifest entry for repo key.
func (c *Config) RepoEntry(key string) (ManualRepo, bool) {
	for _, r := range c.Repos {
		if manualKey(r) == key {
			return r, true
		}
	}
	return ManualRepo{}, false
}

// MatchesRepo reports whether a repos: entry, as a config file's YAML node,
// is repo key's.
func MatchesRepo(key string) func(*yaml.Node) bool {
	matches := func(n *yaml.Node) bool {
		var r ManualRepo
		same := n.Decode(&r) == nil && manualKey(r) == key
		return same
	}
	return matches
}

// manifestLock is the lock file for the manifest at path: in gitstead's cache
// directory, named for the manifest's path, never beside it, where it would
// end up committed to the dotfiles repo it sits in.
func manifestLock(path string) (string, error) {
	dir := filepath.Join(CacheDir(), "locks")
	err := os.MkdirAll(dir, 0o700)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(abs))
	lock := filepath.Join(dir, "manifest-"+hex.EncodeToString(sum[:8])+".lock")
	return lock, nil
}

// lockFile takes an exclusive flock on path, retrying until wait passes.
func lockFile(path string, wait time.Duration) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			f.Close()
			return nil, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}
