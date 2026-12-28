package reconcile

import (
	"reflect"
	"testing"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
)

func TestSelection(t *testing.T) {
	st := &state.State{Repos: map[string]*state.RepoState{
		"github.com/acme/api": {Tags: []string{"backend"}},
		"github.com/acme/web": {Tags: []string{"frontend"}},
		"github.com/acme/old": {Tags: []string{"backend"}, IsArchived: true},
		"gitlab.com/x/tool":   {Tags: []string{"backend"}, DiscoveredBy: "lab"},
	}}
	cfg := &config.Config{
		Accounts: []config.Account{{Name: "work", Hosts: []string{"github.com"}, Owners: []string{"acme"}}},
		Sets: []config.RepoSet{
			{Name: "acme", Repos: []string{"github.com/acme/*"}},
			{Name: "backend", Tags: []string{"backend"}},
			{Name: "active-backend", Tags: []string{"backend"}, ExcludeArchived: true},
			{Name: "mix", Repos: []string{"gitlab.com/*"}, Tags: []string{"frontend"}},
			{Name: "work", Accounts: []string{"work"}, ExcludeArchived: true},
			{Name: "found-on-lab", Rules: []string{"lab"}},
		},
	}

	cases := []struct {
		name string
		sel  Selection
		want []string
	}{
		{"glob", Selection{Repos: "github.com/acme/*"}, []string{"github.com/acme/api", "github.com/acme/old", "github.com/acme/web"}},
		{"tag", Selection{Tag: "backend"}, []string{"github.com/acme/api", "github.com/acme/old", "gitlab.com/x/tool"}},
		{"set-glob", Selection{Set: "acme"}, []string{"github.com/acme/api", "github.com/acme/old", "github.com/acme/web"}},
		{"set-tag", Selection{Set: "backend"}, []string{"github.com/acme/api", "github.com/acme/old", "gitlab.com/x/tool"}},
		{"set-exclude-archived", Selection{Set: "active-backend"}, []string{"github.com/acme/api", "gitlab.com/x/tool"}},
		{"set-union", Selection{Set: "mix"}, []string{"github.com/acme/web", "gitlab.com/x/tool"}},
		{"set-AND-inline-tag", Selection{Set: "acme", Tag: "frontend"}, []string{"github.com/acme/web"}},
		{"set-account", Selection{Set: "work"}, []string{"github.com/acme/api", "github.com/acme/web"}},
		{"set-rule", Selection{Set: "found-on-lab"}, []string{"gitlab.com/x/tool"}},
	}
	for _, c := range cases {
		got, err := c.sel.Keys(cfg, st)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}

	_, err := Selection{Set: "nope"}.Keys(cfg, st)
	if err == nil {
		t.Error("expected error for unknown set")
	}
}
