package cmd

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/oplog"
)

// Run summarizes operation-log activity over a window: how many clones, backups,
// removes, and workspace ops happened, plus aggregate sync totals.
func (c *ReportCmd) Run(ctx context.Context, rt *Runtime) error {
	since := rt.Now().Add(-c.Since)
	s, _ := openConfig(ctx, rt) // the journal is there without a config that loads
	evs, err := s.journal.Since(since)
	if err != nil {
		return err
	}
	if len(evs) == 0 {
		fmt.Fprintf(rt.Out, "No gitstead activity in the last %s.\n", c.Since)
	}

	counts := map[string]int{}
	syncRuns, fetched, backedUp, failed := 0, 0, 0, 0
	for _, e := range evs {
		counts[e.Action]++
		if e.Action == "sync" {
			syncRuns++
			for _, kv := range strings.Fields(e.Detail) {
				k, v, _ := strings.Cut(kv, "=")
				n, _ := strconv.Atoi(v)
				switch k {
				case "fetched":
					fetched += n
				case "backed_up":
					backedUp += n
				case "failed":
					failed += n
				}
			}
		}
	}

	if rt.JSON {
		err = rt.Emit(struct {
			Since   string         `json:"since"`
			Events  int            `json:"events"`
			Actions map[string]int `json:"actions"`
			Syncs   int            `json:"syncs"`
			Fetched int            `json:"fetched"`
			Backups int            `json:"backed_up"`
			Failed  int            `json:"failed"`
		}{c.Since.String(), len(evs), counts, syncRuns, fetched, backedUp, failed})
		return err
	}
	if len(evs) == 0 {
		return nil
	}
	fmt.Fprintf(rt.Out, "Activity in the last %s (%d events):\n", c.Since, len(evs))
	fmt.Fprintf(rt.Out, "  clones:           %d\n", counts["clone"])
	fmt.Fprintf(rt.Out, "  adopts:           %d\n", counts["adopt"])
	fmt.Fprintf(rt.Out, "  backups:          %d\n", counts["backup"])
	fmt.Fprintf(rt.Out, "  removes:          %d\n", counts["remove"])
	fmt.Fprintf(rt.Out, "  workspaces +/-:   %d / %d\n", counts["ws_create"]+counts["create-workspace"], counts["ws_remove"]+counts["remove-workspace"])
	fmt.Fprintf(rt.Out, "  sync runs:        %d (fetched %d, backed up %d, failed %d)\n", syncRuns, fetched, backedUp, failed)
	return nil
}

// Run prints the most recent raw operation-log events.
func (c *LogCmd) Run(ctx context.Context, rt *Runtime) error {
	s, _ := openConfig(ctx, rt) // the journal is there without a config that loads
	evs, err := s.journal.Since(time.Time{})
	if err != nil {
		return err
	}
	if c.Lines > 0 && len(evs) > c.Lines {
		evs = evs[len(evs)-c.Lines:]
	}
	if rt.JSON {
		if evs == nil {
			evs = []oplog.Event{}
		}
		err = rt.Emit(evs)
		return err
	}
	for _, e := range evs {
		fmt.Fprintf(rt.Out, "%s  %-9s  %s  %s\n", e.Time.Format("2006-01-02 15:04:05"), e.Action, e.Repo, e.Detail)
	}
	return nil
}
