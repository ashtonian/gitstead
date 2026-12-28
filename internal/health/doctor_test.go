package health

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/setup"
	"github.com/ashtonian/gitstead/internal/state"
)

// heard is a Reporter that keeps what it hears.
type heard struct {
	checks []setup.Check
}

func (h *heard) Checked(check setup.Check) { h.checks = append(h.checks, check) }

// saying is the check among checks whose message contains text.
func saying(checks []setup.Check, text string) (setup.Check, bool) {
	for _, c := range checks {
		if strings.Contains(c.Message, text) {
			return c, true
		}
	}
	return setup.Check{}, false
}

func newRepo(t *testing.T, dir, origin string) {
	t.Helper()
	for _, args := range [][]string{{"init", "-q", dir}, {"-C", dir, "remote", "add", "origin", origin}} {
		out, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

func TestCheckup(t *testing.T) {
	root := t.TempDir()
	cfg := config.Defaults()
	cfg.BaseDir = filepath.Join(root, "repos")
	cfg.Backup.ArchiveDir = filepath.Join(root, "archive")
	st, err := state.Load(filepath.Join(root, "state.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(cfg.BaseDir, "moved")
	newRepo(t, moved, "https://example.com/o/elsewhere.git")
	st.Repos = map[string]*state.RepoState{
		"example.com/o/gone":     {LocalPath: filepath.Join(cfg.BaseDir, "gone"), Cloned: true},
		"example.com/o/moved":    {LocalPath: moved, Cloned: true},
		"example.com/o/uncloned": {LocalPath: filepath.Join(cfg.BaseDir, "uncloned")},
	}
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	service := newService(cfg, st, now)
	ears := &heard{}

	report := service.Checkup(t.Context(), Options{}, ears)

	if !slices.Equal(ears.checks, report.Checks) {
		t.Errorf("the reporter heard %+v\nthe report has %+v", ears.checks, report.Checks)
	}
	for _, want := range []setup.Check{
		{Status: setup.Pass, Message: "git version "},
		{Status: setup.Pass, Message: "no file at /home/me/config.yaml, the defaults apply"},
		{Status: setup.Pass, Message: "base_dir writable: " + cfg.BaseDir},
		{Status: setup.Pass, Message: "state lock free"},
		{Status: setup.Warn, Message: "schedules: no schedules here"},
		{Status: setup.Fail, Message: "repo example.com/o/gone: not on disk"},
		{Status: setup.Warn, Message: "repo example.com/o/moved: origin now points to example.com/o/elsewhere"},
	} {
		got, ok := saying(report.Checks, want.Message)
		if !ok || got.Status != want.Status {
			t.Errorf("no %s check says %q: %+v", want.Status, want.Message, report.Checks)
		}
	}
	problems, warnings := 0, 0
	for _, c := range report.Checks {
		switch c.Status {
		case setup.Fail:
			problems++
		case setup.Warn:
			warnings++
		}
	}
	if report.Problems != 1 || report.Problems != problems || report.Warnings != warnings {
		t.Errorf("counted %d problems and %d warnings among %+v", report.Problems, report.Warnings, report.Checks)
	}

	inSchedule := service.Checkup(t.Context(), Options{Scheduled: true}, unheard{})
	schedules, ok := saying(inSchedule.Checks, "schedules: ")
	if ok {
		t.Errorf("a schedule's own checkup looked at the schedules: %+v", schedules)
	}
}

// A sync or a stuck write under way is told from a free lock.
func TestCheckLocks_Held(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.yaml")
	other, err := state.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	release, err := other.RunLock(t.Context(), "sync")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	st, err := state.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	service := newService(config.Defaults(), st, time.Time{})
	found := &findings{report: unheard{}}

	service.checkLocks(t.Context(), found)

	want := []setup.Check{{Status: setup.Info, Message: "a sync is running"}, {Status: setup.Pass, Message: "state lock free"}}
	if !slices.Equal(found.Checks, want) {
		t.Errorf("checks = %+v, want %+v", found.Checks, want)
	}
	err = other.Lock(t.Context(), 0)
	if err != nil {
		t.Fatalf("the checkup kept the state lock: %v", err)
	}
	other.ReleaseLock()
}

func TestCheckLaunchers(t *testing.T) {
	bin := t.TempDir()
	stand := func(name, script string) string {
		path := filepath.Join(bin, name)
		err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o700)
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	stand("tmux", "exit 1")
	stand("gitstead-launch-mine", "exit 1")
	muxy := stand("some-muxy", `echo "muxy 9.1"`)
	broken := stand("broken-muxy", "exit 4")
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	tests := []struct {
		name string
		set  func(cfg *config.Config)
		want setup.Check
	}{
		{"tmux", func(cfg *config.Config) { cfg.Launchers.Default = "tmux" }, setup.Check{Status: setup.Pass, Message: "launcher tmux: installed"}},
		{"a plugin", func(cfg *config.Config) { cfg.Launchers.Default = "mine" }, setup.Check{Status: setup.Pass, Message: "launcher mine: gitstead-launch-mine found"}},
		{"a plugin that isn't there", func(cfg *config.Config) { cfg.Launchers.Default = "yours" }, setup.Check{Status: setup.Fail, Message: "launcher yours: no gitstead-launch-yours on PATH"}},
		{"muxy, for its projects", func(cfg *config.Config) {
			cfg.Launchers.Muxy.SyncProjects = true
			cfg.Launchers.Muxy.Command = muxy
		}, setup.Check{Status: setup.Pass, Message: "launcher muxy: muxy 9.1"}},
		{"a muxy that doesn't run", func(cfg *config.Config) {
			cfg.Launchers.Default = "muxy"
			cfg.Launchers.Muxy.Command = broken
		}, setup.Check{Status: setup.Fail, Message: "launcher muxy: " + broken + " doesn't run: exit status 4"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Defaults()
			tt.set(cfg)
			service := newService(cfg, &state.State{}, time.Time{})
			found := &findings{report: unheard{}}

			service.checkLaunchers(t.Context(), found)

			if !slices.Equal(found.Checks, []setup.Check{tt.want}) {
				t.Errorf("checks = %+v, want %+v", found.Checks, tt.want)
			}
		})
	}
}
