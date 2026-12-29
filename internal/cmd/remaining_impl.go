package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/inventory"
	"github.com/ashtonian/gitstead/internal/jump"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
)

func (c *RemoveCmd) Run(ctx context.Context, rt *Runtime) error {
	_, err := openConfig(ctx, rt)
	if err != nil {
		return err
	}
	sel := reconcile.Selection{Repos: c.Pattern, Tag: c.Tag, Set: c.Set}
	if sel.Empty() {
		err = fmt.Errorf("specify a repo pattern, --tag, or --set")
		return err
	}

	// Unlocked through the prompt and the archiving; the untracking is one
	// locked write at the end.
	s, err := open(ctx, rt)
	if err != nil {
		return err
	}
	cfg, st := s.cfg, s.st

	toRemove, err := sel.Keys(cfg, st)
	if err != nil {
		return err
	}
	if len(toRemove) == 0 {
		err = fmt.Errorf("no repos matched")
		return err
	}

	if !c.Yes && rt.JSON {
		err = errNeedsYes("remove")
		return err
	}
	if !c.Yes {
		fmt.Fprintf(rt.Out, "Will remove %d repos from tracking:\n", len(toRemove))
		for _, k := range toRemove {
			fmt.Fprintf(rt.Out, "  %s\n", k)
		}
		switch {
		case c.Delete:
			fmt.Fprintf(rt.Out, "  (will also delete from disk; unique work is archived to %s first)\n", cfg.Backup.ArchiveDir)
			printReposIgnored(ctx, rt.Out, rt.archives(s), st, toRemove)
		case c.Archive:
			fmt.Fprintf(rt.Out, "  (will also move each clone into %s)\n", cfg.Backup.ArchiveDir)
		}
		fmt.Fprint(rt.Out, "Continue? (y/n): ")
		if !readYes(rt.In) {
			fmt.Fprintln(rt.Out, "Cancelled.")
			return nil
		}
	}

	fate := inventory.LeaveClone
	switch {
	case c.Delete:
		fate = inventory.DeleteClone
	case c.Archive:
		fate = inventory.ArchiveClone
	}
	removed, err := rt.inventory(s).Remove(ctx, toRemove, fate, removeReporter{rt})
	if err != nil {
		return err
	}
	var (
		kept     []targetError
		keptErrs []error
		keptKeys []string
	)
	for _, k := range removed.Kept {
		kept = append(kept, targetError{k.Repo, k.Err.Error()})
		keptErrs, keptKeys = append(keptErrs, k.Err), append(keptKeys, k.Repo)
	}
	doc := struct {
		Removed  []string             `json:"removed"`
		Kept     []targetError        `json:"kept,omitempty"`
		Archives []state.ArchiveEntry `json:"archives,omitempty"`
	}{nonNil(removed.Repos), kept, removed.Archives}
	keptErr := outcomeOf(keptErrs, len(toRemove), "repos could not be deleted or archived and are still tracked: %s", strings.Join(keptKeys, ", "))
	err = rt.finish(doc, errors.Join(keptErr, removed.ManifestErr))
	return err
}

func (c *ConfigCmd) Run(ctx context.Context, rt *Runtime) error {
	if c.ShowPath {
		fmt.Fprintln(rt.Out, rt.ConfigPath())
		doc := map[string]string{"path": rt.ConfigPath()}
		err := rt.finish(doc, nil)
		return err
	}
	if c.Validate {
		s, err := openConfig(ctx, rt)
		if err != nil {
			return err
		}
		fmt.Fprintln(rt.Out, "Config is valid.")
		doc := map[string]any{"path": rt.ConfigPath(), "files": s.cfg.Files(), "valid": true}
		err = rt.finish(doc, nil)
		return err
	}
	if c.Edit && rt.JSON {
		err := errNoJSON("config --edit")
		return err
	}
	if c.Edit {
		// A config that doesn't load is what you'd be editing to fix.
		s, _ := openConfig(ctx, rt)
		editor := rt.editor(s.cfg)
		if editor == "" {
			editor = "vi"
		}
		path := rt.ConfigPath()
		streams := jump.Streams{In: rt.In, Out: rt.Out, Err: rt.Err}
		err := jump.RunEditor(ctx, streams, editor, path, filepath.Dir(path))
		return err
	}

	s, err := openConfig(ctx, rt)
	if err != nil {
		return err
	}
	cfg := s.cfg

	if c.ForRepo != "" {
		err = c.showForRepo(rt, cfg)
		return err
	}

	// Print full resolved config (--redact blanks inline provider tokens so the
	// output is safe to share / carry to another machine; token_env and
	// token_command are references, not secrets, so they're kept).
	if c.Redact {
		for i := range cfg.Providers {
			if cfg.Providers[i].Token != "" {
				cfg.Providers[i].Token = "REDACTED"
			}
		}
	}
	// This machine's section is already laid over the rest; the others'
	// are only named.
	machine, applied := cfg.MachineSection()
	sections := cfg.MachineNames()
	effective := *cfg
	effective.Machines = nil
	out, err := yaml.Marshal(&effective)
	if err != nil {
		return err
	}
	files := cfg.Files()
	if rt.JSON {
		// The config file's own keys, not Go's field names.
		var doc map[string]any
		err = yaml.Unmarshal(out, &doc)
		if err != nil {
			return err
		}
		doc["files"] = files
		if len(sections) > 0 {
			doc["machine_applied"] = applied
		}
		err = rt.Emit(doc)
		return err
	}
	if len(files) == 0 {
		fmt.Fprintf(rt.Out, "# No config file at %s: the defaults and environment apply.\n", rt.tildify(rt.ConfigPath()))
	} else {
		shown := make([]string, len(files))
		for i, f := range files {
			shown[i] = rt.tildify(f)
		}
		fmt.Fprintf(rt.Out, "# Files read, in merge order: %s\n", strings.Join(shown, ", "))
	}
	switch {
	case applied && len(cfg.Machines[machine].Aliases) > 0:
		fmt.Fprintf(rt.Out, "# Machine %q, also %s: its machines: section is applied below (sections: %s).\n", machine, strings.Join(cfg.Machines[machine].Aliases, ", "), strings.Join(sections, ", "))
	case applied:
		fmt.Fprintf(rt.Out, "# Machine %q: its machines: section is applied below (sections: %s).\n", machine, strings.Join(sections, ", "))
	case len(sections) > 0:
		fmt.Fprintf(rt.Out, "# Machine %q has no machines: section; the top-level settings apply (sections: %s).\n", machine, strings.Join(sections, ", "))
	}
	fmt.Fprint(rt.Out, string(out))
	return nil
}

// showForRepo prints the config as it resolves for the repo --for-repo
// names.
func (c *ConfigCmd) showForRepo(rt *Runtime, cfg *config.Config) error {
	rule := ""
	s, err := openState(rt)
	if err == nil {
		r, ok := s.st.Repos[c.ForRepo]
		if ok {
			rule = r.DiscoveredBy
		}
	}
	resolved := cfg.ResolveForRepo(c.ForRepo)
	remoteSync := cfg.RemoteSyncFor(c.ForRepo, rule)
	account := cfg.AccountFor(c.ForRepo, rule)
	sshKey := cfg.ResolveSSHKey(c.ForRepo, rule)
	if rt.JSON {
		doc := map[string]any{
			"repo": c.ForRepo, "discovered_by": rule, "path_template": resolved.PathTemplate,
			"ssh_key": sshKey,
		}
		// Each section as the config file spells it: its keys, and
		// durations such as "5m0s".
		sections := map[string]any{
			"sync": resolved.Sync, "backup": resolved.Backup, "remote_sync": remoteSync,
			"clone": cfg.CloneFor(c.ForRepo, rule), "hooks": cfg.HooksFor(c.ForRepo, rule), "mirror": cfg.MirrorFor(c.ForRepo, rule),
		}
		for key, section := range sections {
			spelled, spellErr := asConfigValue(section)
			if spellErr != nil {
				return spellErr
			}
			doc[key] = spelled
		}
		if account != nil {
			doc["account"] = account.Name
			doc["user.name"], doc["user.email"] = account.Git.Name, account.Git.Email
		}
		err = rt.Emit(doc)
		return err
	}
	fmt.Fprintf(rt.Out, "Resolved config for %s:\n", c.ForRepo)
	if rule != "" {
		fmt.Fprintf(rt.Out, "  discovered_by: %s\n", rule)
	}
	fmt.Fprintf(rt.Out, "  path_template: %s\n", resolved.PathTemplate)
	fmt.Fprintf(rt.Out, "  ssh_key: %s\n", sshKey)
	if account == nil {
		fmt.Fprintln(rt.Out, "  account: (none; your global git identity applies)")
	}
	if account != nil {
		fmt.Fprintf(rt.Out, "  account: %s\n", account.Name)
		fmt.Fprintf(rt.Out, "  user.name: %s\n", cmp.Or(account.Git.Name, "(inherited)"))
		fmt.Fprintf(rt.Out, "  user.email: %s\n", cmp.Or(account.Git.Email, "(inherited)"))
	}
	fmt.Fprintf(rt.Out, "  sync.timeout_per_repo: %s\n", resolved.Sync.TimeoutPerRepo)
	fmt.Fprintf(rt.Out, "  sync.min_fetch_interval: %s\n", resolved.Sync.MinFetchInterval)
	fmt.Fprintf(rt.Out, "  backup.enabled: %v\n", resolved.Backup.Enabled)
	fmt.Fprintf(rt.Out, "  backup.strategy: %s\n", resolved.Backup.Strategy)
	fmt.Fprintf(rt.Out, "  remote_sync.enabled: %v\n", remoteSync.Enabled)
	return nil
}

// asConfigValue is v as config spells it, for JSON: marshalled by its YAML
// keys, so a duration reads "5m0s" and a field its config key.
func asConfigValue(v any) (any, error) {
	data, err := yaml.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	err = yaml.Unmarshal(data, &out)
	return out, err
}
