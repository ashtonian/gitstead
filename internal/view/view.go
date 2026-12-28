// Package view builds `gitstead top`'s picture of everything gitstead manages:
// each repo's working tree, and each workspace copy with its agent's state
// and terminal activity. Collect reads it, live and without the network, and
// Repos the repos alone, for `gitstead status --live`; Render lays it out.
package view

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ashtonian/gitstead/internal/activity"
	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// Snapshot is everything at one moment.
type Snapshot struct {
	Taken  time.Time `json:"taken"`
	Copies []CopyRow `json:"copies"`
	Repos  []RepoRow `json:"repos"`
}

// RepoRow is a tracked repo's working tree, and what the last run found.
type RepoRow struct {
	Key        string    `json:"key"`
	Path       string    `json:"path"`
	State      string    `json:"state"` // clean, dirty, conflict, missing, error
	Branch     string    `json:"branch,omitempty"`
	Upstream   string    `json:"upstream,omitempty"`
	Ahead      int       `json:"ahead"`
	Behind     int       `json:"behind"`
	LastFetch  time.Time `json:"last_fetch,omitzero"`
	LastBackup time.Time `json:"last_backup,omitzero"`
	// Problem is the last run's fetch or backup error.
	Problem string `json:"problem,omitempty"`
}

// Attention reports whether the repo needs a look: neither clean nor
// empty, ahead or behind, or with an error.
func (r RepoRow) Attention() bool {
	settled := r.State == "clean" || r.State == "empty"
	needsLook := !settled || r.Ahead > 0 || r.Behind > 0 || r.Problem != ""
	return needsLook
}

// CopyRow is a workspace copy, its agent, and its working tree.
type CopyRow struct {
	Workspace string `json:"workspace"`
	Agent     string `json:"agent,omitempty"`
	Label     string `json:"label"`
	Path      string `json:"path"`
	Repo      string `json:"repo,omitempty"`
	// AgentState is the agent's lifecycle state; Activity what its terminal
	// shows: when its pane last printed (tmux), or the agent's state (Muxy).
	AgentState string `json:"agent_state"`
	// Waiting is when the running agent began waiting for you, and
	// WaitingFor what for; zero when it isn't.
	Waiting    time.Time     `json:"waiting,omitzero"`
	WaitingFor string        `json:"waiting_for,omitempty"`
	Activity   string        `json:"activity,omitempty"`
	Idle       time.Duration `json:"idle,omitempty"`
	Branch     string        `json:"branch,omitempty"`
	State      string        `json:"state"`
	Compare    string        `json:"compare,omitempty"`
	Ahead      int           `json:"ahead"`
	Behind     int           `json:"behind"`
	LastBackup time.Time     `json:"last_backup,omitzero"`
	// PR is the copy's pull or merge request, and Request what its forge
	// last said of it.
	PR      string               `json:"pr,omitempty"`
	Request *state.RequestStatus `json:"request,omitempty"`
	// Issues are what a person should look at; Notes how the copy differs
	// from one just set up and brought up to date (workspace.CopyHealth).
	Issues []string `json:"issues,omitempty"`
	Notes  []string `json:"notes,omitempty"`
}

// Options shape a collection.
type Options struct {
	// Repos selects the repos shown; nil shows all.
	Repos       func(key string, r *state.RepoState) bool
	Concurrency int
	Now         func() time.Time
	// Activity reads agents' terminal activity, such as an activity.Tracker's Read,
	// which a refreshing view keeps between looks; nil uses a new Tracker.
	Activity func(ctx context.Context, holders []agents.Holder) map[string]activity.Activity
}

// Collect reads the snapshot: every copy of every workspace and every
// selected repo, inspected at once up to opts.Concurrency.
func Collect(ctx context.Context, cfg *config.Config, st *state.State, opts Options) Snapshot {
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	snap := Snapshot{Taken: now()}

	type copyJob struct {
		spec *workspace.Spec
		loc  workspace.Located
	}
	var jobs []copyJob
	var holders []agents.Holder
	held := map[string][]agents.Holder{} // workspace/agent -> its runs
	for _, name := range slices.Sorted(maps.Keys(st.Workspaces)) {
		ws := st.Workspaces[name]
		spec := workspace.FromState(cfg, st, ws)
		if spec.Shared() {
			// Every agent works in the one folder: a row each, for their
			// states and activity.
			for _, r := range spec.Replicas {
				jobs = append(jobs, copyJob{spec, workspace.Located{Workspace: name, Agent: r.Agent, Copy: workspace.Copy{Path: r.Path}}})
			}
		} else {
			for _, t := range spec.Copies() {
				jobs = append(jobs, copyJob{spec, t})
			}
		}
		for i := range ws.Replicas {
			r := &ws.Replicas[i]
			// A subagent's claim has no terminal of its own to read.
			for _, run := range workspace.RunningRuns(st.Dir(), name, r) {
				held[name+"/"+r.Agent] = append(held[name+"/"+r.Agent], run.Holder)
				holders = append(holders, run.Holder)
			}
		}
	}
	read := opts.Activity
	if read == nil {
		tracker := activity.NewTracker()
		read = tracker.Read
	}
	var acts map[string]activity.Activity
	if len(holders) > 0 {
		acts = read(ctx, holders)
	}

	snap.Copies = make([]CopyRow, len(jobs))
	keys := shownRepos(st, opts)
	snap.Repos = make([]RepoRow, len(keys))

	g, gctx := errgroup.WithContext(ctx)
	limit := gitops.ScanConcurrency(opts.Concurrency)
	g.SetLimit(limit)
	for i, j := range jobs {
		g.Go(func() error {
			snap.Copies[i] = copyRow(gctx, st, j.spec, j.loc, held, acts)
			return nil
		})
	}
	for i, key := range keys {
		g.Go(func() error {
			snap.Repos[i] = repoRow(gctx, key, st.Repos[key])
			return nil
		})
	}
	_ = g.Wait()
	return snap
}

// Repos reads every selected repo, inspected at once up to opts.Concurrency.
func Repos(ctx context.Context, st *state.State, opts Options) []RepoRow {
	keys := shownRepos(st, opts)
	rows := make([]RepoRow, len(keys))
	g, gctx := errgroup.WithContext(ctx)
	limit := gitops.ScanConcurrency(opts.Concurrency)
	g.SetLimit(limit)
	for i, key := range keys {
		g.Go(func() error {
			rows[i] = repoRow(gctx, key, st.Repos[key])
			return nil
		})
	}
	_ = g.Wait()
	return rows
}

// shownRepos are the keys of the cloned repos opts selects, sorted.
func shownRepos(st *state.State, opts Options) []string {
	keys := slices.Sorted(maps.Keys(st.Repos))
	keys = slices.DeleteFunc(keys, func(k string) bool {
		hidden := !st.Repos[k].Cloned || opts.Repos != nil && !opts.Repos(k, st.Repos[k])
		return hidden
	})
	return keys
}

func copyRow(ctx context.Context, st *state.State, spec *workspace.Spec, l workspace.Located, held map[string][]agents.Holder, acts map[string]activity.Activity) CopyRow {
	hs := workspace.Health(ctx, spec, []workspace.Located{l})
	h := hs[0]
	row := CopyRow{
		Workspace: spec.Name, Agent: l.Agent, Label: l.Label(spec), Path: l.Path, Repo: l.Repo,
		Branch: h.Branch, State: h.State(), Ahead: h.Ahead, Behind: h.Behind, Issues: h.Issues, Notes: h.Notes,
	}
	runs := held[spec.Name+"/"+l.Agent]
	ws := st.Workspaces[spec.Name]
	row.Activity, row.Idle = runsActivity(runs, acts)
	r := ws.Replica(l.Agent)
	if r == nil {
		return row
	}
	row.AgentState = workspace.AgentState(st.Dir(), spec.Name, r)
	if row.AgentState == workspace.AgentRunning {
		row.Waiting, row.WaitingFor = earliestWait(r, runs)
	}
	c := r.CopyAt(l.Path)
	if c != nil {
		row.LastBackup, row.PR, row.Request = c.LastBackup, c.PR, c.Request
	}
	return row
}

// earliestWait is when the first of runs, recorded in r, began waiting for
// you and what for, naming its profile when several runs share r.
func earliestWait(r *state.ReplicaState, runs []agents.Holder) (time.Time, string) {
	var since time.Time
	var what string
	for _, h := range runs {
		run := r.RunAt(h.PID, h.Started)
		at, said, ok := workspace.WaitingFor(run)
		if !ok || !since.IsZero() && !at.Before(since) {
			continue
		}
		since, what = at, said
		if len(runs) > 1 && h.Profile != "" && said != "" {
			what = h.Profile + ": " + said
		}
	}
	return since, what
}

// runsActivity is what the terminals of runs show, each named by its
// profile when there are several, and the longest any has been idle: the
// one likeliest to be waiting for you.
func runsActivity(runs []agents.Holder, acts map[string]activity.Activity) (string, time.Duration) {
	var texts []string
	var idle time.Duration
	for _, h := range runs {
		a := acts[activity.Key(h)]
		idle = max(idle, a.Idle)
		text := a.Text
		if len(runs) > 1 && h.Profile != "" && text != "" {
			text = h.Profile + ": " + text
		}
		if text != "" {
			texts = append(texts, text)
		}
	}
	shown := strings.Join(texts, " · ")
	return shown, idle
}

func repoRow(ctx context.Context, key string, r *state.RepoState) RepoRow {
	row := RepoRow{Key: key, Path: r.LocalPath, LastFetch: r.LastFetch, LastBackup: r.LastBackup}
	switch {
	case r.LastFetchError != "":
		row.Problem = "fetch: " + firstLine(r.LastFetchError)
	case r.LastBackupError != "":
		row.Problem = "backup: " + firstLine(r.LastBackupError)
	case r.LastMirrorError != "":
		row.Problem = "mirror: " + firstLine(r.LastMirrorError)
	}
	if !gitops.HasGitDir(r.LocalPath) {
		row.State = "missing"
		return row
	}
	rs, err := gitops.GetStatus(ctx, r.LocalPath)
	if err != nil {
		row.State = "error"
		return row
	}
	row.State, row.Branch = rs.StatusString(), rs.CurrentBranch
	row.Upstream, row.Ahead, row.Behind = rs.Upstream, rs.Ahead, rs.Behind
	return row
}

func firstLine(s string) string {
	trimmed := strings.TrimSpace(s)
	line, _, _ := strings.Cut(trimmed, "\n")
	return line
}
