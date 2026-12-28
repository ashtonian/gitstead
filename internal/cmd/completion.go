package cmd

import (
	"context"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/jump"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/posener/complete"
	"github.com/willabides/kongplete"
)

// CompletionPredictors returns kongplete options that complete dynamic values --
// repo keys, tags, named sets, workspace and fleet names, jump targets and archive
// IDs -- for any arg/flag tagged
// with the matching `predictor:"..."`. They run at completion time, before flags are
// parsed, resolving the state/config path from the environment getenv reads or the
// default, best-effort (no candidates on error).
func CompletionPredictors(ctx context.Context, getenv func(string) string) []kongplete.Option {
	options := []kongplete.Option{
		kongplete.WithPredictor("repo", complete.PredictFunc(func(complete.Args) []string {
			keys := completionRepoKeys(getenv)
			return keys
		})),
		kongplete.WithPredictor("tag", complete.PredictFunc(func(complete.Args) []string {
			tags := completionTags(getenv)
			return tags
		})),
		kongplete.WithPredictor("set", complete.PredictFunc(func(complete.Args) []string {
			names := completionSetNames(ctx, getenv)
			return names
		})),
		kongplete.WithPredictor("workspace", complete.PredictFunc(func(complete.Args) []string {
			names := completionWorkspaces(ctx, getenv)
			return names
		})),
		kongplete.WithPredictor("fleet", complete.PredictFunc(func(complete.Args) []string {
			names := completionFleets(ctx, getenv)
			return names
		})),
		kongplete.WithPredictor("target", complete.PredictFunc(func(complete.Args) []string {
			labels := completionTargets(getenv)
			return labels
		})),
		kongplete.WithPredictor("archive", complete.PredictFunc(func(complete.Args) []string {
			ids := completionArchives(getenv)
			return ids
		})),
	}
	return options
}

func completionState(getenv func(string) string) *state.State {
	path := getenv("GITSTEAD_STATE")
	if path == "" {
		path = config.DefaultStatePath()
	}
	st, err := state.Load(path)
	if err != nil {
		return nil
	}
	return st
}

func completionConfig(ctx context.Context, getenv func(string) string) *config.Config {
	path := getenv("GITSTEAD_CONFIG")
	var opts []config.Option
	if path == "" {
		path, opts = config.DefaultConfigPath(), append(opts, config.WithOptionalFile())
	}
	cfg, err := config.Load(ctx, path, opts...)
	if err != nil {
		return nil
	}
	return cfg
}

func completionRepoKeys(getenv func(string) string) []string {
	st := completionState(getenv)
	if st == nil {
		return nil
	}
	out := make([]string, 0, len(st.Repos))
	for k := range st.Repos {
		out = append(out, k)
	}
	return out
}

func completionTags(getenv func(string) string) []string {
	st := completionState(getenv)
	if st == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, r := range st.Repos {
		for _, t := range r.Tags {
			if !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		}
	}
	return out
}

func completionSetNames(ctx context.Context, getenv func(string) string) []string {
	cfg := completionConfig(ctx, getenv)
	if cfg == nil {
		return nil
	}
	out := make([]string, 0, len(cfg.Sets))
	for _, s := range cfg.Sets {
		out = append(out, s.Name)
	}
	return out
}

func completionWorkspaces(ctx context.Context, getenv func(string) string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(n string) {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	st := completionState(getenv)
	if st != nil {
		for n := range st.Workspaces {
			add(n)
		}
	}
	cfg := completionConfig(ctx, getenv)
	if cfg != nil {
		for _, w := range cfg.Workspaces {
			add(w.Name)
		}
	}
	return out
}

func completionFleets(ctx context.Context, getenv func(string) string) []string {
	cfg := completionConfig(ctx, getenv)
	if cfg == nil {
		return nil
	}
	out := make([]string, 0, len(cfg.Fleets))
	for _, f := range cfg.Fleets {
		out = append(out, f.Name)
	}
	return out
}

func completionArchives(getenv func(string) string) []string {
	st := completionState(getenv)
	if st == nil {
		return nil
	}
	out := make([]string, 0, len(st.Archives))
	for _, a := range st.Archives {
		out = append(out, a.ID)
	}
	return out
}

func completionTargets(getenv func(string) string) []string {
	st := completionState(getenv)
	if st == nil {
		return nil
	}
	var out []string
	for _, t := range jump.Targets(st) {
		out = append(out, t.Label)
	}
	return out
}
