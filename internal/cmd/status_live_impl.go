package cmd

import (
	"cmp"
	"context"
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/state"
	"golang.org/x/sync/errgroup"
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
func (c *StatusCmd) runLive(ctx context.Context, rt *Runtime, st *state.State, pass func(string, *state.RepoState) bool) error {
	type cand struct {
		key  string
		repo *state.RepoState
	}
	var cands []cand
	for key, repo := range st.Repos {
		if !pass(key, repo) || !repo.Cloned {
			continue
		}
		cands = append(cands, cand{key, repo})
	}

	concurrency := 8
	cfg, cfgErr := rt.LoadConfig(ctx)
	if cfgErr == nil && cfg.Concurrency > 0 {
		concurrency = cfg.Concurrency
	}

	rows := make([]liveRepo, len(cands))
	g, gctx := errgroup.WithContext(ctx)
	scans := gitops.ScanConcurrency(concurrency)
	sem := make(chan struct{}, scans)
	for i, cd := range cands {
		g.Go(func() error {
			sem <- struct{}{}
			defer func() { <-sem }()
			tags := strings.Join(cd.repo.Tags, ",")
			row := liveRepo{Key: cd.key, Tags: tags}
			switch {
			case !gitops.HasGitDir(cd.repo.LocalPath):
				row.State = "missing"
			default:
				rs, err := gitops.GetStatus(gctx, cd.repo.LocalPath)
				if err != nil {
					row.State = "error"
					break
				}
				row.State = rs.StatusString()
				row.Branch = rs.CurrentBranch
				row.Upstream, row.Ahead, row.Behind = rs.Upstream, rs.Ahead, rs.Behind
			}
			rows[i] = row
			return nil
		})
	}
	_ = g.Wait()

	// Apply state-based filters on the live result (not the cached status).
	filtered := rows[:0:0]
	for _, r := range rows {
		if c.Dirty && r.State != "dirty" {
			continue
		}
		if c.Errors && r.State != "error" && r.State != "missing" {
			continue
		}
		filtered = append(filtered, r)
	}
	sort.Slice(filtered, func(i, j int) bool {
		before := filtered[i].Key < filtered[j].Key
		return before
	})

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
