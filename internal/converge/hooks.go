package converge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// HookReporter hears what running copies' hooks again does while it goes on
// with the rest.
type HookReporter interface {
	// NoCopy hears of a copy passed over: nothing is at path, where it should
	// be.
	NoCopy(copy, path string)
	// HooksStarting hears that target's hooks are about to run.
	HooksStarting(target string)
	// HooksRan hears how they went.
	HooksRan(result hook.Result)
}

// RunPostCreate runs the post_create hooks of the copies of workspace name
// again, or of agents' alone when any are given, one copy after another.
// Their output also goes to out, as it comes.
func (w *Workspaces) RunPostCreate(ctx context.Context, name string, agents []string, out io.Writer, report HookReporter) ([]hook.Result, error) {
	recorded := w.st.Workspaces[name]
	if recorded == nil {
		err := fmt.Errorf("no workspace %q; `gitstead ws ls` lists them", name)
		return nil, err
	}
	spec := workspace.FromState(w.cfg, w.st, recorded)
	runner := w.hooks
	runner.Echo = out
	var results []hook.Result
	for _, l := range spec.Copies() {
		if len(agents) > 0 && !slices.Contains(agents, l.Agent) {
			continue
		}
		if len(l.PostCreate) == 0 {
			continue
		}
		label := l.Label(spec)
		if !pathutil.OnDisk(l.Path) {
			report.NoCopy(label, l.Path)
			continue
		}
		report.HooksStarting(label)
		err := w.runPostCreate(ctx, runner, name, l)
		result := hook.Result{Target: label, Path: l.Path, Err: err}
		report.HooksRan(result)
		results = append(results, result)
	}
	return results, nil
}

// RerunPostCreate runs the post_create hooks again in the copies of agent's
// replica that starting it afresh cleaned: what they set up went with the
// ignored files.
func (w *Workspaces) RerunPostCreate(ctx context.Context, spec *workspace.Spec, agent string) error {
	var errs []error
	for _, l := range workspace.OfAgent(spec.Copies(), agent) {
		if !l.Ignored.Clean || len(l.PostCreate) == 0 {
			continue
		}
		err := w.runPostCreate(ctx, w.hooks, spec.Name, l)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s was cleaned, but %w", l.Label(spec), err))
		}
	}
	err := errors.Join(errs...)
	return err
}

// runPostCreate runs the post_create hooks of copy l of workspace name, with
// its agent's environment.
func (w *Workspaces) runPostCreate(ctx context.Context, runner hook.Runner, name string, l workspace.Located) error {
	settings := workspace.SettingsFor(w.cfg, name)
	vars, err := workspace.AgentEnv(ctx, w.st, w.update, settings, name, l.Agent)
	if err != nil {
		return err
	}
	postCreate := workspace.PostCreateHook(name, l.Agent, l.Copy, vars)
	err = runner.Run(ctx, postCreate)
	return err
}
