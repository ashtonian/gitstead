package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// ignoredIn is the ignored files a copy holds, or why they couldn't be
// listed.
type ignoredIn struct {
	found gitops.IgnoredFiles
	err   error
}

// inspectIgnored lists the ignored files of each of copies, several at once.
func inspectIgnored(ctx context.Context, spec *workspace.Spec, copies []workspace.Located) []ignoredIn {
	out := make([]ignoredIn, len(copies))
	var g errgroup.Group
	limit := gitops.ScanConcurrency(spec.Concurrency)
	g.SetLimit(limit)
	for i, l := range copies {
		g.Go(func() error {
			out[i].found, out[i].err = workspace.InspectIgnored(ctx, l.Copy)
			return nil
		})
	}
	_ = g.Wait()
	return out
}

// printIgnored says, before copies are removed, which ignored files go with
// each: how many and how large, and with names, where they are. With discard
// none is kept in an archive.
func printIgnored(ctx context.Context, out io.Writer, spec *workspace.Spec, copies []workspace.Located, discard, names bool) {
	for i, in := range inspectIgnored(ctx, spec, copies) {
		label := copies[i].Label(spec)
		if in.err != nil {
			fmt.Fprintf(out, "  %s: its ignored files can't be listed: %v\n", label, in.err)
			continue
		}
		if in.found.Files == 0 {
			continue
		}
		if discard {
			in.found.Keep, in.found.Over = nil, nil
		}
		printGoing(out, label, in.found)
		if names {
			printIgnoredNames(out, in.found)
		}
	}
}

func printIgnoredNames(out io.Writer, found gitops.IgnoredFiles) {
	for _, e := range found.Entries {
		size := human.Bytes(e.Bytes)
		if strings.HasSuffix(e.Path, "/") {
			files := "files"
			if e.Files == 1 {
				files = "file"
			}
			size = fmt.Sprintf("%d %s, %s", e.Files, files, size)
		}
		fmt.Fprintf(out, "      %s (%s)\n", e.Path, size)
	}
	if len(found.Keep) > 0 {
		fmt.Fprintf(out, "    kept in its archive: %s\n", strings.Join(found.Keep, ", "))
	}
	if len(found.Over) > 0 {
		fmt.Fprintf(out, "    over ignored_files.keep_max_mb, not kept: %s\n", strings.Join(found.Over, ", "))
	}
}

// wouldRemove describes, for --dry-run, the copies a command would remove,
// and prints the ignored files each holds.
func wouldRemove(ctx context.Context, out io.Writer, spec *workspace.Spec, copies []workspace.Located, discard bool) []copyRefJSON {
	refs := []copyRefJSON{}
	for i, in := range inspectIgnored(ctx, spec, copies) {
		l := copies[i]
		label := l.Label(spec)
		fmt.Fprintf(out, "  would remove %s\n", label)
		ref := copyRefJSON{Copy: label, Path: l.Path}
		switch {
		case in.err != nil:
			fmt.Fprintf(out, "    its ignored files can't be listed, which would keep it: %v\n", in.err)
		case in.found.Files > 0:
			if discard {
				in.found.Keep, in.found.Over = nil, nil
			}
			ref.Ignored = &in.found
			fmt.Fprintf(out, "    with %s:\n", in.found)
			printIgnoredNames(out, in.found)
		}
		refs = append(refs, ref)
	}
	return refs
}

// reportIgnoredDeleted says on stderr which ignored files went with the
// copies a claim, a release or a sync retired, where no one was asked.
func reportIgnoredDeleted(rt *Runtime, spec *workspace.Spec, r workspace.Retired) {
	if rt.Quiet {
		return
	}
	for _, l := range r.Removed {
		found, held := r.Ignored[l.Path]
		if held {
			fmt.Fprintf(rt.Err, "gitstead: removing %s deleted %s%s\n", l.Label(spec), found, found.Fate())
		}
	}
}

// ignoredRules is how config has a tracked repo's ignored files kept.
func ignoredRules(cfg *config.Config, repoKey string) gitops.IgnoredRules {
	ignored := cfg.IgnoredFor(repoKey)
	rules := reconcile.IgnoredRules(ignored)
	return rules
}

// ignoredOfRepo describes the ignored files deleting the tracked clone at path
// deletes; "" when it has none.
func ignoredOfRepo(ctx context.Context, path string, rules gitops.IgnoredRules) (string, error) {
	found, err := inspectRepo(ctx, path, rules)
	if err != nil || found.Files == 0 {
		return "", err
	}
	described := found.String() + found.Fate()
	return described, nil
}

// inspectRepo lists the ignored files of the clone at path: none when there is
// no clone.
func inspectRepo(ctx context.Context, path string, rules gitops.IgnoredRules) (gitops.IgnoredFiles, error) {
	if !gitops.HasGitDir(path) {
		return gitops.IgnoredFiles{}, nil
	}
	found, err := gitops.InspectIgnored(ctx, path, "", rules)
	return found, err
}

// rerunPostCreate runs the post_create hooks again in the copies of agent's
// replica that starting it afresh cleaned: what they set up went with the
// ignored files.
func rerunPostCreate(ctx context.Context, rt *Runtime, cfg *config.Config, st *state.State, spec *workspace.Spec, agent string) error {
	runner := rt.hookRunner(cfg, st, nil)
	var errs []error
	for _, l := range workspace.OfAgent(spec.Copies(), agent) {
		if !l.Ignored.Clean || len(l.PostCreate) == 0 {
			continue
		}
		vars, err := agentEnv(ctx, cfg, st, spec.Name, agent)
		if err == nil {
			toRun := workspace.PostCreateHook(spec.Name, agent, l.Copy, vars)
			err = runner.Run(ctx, toRun)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s was cleaned, but %w", l.Label(spec), err))
		}
	}
	err := errors.Join(errs...)
	return err
}

// printReposIgnored says, before the clones of the repos keys name are
// deleted, which ignored files go with each.
func printReposIgnored(ctx context.Context, out io.Writer, cfg *config.Config, st *state.State, keys []string) {
	for _, key := range keys {
		rules := ignoredRules(cfg, key)
		found, err := inspectRepo(ctx, st.Repos[key].LocalPath, rules)
		if err != nil {
			fmt.Fprintf(out, "  %s: its ignored files can't be listed: %v\n", key, err)
			continue
		}
		if found.Files > 0 {
			printGoing(out, key, found)
		}
	}
}

func printGoing(out io.Writer, label string, found gitops.IgnoredFiles) {
	fmt.Fprintf(out, "  %s holds %s, which go with it%s\n", label, found, found.Fate())
}
