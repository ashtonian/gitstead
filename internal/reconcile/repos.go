package reconcile

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/ctxutil"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/hook"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
)

// PlanRepos compares what config wants for each repo with what state
// records and what seen found on disk. overwrite puts gitstead's values back
// over values changed by hand instead of reporting them as drift.
func (pl *Planner) PlanRepos(desired map[string]Repo, st *state.State, seen Seen, overwrite bool) *plan.Plan {
	p := &plan.Plan{}
	renamedOld := map[string]bool{}
	renames := map[string]string{}
	for key, d := range desired {
		old := renamedFrom(d, desired, st)
		if old != "" {
			renames[key], renamedOld[old] = old, true
		}
	}

	var first, rest []plan.Action
	for _, key := range slices.Sorted(maps.Keys(desired)) {
		if renamedOld[key] {
			continue
		}
		d := desired[key]
		applied := st.Repos[key]
		old, ok := renames[key]
		if ok {
			applied = st.Repos[old]
			if applied.ManuallyAdded {
				d.Pinned, d.Path, d.URL, d.UserTags = true, applied.LocalPath, applied.CloneURL, applied.UserTags
				d.Tags = tagUnion(d.Tags, applied.UserTags)
				d.Config = managedConfig(d.URL, d.SSHKey, d.accountConfig, d.Clone)
			}
			first = append(first, plan.Action{
				Kind: KindRename, Target: key, From: old, To: key,
				Note: "same repository (provider ID " + d.ProviderID + ")",
				Run:  renameRepo(old, d),
			})
		}
		if applied == nil {
			rest = append(rest, pl.planNewRepo(p, d, seen)...)
			continue
		}
		rest = append(rest, pl.planTrackedRepo(p, d, applied, renames[key] == "", seen, overwrite)...)
	}
	p.Actions = append(first, rest...)
	return p
}

// renamedFrom returns the tracked key that desired repo d was renamed or
// transferred from: the one entry with d's provider ID on d's host that this
// run's discovery did not find under its own key.
func renamedFrom(d Repo, desired map[string]Repo, st *state.State) string {
	if d.ProviderID == "" || st.Repos[d.Key] != nil {
		return ""
	}
	match := ""
	for key, a := range st.Repos {
		if key == d.Key || a.ProviderID != d.ProviderID || a.Host != d.Host {
			continue
		}
		other, ok := desired[key]
		if ok && other.Found != nil {
			continue
		}
		if match != "" {
			return "" // ambiguous; clone rather than guess
		}
		match = key
	}
	return match
}

func (pl *Planner) planNewRepo(p *plan.Plan, d Repo, seen Seen) []plan.Action {
	c := seen.At(d.Path)
	switch {
	case !c.Exists:
		actions := []plan.Action{{Kind: KindClone, Target: d.Key, From: d.URL, To: d.Path, Run: pl.cloneRepo(d, false)}}
		return actions
	case c.Is(d.Key, ""):
		actions := []plan.Action{{Kind: KindAdopt, Target: d.Key, To: d.Path, Note: "already cloned there", Run: pl.cloneRepo(d, true)}}
		return actions
	default:
		p.Blocked = append(p.Blocked, plan.Blocked{Target: d.Key, Reason: Occupied(d.Path, c)})
		return nil
	}
}

func (pl *Planner) planTrackedRepo(p *plan.Plan, d Repo, a *state.RepoState, sameKey bool, seen Seen, overwrite bool) []plan.Action {
	here := seen.At(a.LocalPath)
	if !here.Exists {
		there := seen.At(d.Path)
		switch {
		case d.Path != a.LocalPath && there.Is(d.Key, a.CopyID):
			actions := []plan.Action{{Kind: KindMove, Target: d.Key, From: a.LocalPath, To: d.Path, Note: "already moved; recording it",
				Run: recordMove(d.Key, a.LocalPath, d.Path)}}
			return actions
		case d.Path != a.LocalPath && there.Exists:
			p.Blocked = append(p.Blocked, plan.Blocked{Target: d.Key, Reason: "gone from " + a.LocalPath + ", and " + Occupied(d.Path, there)})
			return nil
		default:
			actions := []plan.Action{{Kind: KindClone, Target: d.Key, From: d.URL, To: d.Path, Note: "gone from disk; cloning it again",
				Run: pl.cloneRepo(d, false)}}
			return actions
		}
	}
	if here.Err != nil {
		p.Blocked = append(p.Blocked, plan.Blocked{Target: d.Key, Reason: fmt.Sprintf("reading %s: %v", a.LocalPath, here.Err)})
		return nil
	}
	if !here.IsRepo {
		p.Blocked = append(p.Blocked, plan.Blocked{Target: d.Key, Reason: a.LocalPath + " is not a git repository"})
		return nil
	}
	if sameKey {
		p.AddObservation(recordRepo(d, here))
	}

	var actions []plan.Action
	tags := tagUnion(a.Tags)
	if !slices.Equal(tags, d.Tags) || a.DiscoveredBy != d.Rule {
		actions = append(actions, plan.Action{Kind: KindTags, Target: d.Key,
			From: describeTags(tags, a.DiscoveredBy), To: describeTags(d.Tags, d.Rule), Run: retag(d)})
	}
	actions = append(actions, planURL(p, d, a, here, overwrite)...)
	actions = append(actions, PlanConfig(p, KindConfig, d.Key, d.Config, a.ManagedConfig, here.Config, overwrite, false,
		func(k, v string, unset, recordOnly bool) plan.RunFunc {
			run := setConfig(d.Key, a.LocalPath, k, v, unset, recordOnly)
			return run
		})...)
	if !d.Pinned && d.Path != a.LocalPath {
		there := seen.At(d.Path)
		if there.Exists {
			p.Blocked = append(p.Blocked, plan.Blocked{Target: d.Key, Reason: "cannot move from " + a.LocalPath + ": " + Occupied(d.Path, there)})
		} else {
			actions = append(actions, plan.Action{Kind: KindMove, Target: d.Key, From: a.LocalPath, To: d.Path, Disruptive: true,
				Run: pl.moveRepo(d.Key, a.LocalPath, d.Path)})
		}
	}
	return actions
}

func planURL(p *plan.Plan, d Repo, a *state.RepoState, here Copy, overwrite bool) []plan.Action {
	want, recorded, have := d.URL, a.CloneURL, here.Origin
	set := func(from, note string) []plan.Action {
		actions := []plan.Action{{Kind: KindURL, Target: d.Key, From: from, To: want, Note: note, Run: setURL(d.Key, a.LocalPath, want)}}
		return actions
	}
	switch {
	case have == want && recorded == want:
		return nil
	case have == want:
		actions := set(recorded, "already set; recording it")
		return actions
	case have == recorded:
		actions := set(recorded, "")
		return actions
	case overwrite:
		actions := set(repourl.Redact(have), "changed by hand; restoring")
		return actions
	default:
		// An origin set by hand may embed a token: it is shown redacted.
		p.Drift = append(p.Drift, plan.Drift{Target: d.Key, What: "origin URL", Recorded: recorded, Found: repourl.Redact(OrUnset(have)), Wanted: want})
		return nil
	}
}

// ConfigSetter builds the action that applies one managed config change to a
// copy and records it.
type ConfigSetter func(key, value string, unset, recordOnly bool) plan.RunFunc

// PlanConfig plans one copy's managed git config: want is what config asks
// for, recorded what gitstead set, have what is set now. A key set by hand is
// taken over when it already holds the wanted value, reported as drift when
// it doesn't, and dropped from management when config stops wanting it. The
// actions are serial when serial is set.
func PlanConfig(p *plan.Plan, kind plan.Kind, target string, want, recorded, have map[string]string, overwrite, serial bool, set ConfigSetter) []plan.Action {
	keys := map[string]bool{}
	for k := range want {
		keys[k] = true
	}
	for k := range recorded {
		keys[k] = true
	}
	var actions []plan.Action
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		w, wantOK := want[k]
		rec, recOK := recorded[k]
		h, haveOK := have[k]
		act := func(from, to string, unset, recordOnly bool, note string) {
			actions = append(actions, plan.Action{Kind: kind, Target: target, Field: k, From: from, To: to, Note: note,
				Run: set(k, to, unset, recordOnly), Serial: serial})
		}
		switch {
		case wantOK && haveOK && h == w:
			if !recOK || rec != w {
				act(h, w, false, true, "already set; now managed")
			}
		case wantOK && ((!recOK && !haveOK) || (recOK && haveOK && h == rec)):
			act(OrUnset(h), w, false, false, "")
		case wantOK && overwrite:
			act(OrUnset(h), w, false, false, "changed by hand; restoring")
		case wantOK:
			p.Drift = append(p.Drift, plan.Drift{Target: target, What: k, Recorded: OrUnset(rec), Found: OrUnset(h), Wanted: w})
		case haveOK && h == rec:
			act(rec, "", true, false, "no longer configured")
		default:
			act(OrUnset(h), "", true, true, "changed by hand; no longer managed")
		}
	}
	return actions
}

func describeTags(tags []string, rule string) string {
	s := "[" + strings.Join(tags, " ") + "]"
	if rule != "" {
		s += " rule " + rule
	}
	return s
}

// OrUnset shows an empty value as "(unset)".
func OrUnset(v string) string {
	if v == "" {
		return "(unset)"
	}
	return v
}

// Occupied says what at path stands in the way.
func Occupied(path string, c Copy) string {
	switch {
	case c.Err != nil:
		why := fmt.Sprintf("%s can't be read: %v", path, c.Err)
		return why
	case !c.IsRepo:
		why := path + " is already taken by something that isn't a git repository"
		return why
	case c.Origin != "":
		why := path + " already holds a clone of " + repourl.Redact(c.Origin)
		return why
	default:
		why := path + " already holds another repository"
		return why
	}
}

// recordRepo stores what this run observed of a tracked repo: that it is on
// disk, its copy ID (created if missing), its provider ID and whether the
// provider has archived it. A repo moved meanwhile is left to the run that
// moved it.
func recordRepo(d Repo, here Copy) plan.Observation {
	record := func(ctx context.Context) func(*state.State) {
		copyID := here.CopyID
		if copyID == "" {
			id, err := gitops.CopyID(ctx, here.Path)
			if err == nil {
				copyID = id
			}
		}
		change := func(st *state.State) {
			a := st.Repos[d.Key]
			if a == nil || a.LocalPath != here.Path {
				return
			}
			a.Cloned = true
			if d.ProviderID != "" {
				a.ProviderID = d.ProviderID
			}
			if copyID != "" {
				a.CopyID = copyID
			}
			if d.Found != nil {
				a.IsArchived = d.Found.IsArchived
			}
		}
		return change
	}
	return record
}

// cloneRepo clones d to its path, or with adopt takes the clone already
// there, then writes its managed git config, runs a new clone's post_clone
// hooks and records it. The clone runs outside the state lock, within
// the clone timeout; one that fails removes what it left behind, so a
// half-made clone is never adopted later. A clone whose submodules couldn't
// all be checked out, or whose hooks failed, is whole otherwise: it is
// recorded, and the failure reported.
func (pl *Planner) cloneRepo(d Repo, adopt bool) plan.RunFunc {
	run := func(ctx context.Context) (plan.Outcome, error) {
		var partly error
		if !adopt {
			err := pl.cloneInto(ctx, d)
			submodules := (*gitops.SubmoduleError)(nil)
			if errors.As(err, &submodules) {
				partly, err = err, nil
			}
			if err != nil {
				outcome := plan.Outcome{Record: func(st *state.State) error {
					a := st.Repos[d.Key]
					if a != nil {
						a.Cloned, a.Status = false, "missing"
					}
					return nil
				}}
				return outcome, err
			}
		}
		octx, cancel := ctxutil.WithTimeout(ctx, pl.timeouts.Inspect)
		c := ObserveCopy(octx, d.Path)
		cancel()
		if !c.IsRepo || c.Err != nil {
			err := fmt.Errorf("%s is not a readable git repository", d.Path)
			return plan.Outcome{}, err
		}
		if c.Origin != d.URL {
			err := gitops.SetOriginURL(ctx, d.Path, d.URL)
			if err != nil {
				return plan.Outcome{}, err
			}
		}
		managed, err := WriteManagedConfig(ctx, d.Path, d.Config, c.Config)
		if err != nil {
			return plan.Outcome{}, err
		}
		copyID, err := gitops.CopyID(ctx, d.Path)
		if err != nil {
			return plan.Outcome{}, err
		}
		var info string
		if !adopt && len(d.PostClone) > 0 {
			info = "ran post_clone hooks"
			err = pl.hooks.Run(ctx, PostCloneHook(d.Key, d.Path, d.PostClone))
			if err != nil {
				partly = errors.Join(partly, fmt.Errorf("cloned, but %w\n(`gitstead hooks post-clone %s` runs them again)", err, d.Key))
			}
		}

		outcome := plan.Outcome{Info: info, Record: func(st *state.State) error {
			a := st.Repos[d.Key]
			if a == nil {
				a = &state.RepoState{ManuallyAdded: d.Pinned}
				st.Repos[d.Key] = a
			}
			a.Host, a.Owner, a.Name, a.FullName = d.Host, d.Owner, d.Name, d.FullName
			a.CloneURL, a.LocalPath, a.CopyID, a.ManagedConfig = d.URL, d.Path, copyID, managed
			a.Tags, a.UserTags, a.DiscoveredBy = d.Tags, d.UserTags, d.Rule
			a.Cloned, a.Status = true, "clean"
			if d.ProviderID != "" {
				a.ProviderID = d.ProviderID
			}
			if d.Found != nil {
				a.IsArchived = d.Found.IsArchived
			}
			return nil
		}}
		return outcome, partly
	}
	return run
}

func (pl *Planner) cloneInto(ctx context.Context, d Repo) error {
	sshKey := d.SSHKey
	if repourl.IsHTTP(d.URL) {
		sshKey = ""
	}
	ctx, cancel := ctxutil.WithTimeout(ctx, pl.timeouts.Clone)
	defer cancel()
	err := ctxutil.TimedOut(ctx, gitops.Clone(ctx, d.URL, d.Path, CloneOptions(sshKey, d.Clone)), "clone", pl.timeouts.Clone, "sync.clone_timeout")
	return err
}

// PostCloneHook is the post_clone hook of the clone of repo key at path.
func PostCloneHook(key, path string, commands []string) hook.Hook {
	postClone := hook.Hook{Event: hook.PostClone, Commands: commands, Dir: path, Name: key, Env: hook.Env{Repo: key, Source: path}}
	return postClone
}

// CloneOptions is how gitstead clones a repo with clone config c, fetching
// with sshKey ("" for ssh's own choice), and shapes each checkout of it.
func CloneOptions(sshKey string, c config.CloneConfig) gitops.CloneOptions {
	cloneOptions := gitops.CloneOptions{
		SSHKey: sshKey,
		Filter: c.Filter,
		Depth:  c.Depth,
		Shape:  gitops.Shape{Sparse: c.Sparse, Submodules: c.Submodules, SkipLFS: c.SkipLFS()},
	}
	return cloneOptions
}

// IgnoredRules is how a repo's ignored files are carried and kept, as config c
// has it.
func IgnoredRules(c config.IgnoredConfig) gitops.IgnoredRules {
	rules := gitops.IgnoredRules{Carry: c.Carry, Keep: c.Keep, KeepMaxBytes: int64(c.KeepMaxMB) << 20}
	return rules
}

// WriteManagedConfig sets each wanted key that isn't set, and returns what it
// manages. A key already set to the wanted value is managed too; one set to
// something else was set by hand and is left for the next plan to report.
func WriteManagedConfig(ctx context.Context, path string, want, have map[string]string) (map[string]string, error) {
	managed := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(want)) {
		v := want[k]
		cur, set := have[k]
		switch {
		case set && cur == v:
		case set:
			continue
		default:
			err := gitops.SetLocalConfig(ctx, path, k, v)
			if err != nil {
				return managed, err
			}
		}
		managed[k] = v
	}
	if len(managed) == 0 {
		return nil, nil
	}
	return managed, nil
}

func renameRepo(old string, d Repo) plan.RunFunc {
	run := func(context.Context) (plan.Outcome, error) {
		outcome := plan.Outcome{Record: func(st *state.State) error {
			a := st.Repos[old]
			if a == nil {
				err := fmt.Errorf("%s is no longer tracked", old)
				return err
			}
			if st.Repos[d.Key] != nil {
				err := fmt.Errorf("%s is already tracked", d.Key)
				return err
			}
			a.Host, a.Owner, a.Name, a.FullName, a.ProviderID = d.Host, d.Owner, d.Name, d.FullName, d.ProviderID
			st.RenameRepo(old, d.Key)
			return nil
		}}
		return outcome, nil
	}
	return run
}

func retag(d Repo) plan.RunFunc {
	run := func(context.Context) (plan.Outcome, error) {
		outcome := plan.Outcome{Record: func(st *state.State) error {
			a, err := trackedRepo(st, d.Key)
			if err != nil {
				return err
			}
			a.Tags, a.DiscoveredBy = d.Tags, d.Rule
			return nil
		}}
		return outcome, nil
	}
	return run
}

// setURL sets the origin URL of the copy at path, where the repo key was
// when the plan was made.
func setURL(key, path, url string) plan.RunFunc {
	run := func(ctx context.Context) (plan.Outcome, error) {
		have, err := gitops.Git(ctx, path, "remote", "get-url", "origin")
		if err != nil || have != url {
			err = gitops.SetOriginURL(ctx, path, url)
			if err != nil {
				return plan.Outcome{}, err
			}
		}
		outcome := plan.Outcome{Record: func(st *state.State) error {
			a, err := trackedRepo(st, key)
			if err == nil {
				a.CloneURL = url
			}
			return err
		}}
		return outcome, nil
	}
	return run
}

// setConfig sets or unsets one managed git config key of the copy at path,
// where the repo key was when the plan was made.
func setConfig(key, path, name, value string, unset, recordOnly bool) plan.RunFunc {
	run := func(ctx context.Context) (plan.Outcome, error) {
		if !recordOnly {
			err := WriteConfig(ctx, path, name, value, unset)
			if err != nil {
				return plan.Outcome{}, err
			}
		}
		outcome := plan.Outcome{Record: func(st *state.State) error {
			a, err := trackedRepo(st, key)
			if err == nil {
				RecordConfig(&a.ManagedConfig, name, value, unset)
			}
			return err
		}}
		return outcome, nil
	}
	return run
}

func trackedRepo(st *state.State, key string) (*state.RepoState, error) {
	a := st.Repos[key]
	if a != nil {
		return a, nil
	}
	err := fmt.Errorf("%s is no longer tracked", key)
	return nil, err
}

// WriteConfig sets or unsets one git config key in the copy at path.
func WriteConfig(ctx context.Context, path, name, value string, unset bool) error {
	if unset {
		err := gitops.UnsetLocalConfig(ctx, path, name)
		return err
	}
	err := gitops.SetLocalConfig(ctx, path, name, value)
	return err
}

// RecordConfig records a managed key's new value, or that it is no longer
// managed.
func RecordConfig(managed *map[string]string, name, value string, unset bool) {
	if unset {
		delete(*managed, name)
		if len(*managed) == 0 {
			*managed = nil
		}
		return
	}
	if *managed == nil {
		*managed = map[string]string{}
	}
	(*managed)[name] = value
}

// moveRepo renames the repo's directory to its desired path, then reconnects
// the copies made from it: its linked worktrees, and the clones fetching from
// or borrowing objects from it. It refuses a move across filesystems, which
// would be a copy. It holds the repo's lock throughout, so no copy is begun
// from the old path meanwhile and every copy made is in state. The rename is
// made as the move is recorded, under the state lock, so no other run sees
// the repo missing from the path state records; so is the tidying of the
// parent directories it emptied, so no other move or clone of this run has a
// directory removed from under it.
func (pl *Planner) moveRepo(key, from, to string) plan.RunFunc {
	run := func(ctx context.Context) (plan.Outcome, error) {
		release, err := gitops.LockRepo(ctx, from, true, pl.timeouts.LockWait)
		if err != nil {
			return plan.Outcome{}, err
		}
		var copies []string
		var unsynced error
		outcome := plan.Outcome{
			Release: release,
			Record: func(st *state.State) error {
				err := pathutil.MkdirAll(filepath.Dir(to), 0o755)
				if err != nil {
					return err
				}
				err = pathutil.RenameNoReplace(from, to)
				if err != nil {
					switch {
					case errors.Is(err, fs.ErrExist):
						err = fmt.Errorf("cannot move to %s: it already exists", to)
						return err
					case errors.Is(err, syscall.EXDEV):
						err = fmt.Errorf("%s and %s are on different filesystems; move it yourself and run gitstead apply to record it", from, to)
						return err
					}
					return err
				}
				// The repo is at to now, synced or not, so that is recorded;
				// a failed sync is reported once it is.
				unsynced = errors.Join(pathutil.SyncDir(filepath.Dir(to)), pathutil.SyncDir(filepath.Dir(from)))
				recordMoved(st, key, to)
				copies = copiesOf(st, key, to)
				pathutil.RemoveEmptyParents(from, pl.keepDirs)
				return nil
			},
			After: func(ctx context.Context) (string, error) {
				err := reconnectCopies(ctx, copies, from, to)
				if unsynced != nil {
					err = errors.Join(fmt.Errorf("moved, but a crash could still undo it: %w", unsynced), err)
				}
				return "", err
			},
		}
		return outcome, nil
	}
	return run
}

// copiesOf lists the workspace copies made from repo key, which is now at
// to. It reads st under the state lock, as a record does: repo actions run
// at once, so one mustn't read the shared state while another saves it.
func copiesOf(st *state.State, key, to string) []string {
	var out []string
	for _, ws := range st.Workspaces {
		for _, r := range ws.Replicas {
			for _, c := range r.Copies {
				if c.Repo == key && c.Path != to && !c.Pending {
					out = append(out, c.Path)
				}
			}
		}
	}
	return out
}

// reconnectCopies points what was made from the repo at from to its new path
// to: its linked worktrees, and the workspace clones at copies that fetch
// from it or borrow its objects.
func reconnectCopies(ctx context.Context, copies []string, from, to string) error {
	var errs []error
	err := gitops.WorktreeRepair(ctx, to)
	if err != nil {
		errs = append(errs, fmt.Errorf("reconnecting its worktrees failed (run `git worktree repair` in %s): %w", to, err))
	}
	for _, path := range copies {
		err = gitops.RepointSource(ctx, path, from, to)
		if err != nil {
			errs = append(errs, fmt.Errorf("reconnecting %s: %w", path, err))
		}
	}
	if len(errs) > 0 {
		err = fmt.Errorf("moved, but: %w", errors.Join(errs...))
		return err
	}
	return nil
}

func recordMove(key, from, to string) plan.RunFunc {
	run := func(context.Context) (plan.Outcome, error) {
		var copies []string
		outcome := plan.Outcome{
			Record: func(st *state.State) error {
				recordMoved(st, key, to)
				copies = copiesOf(st, key, to)
				return nil
			},
			After: func(ctx context.Context) (string, error) {
				err := reconnectCopies(ctx, copies, from, to)
				return "", err
			},
		}
		return outcome, nil
	}
	return run
}

func recordMoved(st *state.State, key, to string) {
	a := st.Repos[key]
	if a != nil {
		a.LocalPath = to
	}
}
