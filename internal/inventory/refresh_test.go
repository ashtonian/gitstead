package inventory

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/state"
)

const acmeRule = "{name: all, provider: forge, org: acme}"

// discovered is a machine whose one rule found app and lib, both cloned, and
// that would now find app alone.
func discovered(t *testing.T, settings string) *machine {
	t.Helper()
	m := newMachine(t, "")
	m.remote(t, "app")
	m.remote(t, "lib")
	repos := []string{"app", "lib"}
	m.configure(t, m.forge(t, &repos)+settings)
	refreshed, err := m.Refresh(t.Context(), RefreshOptions{Apply: plan.All}, m)
	if err != nil || len(refreshed.Applied.Errors()) > 0 {
		t.Fatalf("Refresh = %+v, %v", refreshed, err)
	}
	if !slices.Equal(m.heard, []string{"discovered 2 new, 0 existing, failed: false", "applied 2"}) {
		t.Errorf("heard %q", m.heard)
	}
	repos = repos[:1]
	m.heard = nil
	return m
}

// lib is the clone of lib, which discovered found, while it is tracked.
func (m *machine) lib() *state.RepoState {
	for key, repo := range m.st.Repos {
		if strings.HasSuffix(key, "acme/lib") {
			return repo
		}
	}
	return nil
}

// A preview says what is stale and changes nothing; applied, the cleanup
// policy decides what becomes of its clone.
func TestRefresh_CleansUpWhatNoRuleFinds(t *testing.T) {
	for _, tt := range []struct {
		policy  string
		archive bool
	}{
		{policy: "remove_and_delete"},
		{policy: "archive", archive: true},
	} {
		t.Run(tt.policy, func(t *testing.T) {
			m := discovered(t, "discovery: ["+acmeRule+"]\ncleanup: {policy: "+tt.policy+", grace_period: 0s}\n")
			clone := m.lib().LocalPath
			// The run that first misses it marks it, and the next one, past
			// the grace period, cleans it up.
			marked, err := m.Refresh(t.Context(), RefreshOptions{Apply: plan.All}, m)
			if err != nil || marked.Stale.NewlyStale != 1 || m.lib() == nil {
				t.Fatalf("Refresh = %+v, %v, want lib marked", marked.Stale, err)
			}

			preview, err := m.Refresh(t.Context(), RefreshOptions{}, m)
			if err != nil || preview.Preview == nil || preview.Applied != nil || !preview.Stale.Judged {
				t.Errorf("a preview: %+v, %v", preview, err)
			}
			if preview.Stale.Reapable != 1 || m.lib() == nil || !exists(clone) {
				t.Errorf("a preview: %+v, tracking %v, clone there: %t", preview.Stale, m.lib(), exists(clone))
			}

			cleaned, err := m.Refresh(t.Context(), RefreshOptions{Apply: plan.All}, m)
			if err != nil || cleaned.Stale.Reaped != 1 {
				t.Errorf("Refresh = %+v, %v", cleaned.Stale, err)
			}
			if m.lib() != nil || exists(clone) {
				t.Error("it is still there")
			}
			if (len(m.st.Archives) == 1) != tt.archive {
				t.Errorf("archives = %+v", m.st.Archives)
			}
		})
	}
}

// With a rule failed nothing is judged stale: what it would have found is
// missing from what was discovered.
func TestRefresh_JudgesNothingWhenARuleFailed(t *testing.T) {
	m := discovered(t, "discovery: ["+acmeRule+"]\n")
	settings, err := os.ReadFile(m.file.Path())
	if err != nil {
		t.Fatal(err)
	}
	broken := strings.Replace(string(settings), acmeRule, acmeRule+", {name: gone, provider: forge, org: gone}", 1)
	write(t, m.file.Path(), broken)
	cfg, err := m.file.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	refreshed, err := m.on(cfg).Refresh(t.Context(), RefreshOptions{Apply: plan.All}, m)

	if err != nil || !refreshed.Stale.RuleFailed || refreshed.Stale.Judged {
		t.Errorf("Refresh = %+v, %v", refreshed.Stale, err)
	}
	if m.lib() == nil || !m.lib().StaleSince.IsZero() {
		t.Errorf("lib = %+v, want it as it was", m.lib())
	}
}

// Without discovery, or when every rule fails and may, nothing is judged; the
// failure otherwise ends the refresh before anything is changed.
func TestRefresh_WithoutDiscovery(t *testing.T) {
	m := newMachine(t, "")
	m.cloned(t, m.remote(t, "app"))
	var none []string
	m.configure(t, m.forge(t, &none)+"discovery: [{name: gone, provider: forge, org: gone}]\n")

	_, err := m.Refresh(t.Context(), RefreshOptions{Apply: plan.All}, m)
	if err == nil || !strings.Contains(err.Error(), `rule "gone"`) || len(m.heard) > 0 {
		t.Errorf("Refresh = %v, heard %q", err, m.heard)
	}

	refreshed, err := m.Refresh(t.Context(), RefreshOptions{DiscoveryMayFail: true, Apply: plan.All}, m)
	if err != nil || refreshed.Applied == nil || refreshed.Stale.Judged || !refreshed.Stale.RuleFailed {
		t.Errorf("Refresh = %+v, %v", refreshed, err)
	}
	if !slices.Equal(m.heard, []string{"discovered 0 new, 0 existing, failed: true", "applied 0"}) {
		t.Errorf("heard %q", m.heard)
	}

	m.heard = nil
	refreshed, err = m.Refresh(t.Context(), RefreshOptions{NoDiscovery: true, Apply: plan.All}, m)
	if err != nil || refreshed.Stale.Judged || refreshed.Stale.RuleFailed {
		t.Errorf("Refresh = %+v, %v", refreshed, err)
	}
	if !slices.Equal(m.heard, []string{"applied 0"}) {
		t.Errorf("heard %q, want no discovery", m.heard)
	}
}
