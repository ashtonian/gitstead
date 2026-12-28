package cmd

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
	"gopkg.in/yaml.v3"
)

func (c *ManifestExportCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	keys, err := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}.Keys(cfg, st)
	if err != nil {
		return err
	}

	var m config.Manifest
	for _, key := range keys {
		e, ok := manifestEntry(cfg, key, st.Repos[key], st.Repos[key].Tags)
		if ok {
			m.Repos = append(m.Repos, e)
		}
	}

	if m.Repos == nil {
		m.Repos = []config.ManualRepo{}
	}
	out, err := yaml.Marshal(m)
	if err != nil {
		return err
	}
	if c.Out == "" {
		if rt.JSON {
			err = rt.Emit(m)
			return err
		}
		_, err = rt.Out.Write(out)
		return err
	}
	err = os.WriteFile(config.ExpandHome(c.Out), out, 0o600)
	if err != nil {
		return err
	}
	if !rt.Quiet {
		fmt.Fprintf(rt.Out, "Exported %d repos to %s\n", len(m.Repos), c.Out)
	}
	if rt.JSON {
		err = rt.Emit(map[string]any{"path": config.ExpandHome(c.Out), "repos": len(m.Repos)})
		return err
	}
	return nil
}

func (c *ManifestImportCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(config.ExpandHome(c.File))
	if err != nil {
		err = fmt.Errorf("reading manifest: %w", err)
		return err
	}
	var m config.Manifest
	err = yaml.Unmarshal(data, &m)
	if err != nil {
		err = fmt.Errorf("parsing manifest: %w", err)
		return err
	}

	// Importing locks the state per change, so this reads it unlocked.
	st, err := rt.LoadState()
	if err != nil {
		return err
	}

	added, skipped := 0, 0
	var errs []error
	for _, mr := range m.Repos {
		err = repourl.CheckNoCredentials(mr.URL)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		id, perr := mr.Identity()
		if perr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", mr.Ref(), perr))
			continue
		}
		if mr.Repo != "" {
			id.URL = id.SSHURL
			if cfg.CloneProtocolFor(id.Key(), "") == "https" {
				id.URL = id.HTTPSURL()
			}
		}
		_, exists := st.Repos[id.Key()]
		if exists {
			skipped++
			continue
		}
		dest := cfg.ManualPath(id.Key(), mr.Path)
		if mr.Path == "" {
			var derr error
			dest, derr = reconcile.TemplatePath(cfg, id.Key(), id.Host, id.Owner, id.Name, id.FullName)
			if derr != nil {
				errs = append(errs, derr)
				continue
			}
		}
		// An entry's account or key is kept in config before its clone is
		// made, so the clone gets that account's identity and key, and
		// keeps them on every later run.
		if (mr.Account != "" || mr.SSHKey != "") && !c.DryRun {
			err = keepBinding(ctx, rt, cfg, id.Key(), mr)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", mr.Ref(), err))
				continue
			}
			cfg, err = rt.ReloadConfig(ctx)
			if err != nil {
				return err
			}
		}
		d := reconcile.HandAdded(cfg, id, dest, mr.Tags)
		err = addByHand(ctx, rt, cfg, st, d, c.DryRun)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		added++
	}
	if !c.DryRun {
		fmt.Fprintf(rt.Out, "Imported %d repos (%d already tracked)\n", added, skipped)
	}
	for _, err := range errs {
		fmt.Fprintf(rt.Err, "  %v\n", err)
		rt.noteError(c.File, err)
	}
	err = rt.finishChanges(outcome(len(errs), added+len(errs), "manifest entries could not be imported"))
	return err
}

// manifestEntry is repo key's manifest entry: its URL, tags, its path when
// config wouldn't put it there, and the account or key its own repos: or
// manifest entry binds it to. A repo with no URL on record has none.
func manifestEntry(cfg *config.Config, key string, r *state.RepoState, tags []string) (config.ManualRepo, bool) {
	if r == nil || r.CloneURL == "" {
		return config.ManualRepo{}, false
	}
	templated, _ := reconcile.TemplatePath(cfg, key, r.Host, r.Owner, r.Name, r.FullName)
	base := config.ExpandHome(cfg.ResolveForRepo(key).BaseDir)
	e := config.ManualRepo{URL: r.CloneURL, Tags: tags, Path: config.PortablePath(r.LocalPath, templated, base)}
	listed, ok := cfg.RepoEntry(key)
	if ok {
		e.Account, e.SSHKey = listed.Account, listed.SSHKey
	}
	return e, true
}

// keepBinding saves the account or SSH key a manifest entry binds repo key
// to, where config reads it from: the shared manifest when config names one,
// else config's repos:.
func keepBinding(ctx context.Context, rt *Runtime, cfg *config.Config, key string, mr config.ManualRepo) error {
	if mr.Account != "" && cfg.FindAccount(mr.Account) == nil {
		err := fmt.Errorf("names unknown account %q", mr.Account)
		return err
	}
	if cfg.Manifest != "" {
		err := config.UpdateManifest(ctx, cfg.Manifest, func(m *config.Manifest) error {
			m.Upsert(mr)
			return nil
		})
		return err
	}
	doc, err := config.OpenDocument(rt.ConfigPath())
	if err != nil {
		return err
	}
	err = doc.UpsertRepo(mr)
	if err != nil {
		return err
	}
	err = doc.Save(ctx)
	if err != nil {
		err = fmt.Errorf("its account or key must be kept in config, but adding it to %s's repos: failed (%w); add the entry there yourself, or point manifest: at a file to keep it in", rt.ConfigPath(), err)
		return err
	}
	fmt.Fprintf(rt.Out, "  Added %s to %s's repos:, for its account or key\n", key, rt.ConfigPath())
	return nil
}

// recordInManifest adds the repos with keys, tracked by hand, to the shared
// manifest when config names one.
func recordInManifest(ctx context.Context, cfg *config.Config, st *state.State, keys ...string) error {
	if cfg.Manifest == "" {
		return nil
	}
	var entries []config.ManualRepo
	for _, key := range keys {
		r := st.Repos[key]
		if r == nil || !r.ManuallyAdded {
			continue
		}
		e, ok := manifestEntry(cfg, key, r, r.UserTags)
		if ok {
			entries = append(entries, e)
		}
	}
	if len(entries) == 0 {
		return nil
	}
	err := config.UpdateManifest(ctx, cfg.Manifest, func(m *config.Manifest) error {
		for _, e := range entries {
			m.Upsert(e)
		}
		return nil
	})
	if err != nil {
		err = fmt.Errorf("tracked, but not saved in the manifest %s: %w", cfg.Manifest, err)
		return err
	}
	return nil
}

// dropFromManifest removes the repos with keys from the shared manifest when
// config names one.
func dropFromManifest(ctx context.Context, cfg *config.Config, keys ...string) error {
	if cfg.Manifest == "" || len(keys) == 0 {
		return nil
	}
	err := config.UpdateManifest(ctx, cfg.Manifest, func(m *config.Manifest) error {
		for _, key := range keys {
			m.Remove(key)
		}
		return nil
	})
	if err != nil {
		err = fmt.Errorf("removed, but still in the manifest %s: %w", cfg.Manifest, err)
		return err
	}
	return nil
}

// Run saves each repo tracked by hand that neither config's repos: nor the
// manifest lists. With no manifest configured it prints them as repos:
// entries to add to config instead.
func (c *ManifestSaveCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	listed := config.Manifest{Repos: cfg.Repos} // repos: entries and the manifest's
	var keys []string
	var entries []config.ManualRepo
	for _, key := range slices.Sorted(maps.Keys(st.Repos)) {
		r := st.Repos[key]
		if !r.ManuallyAdded || listed.Has(key) {
			continue
		}
		e, ok := manifestEntry(cfg, key, r, r.UserTags)
		if ok {
			keys, entries = append(keys, key), append(entries, e)
		}
	}
	doc := struct {
		Manifest string              `json:"manifest,omitempty"`
		Saved    bool                `json:"saved"`
		Repos    []config.ManualRepo `json:"repos"`
	}{cfg.Manifest, false, entries}
	if len(entries) == 0 {
		fmt.Fprintln(rt.Out, "Every repo tracked by hand is already in config or the manifest.")
		doc.Repos = []config.ManualRepo{}
		err = rt.finish(doc, nil)
		return err
	}
	if cfg.Manifest == "" || c.DryRun {
		if rt.JSON {
			err = rt.Emit(doc)
			return err
		}
		if cfg.Manifest == "" {
			fmt.Fprintln(rt.Err, "No manifest: in config; these repos: entries make other machines track them too:")
		}
		out, marshalErr := yaml.Marshal(config.Manifest{Repos: entries})
		if marshalErr != nil {
			return marshalErr
		}
		_, err = rt.Out.Write(out)
		return err
	}
	err = recordInManifest(ctx, cfg, st, keys...)
	if err != nil {
		return err
	}
	fmt.Fprintf(rt.Out, "Saved %d repos in %s\n", len(entries), rt.tildify(cfg.Manifest))
	doc.Saved = true
	err = rt.finish(doc, nil)
	return err
}
