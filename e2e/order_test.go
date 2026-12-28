package e2e

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestE2E_ReplicasGoInNameOrder: a replica made again after its name was
// retired is recorded after the ones made since. A claim still takes the
// first vacant replica by name, and the status lists them by name.
func TestE2E_ReplicasGoInNameOrder(t *testing.T) {
	w := newLandedWorld(t, "clone")
	w.inRun(t, `"$G" ws claim --label one; "$G" ws claim --label two`)
	w.run(t, "ws", "retire", "app", "agent-2", "--yes")
	// agent-3 is vacant and taken first; agent-2 is then made again.
	w.inRun(t, `"$G" ws claim --label one; "$G" ws claim --label two`)

	w.inRun(t, `"$G" ws claim --label next > "$R/next"`)

	next := filepath.Base(w.result(t, "next"))
	if next != "agent-2" {
		t.Errorf("the claim took %s, want agent-2, the first vacant replica by name", next)
	}
	status := w.run(t, "ws", "status", "app")
	second := strings.Index(status, "agent-2")
	third := strings.Index(status, "agent-3")
	if second < 0 || third < 0 || second > third {
		t.Errorf("status should list agent-2 before agent-3:\n%s", status)
	}
}
