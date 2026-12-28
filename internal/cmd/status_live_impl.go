package cmd

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/view"
)

// liveRepo is a repo's working-tree state inspected live (off disk, no network).
type liveRepo struct {
	Key      string `json:"key"`
	State    string `json:"state"` // clean|dirty|conflict|missing|error
	Branch   string `json:"branch,omitempty"`
	Upstream string `json:"upstream,omitempty"`
	Ahead    int    `json:"ahead"`
	Behind   int    `json:"behind"`
	Tags     string `json:"tags,omitempty"`
}

// runLive inspects every matching repo's working tree concurrently (dirty state
// + ahead/behind vs upstream) instead of rendering the cached state. It is
// read-only and makes no network calls, so it answers "what needs attention
// right now?" without a sync.
func (c *StatusCmd) runLive(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, pass func(string, *state.RepoState) bool) error {
	rows := view.Repos(ctx, st, view.Options{Repos: pass, Concurrency: cfg.Concurrency})

	// The state filters go by what was found, not the cached status.
	filtered := []liveRepo{}
	for _, row := range rows {
		if c.Dirty && row.State != "dirty" {
			continue
		}
		if c.Errors && row.State != "error" && row.State != "missing" {
			continue
		}
		tags := strings.Join(st.Repos[row.Key].Tags, ",")
		shown := liveRepo{
			Key: row.Key, State: row.State, Branch: row.Branch,
			Upstream: row.Upstream, Ahead: row.Ahead, Behind: row.Behind,
			Tags: tags,
		}
		filtered = append(filtered, shown)
	}

	if rt.JSON {
		err := rt.Emit(filtered)
		return err
	}

	tw := tabwriter.NewWriter(rt.Out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "REPO\tSTATE\tBRANCH\tAHEAD/BEHIND\tUPSTREAM\tTAGS")
	counts := map[string]int{}
	for _, r := range filtered {
		counts[r.State]++
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d/%d\t%s\t%s\n",
			r.Key, r.State, cmp.Or(r.Branch, "-"), r.Ahead, r.Behind, cmp.Or(r.Upstream, "-"), r.Tags)
	}
	tw.Flush()

	var parts []string
	for _, s := range []string{"dirty", "conflict", "missing", "error", "empty", "clean"} {
		if counts[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[s], s))
		}
	}
	fmt.Fprintf(rt.Out, "\n%d repos", len(filtered))
	if len(parts) > 0 {
		fmt.Fprintf(rt.Out, " (%s)", strings.Join(parts, ", "))
	}
	fmt.Fprintln(rt.Out)
	return nil
}
