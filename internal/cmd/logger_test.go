package cmd

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashtonian/gitstead/internal/logfile"
)

// The logger follows log.level, log.format and log.file; --quiet quiets the
// terminal, not the file.
func TestLogger_FollowsLogSettings(t *testing.T) {
	keepDefaultLogger(t)
	dir := t.TempDir()
	logFile := filepath.Join(dir, "logs", "gitstead.log")
	cfg := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(cfg, []byte("log:\n  level: warn\n  format: text\n  file: "+logFile+"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	rt := testRuntime(t)
	rt.Config, rt.Quiet = cfg, true
	s, err := openConfig(t.Context(), rt)
	if err != nil {
		t.Fatal(err)
	}
	s.log.Info("left out")
	s.log.Warn("kept", "repo", "github.com/acme/api")
	slog.Warn("through the default logger")

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if strings.Contains(got, "left out") || !strings.Contains(got, "level=WARN msg=kept repo=github.com/acme/api") ||
		!strings.Contains(got, "through the default logger") {
		t.Errorf("log file:\n%s", got)
	}
}

// A log.file past its bound is moved aside when gitstead opens it, and the
// run logs to a new one.
func TestLogger_RotatesLogFile(t *testing.T) {
	keepDefaultLogger(t)
	dir := t.TempDir()
	logFile := filepath.Join(dir, "gitstead.log")
	sized(t, logFile, logfile.MaxBytes+1)
	cfg := filepath.Join(dir, "config.yaml")
	err := os.WriteFile(cfg, []byte("log:\n  level: warn\n  file: "+logFile+"\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	rt := testRuntime(t)
	rt.Config, rt.Quiet = cfg, true
	s, err := openConfig(t.Context(), rt)
	if err != nil {
		t.Fatal(err)
	}
	s.log.Warn("after the rotation")

	info, err := os.Stat(logfile.Rotated(logFile))
	if err != nil || info.Size() != logfile.MaxBytes+1 {
		t.Errorf("older generation: %v, %v; want the whole old log", info, err)
	}
	data, err := os.ReadFile(logFile)
	if err != nil || !strings.Contains(string(data), "after the rotation") || len(data) > 1024 {
		t.Errorf("new log: %d bytes, %v; want only this run's line", len(data), err)
	}
}

// sized makes path a file of size bytes, sparse so the test writes nothing.
func sized(t *testing.T, path string, size int64) {
	t.Helper()
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	err = f.Truncate(size)
	if err != nil {
		t.Fatal(err)
	}
}
