package e2e

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// TestE2E_SyncForgetsAFleetThatLeftConfig: what opening a fleet left stays
// in state while config has the fleet, and the next sync drops it once the
// fleet is gone.
func TestE2E_SyncForgetsAFleetThatLeftConfig(t *testing.T) {
	env := newLocalEnv(t)
	cfg := fmt.Sprintf("base_dir: %s\nfleets:\n  - {name: kept, workspaces: [app]}\n", env.baseDir)
	err := os.WriteFile(env.configFile, []byte(cfg), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	first, code := env.run(t, "sync")
	if code != 0 {
		t.Fatalf("sync exit %d:\n%s", code, first)
	}
	recorded, err := os.ReadFile(env.stateFile)
	if err != nil {
		t.Fatal(err)
	}
	opened := `fleets:
  kept: {name: kept, launcher: tmux, opened: 2026-10-12T15:00:00Z}
  gone: {name: gone, launcher: muxy, opened: 2026-10-12T15:00:00Z, muxy_projects: {app: p1}}
`
	err = os.WriteFile(env.stateFile, append(recorded, opened...), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	second, code := env.run(t, "sync")
	if code != 0 {
		t.Fatalf("sync exit %d:\n%s", code, second)
	}

	after, err := os.ReadFile(env.stateFile)
	if err != nil {
		t.Fatal(err)
	}
	left := string(after)
	if !strings.Contains(left, "kept:") || strings.Contains(left, "gone:") {
		t.Errorf("after a sync, state keeps the wrong fleets:\n%s", left)
	}
}
