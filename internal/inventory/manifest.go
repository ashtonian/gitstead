package inventory

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"

	"gopkg.in/yaml.v3"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
)

// Export is the manifest of the tracked repos sel selects. A repo with no URL
// on record is left out.
func (s *Service) Export(sel reconcile.Selection) (config.Manifest, error) {
	keys, err := sel.Keys(s.cfg, s.st)
	if err != nil {
		return config.Manifest{}, err
	}
	manifest := config.Manifest{Repos: []config.ManualRepo{}}
	for _, key := range keys {
		repo := s.st.Repos[key]
		entry, ok := s.manifestEntry(key, repo, repo.Tags)
		if ok {
			manifest.Repos = append(manifest.Repos, entry)
		}
	}
	return manifest, nil
}

// ExportTo writes the manifest of the tracked repos sel selects to the file at
// path, and returns it.
func (s *Service) ExportTo(path string, sel reconcile.Selection) (config.Manifest, error) {
	manifest, err := s.Export(sel)
	if err != nil {
		return config.Manifest{}, err
	}
	data, err := yaml.Marshal(manifest)
	if err != nil {
		return config.Manifest{}, err
	}
	err = os.WriteFile(path, data, 0o600)
	if err != nil {
		return config.Manifest{}, err
	}
	return manifest, nil
}

// Unlisted are the manifest entries of the repos tracked by hand that neither
// config's repos: nor the manifest lists.
func (s *Service) Unlisted() []config.ManualRepo {
	listed := config.Manifest{Repos: s.cfg.Repos} // repos: entries and the manifest's
	entries := []config.ManualRepo{}
	for _, key := range slices.Sorted(maps.Keys(s.st.Repos)) {
		repo := s.st.Repos[key]
		if !repo.ManuallyAdded || listed.Has(key) {
			continue
		}
		entry, ok := s.manifestEntry(key, repo, repo.UserTags)
		if ok {
			entries = append(entries, entry)
		}
	}
	return entries
}

// SaveInManifest adds entries to the shared manifest config names, replacing
// those of the same repos.
func (s *Service) SaveInManifest(ctx context.Context, entries []config.ManualRepo) error {
	err := config.UpdateManifest(ctx, s.cfg.Manifest, func(m *config.Manifest) error {
		for _, entry := range entries {
			m.Upsert(entry)
		}
		return nil
	})
	if err != nil {
		err = fmt.Errorf("tracked, but not saved in the manifest %s: %w", s.cfg.Manifest, err)
		return err
	}
	return nil
}

// manifestEntry is repo key's manifest entry: its URL, tags, its path when
// config wouldn't put it there, and the account or key its own repos: or
// manifest entry binds it to. A repo with no URL on record has none.
func (s *Service) manifestEntry(key string, r *state.RepoState, tags []string) (config.ManualRepo, bool) {
	if r == nil || r.CloneURL == "" {
		return config.ManualRepo{}, false
	}
	templated, _ := reconcile.TemplatePath(s.cfg, key, r.Host, r.Owner, r.Name, r.FullName)
	base := config.ExpandHome(s.cfg.ResolveForRepo(key).BaseDir)
	entry := config.ManualRepo{URL: r.CloneURL, Tags: tags, Path: config.PortablePath(r.LocalPath, templated, base)}
	listed, ok := s.cfg.RepoEntry(key)
	if ok {
		entry.Account, entry.SSHKey = listed.Account, listed.SSHKey
	}
	return entry, true
}

// recordInManifest adds repo key, tracked by hand, to the shared manifest
// when config names one.
func (s *Service) recordInManifest(ctx context.Context, key string) error {
	if s.cfg.Manifest == "" {
		return nil
	}
	repo := s.st.Repos[key]
	if repo == nil || !repo.ManuallyAdded {
		return nil
	}
	entry, ok := s.manifestEntry(key, repo, repo.UserTags)
	if !ok {
		return nil
	}
	err := s.SaveInManifest(ctx, []config.ManualRepo{entry})
	return err
}

// dropFromManifest removes the repos with keys from the shared manifest when
// config names one.
func (s *Service) dropFromManifest(ctx context.Context, keys []string) error {
	if s.cfg.Manifest == "" || len(keys) == 0 {
		return nil
	}
	err := config.UpdateManifest(ctx, s.cfg.Manifest, func(m *config.Manifest) error {
		for _, key := range keys {
			m.Remove(key)
		}
		return nil
	})
	if err != nil {
		err = fmt.Errorf("removed, but still in the manifest %s: %w", s.cfg.Manifest, err)
		return err
	}
	return nil
}

// ImportOptions are how a manifest is imported.
type ImportOptions struct {
	// DryRun plans tracking each repo and changes nothing.
	DryRun bool
}

// ImportReporter hears what importing a manifest does while it goes on with
// the rest.
type ImportReporter interface {
	AddReporter
	// BindingKept hears that repo key, which its entry gives an account or
	// SSH key, was added to config's repos: to keep it.
	BindingKept(key string)
}

// Imported is what importing a manifest did.
type Imported struct {
	// Entries are the entries it went through, in order, but for those of
	// repos tracked already, which Tracked counts.
	Entries []ImportedEntry
	Tracked int
	// Config is the config as it is now: keeping an entry's account or key
	// changes it.
	Config *config.Config
}

// ImportedEntry is what importing one entry did. Err is why nothing was tried
// for it, nil when something was.
type ImportedEntry struct {
	Added Added
	Err   error
}

// Import tracks every repo the manifest at path lists that isn't tracked yet,
// cloning it or adopting the clone already where it goes. An entry that can't
// be is left out and the rest go on.
func (s *Service) Import(ctx context.Context, path string, opts ImportOptions, report ImportReporter) (Imported, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		err = fmt.Errorf("reading manifest: %w", err)
		return Imported{}, err
	}
	var manifest config.Manifest
	err = yaml.Unmarshal(data, &manifest)
	if err != nil {
		err = fmt.Errorf("parsing manifest: %w", err)
		return Imported{}, err
	}
	current := s
	var imported Imported
	for _, entry := range manifest.Repos {
		repo, tracked, entryErr := current.wantedOf(entry)
		if tracked {
			imported.Tracked++
			continue
		}
		if entryErr != nil {
			imported.Entries = append(imported.Entries, ImportedEntry{Err: entryErr})
			continue
		}
		// An entry's account or key is kept in config before its clone is
		// made, so the clone gets that account's identity and key, and keeps
		// them on every later run.
		bound := entry.Account != "" || entry.SSHKey != ""
		if bound && !opts.DryRun {
			keepErr := current.keepBinding(ctx, repo.id.Key(), entry, report)
			if keepErr != nil {
				keepErr = fmt.Errorf("%s: %w", entry.Ref(), keepErr)
				imported.Entries = append(imported.Entries, ImportedEntry{Err: keepErr})
				continue
			}
			cfg, loadErr := s.file.Load(ctx)
			if loadErr != nil {
				return Imported{}, loadErr
			}
			current = s.on(cfg)
		}
		wanted := reconcile.HandAdded(current.cfg, repo.id, repo.path, entry.Tags)
		added := current.add(ctx, wanted, opts.DryRun, report)
		imported.Entries = append(imported.Entries, ImportedEntry{Added: added})
	}
	imported.Config = current.cfg
	return imported, nil
}

// listedRepo is a repo a manifest entry lists, and where its clone goes.
type listedRepo struct {
	id   *repourl.Identity
	path string
}

// wantedOf is the repo entry lists, or that it is tracked already.
func (s *Service) wantedOf(entry config.ManualRepo) (repo listedRepo, tracked bool, err error) {
	err = repourl.CheckNoCredentials(entry.URL)
	if err != nil {
		return listedRepo{}, false, err
	}
	id, err := entry.Identity()
	if err != nil {
		err = fmt.Errorf("%s: %w", entry.Ref(), err)
		return listedRepo{}, false, err
	}
	if entry.Repo != "" {
		id.URL = id.SSHURL
		if s.cfg.CloneProtocolFor(id.Key(), "") == "https" {
			id.URL = id.HTTPSURL()
		}
	}
	_, exists := s.st.Repos[id.Key()]
	if exists {
		return listedRepo{}, true, nil
	}
	path := s.cfg.ManualPath(id.Key(), entry.Path)
	if entry.Path == "" {
		path, err = reconcile.TemplatePath(s.cfg, id.Key(), id.Host, id.Owner, id.Name, id.FullName)
		if err != nil {
			return listedRepo{}, false, err
		}
	}
	repo = listedRepo{id: id, path: path}
	return repo, false, nil
}

// keepBinding saves the account or SSH key a manifest entry binds repo key
// to, where config reads it from: the shared manifest when config names one,
// else config's repos:.
func (s *Service) keepBinding(ctx context.Context, key string, entry config.ManualRepo, report ImportReporter) error {
	if entry.Account != "" && s.cfg.FindAccount(entry.Account) == nil {
		err := fmt.Errorf("names unknown account %q", entry.Account)
		return err
	}
	if s.cfg.Manifest != "" {
		err := config.UpdateManifest(ctx, s.cfg.Manifest, func(m *config.Manifest) error {
			m.Upsert(entry)
			return nil
		})
		return err
	}
	doc, err := config.OpenDocument(s.file.Path())
	if err != nil {
		return err
	}
	err = doc.UpsertRepo(entry)
	if err != nil {
		return err
	}
	err = doc.Save(ctx)
	if err != nil {
		err = fmt.Errorf("its account or key must be kept in config, but adding it to %s's repos: failed (%w); add the entry there yourself, or point manifest: at a file to keep it in", s.file.Path(), err)
		return err
	}
	report.BindingKept(key)
	return nil
}
