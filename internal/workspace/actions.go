package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/ctxutil"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/state"
)

func recorded(st *state.State, name string) (*state.WorkspaceState, error) {
	ws := st.Workspaces[name]
	if ws != nil {
		return ws, nil
	}
	err := fmt.Errorf("workspace %s is no longer recorded", name)
	return nil, err
}

func recordedCopy(st *state.State, name, agent, path string) (*state.CopyState, error) {
	c := st.CopyAt(name, agent, path)
	if c != nil {
		return c, nil
	}
	err := fmt.Errorf("%s/%s's copy at %s is no longer recorded", name, agent, path)
	return nil, err
}

// currentSource is where c's repo's clone is now: its repo may have moved
// since the plan was made.
func currentSource(st *state.State, c Copy) string {
	repo := st.Repos[c.Repo]
	if repo != nil && repo.LocalPath != "" {
		return repo.LocalPath
	}
	return c.Source
}

func createWorkspace(spec *Spec) reconcile.RunFunc {
	run := func(_ context.Context, env *reconcile.Env) (reconcile.Outcome, error) {
		created := env.Time()
		ws := &state.WorkspaceState{
			Name: spec.Name, Dir: spec.Dir, Isolation: spec.Isolation, BaseRef: spec.BaseRef,
			Declared: spec.Declared, CreatedAt: created,
		}
		if spec.Folder != "" {
			err := os.MkdirAll(spec.Folder, 0o755)
			if err != nil {
				return reconcile.Outcome{}, err
			}
		}
		switch {
		case spec.Shared():
			for _, r := range spec.Replicas {
				ws.Replicas = append(ws.Replicas, state.ReplicaState{Agent: r.Agent, Path: r.Path})
			}
		case !spec.Declared:
			// A workspace made from flags is wanted as it is recorded, so its
			// copies are recorded before they are made: one that fails, or a
			// run cut short, is left for a later run (ws ensure) to make.
			for _, r := range spec.Replicas {
				rs := state.ReplicaState{Agent: r.Agent, Path: r.Path}
				for _, c := range r.Copies {
					rs.Copies = append(rs.Copies, state.CopyState{Repo: c.Repo, Path: c.Path, Branch: c.Branch, Pending: true})
				}
				ws.Replicas = append(ws.Replicas, rs)
			}
		}
		record := func(st *state.State) error {
			if st.Workspaces[spec.Name] != nil {
				taken := fmt.Errorf("workspace %s was recorded by another run meanwhile", spec.Name)
				return taken
			}
			st.Workspaces[spec.Name] = ws
			return nil
		}
		out := reconcile.Outcome{Record: record}
		return out, nil
	}
	return run
}

func updateWorkspace(spec *Spec) reconcile.RunFunc {
	record := func(st *state.State) error {
		ws, err := recorded(st, spec.Name)
		if err != nil {
			return err
		}
		ws.Dir, ws.BaseRef, ws.Declared = spec.Dir, spec.BaseRef, spec.Declared
		if spec.Shared() {
			// An agent kept keeps its record: its runs and its ports.
			var replicas []state.ReplicaState
			for _, r := range spec.Replicas {
				rs := state.ReplicaState{Agent: r.Agent}
				old := ws.Replica(r.Agent)
				if old != nil {
					rs = *old
				}
				rs.Path = r.Path
				replicas = append(replicas, rs)
			}
			ws.Replicas = replicas
		}
		return nil
	}
	run := func(context.Context, *reconcile.Env) (reconcile.Outcome, error) {
		out := reconcile.Outcome{Record: record}
		return out, nil
	}
	return run
}

// createCopy makes copy c, outside the state lock, and records it; replaces
// is the path of the record it replaces, when the copy was recorded
// elsewhere.
func createCopy(spec *Spec, r Replica, c Copy, replaces string) reconcile.RunFunc {
	run := func(ctx context.Context, env *reconcile.Env) (reconcile.Outcome, error) {
		_, err := recorded(env.State, spec.Name)
		if err != nil {
			return reconcile.Outcome{}, err
		}
		c.Source = currentSource(env.State, c)
		// Held until the copy is recorded: the repo is neither deleted nor
		// moved while a copy of it is made, and whatever does either then
		// finds the copy in state.
		release := func() {}
		if gitops.HasGitDir(c.Source) {
			release, err = gitops.LockRepo(ctx, c.Source, false, env.LockWait)
			if err != nil {
				return reconcile.Outcome{}, err
			}
		}
		cctx, cancel := ctxutil.WithTimeout(ctx, env.CloneTimeout)
		err = CreateCopy(cctx, spec.Isolation, spec.BaseRef, c)
		err = ctxutil.TimedOut(cctx, err, "making the copy", env.CloneTimeout, "sync.clone_timeout")
		cancel()
		// A copy missing only some submodules or ignored files is made: it is
		// recorded, and the failure reported.
		var partly error
		if madeInPart(err) {
			partly, err = err, nil
		}
		if err != nil {
			held := reconcile.Outcome{Release: release}
			return held, err
		}
		cs, err := copyState(ctx, spec.Isolation, c)
		record := recordCopyState(spec.Name, r, cs, replaces)
		out := reconcile.Outcome{Record: record, Release: release}
		if err != nil || len(c.PostCreate) == 0 {
			joined := errors.Join(partly, err)
			return out, joined
		}
		// Hooks run once the copy is recorded: they are told the agent's
		// ports, which its replica's record keeps.
		out.After = func(hookCtx context.Context) (string, error) {
			vars, hookErr := AgentEnv(hookCtx, env.State, env.Update, spec.Settings, spec.Name, r.Agent)
			if hookErr == nil {
				toRun := PostCreateHook(spec.Name, r.Agent, c, vars)
				hookErr = env.Hooks.Run(hookCtx, toRun)
			}
			if hookErr != nil {
				hookErr = fmt.Errorf("made, but %w\n(`gitstead hooks post-create %s %s` runs them again)", hookErr, spec.Name, r.Agent)
				return "", hookErr
			}
			return "ran post_create hooks", nil
		}
		return out, partly
	}
	return run
}

// madeInPart reports whether err, from CreateCopy, leaves a copy made but for
// some of its submodules or of the ignored files it is given.
func madeInPart(err error) bool {
	var submodules *gitops.SubmoduleError
	var carry *gitops.CarryError
	made := errors.As(err, &submodules) || errors.As(err, &carry)
	return made
}

// recordCopy records copy c, found already made.
func recordCopy(spec *Spec, r Replica, c Copy) reconcile.RunFunc {
	run := func(ctx context.Context, _ *reconcile.Env) (reconcile.Outcome, error) {
		cs, err := copyState(ctx, spec.Isolation, c)
		record := recordCopyState(spec.Name, r, cs, "")
		out := reconcile.Outcome{Record: record}
		return out, err
	}
	return run
}

// copyState is what to record of copy c, on disk: its ID and, for a clone,
// the managed git config it wants that isn't set yet, written now.
func copyState(ctx context.Context, isolation string, c Copy) (state.CopyState, error) {
	cs := state.CopyState{Repo: c.Repo, Path: c.Path, Branch: c.Branch}
	id, err := gitops.CopyID(ctx, c.Path)
	if err != nil {
		return cs, err
	}
	cs.CopyID = id
	if isolation == config.IsolationWorktree {
		return cs, nil
	}
	cs.URL = c.URL
	if len(c.Config) == 0 {
		return cs, nil
	}
	have, err := gitops.LocalConfig(ctx, c.Path)
	if err != nil {
		return cs, err
	}
	cs.ManagedConfig, err = reconcile.WriteManagedConfig(ctx, c.Path, c.Config, have)
	if err != nil {
		return cs, err
	}
	return cs, nil
}

func recordCopyState(name string, r Replica, cs state.CopyState, replaces string) func(*state.State) error {
	record := func(st *state.State) error {
		ws, err := recorded(st, name)
		if err != nil {
			return err
		}
		rr := ws.UpsertReplica(r.Agent, r.Path)
		rr.Path = r.Path
		if replaces != "" {
			rr.DropCopy(replaces)
		}
		rr.UpsertCopy(cs)
		return nil
	}
	return record
}

func recordCopyRepo(name, agent, path, repo string) reconcile.RunFunc {
	record := func(st *state.State) error {
		c, err := recordedCopy(st, name, agent, path)
		if err == nil {
			c.Repo = repo
		}
		return err
	}
	run := func(context.Context, *reconcile.Env) (reconcile.Outcome, error) {
		out := reconcile.Outcome{Record: record}
		return out, nil
	}
	return run
}

// moveCopy moves a copy as it is recorded, under the state lock, as a repo's
// move is.
func moveCopy(spec *Spec, r Replica, rec state.CopyState, c Copy) reconcile.RunFunc {
	run := func(ctx context.Context, env *reconcile.Env) (reconcile.Outcome, error) {
		source := currentSource(env.State, c)
		from := Copy{Repo: rec.Repo, Path: rec.Path, Source: source}
		record := func(st *state.State) error {
			_, err := recordedCopy(st, spec.Name, r.Agent, rec.Path)
			if err != nil {
				return err
			}
			err = MoveCopy(ctx, spec.Isolation, from, c.Path)
			if err != nil {
				return err
			}
			err = movedCopy(st, spec.Name, r, rec.Path, c.Path)
			return err
		}
		after := func(context.Context) (string, error) {
			reconcile.RemoveEmptyParents(env, rec.Path)
			return "", nil
		}
		out := reconcile.Outcome{Record: record, After: after}
		return out, nil
	}
	return run
}

func recordCopyMove(name string, r Replica, from, to string) reconcile.RunFunc {
	record := func(st *state.State) error {
		err := movedCopy(st, name, r, from, to)
		return err
	}
	run := func(context.Context, *reconcile.Env) (reconcile.Outcome, error) {
		out := reconcile.Outcome{Record: record}
		return out, nil
	}
	return run
}

func movedCopy(st *state.State, name string, r Replica, from, to string) error {
	c, err := recordedCopy(st, name, r.Agent, from)
	if err != nil {
		return err
	}
	c.Path = to
	replica := st.Workspaces[name].Replica(r.Agent)
	replica.Path = r.Path
	return nil
}

func setCopyURL(name, agent, path, url string) reconcile.RunFunc {
	record := func(st *state.State) error {
		c, err := recordedCopy(st, name, agent, path)
		if err == nil {
			c.URL = url
		}
		return err
	}
	run := func(ctx context.Context, _ *reconcile.Env) (reconcile.Outcome, error) {
		have, err := gitops.Git(ctx, path, "remote", "get-url", "origin")
		if err != nil || have != url {
			err = gitops.SetOriginURL(ctx, path, url)
			if err != nil {
				return reconcile.Outcome{}, err
			}
		}
		out := reconcile.Outcome{Record: record}
		return out, nil
	}
	return run
}

func setCopyConfig(name, agent, path, key, value string, unset, recordOnly bool) reconcile.RunFunc {
	record := func(st *state.State) error {
		c, err := recordedCopy(st, name, agent, path)
		if err == nil {
			reconcile.RecordConfig(&c.ManagedConfig, key, value, unset)
		}
		return err
	}
	run := func(ctx context.Context, _ *reconcile.Env) (reconcile.Outcome, error) {
		if !recordOnly {
			err := reconcile.WriteConfig(ctx, path, key, value, unset)
			if err != nil {
				return reconcile.Outcome{}, err
			}
		}
		out := reconcile.Outcome{Record: record}
		return out, nil
	}
	return run
}

func repointCopy(path, from, to string) reconcile.RunFunc {
	run := func(ctx context.Context, _ *reconcile.Env) (reconcile.Outcome, error) {
		err := gitops.RepointSource(ctx, path, from, to)
		return reconcile.Outcome{}, err
	}
	return run
}

func forgetCopy(name, agent, path string) reconcile.RunFunc {
	record := dropCopy(name, agent, path)
	run := func(context.Context, *reconcile.Env) (reconcile.Outcome, error) {
		out := reconcile.Outcome{Record: record}
		return out, nil
	}
	return run
}

// dropCopy forgets a copy, and its replica once it has none left.
func dropCopy(name, agent string, paths ...string) func(*state.State) error {
	drop := func(st *state.State) error {
		ws, err := recorded(st, name)
		if err != nil {
			return err
		}
		DropCopies(ws, agent, paths...)
		return nil
	}
	return drop
}

// DropCopies forgets the agent's copies at paths, and its replica once it
// has none left.
func DropCopies(ws *state.WorkspaceState, agent string, paths ...string) {
	r := ws.Replica(agent)
	if r == nil {
		return
	}
	for _, p := range paths {
		r.DropCopy(p)
	}
	if len(r.Copies) == 0 && ws.Isolation != config.IsolationShared {
		ws.DropReplica(agent)
	}
}

// removeCopy retires a copy (see Retire), outside the state lock; on any
// failure it stays on disk and in state.
func removeCopy(name, agent, path string) reconcile.RunFunc {
	run := func(ctx context.Context, env *reconcile.Env) (reconcile.Outcome, error) {
		ws, err := recorded(env.State, name)
		if err != nil {
			return reconcile.Outcome{}, err
		}
		spec := recordedSpec(env, ws)
		opts := retireOptions(env)
		paths := []string{path}
		r := Retire(ctx, spec, ws, agent, paths, opts)
		if len(r.Kept) > 0 {
			return reconcile.Outcome{}, r.Kept[0].Err
		}
		retired := map[string]Retired{agent: r}
		out := retiredOutcome(env, name, retired)
		return out, nil
	}
	return run
}

// removeWorkspace retires every copy of workspace name and, once none is
// left, forgets it and deletes the cache its agents shared at cacheDir.
func removeWorkspace(name, cacheDir string) reconcile.RunFunc {
	run := func(ctx context.Context, env *reconcile.Env) (reconcile.Outcome, error) {
		ws, err := recorded(env.State, name)
		if err != nil {
			return reconcile.Outcome{}, err
		}
		spec := recordedSpec(env, ws)
		opts := retireOptions(env)
		retired := map[string]Retired{}
		var errs []error
		for _, rs := range ws.Replicas {
			r := Retire(ctx, spec, ws, rs.Agent, nil, opts)
			retired[rs.Agent] = r
			for _, k := range r.Kept {
				kept := fmt.Errorf("%s kept: %w", k.Label(spec), k.Err)
				errs = append(errs, kept)
			}
		}
		out := retiredOutcome(env, name, retired)
		record := out.Record
		out.Record = func(st *state.State) error {
			recordErr := record(st)
			if recordErr != nil {
				return recordErr
			}
			left := st.Workspaces[name]
			if left != nil && (left.Isolation == config.IsolationShared || len(left.Replicas) == 0) {
				delete(st.Workspaces, name)
			}
			return nil
		}
		if len(errs) == 0 {
			err = RemoveCache(opts.Guard, cacheDir)
			if err != nil {
				errs = append(errs, err)
			}
		}
		joined := errors.Join(errs...)
		return out, joined
	}
	return run
}

// recordedSpec is ws as a plan's action retires it: as recorded, with what
// becomes of each repo's ignored files.
func recordedSpec(env *reconcile.Env, ws *state.WorkspaceState) *Spec {
	spec := FromState(nil, env.State, ws)
	if env.IgnoredFor == nil {
		return spec
	}
	for _, r := range spec.Replicas {
		for i := range r.Copies {
			c := &r.Copies[i]
			c.Ignored = env.IgnoredFor(c.Repo)
		}
	}
	return spec
}

// retireOptions is how a plan's action retires copies. The guard is made
// from state as it is when the action runs: the actions before it may have
// made copies.
func retireOptions(env *reconcile.Env) RetireOptions {
	guard := env.Guard()
	opts := RetireOptions{StateDir: env.StateDir, ArchiveDir: env.ArchiveDir, Timeout: env.CloneTimeout, Guard: guard, Now: env.Time}
	return opts
}

// retiredOutcome records retirements: the copies dropped, their tombstones
// and archives; then tidies the directories and leases they left.
func retiredOutcome(env *reconcile.Env, name string, retired map[string]Retired) reconcile.Outcome {
	var infos []string
	for _, r := range retired {
		for _, a := range r.Archives {
			info := archivedInfo(a)
			infos = append(infos, info)
		}
		for path, ignored := range r.Ignored {
			infos = append(infos, "deleted "+ignored.String()+" in "+path+ignored.Fate())
		}
	}
	slices.Sort(infos)
	record := func(st *state.State) error {
		ws, err := recorded(st, name)
		if err != nil {
			return err
		}
		for agent, r := range retired {
			DropCopies(ws, agent, r.Paths()...)
			st.Bury(r.Tombstones, r.Archives)
		}
		return nil
	}
	after := func(context.Context) (string, error) {
		for agent, r := range retired {
			for _, p := range r.Paths() {
				reconcile.RemoveEmptyParents(env, p)
			}
			gone := true
			ws := env.State.Workspaces[name]
			if ws != nil {
				gone = ws.Replica(agent) == nil
			}
			if gone {
				ForgetRuns(env.StateDir, name, agent)
			}
		}
		return "", nil
	}
	info := strings.Join(infos, "; ")
	out := reconcile.Outcome{Info: info, Record: record, After: after}
	return out
}

// ArchiveName names the archive of a copy's unique work.
func ArchiveName(l Located) string {
	name := l.Workspace + "-" + l.Agent
	if l.Repo != "" {
		slash := strings.LastIndex(l.Repo, "/")
		name += "-" + l.Repo[slash+1:]
	}
	return name
}

func archivedInfo(a state.ArchiveEntry) string {
	saved := a.Work
	if saved == "" {
		saved = "unique work"
	}
	info := saved + " archived to " + a.Path
	return info
}
