package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/ashtonian/pkg/config/kongprovider"

	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/setup"
)

// `gitstead init` is setup: the same questions, the same --yes.
func TestInitIsSetup(t *testing.T) {
	parser, err := kong.New(&CLI{}, kong.Vars{"version": "test"})
	if err != nil {
		t.Fatal(err)
	}
	kctx, err := parser.Parse([]string{"init", "--yes", "--dry-run"})
	if err != nil {
		t.Fatal(err)
	}
	got := kctx.Selected().Name
	if got != "setup" {
		t.Errorf("init runs %q, want setup", got)
	}
}

func TestTrackLabel(t *testing.T) {
	for _, tt := range []struct {
		track setup.Track
		want  string
	}{
		{setup.Track{Owner: "me", Kind: "self"}, "me (your own repos)"},
		{setup.Track{Owner: "acme", Kind: "org", Names: []string{"billing", "payments"}, Skip: []string{"billing-old"}}, "acme, named billing or payments, skipping 1 by name"},
		{setup.Track{Owner: "acme", Kind: "org", Languages: []string{"Go"}, Topics: []string{"service", "api"}, NamePattern: "^svc-"},
			"acme, matching ^svc-, in Go, with topics service and api"},
	} {
		got := trackLabel(tt.track)
		if got != tt.want {
			t.Errorf("trackLabel = %q, want %q", got, tt.want)
		}
	}
}

func TestSample(t *testing.T) {
	names := []string{"a", "b", "c", "d"}
	got := sample(names, 4)
	if got != "a, b, c, d" {
		t.Errorf("sample = %q", got)
	}
	got = sample(names, 2)
	if got != "a, b, and 2 more" {
		t.Errorf("sample = %q", got)
	}
}

// The clone question counts the repos only when every account's were
// looked up.
func TestFoundTotal(t *testing.T) {
	accounts := []setup.Account{{Name: "work"}, {Name: "personal"}}
	n, ok := foundTotal(accounts, map[string]int{"work": 12, "personal": 3})
	if !ok || n != 15 {
		t.Errorf("foundTotal = %d, %v", n, ok)
	}
	_, ok = foundTotal(accounts, map[string]int{"work": 12})
	if ok {
		t.Error("an account not looked up makes the total unknown")
	}
}

// Choosing an owner again keeps every rule it had, filters and all; a new
// owner gets one new rule.
func TestTracksFor(t *testing.T) {
	previous := []setup.Track{
		{Owner: "acme", Kind: "org", Rule: "work/acme", Names: []string{"billing"}},
		{Owner: "me", Kind: "self", Rule: "work"},
		{Owner: "acme", Kind: "org", Rule: "acme-ledger", Names: []string{"ledger"}, Skip: []string{"ledger-old"}},
	}
	got := tracksFor("ACME", "org", previous)
	if len(got) != 2 || got[0].Rule != "work/acme" || got[1].Rule != "acme-ledger" || got[1].Skip[0] != "ledger-old" {
		t.Errorf("tracksFor(acme) = %+v", got)
	}
	got = tracksFor("acme-labs", "org", previous)
	if len(got) != 1 || got[0].Rule != "" || got[0].Kind != "org" {
		t.Errorf("a new owner = %+v", got)
	}
}

// The preview counts what each name pattern matches, so one that matches
// far more than meant stands out.
func TestMatchCounts(t *testing.T) {
	names := []string{"billing-api", "billing-worker", "payments", "rebilling", "ops-tools"}
	got := matchCounts([]string{"billing", "payments", "*bill*"}, names)
	if got != "billing 2, payments 1, *bill* 3" {
		t.Errorf("matchCounts = %q", got)
	}
}

// The steps after the config is written go by the machine --machine names, as
// every command does, not by the one setup runs on.
func TestAfterSetup_ForTheMachineNamed(t *testing.T) {
	keepDefaultLogger(t)
	dir := t.TempDir()
	clone := filepath.Join(dir, "app")
	for _, args := range [][]string{
		{"init", "-q", clone},
		{"-C", clone, "remote", "add", "origin", "git@github.com:acme/app.git"},
	} {
		_, err := gitops.Git(t.Context(), dir, args...)
		if err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "config.yaml")
	const config = `overrides: [{repos: ["**"], ssh_key: %[1]s/here}]
machines: {other: {overrides: [{repos: ["**"], ssh_key: %[1]s/other}]}}
`
	err := os.WriteFile(path, fmt.Appendf(nil, config, dir), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	parser, err := kong.New(&CLI{}, kong.Vars{"version": "test"})
	if err != nil {
		t.Fatal(err)
	}
	kctx, err := parser.Parse([]string{"--machine", "other", "setup"})
	if err != nil {
		t.Fatal(err)
	}
	rt := testRuntime(t)
	rt.Config, rt.Flags = path, kongprovider.New(kctx, ConfigFlags)
	s, err := open(t.Context(), rt)
	if err != nil {
		t.Fatal(err)
	}

	done, err := afterSetup(t.Context(), rt, s, setup.Answers{Adopt: []string{clone}}, setup.Detected{})

	if err != nil || len(done.ran) != 1 {
		t.Fatalf("ran %q, %v; want app adopted", done.ran, err)
	}
	command, err := gitops.Git(t.Context(), clone, "config", "core.sshCommand")
	if err != nil || !strings.Contains(command, filepath.Join(dir, "other")) {
		t.Errorf("app's ssh command is %q, %v; want the other machine's key", command, err)
	}
}
