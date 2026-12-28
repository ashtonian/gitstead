package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"charm.land/huh/v2"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/discovery"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/shellutil"
	"github.com/ashtonian/gitstead/internal/state"
)

func (c *CloneCmd) Run(ctx context.Context, rt *Runtime) error {
	selecting := c.Org != "" || c.User != "" || c.Group != "" || c.Query != "" || c.Mine
	filtering := len(c.Language) > 0 || len(c.Topic) > 0 || len(c.Name) > 0 || c.NamePattern != "" || c.Visibility != "" || c.Forks || c.Archived ||
		c.Provider != "" || c.Save != "" || c.NoSave || c.DryRun
	switch {
	case c.URL != "" && (selecting || filtering):
		err := errors.New("give a repo URL or a selection (--org, --user, --group, --mine, --query), not both")
		return err
	case c.URL == "" && !selecting:
		err := errors.New("give a repo URL, or select repos with --org, --user, --group, --mine or --query")
		return err
	case selecting && c.Path != "":
		err := errors.New("--path places one repo; a selection's repos go where config puts each")
		return err
	case c.Save != "" && c.NoSave:
		err := errors.New("--save and --no-save contradict each other")
		return err
	}
	if selecting {
		err := c.cloneSelection(ctx, rt)
		return err
	}

	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}

	err = repourl.CheckNoCredentials(c.URL)
	if err != nil {
		return err
	}
	id, err := repourl.Parse(c.URL)
	if err != nil {
		err = fmt.Errorf("parsing URL: %w", err)
		return err
	}
	_, tracked := st.Repos[id.Key()]
	if tracked {
		err = fmt.Errorf("repo %s is already tracked", id.Key())
		return err
	}

	var dest string
	if c.Path == "" {
		dest, err = reconcile.TemplatePath(cfg, id.Key(), id.Host, id.Owner, id.Name, id.FullName)
	} else {
		dest, err = filepath.Abs(config.ExpandHome(c.Path))
	}
	if err != nil {
		return err
	}
	err = rt.finishChanges(addByHand(ctx, rt, cfg, st, reconcile.HandAdded(cfg, id, dest, splitTags(c.Tag)), false))
	return err
}

// addByHand plans tracking one repo added by hand -- cloning it, or adopting
// the clone already at its path -- and applies the plan unless dryRun. A repo
// it tracks goes in the shared manifest, if config names one, so every
// machine reading it has the repo too.
func addByHand(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, d reconcile.Repo, dryRun bool) error {
	desired := map[string]reconcile.Repo{d.Key: d}
	seen := reconcile.Observe(ctx, reconcile.RepoPaths(desired, st), 1, cfg.Sync.InspectTimeout)
	planned := rt.repoPlanner(cfg, st).PlanRepos(desired, st, seen, false)
	if dryRun {
		printPlan(rt.Out, rt.home(), planned, "all")
		err := blockedErr(planned)
		return err
	}
	printDriftAndBlocked(rt.Out, rt.home(), planned)
	applied := rt.converger(ctx, cfg, st).Apply(ctx, converge.RepoPlan(planned), plan.All)
	rt.noteChanges(applied)
	printResults(rt.Out, rt.Err, rt.home(), applied.Results, resultsEach)
	err := errors.Join(changesOutcome(applied), recordInManifest(ctx, cfg, st, d.Key))
	return err
}

func splitTags(s string) []string {
	if s == "" {
		return nil
	}
	tags := strings.Split(s, ",")
	return tags
}

// cloneSelection clones every repo the selection finds that isn't tracked
// yet. Saved as a discovery rule, the selection keeps working: every sync
// clones what newly matches. Unsaved, its repos are added by hand -- kept
// where they are, never judged stale, and in the shared manifest when there
// is one -- as if each had been cloned by its URL.
func (c *CloneCmd) cloneSelection(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	provider, inConfig, err := c.provider(ctx, rt, cfg)
	if err != nil {
		return err
	}
	rule := c.rule(cfg, provider)
	trial := withRule(cfg, provider, inConfig, rule)
	err = config.Check(trial)
	if err != nil {
		err = fmt.Errorf("the selection: %w", err)
		return err
	}

	if !rt.Quiet {
		fmt.Fprintf(rt.Out, "Searching %s on %s...\n", c.what(), provider.Host())
	}
	results, discovered, err := discovery.RunDiscovery(ctx, trial, rule.Name, "")
	if err != nil {
		return err
	}
	for _, r := range results {
		if r.Err != nil {
			return r.Err
		}
		for _, w := range r.Warnings {
			fmt.Fprintf(rt.Err, "warning: %s\n", w)
		}
		for _, why := range r.Incomplete {
			fmt.Fprintf(rt.Err, "warning: the search may be missing repos: %s\n", why)
		}
	}
	var found, tracked []string
	for _, key := range slices.Sorted(maps.Keys(discovered)) {
		if st.Repos[key] != nil {
			tracked = append(tracked, key)
		} else {
			found = append(found, key)
		}
	}
	fmt.Fprintf(rt.Out, "%d %s match", len(discovered), human.Plural(len(discovered), "repo", "repos"))
	if len(tracked) > 0 {
		fmt.Fprintf(rt.Out, ", %d tracked already", len(tracked))
	}
	fmt.Fprintln(rt.Out, ":")
	for _, key := range found {
		fmt.Fprintf(rt.Out, "  + %s\n", key)
	}
	if c.DryRun {
		err = rt.finish(map[string]any{"rule": rule.Name, "provider": provider.Name, "new": nonNil(found), "tracked": nonNil(tracked)}, nil)
		return err
	}

	interactive := !rt.JSON && isTerminal(rt.In)
	if interactive && len(found) > 0 {
		kept, chooseErr := chooseClones(rt, found)
		if errors.Is(chooseErr, huh.ErrUserAborted) || chooseErr == nil && len(kept) == 0 {
			fmt.Fprintln(rt.Out, "Cancelled; nothing cloned.")
			return nil
		}
		if chooseErr != nil {
			return chooseErr
		}
		// What was picked off stays off: the rule, if kept, skips it.
		for _, key := range found {
			if !slices.Contains(kept, key) {
				rule.Skip = append(rule.Skip, discovered[key].Name)
				delete(discovered, key)
			}
		}
		found = kept
	}

	save := c.Save != ""
	if !save && !c.NoSave && interactive {
		save = true
		err = rt.runField(huh.NewConfirm().
			Title(fmt.Sprintf("Keep this selection, as discovery rule %q?", rule.Name)).
			Description("Every sync then clones what newly matches. Without it, these repos are tracked as cloned by hand.").
			Value(&save))
		if err != nil && !errors.Is(err, huh.ErrUserAborted) {
			return err
		}
		if errors.Is(err, huh.ErrUserAborted) {
			fmt.Fprintln(rt.Out, "Cancelled; nothing cloned.")
			return nil
		}
	}
	if save {
		err = saveRule(ctx, rt, provider, inConfig, rule)
		if err != nil {
			return err
		}
		fmt.Fprintf(rt.Out, "Saved discovery rule %q in %s\n", rule.Name, rt.tildify(rt.ConfigPath()))
		cfg, err = rt.ReloadConfig(ctx)
		if err != nil {
			return err
		}
		trial = cfg
	}
	if len(found) == 0 {
		fmt.Fprintln(rt.Out, "Nothing new to clone.")
		err = rt.finishChanges(nil)
		return err
	}

	desired, blocked := reconcile.Repos(trial, st, discovered, discovery.StaleScope{})
	for key, d := range desired {
		if !slices.Contains(found, key) {
			delete(desired, key)
			continue
		}
		if !save {
			// Added by hand: the rule goes with this run, so its tags become
			// the repo's own and its path and URL the recorded ones.
			d.Pinned, d.Rule, d.UserTags = true, "", rule.Tags
			desired[key] = d
		}
	}
	seen := reconcile.Observe(ctx, reconcile.RepoPaths(desired, st), cfg.Concurrency, cfg.Sync.InspectTimeout)
	planned := rt.repoPlanner(cfg, st).PlanRepos(desired, st, seen, false)
	planned.Blocked = append(planned.Blocked, blocked...)
	printDriftAndBlocked(rt.Out, rt.home(), planned)
	applied := rt.converger(ctx, cfg, st).Apply(ctx, converge.RepoPlan(planned), plan.Safe)
	rt.noteChanges(applied)
	printResults(rt.Out, rt.Err, rt.home(), applied.Results, resultsEach)
	errs := []error{changesOutcome(applied)}
	if !save {
		for _, key := range found {
			errs = append(errs, recordInManifest(ctx, cfg, st, key))
		}
	}
	err = rt.finishChanges(errors.Join(errs...))
	return err
}

// what names what the selection searches: acme's repos, your own, or a
// search's results.
func (c *CloneCmd) what() string {
	switch {
	case c.Org != "":
		described := c.Org + "'s repos"
		return described
	case c.User != "":
		described := c.User + "'s repos"
		return described
	case c.Group != "":
		described := c.Group + "'s projects"
		return described
	case c.Mine:
		return "your own repos"
	}
	described := fmt.Sprintf("for %q", c.Query)
	return described
}

// chooseClones asks whether to clone all of keys, some of them, or none, and
// returns the ones to clone.
func chooseClones(rt *Runtime, keys []string) ([]string, error) {
	choice := "all"
	err := rt.runField(huh.NewSelect[string]().
		Title(fmt.Sprintf("Clone %s?", human.Plural(len(keys), "this repo", fmt.Sprintf("these %d repos", len(keys))))).
		Options(
			huh.NewOption("Yes, all of them", "all"),
			huh.NewOption("Pick from the list", "pick"),
			huh.NewOption("No", "none"),
		).Value(&choice))
	if err != nil {
		return nil, err
	}
	switch choice {
	case "all":
		return keys, nil
	case "pick":
		picked, pickErr := pickRepos(rt, "Which to clone", keys)
		return picked, pickErr
	}
	return nil, nil
}

// provider is the provider a selection searches: --provider's, the only
// configured one, or, with none configured, github.com, reading its token
// from gh when gh is logged in there and GITHUB_TOKEN isn't set. inConfig
// reports whether config has it already.
func (c *CloneCmd) provider(ctx context.Context, rt *Runtime, cfg *config.Config) (p config.Provider, inConfig bool, err error) {
	names := make([]string, len(cfg.Providers))
	for i, p := range cfg.Providers {
		if p.Name == c.Provider {
			return p, true, nil
		}
		names[i] = p.Name
	}
	switch {
	case c.Provider != "":
		err = fmt.Errorf("no provider %q in config (it has: %s)", c.Provider, cmp.Or(strings.Join(names, ", "), "none"))
		return p, false, err
	case len(cfg.Providers) == 1:
		return cfg.Providers[0], true, nil
	case len(cfg.Providers) > 1:
		err = fmt.Errorf("config has several providers (%s); pick one with --provider", strings.Join(names, ", "))
		return p, false, err
	}
	p = config.Provider{Name: "github.com", Type: "github"}
	if rt.Getenv("GITHUB_TOKEN") == "" {
		login, ok := detectGitHubCLI(ctx, rt)
		if ok {
			p.TokenCommand = "gh auth token --hostname github.com --user " + shellutil.Quote(login)
		}
	}
	return p, false, nil
}

// rule is the discovery rule the selection describes, named by --save or
// after what it selects.
func (c *CloneCmd) rule(cfg *config.Config, provider config.Provider) config.DiscoveryRule {
	r := config.DiscoveryRule{
		Provider: provider.Name, Org: c.Org, User: c.User, Group: c.Group, Query: c.Query,
		Languages: c.Language, Topics: c.Topic, Names: c.Name, NamePattern: c.NamePattern, Visibility: c.Visibility,
		IncludeForks: c.Forks, IncludeArchived: c.Archived, Tags: splitTags(c.Tag),
	}
	if c.Mine && config.NormalizeProviderType(provider.Type) == "github" {
		r.Affiliation = []string{"owner"}
	}
	r.Name = c.Save
	if r.Name == "" {
		r.Name = ruleName(cfg, r, c.Mine)
	}
	return r
}

// ruleName names a selection after what it selects -- acme-go-service,
// acme-billing-payments -- unique among config's rules.
func ruleName(cfg *config.Config, r config.DiscoveryRule, mine bool) string {
	var parts []string
	switch {
	case r.Org != "":
		parts = append(parts, r.Org)
	case r.User != "":
		parts = append(parts, r.User)
	case r.Group != "":
		parts = append(parts, r.Group)
	case mine:
		parts = append(parts, "mine")
	default:
		parts = append(parts, "search")
	}
	parts = append(append(append(parts, r.Languages...), r.Topics...), r.Names...)
	base := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(strings.Join(parts, "-")), "-"), "-")
	taken := func(name string) bool {
		taken := slices.ContainsFunc(cfg.Discovery, func(d config.DiscoveryRule) bool {
			same := d.Name == name
			return same
		})
		return taken
	}
	name := base
	for i := 2; taken(name); i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return name
}

var nonSlug = regexp.MustCompile(`[^a-z0-9/]+`)

// withRule is cfg with rule, and its provider when config lacks it.
func withRule(cfg *config.Config, provider config.Provider, inConfig bool, rule config.DiscoveryRule) *config.Config {
	trial := *cfg
	if !inConfig {
		trial.Providers = append(slices.Clone(cfg.Providers), provider)
	}
	trial.Discovery = append(slices.Clone(cfg.Discovery), rule)
	updated := &trial
	return updated
}

// saveRule writes rule, and its provider when config lacks it, into the
// config file, editing it in place as setup does; Save checks the result
// loads, with the file's fragments, before writing it.
func saveRule(ctx context.Context, rt *Runtime, provider config.Provider, inConfig bool, rule config.DiscoveryRule) error {
	doc, err := config.OpenDocument(rt.ConfigPath())
	if err != nil {
		err = fmt.Errorf("saving discovery rule %q: %w", rule.Name, err)
		return err
	}
	if !inConfig {
		err = doc.Upsert("providers", config.Named(provider.Name), provider)
		if err != nil {
			return err
		}
	}
	err = doc.Upsert("discovery", config.Named(rule.Name), rule)
	if err != nil {
		return err
	}
	err = doc.Save(ctx)
	if err != nil {
		err = fmt.Errorf("saving discovery rule %q in %s (clone without saving with --no-save): %w", rule.Name, rt.ConfigPath(), err)
		return err
	}
	return nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
