package e2e

import (
	"strings"
	"testing"
	"time"
)

// TestE2E_StatusSaysWhatIdleReplicasHold: of each replica no run or claim
// is in, ws status --idle says whether a claim may take it -- free, or
// holding work and from when a claim reclaims it -- which ws status points
// to and doesn't inspect for; ws ls counts the replicas a workspace has, may
// have and has in use.
func TestE2E_StatusSaysWhatIdleReplicasHold(t *testing.T) {
	w := newReclaimWorld(t, "clone", "168h")
	now := time.Now()
	w.leaveWork(t, "agent-2", now.Add(-24*time.Hour))
	w.leaveWork(t, "agent-3", now.Add(-30*24*time.Hour))

	var rows []struct {
		Agent   string
		Replica *struct {
			Free          bool
			Holds         []string
			LastActive    time.Time `json:"last_active"`
			ReclaimableAt time.Time `json:"reclaimable_at"`
			Kept          string
		}
	}
	stderr, code := w.env.runJSON(t, &rows, "ws", "status", "app", "--idle")
	if code != 0 || len(rows) != 3 {
		t.Fatalf("ws status --idle --json exit %d, %d rows:\n%s", code, len(rows), stderr)
	}
	for _, row := range rows {
		if row.Replica == nil {
			t.Fatalf("%s: no replica in ws status --idle --json, though no run is in it", row.Agent)
		}
	}
	free, held, due := rows[0].Replica, rows[1].Replica, rows[2].Replica
	if !free.Free || len(free.Holds) != 0 {
		t.Errorf("agent-1, never run: %+v, want it free", free)
	}
	if held.Free || len(held.Holds) == 0 || held.Kept != "" {
		t.Errorf("agent-2, with work of a day ago: %+v, want it holding work a claim will reclaim", held)
	}
	week := 168 * time.Hour
	if !held.ReclaimableAt.Equal(held.LastActive.Add(week)) || !held.ReclaimableAt.After(now) {
		t.Errorf("agent-2 last active %v, reclaimable at %v: want a week later, ahead of now", held.LastActive, held.ReclaimableAt)
	}
	if due.Free || due.ReclaimableAt.IsZero() || due.ReclaimableAt.After(now) {
		t.Errorf("agent-3, with work of a month ago: %+v, want it reclaimable already", due)
	}

	inspected := w.run(t, "ws", "status", "app", "--idle")
	for _, want := range []string{"REPLICA", "free", "holds work, last active ", "a claim finding none free may reclaim it from ", "a claim finding none free reclaims it"} {
		if !strings.Contains(inspected, want) {
			t.Errorf("ws status --idle doesn't say %q:\n%s", want, inspected)
		}
	}
	status := w.run(t, "ws", "status", "app")
	if strings.Contains(status, "REPLICA") || strings.Contains(status, "holds work") {
		t.Errorf("ws status inspected the idle replicas unasked:\n%s", status)
	}
	if !strings.Contains(status, "3 of 3 agents are idle; 'gitstead ws status app --idle' says") {
		t.Errorf("ws status doesn't point to --idle:\n%s", status)
	}
	list := w.run(t, "ws", "ls")
	if !strings.Contains(list, "3 of 3") || strings.Contains(list, "running") {
		t.Errorf("ws ls with nothing running, want 3 of 3 agents and none in use:\n%s", list)
	}

	w.inRun(t, `"$G" ws ls > "$R/ls"; "$G" ws status app --idle > "$R/status"`)

	if !strings.Contains(w.result(t, "ls"), "1 running, 0 claimed") {
		t.Errorf("ws ls from inside agent-1's run:\n%s", w.result(t, "ls"))
	}
	if !strings.Contains(w.result(t, "status"), "in use") {
		t.Errorf("ws status --idle from inside agent-1's run doesn't show its replica in use:\n%s", w.result(t, "status"))
	}
}
