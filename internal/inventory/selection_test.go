package inventory

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/config"
)

// A selection's rule is named after what it selects, and never takes a name
// config already has.
func TestRuleName(t *testing.T) {
	cfg := &config.Config{Discovery: []config.DiscoveryRule{{Name: "acme-go"}, {Name: "acme-go-2"}}}
	tests := []struct {
		name string
		rule config.DiscoveryRule
		mine bool
		want string
	}{
		{name: "org with filters", rule: config.DiscoveryRule{Org: "Acme", Languages: []string{"Go"}, Topics: []string{"api service"}}, want: "acme-go-api-service"},
		{name: "taken twice", rule: config.DiscoveryRule{Org: "acme", Languages: []string{"go"}}, want: "acme-go-3"},
		{name: "gitlab subgroup", rule: config.DiscoveryRule{Group: "acme/platform"}, want: "acme/platform"},
		{name: "org with name globs", rule: config.DiscoveryRule{Org: "acme", Names: []string{"*billing*", "*payments*"}}, want: "acme-billing-payments"},
		{name: "mine", mine: true, want: "mine"},
		{name: "search", rule: config.DiscoveryRule{Query: "org:acme stars:>50"}, want: "search"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ruleName(cfg, tt.rule, tt.mine)
			if got != tt.want {
				t.Errorf("ruleName = %q, want %q", got, tt.want)
			}
		})
	}
}

// Repos left out of a selection stay out once its rule is saved, and what it
// clones is the rule's. Unsaved, they are added by hand with the rule's tags.
func TestCloneSelected(t *testing.T) {
	for _, saved := range []bool{true, false} {
		m := newMachine(t, "")
		for _, name := range []string{"app", "lib", "web"} {
			m.remote(t, name)
		}
		repos := []string{"app", "lib", "web"}
		m.configure(t, m.forge(t, &repos)+"manifest: \"{root}/shared.yaml\"\n")
		request := SelectRequest{Rule: config.DiscoveryRule{Org: "acme", Tags: []string{"team"}}}
		selection, err := m.Select(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		_, err = m.Search(t.Context(), selection)
		if err != nil || len(selection.New) != 3 || len(selection.Tracked) != 0 {
			t.Fatalf("Search = %v, found %v and %v", err, selection.New, selection.Tracked)
		}
		selection.Keep(selection.New[:2])

		service := m.Service
		if saved {
			cfg, saveErr := m.SaveRule(t.Context(), selection)
			if saveErr != nil {
				t.Fatal(saveErr)
			}
			rule := cfg.Discovery[0]
			if rule.Name != "acme" || rule.Provider != "forge" || !slices.Equal(rule.Skip, []string{"web"}) {
				t.Errorf("saved rule %+v", rule)
			}
			service = m.on(cfg)
		}
		added := service.CloneSelected(t.Context(), selection, m)

		if added.ManifestErr != nil || len(added.Applied.Errors()) > 0 {
			t.Fatalf("CloneSelected = %+v", added)
		}
		keys := slices.Sorted(maps.Keys(m.st.Repos))
		if len(keys) != 2 || !strings.HasSuffix(keys[0], "acme/app") || !strings.HasSuffix(keys[1], "acme/lib") {
			t.Fatalf("tracking %v, want app and lib", keys)
		}
		repo := m.st.Repos[keys[0]]
		if repo.ManuallyAdded == saved || (repo.DiscoveredBy == "acme") != saved || !slices.Contains(repo.Tags, "team") {
			t.Errorf("saved %t: %+v", saved, repo)
		}
		listed := 0
		if !saved {
			listed = len(m.listed(t, m.cfg.Manifest))
		}
		if (listed == 2) == saved {
			t.Errorf("saved %t: the manifest lists %d", saved, listed)
		}
	}
}

func TestSelect_Refuses(t *testing.T) {
	m := newMachine(t, "providers: [{name: one, type: github}, {name: two, type: gitlab}]\n")
	for _, tt := range []struct {
		name string
		rule config.DiscoveryRule
		want string
	}{
		{"several providers", config.DiscoveryRule{Org: "acme"}, "pick one with --provider"},
		{"an unknown provider", config.DiscoveryRule{Org: "acme", Provider: "three"}, "it has: one, two"},
		{"a rule config wouldn't take", config.DiscoveryRule{Org: "acme", Provider: "one", NamePattern: "("}, "the selection: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := m.Select(t.Context(), SelectRequest{Rule: tt.rule})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Select = %v, want %q", err, tt.want)
			}
		})
	}
}

// With no provider configured a selection searches github.com, and saving it
// adds that provider to config.
func TestSelect_WithoutAProviderSearchesGitHub(t *testing.T) {
	m := newMachine(t, "")
	request := SelectRequest{Rule: config.DiscoveryRule{}, Mine: true, GitHubToken: true}

	selection, err := m.Select(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := m.SaveRule(t.Context(), selection)
	if err != nil {
		t.Fatal(err)
	}

	if len(cfg.Providers) != 1 || cfg.Providers[0].Type != "github" || cfg.Providers[0].TokenCommand != "" {
		t.Errorf("providers = %+v", cfg.Providers)
	}
	if len(cfg.Discovery) != 1 || !slices.Equal(cfg.Discovery[0].Affiliation, []string{"owner"}) {
		t.Errorf("rules = %+v, want the token's own repos", cfg.Discovery)
	}
}
