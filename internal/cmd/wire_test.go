package cmd

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// keepDefaultLogger puts slog's default logger, which opening a session sets,
// back after the test.
func keepDefaultLogger(t *testing.T) {
	t.Helper()
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
}

// A run has one session, which a step of a command shares: what the step
// loads, the command has too.
func TestOpen_OneSession(t *testing.T) {
	keepDefaultLogger(t)
	rt := testRuntime(t)
	rt.JSON = true
	if rt.openedSession() != nil {
		t.Fatal("a session is open before anything asked for one")
	}
	var inStep *session
	_, err := rt.captured(t.Context(), func(ctx context.Context, step *Runtime) error {
		var err error
		inStep, err = open(ctx, step)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := open(t.Context(), rt)
	if err != nil {
		t.Fatal(err)
	}
	if s != inStep || rt.openedSession() != s {
		t.Error("the step's session is not the command's")
	}
}

// A config that doesn't load leaves a session to carry on with: the state,
// and a logger and a journal by the default log settings.
func TestOpen_InvalidConfig(t *testing.T) {
	keepDefaultLogger(t)
	rt := testRuntime(t)
	rt.Config = filepath.Join(t.TempDir(), "config.yaml")
	err := os.WriteFile(rt.Config, []byte("concurrency: many\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	s, err := open(t.Context(), rt)
	if err == nil || s.cfg != nil {
		t.Fatalf("config %v, err %v; want the config's error", s.cfg, err)
	}
	if s.st == nil || s.log == nil {
		t.Fatalf("state %v, logger %v; want both", s.st, s.log)
	}
	if rt.openedSession() != nil {
		t.Error("a session without a config counts as opened")
	}
	s.journal.Record(t.Context(), "clone", "github.com/acme/api", "")
	events, err := s.journal.Since(rt.Now().AddDate(0, 0, -1))
	if err != nil || len(events) != 1 {
		t.Errorf("events = %+v, %v; want the one recorded", events, err)
	}
}

// A command that needs only the config, or only the state, works while the
// other doesn't load, and one that then needs both hears of it.
func TestOpen_OnlyWhatIsNeeded(t *testing.T) {
	keepDefaultLogger(t)
	broken := filepath.Join(t.TempDir(), "broken.yaml")
	err := os.WriteFile(broken, []byte("concurrency: many\nrepos: many\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	rt := testRuntime(t)
	rt.State = broken
	s, err := openConfig(t.Context(), rt)
	if err != nil || s.cfg == nil {
		t.Errorf("with a broken state file: config %v, %v; want one", s.cfg, err)
	}
	if rt.openedSession() != nil {
		t.Error("a session without its state counts as opened")
	}
	_, err = open(t.Context(), rt)
	if err == nil || !strings.Contains(err.Error(), "parsing state file") {
		t.Errorf("err = %v; want the state's", err)
	}

	rt = testRuntime(t)
	rt.Config = broken
	s, err = openState(rt)
	if err != nil || s.st == nil {
		t.Errorf("with a broken config: state %v, %v; want one", s.st, err)
	}
	if rt.openedSession() != nil {
		t.Error("a session without its config counts as opened")
	}
	_, err = open(t.Context(), rt)
	if err == nil || strings.Contains(err.Error(), "state file") {
		t.Errorf("err = %v; want the config's", err)
	}
}

// A config a use case changed is the session's from then on, in place of one
// that didn't load, with its own log settings.
func TestUseConfig(t *testing.T) {
	keepDefaultLogger(t)
	dir := t.TempDir()
	rt := testRuntime(t)
	rt.Config = filepath.Join(dir, "config.yaml")
	err := os.WriteFile(rt.Config, []byte("concurrency: many\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	s, err := open(t.Context(), rt)
	if err == nil {
		t.Fatal("the config loads; want one that doesn't")
	}
	err = os.WriteFile(rt.Config, []byte("log: {events: false}\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := rt.configFile().Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	s.useConfig(rt, changed)

	again, err := open(t.Context(), rt)
	if err != nil || again.cfg != changed {
		t.Errorf("opened again: config %p, %v; want %p, the changed one", again.cfg, err, changed)
	}
	s.journal.Record(t.Context(), "clone", "github.com/acme/api", "")
	events, err := s.journal.Since(rt.Now().AddDate(0, 0, -1))
	if err != nil || len(events) != 0 {
		t.Errorf("events = %+v, %v; want none, as the changed config asks", events, err)
	}
}
