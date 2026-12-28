package reconcile

import (
	"fmt"
	"slices"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
)

// Selection narrows tracked repos by a glob over keys, a tag, and/or a named
// set. The three filters all narrow (AND): a repo must satisfy each one given.
type Selection struct {
	Repos string // glob over repo keys (repourl.MatchKey)
	Tag   string
	Set   string // name of a config.RepoSet
}

// Empty reports whether no filter is set, which selects every repo.
func (s Selection) Empty() bool {
	unset := s.Repos == "" && s.Tag == "" && s.Set == ""
	return unset
}

// Predicate compiles s into a per-repo membership test. A named set's Repos
// globs and Tags are unioned; the set and the inline glob and tag then all
// narrow (AND). A command builds it once and calls it in its repo loop.
func (s Selection) Predicate(cfg *config.Config) (func(key string, repo *state.RepoState) bool, error) {
	var set *config.RepoSet
	if s.Set != "" {
		found, ok := cfg.FindSet(s.Set)
		if !ok {
			err := fmt.Errorf("unknown set %q (define it under `sets:` in config)", s.Set)
			return nil, err
		}
		set = found
	}
	matches := func(key string, repo *state.RepoState) bool {
		if set != nil && !set.Matches(cfg.MemberOf(key, repo.DiscoveredBy, repo.HasTag, repo.IsArchived)) {
			return false
		}
		if s.Repos != "" && !repourl.MatchKey(s.Repos, key) {
			return false
		}
		if s.Tag != "" && !repo.HasTag(s.Tag) {
			return false
		}
		return true
	}
	return matches, nil
}

// Keys returns the sorted keys of the repos st tracks that s selects.
func (s Selection) Keys(cfg *config.Config, st *state.State) ([]string, error) {
	pass, err := s.Predicate(cfg)
	if err != nil {
		return nil, err
	}
	var keys []string
	for key, repo := range st.Repos {
		if pass(key, repo) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys, nil
}
