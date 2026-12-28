// Package workspace is gitstead's workspaces subsystem: repos worked on by
// several agents at once, each in a replica of its own. A replica holds the
// agent's copy of each of the workspace's repos -- a linked worktree of the
// repo's tracked clone by default, or a clone taking its objects from it --
// on a branch of the agent's own; with shared isolation every agent works in
// one folder.
//
// It depends on the inventory (tracked repos, reconcile's plan engine) and
// never the reverse: a workspace names its repos by their tracked keys, and
// its changes are planned and applied as serial reconcile actions, after the
// repos they are made from.
package workspace

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
)

// Spec is a workspace as config wants it, or as state records it.
type Spec struct {
	Name      string
	Dir       string
	Isolation string
	BaseRef   string
	Declared  bool
	// Folder is the folder a workspace over a path shares; "" otherwise.
	Folder   string
	Replicas []Replica
	// Claimable names, in order, every agent the workspace can have: those
	// it always has, then those made when runs claim more (max_agents). A
	// workspace config doesn't declare can have only those it has.
	Claimable []string
	// ReclaimAfter is how long a replica holding work no one runs in stays
	// its last agent's before a claim finding none free reclaims it
	// (reclaim_after; see Reclaimable). 0 when claims don't: reclaim_after
	// is 0, or config doesn't declare the workspace, which then can't make a
	// replica again. FromState sets it.
	ReclaimAfter time.Duration
	// ShrinkAfter is how long a replica made past the agents the workspace
	// always has stays once it is vacant, before a sync retires it
	// (shrink_after; see Shrinkable). 0 when none does: shrink_after is 0,
	// or config doesn't declare the workspace. FromState sets it.
	ShrinkAfter time.Duration
	// Settings are what config says of its agents' commands.
	Settings AgentSettings
	// ProfilesShare makes a replica hold a run of each profile at once
	// (runs_per_replica: one_per_profile) rather than one run.
	ProfilesShare bool
	// Concurrency bounds how many copies are inspected at once, for a claim
	// and for the copies' health (config concurrency); 0 is one at a time.
	Concurrency int
}

// Replica is one agent's folder.
type Replica struct {
	Agent string
	Path  string
	// OnDemand marks a replica past the agents the workspace always has:
	// made when every other one was busy, and removed by ws release or ws
	// prune once vacant.
	OnDemand bool
	Copies   []Copy
}

// Replica returns agent's replica, or nil.
func (s *Spec) Replica(agent string) *Replica {
	for i := range s.Replicas {
		if s.Replicas[i].Agent == agent {
			replica := &s.Replicas[i]
			return replica
		}
	}
	return nil
}

// Copy is one checkout of a repo in a replica.
type Copy struct {
	// Repo is the tracked repo's key; "" for a copy of a repo gitstead
	// doesn't track.
	Repo string
	// Source is the path of the repo's tracked clone, which copies are made
	// from; "" when Repo is.
	Source string
	// URL is the repo's upstream, a clone's origin.
	URL    string
	Path   string
	Branch string
	// SSHKey is the key gitstead fetches and pushes with; Config the git
	// config it manages in a clone (worktrees share their repo's).
	SSHKey string
	Config map[string]string
	// Clone is the repo's clone config: how much of it a copy checks out,
	// and how its submodules are cloned.
	Clone config.CloneConfig
	// Ignored is what becomes of the repo's ignored files: which of them the
	// copy is given, an archive of it keeps, and whether a claim cleans it.
	Ignored config.IgnoredConfig
	// PostCreate is run in a new copy: the repo's post_create hooks, then the
	// workspace's.
	PostCreate []string
}

// Shared reports whether every agent of the workspace works in one folder.
func (s *Spec) Shared() bool {
	shared := s.Isolation == config.IsolationShared
	return shared
}

// Copies lists every copy of every replica.
func (s *Spec) Copies() []Located {
	var out []Located
	for _, r := range s.Replicas {
		for _, c := range r.Copies {
			out = append(out, Located{Workspace: s.Name, Agent: r.Agent, Copy: c})
		}
	}
	return out
}

// Located is a copy with the workspace and agent it belongs to.
type Located struct {
	Workspace, Agent string
	Copy
}

// Label names the copy for people: workspace/agent, plus its folder when its
// replica holds several; just the workspace for a shared folder.
func (l Located) Label(spec *Spec) string {
	if l.Agent == "" {
		return l.Workspace
	}
	for _, r := range spec.Replicas {
		if r.Agent == l.Agent {
			label := copyTarget(l.Workspace, l.Agent, r.Path, l.Path)
			return label
		}
	}
	label := l.Workspace + "/" + l.Agent
	return label
}

// LabelOf names a recorded copy for people, as Located.Label does.
func LabelOf(ws *state.WorkspaceState, agent, path string) string {
	r := ws.Replica(agent)
	if r != nil {
		label := copyTarget(ws.Name, agent, r.Path, path)
		return label
	}
	label := ws.Name + "/" + agent
	return label
}

// Resolve returns the declared workspace decl as config wants it: the
// agents it always has, and of those past them up to max_agents, the ones
// st records and the ones grow names, which a claim is making. st must track
// every repo decl names, as Compute arranges.
func Resolve(cfg *config.Config, st *state.State, decl config.Workspace, grow []string) (*Spec, error) {
	w := cfg.WithDefaults(decl)
	agents, err := w.AgentNames()
	if err != nil {
		return nil, err
	}
	claimable, err := w.ClaimNames()
	if err != nil {
		return nil, err
	}
	spec := &Spec{Name: w.Name, Dir: w.Dir(), Isolation: w.Isolation, BaseRef: w.BaseRef, Declared: true, Settings: SettingsFor(cfg, w.Name), Concurrency: cfg.Concurrency}

	if w.Path != "" {
		spec.Folder, spec.Dir, spec.Claimable = w.Path, w.Path, agents
		for _, a := range agents {
			spec.Replicas = append(spec.Replicas, Replica{Agent: a, Path: w.Path})
		}
		return spec, nil
	}
	keys, err := RepoKeys(cfg, st, decl)
	if err != nil {
		return nil, err
	}
	if spec.Shared() {
		spec.Dir, spec.Claimable = st.Repos[keys[0]].LocalPath, agents
		for _, a := range agents {
			spec.Replicas = append(spec.Replicas, Replica{Agent: a, Path: spec.Dir})
		}
		return spec, nil
	}

	if spec.Isolation != config.IsolationWorktree {
		for _, key := range keys {
			clone := cfg.CloneFor(key, st.Repos[key].DiscoveredBy)
			if clone.Filter != "" {
				err = fmt.Errorf("%s is cloned with clone.filter, so only worktree copies can be made from it", key)
				return nil, err
			}
		}
	}
	spec.Claimable = claimable
	recorded := st.Workspaces[w.Name]
	dirs := copyDirs(keys)
	for i, agent := range claimable {
		onDemand := i >= len(agents)
		made := recorded != nil && recorded.Replica(agent) != nil
		if onDemand && !made && !slices.Contains(grow, agent) {
			continue
		}
		r := Replica{Agent: agent, Path: filepath.Join(spec.Dir, agent), OnDemand: onDemand}
		for _, key := range keys {
			repo := st.Repos[key]
			branch, err := w.BranchFor(agent, i+1, repo.Name)
			if err != nil {
				return nil, err
			}
			c := Copy{Repo: key, Source: repo.LocalPath, URL: repo.CloneURL, Path: r.Path, Branch: branch}
			if len(keys) > 1 {
				c.Path = filepath.Join(r.Path, dirs[key])
			}
			c.SSHKey, c.Config = reconcile.CopyAccess(cfg, key, repo.DiscoveredBy, repo.CloneURL)
			c.Clone = cfg.CloneFor(key, repo.DiscoveredBy)
			c.Ignored = cfg.IgnoredFor(key)
			c.PostCreate = postCreate(cfg, key, repo.DiscoveredBy, w)
			if spec.Isolation == config.IsolationWorktree {
				c.Config = nil // worktrees share their repo's
			}
			r.Copies = append(r.Copies, c)
		}
		spec.Replicas = append(spec.Replicas, r)
	}
	return spec, nil
}

// FromState returns a recorded workspace as it is, with the access, clone
// config and hooks config gives its copies of tracked repos.
func FromState(cfg *config.Config, st *state.State, ws *state.WorkspaceState) *Spec {
	spec := &Spec{Name: ws.Name, Dir: ws.Dir, Isolation: ws.Isolation, BaseRef: ws.BaseRef, Declared: ws.Declared}
	var decl config.Workspace
	// Only a workspace config declares grows past the agents it has.
	var always []string
	if cfg != nil {
		spec.Concurrency = cfg.Concurrency
		spec.Settings = SettingsFor(cfg, ws.Name)
		decl = config.Workspace{Name: ws.Name}
		d := cfg.FindWorkspace(ws.Name)
		if d != nil {
			decl = *d
		}
		decl = cfg.WithDefaults(decl)
		spec.ProfilesShare = decl.RunsPerReplica == config.RunsOnePerProfile
		if d != nil && ws.Declared && !spec.Shared() {
			always, _ = decl.AgentNames()
			spec.Claimable, _ = decl.ClaimNames()
			spec.ReclaimAfter = *decl.ReclaimAfter
			spec.ShrinkAfter = *decl.ShrinkAfter
		}
	}
	if always == nil {
		for _, rs := range ws.Replicas {
			spec.Claimable = append(spec.Claimable, rs.Agent)
		}
	}
	for _, rs := range ws.Replicas {
		onDemand := always != nil && !slices.Contains(always, rs.Agent)
		r := Replica{Agent: rs.Agent, Path: rs.Path, OnDemand: onDemand}
		for _, cs := range rs.Copies {
			c := Copy{Repo: cs.Repo, URL: cs.URL, Path: cs.Path, Branch: cs.Branch}
			if cfg != nil {
				c.Ignored = cfg.IgnoredFor(cs.Repo)
			}
			repo := st.Repos[cs.Repo]
			if repo != nil {
				c.Source = repo.LocalPath
				if c.URL == "" {
					c.URL = repo.CloneURL
				}
				if cfg != nil {
					c.SSHKey, c.Config = reconcile.CopyAccess(cfg, cs.Repo, repo.DiscoveredBy, c.URL)
					c.Clone = cfg.CloneFor(cs.Repo, repo.DiscoveredBy)
					c.PostCreate = postCreate(cfg, cs.Repo, repo.DiscoveredBy, decl)
					if spec.Isolation == config.IsolationWorktree {
						c.Config = nil // worktrees share their repo's
					}
				}
			}
			r.Copies = append(r.Copies, c)
		}
		spec.Replicas = append(spec.Replicas, r)
	}
	return spec
}

// postCreate is what runs in a new copy of repo key in workspace w, which
// has its defaults: the repo's post_create hooks, then the workspace's.
func postCreate(cfg *config.Config, key, rule string, w config.Workspace) []string {
	commands := slices.Clone(cfg.HooksFor(key, rule).PostCreate)
	commands = append(commands, w.PostCreate()...)
	return commands
}

// PostCreateHook is the post_create hook of copy c of agent's replica in
// workspace ws, whose commands run with the agent's environment, vars.
func PostCreateHook(ws, agent string, c Copy, vars []string) hook.Hook {
	postCreateHook := hook.Hook{
		Event: hook.PostCreate, Commands: c.PostCreate, Dir: c.Path, Name: HookName(ws, agent, c.Repo),
		Env:  hook.Env{Repo: c.Repo, Source: c.Source, Workspace: ws, Agent: agent, Branch: c.Branch},
		Vars: vars,
	}
	return postCreateHook
}

// HookName names, in its hook logs, the copy of repo in agent's replica of
// workspace ws; repo is "" for a copy of a repo gitstead doesn't track.
func HookName(ws, agent, repo string) string {
	name := ws + "/" + agent
	if repo != "" {
		name += "/" + repo
	}
	return name
}

// ErrNoRepos reports a workspace whose repos select no tracked repo.
var ErrNoRepos = errors.New("selects no tracked repo")

// RepoKeys returns the tracked repos a declared workspace names, in the
// order it names them: tracked keys, globs over them, local paths and URLs
// of tracked repos, or the repos of a named set.
func RepoKeys(cfg *config.Config, st *state.State, decl config.Workspace) ([]string, error) {
	var keys []string
	add := func(key string) {
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	if decl.Set != "" {
		set, ok := cfg.FindSet(decl.Set)
		if !ok {
			err := fmt.Errorf("unknown set %q", decl.Set)
			return nil, err
		}
		for _, key := range slices.Sorted(maps.Keys(st.Repos)) {
			r := st.Repos[key]
			member := cfg.MemberOf(key, r.DiscoveredBy, r.HasTag, r.IsArchived)
			if set.Matches(member) {
				add(key)
			}
		}
		if len(keys) == 0 {
			err := fmt.Errorf("set %q %w", decl.Set, ErrNoRepos)
			return nil, err
		}
		return keys, nil
	}
	for _, entry := range decl.Repos {
		ref := ParseRef(entry)
		switch ref.Kind {
		case RefGlob:
			var matched []string
			for key := range st.Repos {
				if repourl.MatchKey(entry, key) {
					matched = append(matched, key)
				}
			}
			if len(matched) == 0 {
				err := fmt.Errorf("%s %w", entry, ErrNoRepos)
				return nil, err
			}
			sort.Strings(matched)
			for _, key := range matched {
				add(key)
			}
		case RefPath:
			key := trackedAt(st, ref.Path)
			if key == "" {
				err := fmt.Errorf("%s is not a tracked repo", ref.Path)
				return nil, err
			}
			add(key)
		default:
			if st.Repos[ref.Key] == nil {
				err := fmt.Errorf("%s is not a tracked repo; give its URL or local path and gitstead tracks it", entry)
				return nil, err
			}
			add(ref.Key)
		}
	}
	return keys, nil
}

// RefKind is what a workspace's repos entry names.
type RefKind int

const (
	RefKey  RefKind = iota // a tracked repo key: host/owner/name
	RefGlob                // a glob over tracked keys
	RefPath                // a local path
	RefURL                 // a clone URL
)

// Ref is a parsed repos entry.
type Ref struct {
	Kind RefKind
	Key  string            // RefKey and RefURL
	Path string            // RefPath: absolute
	ID   *repourl.Identity // RefURL
}

// ParseRef classifies a workspace's repos entry.
func ParseRef(entry string) Ref {
	switch {
	case strings.HasPrefix(entry, "/") || strings.HasPrefix(entry, "~") || strings.HasPrefix(entry, "."):
		p := config.ExpandHome(entry)
		abs, err := filepath.Abs(p)
		if err == nil {
			p = abs
		}
		ref := Ref{Kind: RefPath, Path: filepath.Clean(p)}
		return ref
	case strings.ContainsAny(entry, "*?["):
		ref := Ref{Kind: RefGlob}
		return ref
	case strings.Contains(entry, "://") || strings.Contains(entry, "@") && strings.Contains(entry, ":"):
		id, err := repourl.Parse(entry)
		if err == nil {
			ref := Ref{Kind: RefURL, Key: id.Key(), ID: id}
			return ref
		}
	}
	ref := Ref{Kind: RefKey, Key: strings.TrimSuffix(entry, ".git")}
	return ref
}

// trackedAt returns the key of the tracked repo whose clone is at path.
func trackedAt(st *state.State, path string) string {
	want := realPath(path)
	for key, r := range st.Repos {
		here := r.LocalPath != "" && (r.LocalPath == path || realPath(r.LocalPath) == want)
		if here {
			return key
		}
	}
	return ""
}

func realPath(p string) string {
	r, err := filepath.EvalSymlinks(p)
	if err == nil {
		return r
	}
	clean := filepath.Clean(p)
	return clean
}

// copyDirs names each repo's copy in a replica holding several: by name,
// or by as much of its key as tells it apart from the others.
func copyDirs(keys []string) map[string]string {
	dirs := map[string]string{}
	for depth := 1; len(dirs) < len(keys); depth++ {
		count := map[string]int{}
		for _, key := range keys {
			count[suffix(key, depth)]++
		}
		for _, key := range keys {
			_, done := dirs[key]
			settled := !done && (count[suffix(key, depth)] == 1 || depth >= strings.Count(key, "/")+1)
			if settled {
				dirs[key] = suffix(key, depth)
			}
		}
	}
	return dirs
}

// suffix is the last n segments of a repo key, as a relative path.
func suffix(key string, n int) string {
	parts := strings.Split(key, "/")
	if n > len(parts) {
		n = len(parts)
	}
	joined := filepath.Join(parts[len(parts)-n:]...)
	return joined
}

// exists reports whether something is at path.
func exists(path string) bool {
	_, err := os.Lstat(path)
	found := err == nil
	return found
}
