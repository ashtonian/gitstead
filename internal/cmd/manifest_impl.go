package cmd

import (
	"context"
	"fmt"

	"gopkg.in/yaml.v3"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/inventory"
	"github.com/ashtonian/gitstead/internal/reconcile"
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
	service := rt.inventory(ctx, cfg, st)
	sel := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}
	if c.Out == "" {
		manifest, exportErr := service.Export(sel)
		if exportErr != nil {
			return exportErr
		}
		if rt.JSON {
			err = rt.Emit(manifest)
			return err
		}
		err = rt.printManifest(manifest)
		return err
	}
	path := config.ExpandHome(c.Out)
	manifest, err := service.ExportTo(path, sel)
	if err != nil {
		return err
	}
	if !rt.Quiet {
		fmt.Fprintf(rt.Out, "Exported %d repos to %s\n", len(manifest.Repos), c.Out)
	}
	if rt.JSON {
		err = rt.Emit(map[string]any{"path": path, "repos": len(manifest.Repos)})
		return err
	}
	return nil
}

// printManifest prints manifest as the file it would be.
func (rt *Runtime) printManifest(manifest config.Manifest) error {
	out, err := yaml.Marshal(manifest)
	if err != nil {
		return err
	}
	_, err = rt.Out.Write(out)
	return err
}

func (c *ManifestImportCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	// Importing locks the state per change, so this reads it unlocked.
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	opts := inventory.ImportOptions{DryRun: c.DryRun}
	imported, err := rt.inventory(ctx, cfg, st).Import(ctx, config.ExpandHome(c.File), opts, addReporter{rt})
	if err != nil {
		return err
	}
	rt.useConfig(imported.Config)
	var errs []error
	for _, entry := range imported.Entries {
		entryErr := addedOutcome(entry.Added, entry.Err)
		if entryErr != nil {
			errs = append(errs, entryErr)
		}
	}
	added := len(imported.Entries) - len(errs)
	if !c.DryRun {
		fmt.Fprintf(rt.Out, "Imported %d repos (%d already tracked)\n", added, imported.Tracked)
	}
	for _, entryErr := range errs {
		fmt.Fprintf(rt.Err, "  %v\n", entryErr)
		rt.noteError(c.File, entryErr)
	}
	err = rt.finishChanges(outcome(len(errs), len(imported.Entries), "manifest entries could not be imported"))
	return err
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
	service := rt.inventory(ctx, cfg, st)
	entries := service.Unlisted()
	doc := struct {
		Manifest string              `json:"manifest,omitempty"`
		Saved    bool                `json:"saved"`
		Repos    []config.ManualRepo `json:"repos"`
	}{cfg.Manifest, false, entries}
	if len(entries) == 0 {
		fmt.Fprintln(rt.Out, "Every repo tracked by hand is already in config or the manifest.")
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
		err = rt.printManifest(config.Manifest{Repos: entries})
		return err
	}
	err = service.SaveInManifest(ctx, entries)
	if err != nil {
		return err
	}
	fmt.Fprintf(rt.Out, "Saved %d repos in %s\n", len(entries), rt.tildify(cfg.Manifest))
	doc.Saved = true
	err = rt.finish(doc, nil)
	return err
}
