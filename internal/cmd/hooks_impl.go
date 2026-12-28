package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/reconcile"
)

// HooksCmd runs hooks again: after fixing one that failed, or changing one.
type HooksCmd struct {
	PostClone  HooksPostCloneCmd  `cmd:"" name:"post-clone" help:"Run repos' post_clone hooks again, in their clones."`
	PostCreate HooksPostCreateCmd `cmd:"" name:"post-create" help:"Run a workspace's post_create hooks again, in its copies."`
}

// HooksPostCloneCmd runs repos' post_clone hooks.
type HooksPostCloneCmd struct {
	Pattern string `arg:"" optional:"" help:"Repo key glob (or use --tag/--set)." predictor:"repo"`
	Tag     string `help:"Repos with this tag." predictor:"tag"`
	Set     string `help:"Repos in this named set (from config 'sets:')." predictor:"set"`
}

func (c *HooksPostCloneCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	sel := reconcile.Selection{Repos: c.Pattern, Tag: c.Tag, Set: c.Set}
	if sel.Empty() {
		err = errors.New("specify a repo pattern, --tag, or --set")
		return err
	}
	results, err := rt.inventory(ctx, cfg, st).RunPostClone(ctx, sel, rt.Out, hookReporter{rt})
	if err != nil {
		return err
	}
	if len(results) == 0 {
		fmt.Fprintln(rt.Out, "No post_clone hooks to run for these repos.")
	}
	doc, failed := hookResults(results)
	err = rt.finish(doc, outcome(failed, len(results), "post_clone hooks failed in %d of %d repos", failed, len(results)))
	return err
}

// hookRunJSON is what running one checkout's hooks did.
type hookRunJSON struct {
	Target string `json:"target"`
	Path   string `json:"path"`
	OK     bool   `json:"ok"`
	// Command is the one that failed, Log where its run's output is.
	Command string `json:"command,omitempty"`
	Log     string `json:"log,omitempty"`
	Error   string `json:"error,omitempty"`
}

func hookResult(target, path string, err error) hookRunJSON {
	r := hookRunJSON{Target: target, Path: path, OK: err == nil, Error: human.ErrText(err)}
	var hookErr *hook.Error
	if errors.As(err, &hookErr) {
		r.Command, r.Log = hookErr.Command, hookErr.Log
	}
	return r
}

// hookReporter prints what running hooks again does.
type hookReporter struct{ rt *Runtime }

func (r hookReporter) NotCloned(key, path string) {
	fmt.Fprintf(r.rt.Err, "%s: not cloned at %s; skipped\n", key, r.rt.tildify(path))
}

func (r hookReporter) NoCopy(label, path string) {
	fmt.Fprintf(r.rt.Err, "%s: no copy at %s; skipped\n", label, r.rt.tildify(path))
}

func (r hookReporter) HooksStarting(target string) {
	fmt.Fprintf(r.rt.Out, "== %s\n", target)
}

func (r hookReporter) HooksRan(result hook.Result) {
	if result.Err != nil {
		fmt.Fprintf(r.rt.Err, "%s: %v\n", result.Target, result.Err)
	}
}

// hookResults are results as hooks --json prints them, and how many failed.
func hookResults(results []hook.Result) (docs []hookRunJSON, failed int) {
	docs = make([]hookRunJSON, 0, len(results))
	for _, r := range results {
		doc := hookResult(r.Target, r.Path, r.Err)
		docs = append(docs, doc)
		if r.Err != nil {
			failed++
		}
	}
	return docs, failed
}

// HooksPostCreateCmd runs a workspace's post_create hooks.
type HooksPostCreateCmd struct {
	Workspace string   `arg:"" help:"Workspace name." predictor:"workspace"`
	Agents    []string `arg:"" optional:"" name:"agent" help:"Only these agents' copies."`
}

func (c *HooksPostCreateCmd) Run(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	results, err := rt.workspaces(ctx, cfg, st).RunPostCreate(ctx, c.Workspace, c.Agents, rt.Out, hookReporter{rt})
	if err != nil {
		return err
	}
	if len(results) == 0 {
		fmt.Fprintln(rt.Out, "No post_create hooks to run in these copies.")
	}
	doc, failed := hookResults(results)
	err = rt.finish(doc, outcome(failed, len(results), "post_create hooks failed in %d of %d copies", failed, len(results)))
	return err
}
