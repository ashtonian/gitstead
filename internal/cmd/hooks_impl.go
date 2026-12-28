package cmd

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/workspace"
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
	ws := st.Workspaces[c.Workspace]
	if ws == nil {
		err = fmt.Errorf("no workspace %q; `gitstead ws ls` lists them", c.Workspace)
		return err
	}
	spec := workspace.FromState(cfg, st, ws)
	runner := rt.hookRunner(cfg, st, rt.Out)
	ran, failed := 0, 0
	doc := []hookRunJSON{}
	for _, l := range spec.Copies() {
		if len(c.Agents) > 0 && !slices.Contains(c.Agents, l.Agent) {
			continue
		}
		if len(l.PostCreate) == 0 {
			continue
		}
		label := l.Label(spec)
		if !pathutil.OnDisk(l.Path) {
			fmt.Fprintf(rt.Err, "%s: no copy at %s; skipped\n", label, rt.tildify(l.Path))
			continue
		}
		ran++
		fmt.Fprintf(rt.Out, "== %s\n", label)
		vars, envErr := agentEnv(ctx, cfg, st, spec.Name, l.Agent)
		err = envErr
		if err == nil {
			err = runner.Run(ctx, workspace.PostCreateHook(spec.Name, l.Agent, l.Copy, vars))
		}
		doc = append(doc, hookResult(label, l.Path, err))
		if err != nil {
			fmt.Fprintf(rt.Err, "%s: %v\n", label, err)
			failed++
		}
	}
	if ran == 0 {
		fmt.Fprintln(rt.Out, "No post_create hooks to run in these copies.")
	}
	err = rt.finish(doc, outcome(failed, ran, "post_create hooks failed in %d of %d copies", failed, ran))
	return err
}
