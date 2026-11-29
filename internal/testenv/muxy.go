package testenv

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// muxyApp is the desktop app's muxy CLI, which tests run whatever muxy is on
// PATH: an older CLI there may lack the project commands.
const muxyApp = "/Applications/Muxy.app/Contents/MacOS/muxy"

// Muxy gives t a Muxy profile of its own, through MUXY_DIR, and returns the
// CLI to run against it; it skips t where Muxy isn't installed. No server
// runs until a muxy command other than server status starts one, and t's
// cleanup stops it. The profile sits under /tmp, as the server's socket
// path has to fit in a sockaddr_un.
func Muxy(t *testing.T) string {
	t.Helper()
	_, err := os.Stat(muxyApp)
	if err != nil {
		t.Skip("Muxy isn't installed:", err)
	}
	dir, err := os.MkdirTemp("/tmp", "gitstead-muxy-")
	if err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(dir, "profile")
	t.Setenv("MUXY_DIR", profile)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// Exits 1 when no server ran, which is fine.
		_ = exec.CommandContext(ctx, muxyApp, "server", "stop", "--force").Run()
		os.RemoveAll(dir)
	})
	return muxyApp
}
