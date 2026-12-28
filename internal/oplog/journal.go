package oplog

import (
	"context"
	"log/slog"
	"time"
)

// Journal records what gitstead does in the operation log, and reads it back.
type Journal struct {
	path    string
	enabled bool
	log     *slog.Logger
	now     func() time.Time
}

// NewJournal returns the journal kept in the file at path. One that isn't
// enabled (log.events: false) records nothing, and still reads what is there.
func NewJournal(path string, enabled bool, log *slog.Logger, now func() time.Time) *Journal {
	journal := &Journal{path: path, enabled: enabled, log: log, now: now}
	return journal
}

// Record adds an event, now. The action it tells of is done, so an event that
// can't be written is logged, not the caller's error.
func (j *Journal) Record(ctx context.Context, action, repo, detail string) {
	if !j.enabled {
		return
	}
	event := Event{Time: j.now(), Action: action, Repo: repo, Detail: detail}
	err := Append(ctx, j.path, event)
	if err != nil {
		j.log.WarnContext(ctx, "recording an event",
			slog.String("action", action), slog.String("repo", repo), slog.Any("error", err))
	}
}

// Since returns the events recorded at t or later, oldest first; all of them
// for a zero t.
func (j *Journal) Since(t time.Time) ([]Event, error) {
	events, err := Read(j.path, t)
	return events, err
}
