package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/ashtonian/gitstead/internal/claims"
	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/syncrun"
)

func (c *SyncCmd) Run(ctx context.Context, rt *Runtime) error {
	rt.verifyMuxyProjects = true
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	opts := syncrun.Options{
		Selection:   reconcile.Selection{Repos: c.Repos, Tag: c.Tag, Set: c.Set},
		Force:       c.Force,
		NoDiscovery: c.NoDiscover,
		NoBackup:    c.NoBackup,
		NoFetch:     c.NoFetch,
		NoMaintain:  c.NoMaintain,
		ScheduleLog: rt.Getenv(scheduler.LogEnv),
	}
	report := syncReporter{RetireReporter: claimReporter{rt}, rt: rt, auto: cfg.Reconcile.Auto}
	done, err := rt.syncs(ctx, cfg, st).Run(ctx, opts, report)
	if err != nil {
		return err
	}
	if done.AlreadyRunning {
		if !rt.Quiet {
			fmt.Fprintln(rt.Err, "Another sync is running, skipping.")
		}
		err = rt.finish(map[string]string{"skipped": "another sync is running"}, nil)
		return err
	}

	if !rt.Quiet {
		printSynced(rt.Out, done)
	}
	for _, f := range done.Failures {
		fmt.Fprintf(rt.Err, "  %s: %v%s\n", f.Target, f.Err, streakNote(st, f.Tracked))
	}
	doc := newSyncJSON(done, rt.changes)
	err = rt.finish(doc, outcomeOf(done.Errors(), done.Attempted(), "sync operations failed"))
	return err
}

// syncReporter prints what a sync does while it works.
type syncReporter struct {
	claims.RetireReporter
	rt *Runtime
	// auto is reconcile.auto: what it doesn't allow is listed as pending.
	auto string
}

func (r syncReporter) Discovering() {
	if !r.rt.Quiet {
		fmt.Fprintln(r.rt.Out, "Discovering repos (auto-discover enabled)...")
	}
}

func (r syncReporter) Applied(applied converge.Applied) {
	reportApplied(r.rt, applied, plan.AutoFilter(r.auto))
}

// printSynced prints a sync's summary line.
func printSynced(out io.Writer, done syncrun.Report) {
	n := done.Counts
	fmt.Fprintf(out, "Synced: %d fetched, %d skipped (recent), %d skipped (locked), %d failed, %d backed up",
		n.Fetched, n.SkippedRecent, n.SkippedLocked, len(done.Failures), n.BackedUp)
	if n.Updated > 0 {
		fmt.Fprintf(out, ", %d fast-forwarded", n.Updated)
	}
	if n.Mirrored > 0 {
		fmt.Fprintf(out, ", %d mirrored", n.Mirrored)
	}
	if n.TempPackBytes > 0 {
		fmt.Fprintf(out, ", %s of temporary packs removed", human.Bytes(n.TempPackBytes))
	}
	if done.Archives != nil && len(done.Archives.Deleted) > 0 {
		fmt.Fprintf(out, ", %d archives pruned (%s)", len(done.Archives.Deleted), human.Bytes(done.Archives.Bytes))
	}
	if len(done.RetiredReplicas) > 0 {
		replicas := human.Plural(len(done.RetiredReplicas), "idle replica", "idle replicas")
		fmt.Fprintf(out, ", %d %s retired (%s)", len(done.RetiredReplicas), replicas, strings.Join(done.RetiredReplicas, ", "))
	}
	fmt.Fprintln(out)
}

// syncJSON is what sync --json prints.
type syncJSON struct {
	Changes       changesJSON  `json:"changes"`
	Stale         *staleJSON   `json:"stale,omitempty"`
	Copies        []copyJSON   `json:"copies"`
	Mirrors       []mirrorJSON `json:"mirrors,omitempty"`
	Fetched       int          `json:"fetched"`
	Updated       int          `json:"updated"`
	SkippedRecent int          `json:"skipped_recent"`
	SkippedLocked int          `json:"skipped_locked"`
	BackedUp      int          `json:"backed_up"`
	Mirrored      int          `json:"mirrored"`
	// Maintained counts the copies git's maintenance ran in;
	// TempPackBytes is what removing their old temporary packs freed.
	Maintained    int   `json:"maintained"`
	TempPackBytes int64 `json:"temp_pack_bytes"`
	// Archives is what archive retention deleted; nil when it is off.
	Archives *archivePrune `json:"archives,omitempty"`
	// RetiredReplicas are the replicas made past their workspaces' agents
	// that this run retired, vacant for shrink_after: workspace/agent.
	RetiredReplicas []string `json:"retired_replicas,omitempty"`
	// Requests are the requests of workspace copies whose state this run read.
	Requests []requestJSON `json:"requests,omitempty"`
	Failures []targetError `json:"failures,omitempty"`
}

// requestJSON is what reading one copy's request gave.
type requestJSON struct {
	Copy    string               `json:"copy"`
	PR      string               `json:"pr"`
	Request *state.RequestStatus `json:"request,omitempty"`
	Error   string               `json:"error,omitempty"`
}

// newSyncJSON is done with the changes it made, as they were noted.
func newSyncJSON(done syncrun.Report, changes changesJSON) syncJSON {
	n := done.Counts
	doc := syncJSON{
		Changes: changes, Copies: copiesJSON(done.Copies), Mirrors: mirrorsJSON(done.Mirrors),
		Fetched: n.Fetched, Updated: n.Updated, SkippedRecent: n.SkippedRecent, SkippedLocked: n.SkippedLocked,
		BackedUp: n.BackedUp, Mirrored: n.Mirrored, Maintained: n.Maintained, TempPackBytes: n.TempPackBytes,
		RetiredReplicas: done.RetiredReplicas,
	}
	if done.Stale.Judged {
		judged := newStaleJSON(done.Stale)
		doc.Stale = &judged
	}
	if done.Archives != nil {
		pruned := newArchivePrune(*done.Archives)
		doc.Archives = &pruned
	}
	for _, r := range done.Requests {
		entry := requestJSON{Copy: r.Label, PR: r.URL}
		if r.Err != nil {
			entry.Error = r.Err.Error()
		} else {
			status := r.Status
			entry.Request = &status
		}
		doc.Requests = append(doc.Requests, entry)
	}
	for _, f := range done.Failures {
		doc.Failures = append(doc.Failures, targetError{f.Target, f.Err.Error()})
	}
	return doc
}

// streakNote says, for a failure's line, that tracked repo key has failed
// more runs than this one; "" when it hasn't, or key is "".
func streakNote(st *state.State, key string) string {
	repo := st.Repos[key]
	if repo == nil || repo.FailedRuns < 2 {
		return ""
	}
	since := repo.FailingSince.Local().Format("2006-01-02 15:04")
	note := fmt.Sprintf(" (failed %d runs in a row, since %s)", repo.FailedRuns, since)
	return note
}
