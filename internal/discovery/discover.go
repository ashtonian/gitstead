package discovery

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/ctxutil"
	"github.com/ashtonian/gitstead/internal/repourl"
)

// ProviderForConfig creates the right Provider for a given provider config.
// apiTimeout bounds each API request, retries included; 0 means none.
func ProviderForConfig(ctx context.Context, cfg config.Provider, apiTimeout time.Duration) (Provider, error) {
	switch config.NormalizeProviderType(cfg.Type) {
	case "github":
		provider, err := NewGitHubProvider(ctx, cfg, apiTimeout)
		return provider, err
	case "gitlab":
		provider, err := NewGitLabProvider(ctx, cfg, apiTimeout)
		return provider, err
	case "gitea":
		provider, err := NewGiteaProvider(ctx, cfg, apiTimeout)
		return provider, err
	default:
		err := fmt.Errorf("unknown provider type: %s", cfg.Type)
		return nil, err
	}
}

// DiscoverResult holds the result of a discovery run.
type DiscoverResult struct {
	Rule       string
	Provider   string
	Total      int
	NewRepos   []Repo
	Existing   int
	StaleCount int
	Warnings   []string // filters that could not be honored, etc.
	// Incomplete says why repos the rule matches may be missing from this
	// pass: a capped search, a failed filter lookup. Such a rule still adds
	// what it found but judges nothing stale.
	Incomplete []string
	Err        error // non-nil if this rule failed (others may still succeed)
}

// ManualRule is the rule a `repos:` entry is discovered by.
const ManualRule = "_manual"

// AnyFailed reports whether any discovery rule errored. Callers use this to
// suppress stale detection on a partial run: a transient provider outage yields
// an incomplete discovered set, and marking the missing repos stale (or, under
// remove_and_delete, deleting them) would be destructive.
func AnyFailed(results []DiscoverResult) bool {
	for _, r := range results {
		if r.Err != nil {
			return true
		}
	}
	return false
}

// RunDiscovery runs all discovery rules (or a filtered set) and returns discovered repos.
func RunDiscovery(ctx context.Context, cfg *config.Config, ruleFilter, tagFilter string) ([]DiscoverResult, map[string]Repo, error) {
	discovered := make(map[string]Repo)
	var results []DiscoverResult

	for _, rule := range cfg.Discovery {
		if ruleFilter != "" && rule.Name != ruleFilter {
			continue
		}
		if tagFilter != "" && !hasTag(rule.Tags, tagFilter) {
			continue
		}

		// Find the provider config
		var provCfg *config.Provider
		for i, p := range cfg.Providers {
			if p.Name == rule.Provider {
				provCfg = &cfg.Providers[i]
				break
			}
		}
		if provCfg == nil {
			// Config-level error: surface it but keep processing other rules.
			results = append(results, DiscoverResult{
				Rule: rule.Name, Provider: rule.Provider,
				Err: fmt.Errorf("rule %q references unknown provider %q", rule.Name, rule.Provider),
			})
			continue
		}

		provider, err := ProviderForConfig(ctx, *provCfg, cfg.Sync.APITimeout)
		if err != nil {
			results = append(results, DiscoverResult{
				Rule: rule.Name, Provider: provCfg.Name,
				Err: fmt.Errorf("creating provider %q: %w", provCfg.Name, err),
			})
			continue
		}

		ruleCtx, cancel := ctxutil.WithTimeout(ctx, cfg.Sync.DiscoveryTimeout)
		res, err := provider.Discover(ruleCtx, rule)
		if err != nil {
			// A single failing rule must not abort discovery for the rest:
			// otherwise one expired token wipes out the whole run (and, via
			// stale cleanup, could delete healthy repos).
			results = append(results, DiscoverResult{
				Rule: rule.Name, Provider: provCfg.Name,
				Err: fmt.Errorf("discovering from %q rule %q: %w", provCfg.Name, rule.Name, err),
			})
			cancel()
			continue
		}

		filtered, warnings, incomplete := applyFilters(ruleCtx, provider, res, rule, cfg.Exclude, cfg.Concurrency)
		cancel()

		for i := range filtered {
			r := filtered[i]
			r.Tags = rule.Tags
			r.DiscoveredBy = rule.Name
			// A repo can match several rules; union their tags and keep the
			// first matching rule as discoverer (drives ssh-key resolution).
			existing, ok := discovered[r.Key()]
			if ok {
				r.DiscoveredBy = existing.DiscoveredBy
				r.Tags = mergeTags(existing.Tags, rule.Tags)
			}
			discovered[r.Key()] = r
		}

		results = append(results, DiscoverResult{
			Rule:       rule.Name,
			Provider:   provCfg.Name,
			Total:      len(filtered),
			Warnings:   warnings,
			Incomplete: incomplete,
		})
	}

	// If every rule that ran failed, report an aggregate error so callers don't
	// treat an all-failed run as "nothing exists upstream".
	n := len(results)
	if n > 0 {
		failed := 0
		for _, r := range results {
			if r.Err != nil {
				failed++
			}
		}
		if failed == n {
			var errs []error
			for _, r := range results {
				errs = append(errs, r.Err)
			}
			err := errors.Join(errs...)
			return results, discovered, err
		}
	}

	err := addManualRepos(cfg.Repos, tagFilter, discovered)
	if err != nil {
		return nil, nil, err
	}
	return results, discovered, nil
}

// addManualRepos adds repos: entries, those with tagFilter when it is set, to
// what the rules discovered. An entry for a repo a rule found replaces it,
// keeping that rule as its discoverer and adding the entry's tags.
func addManualRepos(entries []config.ManualRepo, tagFilter string, discovered map[string]Repo) error {
	for _, mr := range entries {
		parsed, err := parseManualRepo(mr)
		if err != nil {
			err = fmt.Errorf("manual repo %q: %w", mr.Ref(), err)
			return err
		}
		if tagFilter != "" && !hasTag(parsed.Tags, tagFilter) {
			continue
		}
		existing, ok := discovered[parsed.Key()]
		if ok {
			parsed.Tags = mergeTags(existing.Tags, parsed.Tags)
			if existing.DiscoveredBy != "" && existing.DiscoveredBy != ManualRule {
				parsed.DiscoveredBy = existing.DiscoveredBy
			}
		}
		discovered[parsed.Key()] = *parsed
	}
	return nil
}

// applyFilters runs the client-side portion of discovery: it skips filters the
// provider already enforced server-side, applies the cheap field-based filters,
// then handles language (and, where needed, topics) via per-repo enrichment on
// the survivors only. It returns the matching repos plus any warnings about
// filters that could not be honored.
func applyFilters(ctx context.Context, provider Provider, res ProviderResult, rule config.DiscoveryRule, excludes []config.ExcludeRule, concurrency int) (repos []Repo, warnings, incomplete []string) {
	incomplete = append(incomplete, res.Incomplete...)
	req := requestedFilters(rule)

	// Filters to skip in the cheap client-side pass: those already applied
	// server-side, plus the ones handled below via enrichment.
	skip := FilterSet{}
	for f := range res.Applied {
		skip[f] = true
	}
	skip[FilterLanguage] = true // always handled here, never in FilterRepos
	deferTopics := req.Has(FilterTopics) && !res.Applied.Has(FilterTopics) && res.Capabilities.CanEnrichTopics
	if deferTopics {
		skip[FilterTopics] = true
	}

	// FilterRepos silently ignores an un-compilable name_pattern (it must not
	// panic when driven without config.Validate); surface that as a warning so a
	// bad pattern doesn't look like "nothing matched".
	if rule.NamePattern != "" && !skip.Has(FilterName) {
		_, err := regexp.Compile(rule.NamePattern)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("rule %q: invalid name_pattern %q (%v); name filter not applied", rule.Name, rule.NamePattern, err))
		}
	}

	repos = FilterRepos(res.Repos, rule, excludes, skip)

	// Language: enrich the survivors, then match (any requested language).
	// Enrichment is best-effort: repos whose lookup failed have no languages
	// and drop out, which leaves the rule's result incomplete.
	if req.Has(FilterLanguage) && !res.Applied.Has(FilterLanguage) {
		if res.Capabilities.CanEnrichLanguages {
			err := provider.EnrichLanguages(ctx, repos, concurrency)
			if err != nil {
				incomplete = append(incomplete, fmt.Sprintf("rule %q: some language lookups failed (%v); repos whose lookup failed are left out", rule.Name, err))
			}
			repos = filterByLanguage(repos, rule.Languages)
		} else {
			warnings = append(warnings, fmt.Sprintf("rule %q: provider does not support the 'languages' filter; ignoring it", rule.Name))
		}
	}

	// Topics via enrichment (providers that don't return them inline).
	if deferTopics {
		err := provider.EnrichTopics(ctx, repos, concurrency)
		if err != nil {
			incomplete = append(incomplete, fmt.Sprintf("rule %q: some topic lookups failed (%v); repos whose lookup failed are left out", rule.Name, err))
		}
		repos = filterByTopics(repos, rule.Topics)
	}

	return repos, warnings, incomplete
}

// parseManualRepo converts a ManualRepo config entry into a Repo. A url is any
// form git takes (ssh, scp, https, git://, local), recorded under its own
// transport, so an entry given as https is cloned over https whatever
// clone_protocol says. A repo key gets both conventional URLs, as a provider
// gives a discovered repo, so clone_protocol chooses between them.
func parseManualRepo(mr config.ManualRepo) (*Repo, error) {
	id, err := mr.Identity()
	if err != nil {
		return nil, err
	}
	r := &Repo{
		Host:         id.Host,
		Owner:        id.Owner,
		Name:         id.Name,
		FullName:     id.FullName,
		Tags:         mr.Tags,
		DiscoveredBy: ManualRule,
		Path:         mr.Path,
	}
	switch {
	case mr.Repo != "":
		r.SSHURL, r.HTTPURL = id.SSHURL, id.HTTPSURL()
	case repourl.IsHTTP(mr.URL):
		r.HTTPURL = mr.URL
	default:
		r.SSHURL = mr.URL
	}
	return r, nil
}

// mergeTags returns the de-duplicated union of two tag slices, preserving order.
func mergeTags(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, group := range [][]string{a, b} {
		for _, t := range group {
			if t == "" || seen[t] {
				continue
			}
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

func hasTag(tags []string, target string) bool {
	for _, t := range tags {
		if t == target {
			return true
		}
	}
	return false
}
