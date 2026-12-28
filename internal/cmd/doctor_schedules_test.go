package cmd

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/schedules"
)

// doctor reports a schedule another tool installed, and doesn't call the
// background sync missing; it checks nothing of it.
func TestDoctor_ReportsAnotherToolsSchedule(t *testing.T) {
	var calls []string
	host := scheduler.Host{
		Home: t.TempDir(), UID: 501, BackupDir: t.TempDir(), DaemonDir: t.TempDir(),
		Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return nil, exec.ErrNotFound
		},
	}
	st, err := testRuntime(t).LoadState()
	if err != nil {
		t.Fatal(err)
	}
	service := schedules.New(host, st, time.Now)
	d := &doctorReport{out: io.Discard}
	checkSchedules(t.Context(), st, service, d)
	if len(d.checks) != 1 || !strings.Contains(d.checks[0].Message, "no background schedule installed") {
		t.Errorf("with no schedule anywhere: %+v", d.checks)
	}

	path := filepath.Join(host.Home, "Library", "LaunchAgents", "com.ashtonian.gitstead.plist")
	err = os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(path, []byte("theirs"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	d = &doctorReport{out: io.Discard}
	checkSchedules(t.Context(), st, service, d)
	want := "background sync com.ashtonian.gitstead is installed by another tool (" + path + "); doctor does not check its environment"
	if len(d.checks) != 1 || d.checks[0].Level != "info" || d.checks[0].Message != want || d.fails+d.warns != 0 {
		t.Errorf("checks = %+v, want one info: %s", d.checks, want)
	}
	for _, call := range calls {
		if call != "crontab -l" {
			t.Errorf("doctor ran %s", call)
		}
	}
}
