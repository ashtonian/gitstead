package plan

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/ashtonian/gitstead/internal/state"
)

// recordOnly is an action with no disk work that records key.
func recordOnly(target string) Action {
	action := Action{Kind: "record", Target: target, Run: func(context.Context) (Outcome, error) {
		outcome := Outcome{Record: func(st *state.State) error {
			st.Repos[target] = &state.RepoState{}
			return nil
		}}
		return outcome, nil
	}}
	return action
}

func failing(target string, err error) Action {
	action := Action{Kind: "fail", Target: target, Run: func(context.Context) (Outcome, error) {
		return Outcome{}, err
	}}
	return action
}

// memState is a state kept in memory, and what applies changes to it.
func memState() (*state.State, func(context.Context, func(*state.State) error) error) {
	st := &state.State{Repos: map[string]*state.RepoState{}}
	var mu sync.Mutex
	update := func(_ context.Context, change func(*state.State) error) error {
		mu.Lock()
		defer mu.Unlock()
		err := change(st)
		return err
	}
	return st, update
}

func TestApply_SkipsTheRestOfAFailedTarget(t *testing.T) {
	refused := errors.New("refused")
	p := &Plan{Actions: []Action{failing("a", refused), recordOnly("b"), recordOnly("a"), recordOnly("c")}}
	st, update := memState()

	results := p.Apply(context.Background(), update, 2, All)

	want := []struct {
		target string
		err    error
	}{{"a", refused}, {"b", nil}, {"a", ErrSkipped}, {"c", nil}}
	if len(results) != len(want) {
		t.Fatalf("results = %+v", results)
	}
	for i, w := range want {
		if results[i].Action.Target != w.target || !errors.Is(results[i].Err, w.err) || (w.err == nil) != (results[i].Err == nil) {
			t.Errorf("result %d = %s %v, want %s %v (results stay in plan order)", i, results[i].Action.Target, results[i].Err, w.target, w.err)
		}
	}
	if st.Repos["a"] != nil || st.Repos["b"] == nil || st.Repos["c"] == nil {
		t.Errorf("recorded %v; want b and c, and nothing for a after its failure", st.Repos)
	}
}

// With one slot, the records of three repos' actions share writes only if an
// action waiting for its record to be saved gives up its slot: the first
// write holds until the other two actions have done their work.
func TestApply_ActionsWorkWhileARecordIsSaved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &state.State{Repos: map[string]*state.RepoState{}}
		release := make(chan struct{})
		writes := 0
		update := func(_ context.Context, change func(*state.State) error) error {
			writes++
			if writes == 1 {
				<-release
			}
			err := change(st)
			return err
		}
		p := &Plan{Actions: []Action{recordOnly("a"), recordOnly("b"), recordOnly("c")}}

		var results []Result
		done := make(chan struct{})
		go func() {
			results = p.Apply(context.Background(), update, 1, All)
			close(done)
		}()
		synctest.Wait()
		close(release)
		<-done

		for _, r := range results {
			if r.Err != nil {
				t.Errorf("%s: %v", r.Action.Target, r.Err)
			}
		}
		if writes != 2 {
			t.Errorf("%d writes; b's and c's records should share the write after a's", writes)
		}
	})
}

func TestApply_StopsStartingWorkWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	st, update := memState()
	results := (&Plan{Actions: []Action{recordOnly("a"), recordOnly("b")}}).Apply(ctx, update, 1, All)
	for _, r := range results {
		if !errors.Is(r.Err, context.Canceled) {
			t.Errorf("%s: err = %v, want it cancelled", r.Action.Target, r.Err)
		}
	}
	if len(st.Repos) != 0 {
		t.Errorf("recorded %v after cancelling", st.Repos)
	}
}
