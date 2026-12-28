package inventory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/ctxutil"
	"github.com/ashtonian/gitstead/internal/discovery"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/shellutil"
)

// SelectRequest is which repos to clone.
type SelectRequest struct {
	// Rule selects them, as a discovery rule does. With no Provider it is the
	// only one configured, or github.com when there is none; with no Name it
	// is named after what it selects.
	Rule config.DiscoveryRule
	// Mine selects the repos the provider's token owns.
	Mine bool
	// GitHubToken says that the environment has a token for github.com, which
	// then isn't asked of gh.
	GitHubToken bool
}

// Selection is the repos a discovery rule finds. Saved in config (SaveRule),
// the rule keeps working: every sync clones what newly matches.
type Selection struct {
	Provider config.Provider
	Rule     config.DiscoveryRule
	// New are the repos it found that aren't tracked yet, and Tracked those
	// that are, once Search has run.
	New, Tracked []string

	// cfg is config with the rule in it, and its provider, which is
	// configured when config had it already.
	cfg        *config.Config
	configured bool
	saved      bool
	found      map[string]discovery.Repo
}

// Select returns the selection req describes, checked as config would be with
// its rule in it.
func (s *Service) Select(ctx context.Context, req SelectRequest) (*Selection, error) {
	provider, configured, err := s.providerFor(ctx, req)
	if err != nil {
		return nil, err
	}
	rule := req.Rule
	rule.Provider = provider.Name
	if req.Mine && config.NormalizeProviderType(provider.Type) == "github" {
		rule.Affiliation = []string{"owner"}
	}
	if rule.Name == "" {
		rule.Name = ruleName(s.cfg, rule, req.Mine)
	}
	trial := withRule(s.cfg, provider, configured, rule)
	err = config.Check(trial)
	if err != nil {
		err = fmt.Errorf("the selection: %w", err)
		return nil, err
	}
	selection := &Selection{Provider: provider, Rule: rule, cfg: trial, configured: configured}
	return selection, nil
}

// Search runs sel's rule and fills in what it finds. Its results, with their
// warnings, come back with the error of a rule that failed too.
func (s *Service) Search(ctx context.Context, sel *Selection) ([]discovery.DiscoverResult, error) {
	results, found, err := discovery.RunDiscovery(ctx, sel.cfg, sel.Rule.Name, "")
	if err != nil {
		return nil, err
	}
	for i, r := range results {
		if r.Err != nil {
			return results[:i], r.Err
		}
	}
	sel.found = found
	for _, key := range slices.Sorted(maps.Keys(found)) {
		if s.st.Repos[key] != nil {
			sel.Tracked = append(sel.Tracked, key)
		} else {
			sel.New = append(sel.New, key)
		}
	}
	return results, nil
}

// Keep leaves only keys of the new repos in the selection. The others stay
// out: its rule, if saved, skips them.
func (sel *Selection) Keep(keys []string) {
	for _, key := range sel.New {
		if slices.Contains(keys, key) {
			continue
		}
		repo := sel.found[key]
		sel.Rule.Skip = append(sel.Rule.Skip, repo.Name)
		delete(sel.found, key)
	}
	sel.New = keys
}

// SaveRule writes sel's rule, and its provider when config lacks it, into the
// config file, editing it in place as setup does, and returns the config as it
// is then. Saving checks that the result loads, with the file's fragments,
// before writing it.
func (s *Service) SaveRule(ctx context.Context, sel *Selection) (*config.Config, error) {
	doc, err := config.OpenDocument(s.file.Path())
	if err != nil {
		err = fmt.Errorf("saving discovery rule %q: %w", sel.Rule.Name, err)
		return nil, err
	}
	if !sel.configured {
		err = doc.Upsert("providers", config.Named(sel.Provider.Name), sel.Provider)
		if err != nil {
			return nil, err
		}
	}
	err = doc.Upsert("discovery", config.Named(sel.Rule.Name), sel.Rule)
	if err != nil {
		return nil, err
	}
	err = doc.Save(ctx)
	if err != nil {
		err = fmt.Errorf("saving discovery rule %q in %s (clone without saving with --no-save): %w", sel.Rule.Name, s.file.Path(), err)
		return nil, err
	}
	cfg, err := s.file.Load(ctx)
	if err != nil {
		return nil, err
	}
	sel.cfg, sel.saved = cfg, true
	return cfg, nil
}

// CloneSelected clones the new repos of sel. With its rule saved they are that
// rule's; else they are added by hand -- kept where they are, never judged
// stale, and in the shared manifest when there is one -- as if each had been
// cloned by its URL.
func (s *Service) CloneSelected(ctx context.Context, sel *Selection, report AddReporter) Added {
	desired, blocked := reconcile.Repos(sel.cfg, s.st, sel.found, discovery.StaleScope{})
	for key, repo := range desired {
		if !slices.Contains(sel.New, key) {
			delete(desired, key)
			continue
		}
		if !sel.saved {
			// The rule goes with this run, so its tags become the repo's own
			// and its path and URL the recorded ones.
			repo.Pinned, repo.Rule, repo.UserTags = true, "", sel.Rule.Tags
			desired[key] = repo
		}
	}
	paths := reconcile.RepoPaths(desired, s.st)
	seen := reconcile.Observe(ctx, paths, s.cfg.Concurrency, s.cfg.Sync.InspectTimeout)
	planned := s.repos.PlanRepos(desired, s.st, seen, false)
	planned.Blocked = append(planned.Blocked, blocked...)
	report.Planned(planned)
	applied := s.changes.Apply(ctx, converge.RepoPlan(planned), plan.Safe)
	report.Applied(applied)
	added := Added{Applied: &applied}
	if sel.saved {
		return added
	}
	var errs []error
	for _, key := range sel.New {
		err := s.recordInManifest(ctx, key)
		errs = append(errs, err)
	}
	added.ManifestErr = errors.Join(errs...)
	return added
}

// providerFor is the provider a selection searches: the one its rule names,
// the only configured one, or, with none configured, github.com, reading its
// token from gh when gh is logged in there and the environment has none.
// configured reports whether config has it already.
func (s *Service) providerFor(ctx context.Context, req SelectRequest) (provider config.Provider, configured bool, err error) {
	wanted := req.Rule.Provider
	names := make([]string, len(s.cfg.Providers))
	for i, p := range s.cfg.Providers {
		if p.Name == wanted {
			return p, true, nil
		}
		names[i] = p.Name
	}
	have := strings.Join(names, ", ")
	if wanted != "" {
		err = fmt.Errorf("no provider %q in config (it has: %s)", wanted, cmp.Or(have, "none"))
		return config.Provider{}, false, err
	}
	switch len(s.cfg.Providers) {
	case 0:
	case 1:
		return s.cfg.Providers[0], true, nil
	default:
		err = fmt.Errorf("config has several providers (%s); pick one with --provider", have)
		return config.Provider{}, false, err
	}
	provider = config.Provider{Name: "github.com", Type: "github"}
	if !req.GitHubToken {
		login, ok := s.gitHubLogin(ctx)
		if ok {
			provider.TokenCommand = "gh auth token --hostname github.com --user " + shellutil.Quote(login)
		}
	}
	return provider, false, nil
}

// gitHubLogin returns the logged-in GitHub user if the gh CLI is installed and
// authenticated (so `gh auth token` works), else ("", false).
func (s *Service) gitHubLogin(ctx context.Context) (string, bool) {
	_, err := exec.LookPath("gh")
	if err != nil {
		return "", false
	}
	gh := func(args ...string) ([]byte, error) {
		// Each call is bounded as a provider's API requests are.
		bounded, cancel := ctxutil.WithTimeout(ctx, s.cfg.Sync.APITimeout)
		defer cancel()
		command := exec.CommandContext(bounded, "gh", args...)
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
	parts = append(parts, r.Languages...)
	parts = append(parts, r.Topics...)
	parts = append(parts, r.Names...)
	joined := strings.ToLower(strings.Join(parts, "-"))
	base := strings.Trim(nonSlug.ReplaceAllString(joined, "-"), "-")
	taken := func(name string) bool {
		used := slices.ContainsFunc(cfg.Discovery, func(d config.DiscoveryRule) bool {
			same := d.Name == name
			return same
		})
		return used
	}
	name := base
	for i := 2; taken(name); i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return name
}

var nonSlug = regexp.MustCompile(`[^a-z0-9/]+`)

// withRule is cfg with rule, and its provider unless config has it.
func withRule(cfg *config.Config, provider config.Provider, configured bool, rule config.DiscoveryRule) *config.Config {
	trial := *cfg
	if !configured {
		trial.Providers = append(slices.Clone(cfg.Providers), provider)
	}
	trial.Discovery = append(slices.Clone(cfg.Discovery), rule)
	return &trial
}
