package cmd

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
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
