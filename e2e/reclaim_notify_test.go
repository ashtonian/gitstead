package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestE2E_ReclaimNotifies: a claim that reclaims an idle replica says so in
// a desktop notification as well as on its own stderr, which is an agent's
// screen. The notifier is a stand-in on PATH that records what it is given.
func TestE2E_ReclaimNotifies(t *testing.T) {
	w := newReclaimWorld(t, "clone", "")
	data, err := os.ReadFile(w.env.configFile)
	if err != nil {
		t.Fatal(err)
	}
	cfg := string(data) + "notify:\n  enabled: true\n"
	err = os.WriteFile(w.env.configFile, []byte(cfg), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	notifiers := t.TempDir()
	sent := filepath.Join(t.TempDir(), "sent")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$NOTIFIED\"\n"
	for _, name := range []string{"osascript", "notify-send"} {
		err = os.WriteFile(filepath.Join(notifiers, name), []byte(script), 0o700)
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("NOTIFIED", sent)
	t.Setenv("PATH", notifiers+string(os.PathListSeparator)+os.Getenv("PATH"))
	now := time.Now()
	w.leaveWork(t, "agent-2", now.Add(-5*24*time.Hour))
	w.leaveWork(t, "agent-3", now.Add(-10*24*time.Hour))

	path, said, code := w.claimNext(t)
	if code != "0" || filepath.Base(path) != "agent-3" {
		t.Fatalf("the claim took %q (exit %s), want agent-3:\n%s", path, code, said)
	}

	notified, err := os.ReadFile(sent)
	if err != nil {
		t.Fatalf("no notification was sent: %v", err)
	}
	for _, want := range []string{"gitstead: replica reclaimed", "reclaimed app/agent-3, last active 10d ago", "gitstead archives restore"} {
		if !strings.Contains(string(notified), want) {
			t.Errorf("the notification lacks %q:\n%s", want, notified)
		}
	}
}
