package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/inventory"
	"github.com/ashtonian/gitstead/internal/reconcile"
)

// Run executes the given command in each matching tracked repo's directory,
// concurrently (bounded by concurrency), and prints per-repo output. It is the
// managed-repo counterpart to `ws exec`. Output is buffered per repo and printed
// in a stable order so concurrent runs stay readable.
func (c *ExecCmd) Run(ctx context.Context, rt *Runtime) error {
	if len(c.Command) == 0 {
		err := errors.New("no command given; usage: gitstead exec [--set/--tag/--repos] -- <command> [args]")
		return err
	}
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	sel := reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set}
	opts := inventory.ExecOptions{FailFast: c.FailFast}
	results, err := rt.inventory(ctx, cfg, st).Exec(ctx, sel, c.Command, opts)
	if err != nil {
		return err
	}
	failed := 0
	doc := make([]execJSON, 0, len(results))
	for _, r := range results {
		ran := execJSON{
			Repo:     r.Repo,
			Path:     r.Path,
			OK:       r.Err == nil,
			ExitCode: r.ExitCode,
			Output:   string(r.Output),
			Error:    human.ErrText(r.Err),
		}
		doc = append(doc, ran)
		if r.Err != nil {
			failed++
		}
		if rt.Quiet && r.Err == nil {
			continue
		}
		status := "ok"
		if r.Err != nil {
			status = "FAIL: " + r.Err.Error()
		}
		fmt.Fprintf(rt.Out, "== %s (%s) ==\n", r.Repo, status)
		_, _ = rt.Out.Write(r.Output)
		n := len(r.Output)
		if n > 0 && r.Output[n-1] != '\n' {
			fmt.Fprintln(rt.Out)
		}
	}
	fmt.Fprintf(rt.Out, "\nran in %d repos, %d failed\n", len(results), failed)
	failures := outcome(failed, len(results), "repos failed")
	err = rt.finish(doc, failures)
	return err
}

// execJSON is what a command run in one repo did.
type execJSON struct {
	Repo     string `json:"repo"`
	Path     string `json:"path"`
	OK       bool   `json:"ok"`
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output"`
	Error    string `json:"error,omitempty"`
}
