package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/ctxutil"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"gopkg.in/yaml.v3"
)

func (c *RemoveCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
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
	st, err := rt.LoadState()
	if err != nil {
		return err
	}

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
			printReposIgnored(ctx, rt.Out, cfg, st, toRemove)
		case c.Archive:
			fmt.Fprintf(rt.Out, "  (will also move each clone into %s)\n", cfg.Backup.ArchiveDir)
		}
		fmt.Fprint(rt.Out, "Continue? (y/n): ")
		if !readYes(rt.In) {
			fmt.Fprintln(rt.Out, "Cancelled.")
			return nil
		}
	}

	var kept []targetError
	var keptErrs []error
	keep := func(key string, cause error) {
		fmt.Fprintf(rt.Err, "  %s: kept and still tracked: %v\n", key, cause)
		kept = append(kept, targetError{key, cause.Error()})
		keptErrs = append(keptErrs, cause)
	}
	var archives []state.ArchiveEntry
	untrack := map[string]string{} // key -> the path it was removed at
	take := repoTaker(cfg, st)
	// Each clone is taken -- locked, and checked against state as it is
	// then -- for as long as deleting or archiving it takes, so no workspace
	// copy is made from it meanwhile.
	removeOne := func(key string, repo *state.RepoState) error {
		removeErr := st.CheckRemovable(key)
		if removeErr != nil {
			return removeErr
		}
		if !c.Delete && !c.Archive || repo.LocalPath == "" {
			untrack[key] = repo.LocalPath
			return nil
		}
		taken, removeErr := take(ctx, key, repo.LocalPath)
		if removeErr != nil {
			return removeErr
		}
		defer taken.release()
		rctx, cancel := ctxutil.WithTimeout(ctx, cfg.Sync.CloneTimeout)
		defer cancel()
		timedOut := func(cause error) error {
			bounded := ctxutil.TimedOut(rctx, cause, "archiving "+repo.LocalPath, cfg.Sync.CloneTimeout, "sync.clone_timeout")
			return bounded
		}
		if !c.Delete {
			entry, archiveErr := archiveClone(rctx, rt.Logger(ctx), cfg.Backup.ArchiveDir, key, repo.LocalPath, rt.Now())
			if archiveErr != nil {
				archiveErr = timedOut(archiveErr)
				return archiveErr
			}
			if entry != nil {
				fmt.Fprintf(rt.Out, "  Moved %s to %s (gitstead archives restore %s)\n", repo.LocalPath, entry.Path, entry.ID)
				archives = append(archives, *entry)
			}
			untrack[key] = repo.LocalPath
			return nil
		}
		rules := ignoredRules(cfg, key)
		went, removeErr := ignoredOfRepo(rctx, repo.LocalPath, rules)
		if removeErr != nil {
			removeErr = timedOut(removeErr)
			return removeErr
		}
		opts := gitops.RemoveOptions{KeepHistory: taken.leansOn, Repo: key, Guard: taken.guard, Ignored: rules, Now: rt.Now}
		archived, removeErr := gitops.RemoveClone(rctx, repo.LocalPath, cfg.Backup.ArchiveDir, key, opts)
		if removeErr != nil {
			removeErr = timedOut(removeErr)
			return removeErr
		}
		if archived != "" {
			fmt.Fprintf(rt.Out, "  Archived unique work of %s to %s\n", key, archived)
			entry := archiveEntry(archived, key, repo.LocalPath)
			archives = append(archives, entry)
		}
		if went != "" {
			went = ", with " + went
		}
		fmt.Fprintf(rt.Out, "  Deleted %s%s\n", repo.LocalPath, went)
		untrack[key] = repo.LocalPath
		return nil
	}
	for _, key := range toRemove {
		err = removeOne(key, st.Repos[key])
		if err != nil {
			keep(key, err)
		}
	}

	tookClones := c.Delete || c.Archive
	var stillTracked []string
	untrackAll := func(fresh *state.State) error {
		fresh.Archives = append(fresh.Archives, archives...)
		stillTracked = nil
		for key, path := range untrack {
			repo := fresh.Repos[key]
			if repo == nil {
				continue
			}
			// A repo moved meanwhile wasn't the one deleted, and one a
			// workspace started using meanwhile is still needed.
			unmoved := !tookClones || repo.LocalPath == path
			removable := fresh.CheckRemovable(key) == nil
			if unmoved && removable {
				delete(fresh.Repos, key)
				continue
			}
			stillTracked = append(stillTracked, key)
		}
		return nil
	}
	err = st.Update(ctx, cfg.LockTimeout, untrackAll)
	if err != nil {
		return err
	}
	changed := errors.New("its clone was taken, but it changed in state meanwhile -- moved, or a workspace copy made from it")
	for _, key := range stillTracked {
		keep(key, changed)
	}
	removed := []string{}
	for _, key := range toRemove {
		_, ok := untrack[key]
		if ok && st.Repos[key] == nil {
			removed = append(removed, key)
			rt.journal(ctx).Record(ctx, "remove", key, "")
			fmt.Fprintf(rt.Out, "  Removed %s\n", key)
		}
	}
	keptKeys := make([]string, 0, len(kept))
	for _, k := range kept {
		keptKeys = append(keptKeys, k.Target)
	}
	// Other machines reading the manifest no longer clone it; the ones that
	// have it keep it, as with a repos: entry dropped.
	keptErr := outcomeOf(keptErrs, len(toRemove), "repos could not be deleted or archived and are still tracked: %s", strings.Join(keptKeys, ", "))
	manifestErr := dropFromManifest(ctx, cfg, removed...)
	err = errors.Join(keptErr, manifestErr)
	doc := struct {
		Removed  []string             `json:"removed"`
		Kept     []targetError        `json:"kept,omitempty"`
		Archives []state.ArchiveEntry `json:"archives,omitempty"`
	}{removed, kept, archives}
	err = rt.finish(doc, err)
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
		cfg, err := rt.LoadConfig(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintln(rt.Out, "Config is valid.")
		doc := map[string]any{"path": rt.ConfigPath(), "files": cfg.Files(), "valid": true}
		err = rt.finish(doc, nil)
		return err
	}
	if c.Edit && rt.JSON {
		err := errNoJSON("config --edit")
		return err
	}
	if c.Edit {
		// A config that doesn't load is what you'd be editing to fix.
		cfg, _ := rt.LoadConfig(ctx)
		editor := editorFor(rt.Getenv, cfg)
		if editor == "" {
			editor = "vi"
		}
		path := rt.ConfigPath()
		err := runEditor(rt.In, rt.Out, rt.Err, editor, path, filepath.Dir(path))
		return err
	}

	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}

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
	st, err := rt.LoadState()
	if err == nil {
		r, ok := st.Repos[c.ForRepo]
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

// detectGitHubCLI returns the logged-in GitHub user if the gh CLI is installed
// and authenticated (so `gh auth token` works), else ("", false). clone uses
// it to search github.com with no provider configured.
func detectGitHubCLI(ctx context.Context, rt *Runtime) (string, bool) {
	_, err := exec.LookPath("gh")
	if err != nil {
		return "", false
	}
	// Each call is bounded as a provider's API requests are.
	timeout := config.Defaults().Sync.APITimeout
	cfg, err := rt.LoadConfig(ctx)
	if err == nil {
		timeout = cfg.Sync.APITimeout
	}
	gh := func(args ...string) ([]byte, error) {
		cctx, cancel := ctxutil.WithTimeout(ctx, timeout)
		defer cancel()
		command := exec.CommandContext(cctx, "gh", args...)
		stdout, runErr := command.Output()
		return stdout, runErr
	}
	// Pin to github.com: a user whose gh default host is GitHub Enterprise would
	// otherwise get a github.com provider pointed at the wrong account/host.
	_, err = gh("auth", "token", "--hostname", "github.com")
	if err != nil {
		return "", false
	}
	out, err := gh("api", "user", "--hostname", "github.com", "--jq", ".login")
	if err != nil {
		return "", false
	}
	login := strings.TrimSpace(string(out))
	if login == "" {
		return "", false
	}
	return login, true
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
