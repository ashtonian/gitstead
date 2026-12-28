package reconcile

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/state"
)

// BenchmarkApply_Records applies a state-only change to each of 1,000 tracked
// repos, saved to a state file: the write cost every apply action pays.
func BenchmarkApply_Records(b *testing.B) {
	const n = 1000
	st, err := state.Load(filepath.Join(b.TempDir(), "state.yaml"))
	if err != nil {
		b.Fatal(err)
	}
	var actions []plan.Action
	for i := range n {
		key := fmt.Sprintf("github.com/owner/repo-%d", i)
		st.Repos[key] = &state.RepoState{Host: "github.com", Owner: "owner", Name: fmt.Sprintf("repo-%d", i), FullName: key[len("github.com/"):],
			LocalPath: "/Users/me/projects/" + key, CloneURL: "git@github.com:" + key + ".git", Cloned: true, Tags: []string{"work"}}
		actions = append(actions, plan.Action{Kind: KindTags, Target: key, Run: retag(Repo{Key: key, Tags: []string{"work", "go"}})})
	}
	err = st.Save()
	if err != nil {
		b.Fatal(err)
	}
	writes := 0
	update := func(ctx context.Context, change func(*state.State) error) error {
		writes++
		err := st.Update(ctx, time.Minute, change)
		return err
	}
	for b.Loop() {
		for _, r := range (&plan.Plan{Actions: actions}).Apply(context.Background(), update, 8, plan.All) {
			if r.Err != nil {
				b.Fatal(r.Err)
			}
		}
	}
	b.ReportMetric(float64(writes)/float64(b.N), "writes/op")
}
