package oplog

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A journal records what was done at its clock's time, and reads it back.
func TestJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	now := func() time.Time { return at }
	log := slog.New(slog.DiscardHandler)

	journal := NewJournal(path, true, log, now)
	journal.Record(t.Context(), "clone", "github.com/acme/api", "new")
	off := NewJournal(path, false, log, now)
	off.Record(t.Context(), "backup", "github.com/acme/api", "")

	want := Event{Time: at, Action: "clone", Repo: "github.com/acme/api", Detail: "new"}
	events, err := off.Since(at)
	if err != nil || len(events) != 1 || events[0] != want {
		t.Errorf("events = %+v, %v; want only %+v", events, err, want)
	}
	later, err := journal.Since(at.Add(time.Second))
	if err != nil || len(later) != 0 {
		t.Errorf("events after the last = %+v, %v", later, err)
	}
}

// An event that can't be written is logged, naming what it was about.
func TestJournal_RecordFails(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	err := os.WriteFile(file, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, nil))
	journal := NewJournal(filepath.Join(file, "events.jsonl"), true, log, time.Now)
	journal.Record(t.Context(), "clone", "github.com/acme/api", "")
	got := logged.String()
	if !strings.Contains(got, "level=WARN") || !strings.Contains(got, "action=clone repo=github.com/acme/api error=") {
		t.Errorf("logged %q", got)
	}
}
