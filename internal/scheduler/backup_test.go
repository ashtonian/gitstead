package scheduler_test

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/scheduler"
)

// TestCron_KeepsTheNewestBackups: every edit of the crontab saves a copy of
// it, and the oldest go once there are more than ten.
func TestCron_KeepsTheNewestBackups(t *testing.T) {
	f := &fakeHost{crontab: "0 3 * * * /usr/local/bin/backup.sh\n"}
	h := newHost(t, f)
	edit := time.Date(2030, 1, 10, 12, 0, 0, 0, time.UTC)
	h.Now = func() time.Time { return edit }

	for range 13 {
		edit = edit.Add(time.Minute)
		_, err := h.Install(t.Context(), sched(kind(scheduler.Cron)), false)
		if err != nil {
			t.Fatal(err)
		}
	}

	backups, err := filepath.Glob(filepath.Join(h.BackupDir, "crontab-*.bak"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range backups {
		names = append(names, filepath.Base(b))
	}
	slices.Sort(names)
	if len(names) != 10 || names[0] != "crontab-20300110T120400Z.bak" || names[9] != "crontab-20300110T121300Z.bak" {
		t.Errorf("backups kept: %q\nwant the ten newest, 12:04 to 12:13", names)
	}
}
