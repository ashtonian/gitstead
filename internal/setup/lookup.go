package setup

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/discovery"
)

// lookupLimit bounds a Lookup, which someone at a prompt waits for.
const lookupLimit = 2 * time.Minute

// Lookup is what an account's tracks find at its provider.
type Lookup struct {
	// Rules holds each track's result, in the order of the account's.
	Rules []RuleLookup
	// Total is how many repos they find together.
	Total int
}

// RuleLookup is what one track finds.
type RuleLookup struct {
	Rule string
	// Names are the repos' names, sorted without regard to case.
	Names    []string
	Warnings []string
	// Err is why they couldn't be listed.
	Err error
}

// Lookup asks the account's provider what its tracks find.
func (acct Account) Lookup(ctx context.Context) (Lookup, error) {
	provider, rules := acct.Discovery()
	cfg := config.Defaults()
	cfg.Providers, cfg.Discovery = []config.Provider{provider}, rules
	limited, cancel := context.WithTimeout(ctx, lookupLimit)
	defer cancel()
	results, discovered, err := discovery.RunDiscovery(limited, cfg, "", "")
	if err != nil {
		return Lookup{}, err
	}
	byRule := map[string][]string{}
	for _, r := range discovered {
		byRule[r.DiscoveredBy] = append(byRule[r.DiscoveredBy], r.Name)
	}
	found := Lookup{Total: len(discovered)}
	for _, r := range results {
		names := byRule[r.Rule]
		slices.SortFunc(names, func(a, b string) int {
			order := strings.Compare(strings.ToLower(a), strings.ToLower(b))
			return order
		})
		rule := RuleLookup{Rule: r.Rule, Names: names, Warnings: r.Warnings, Err: r.Err}
		found.Rules = append(found.Rules, rule)
	}
	return found, nil
}

// ListOwners asks the account's provider whose repos its token can see: its
// own login's, then the organizations' or groups' it belongs to.
func (acct Account) ListOwners(ctx context.Context) ([]discovery.Owner, error) {
	provider := config.Provider{
		Name: acct.Name, Type: acct.Type, URL: acct.URL,
		TokenCommand: acct.TokenCommand, TokenEnv: acct.TokenEnv,
	}
	apiTimeout := config.Defaults().Sync.APITimeout
	owners, err := discovery.ListOwners(ctx, provider, apiTimeout)
	return owners, err
}
