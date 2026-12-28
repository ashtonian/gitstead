package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	agents "github.com/ashtonian/gitstead/internal/agent"
	"github.com/ashtonian/gitstead/internal/ctxutil"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/state"
)

// RetireOptions shape a retirement.
type RetireOptions struct {
	StateDir   string // where agents' leases are
	ArchiveDir string
	// Stop ends a running agent's run first, waiting up to StopTimeout for
	// it to end and then as long again for what it started to leave the
	// replica; without it, a running agent's copies are kept.
	Stop        bool
	StopTimeout time.Duration
	// Discard deletes unique work instead of archiving it.
	Discard bool
	// Timeout bounds archiving and removing each copy; 0 means none.
	Timeout time.Duration
	// Leased says the caller holds the agent's lease already -- a claim
	// reclaiming the replica keeps it until the replica is made again -- so
	// Retire takes none.
	Leased bool
	// Guard refuses a copy whose folder is, or holds, one gitstead keeps
	// (see pathutil.NewGuard): it is kept, with nothing archived.
	Guard pathutil.Guard
	// Now dates the retirement and names its archives. Required.
	Now func() time.Time
}

// Retired is what retiring copies did, and what to record of it.
type Retired struct {
	Removed    []Located
	Kept       []KeptCopy
	Tombstones []state.Tombstone
	Archives   []state.ArchiveEntry
	// Ignored holds, by path, the ignored files of each removed copy that had
	// some: deleted with it, but for those its archive keeps.
	Ignored map[string]gitops.IgnoredFiles
}

// KeptCopy is a copy a retirement left, and why.
type KeptCopy struct {
	Located
	Err error
}

// Paths lists the paths of the removed copies.
func (r Retired) Paths() []string {
	var out []string
	for _, l := range r.Removed {
		out = append(out, l.Path)
	}
	return out
}

// Retire retires the agent's copies in a workspace: those at paths, or all
// of them. It holds the agent's lease throughout, or its caller does
// (opts.Leased), so no run starts meanwhile -- a running agent is stopped
// first with opts.Stop, else its copies are kept -- and then, for each
// copy, inspects it afresh, archives and verifies its unique work
// (submodules' and LFS objects included), and deletes it. It returns a
// tombstone for each copy removed and the catalog entry of each archive,
// for the caller to record with the copies dropped. A copy that can't be
// inspected, archived or deleted is kept, and so is every copy of a replica
// that a process is working in (gitops.ErrOccupied).
func Retire(ctx context.Context, spec *Spec, ws *state.WorkspaceState, agent string, paths []string, opts RetireOptions) Retired {
	var out Retired
	var targets []Located
	for _, l := range spec.Copies() {
		if l.Agent == agent && (paths == nil || slices.Contains(paths, l.Path)) {
			targets = append(targets, l)
		}
	}
	if len(targets) == 0 {
		return out
	}
	lease, stopped, err := takeLease(ctx, opts, spec.Name, agent)
	if err != nil {
		for _, l := range targets {
			out.Kept = append(out.Kept, KeptCopy{l, err})
		}
		return out
	}
	defer lease.Release()

	// The replica's own folder is checked as well as each copy: in a
	// workspace of several repos an agent works in the folder holding them.
	replica := ws.Replica(agent)
	if replica != nil {
		var wait time.Duration
		if stopped {
			wait = opts.StopTimeout
		}
		err = checkEmptied(ctx, replica.Path, wait)
		if err != nil {
			err = fmt.Errorf("keeping %s: %w", replica.Path, err)
			for _, l := range targets {
				out.Kept = append(out.Kept, KeptCopy{l, err})
			}
			return out
		}
	}

	now := opts.Now()
	for _, l := range targets {
		rctx, cancel := ctxutil.WithTimeout(ctx, opts.Timeout)
		how := Removal{ArchiveDir: opts.ArchiveDir, Name: ArchiveName(l), Discard: opts.Discard, Guard: opts.Guard, Now: opts.Now}
		ignored, err := InspectIgnored(rctx, l.Copy)
		if opts.Discard {
			// Nothing is kept, so nothing need be known of them to go on.
			err = nil
			ignored.Keep, ignored.Over = nil, nil
		}
		var archived string
		if err == nil {
			archived, err = RemoveCopy(rctx, spec.Isolation, l.Copy, how)
		}
		err = ctxutil.TimedOut(rctx, err, "archiving and removing "+l.Path, opts.Timeout, "sync.clone_timeout")
		cancel()
		if err != nil {
			out.Kept = append(out.Kept, KeptCopy{l, err})
			continue
		}
		out.Removed = append(out.Removed, l)
		if ignored.Files > 0 {
			if out.Ignored == nil {
				out.Ignored = map[string]gitops.IgnoredFiles{}
			}
			out.Ignored[l.Path] = ignored
		}
		tomb := state.Tombstone{Workspace: spec.Name, Agent: agent, Repo: l.Repo, Path: l.Path, Branch: l.Branch, Retired: now}
		r := ws.Replica(agent)
		if r != nil {
			c := r.CopyAt(l.Path)
			if c != nil {
				tomb.CopyID, tomb.PR = c.CopyID, c.PR
			}
		}
		if archived != "" {
			entry := archiveEntry(l, archived, tomb.CopyID, now)
			tomb.Archive = entry.ID
			out.Archives = append(out.Archives, entry)
		}
		out.Tombstones = append(out.Tombstones, tomb)
	}
	return out
}

// Occupied returns an error wrapping gitops.ErrOccupied, naming them, while
// processes are working in agent's replica of ws: what a retirement of it
// would be refused for.
func Occupied(ctx context.Context, ws *state.WorkspaceState, agent string) error {
	replica := ws.Replica(agent)
	if replica == nil {
		return nil
	}
	err := gitops.CheckUnoccupied(ctx, replica.Path)
	return err
}

// checkEmptied returns an error wrapping gitops.ErrOccupied while processes
// are working in dir, a replica's folder, waiting up to wait for them to
// go: a run that was just stopped takes a moment to take what it started
// with it.
func checkEmptied(ctx context.Context, dir string, wait time.Duration) error {
	const poll = 250 * time.Millisecond
	uncancelled := context.WithoutCancel(ctx)
	limit, stop := context.WithTimeout(uncancelled, wait)
	defer stop()
	for {
		err := gitops.CheckUnoccupied(ctx, dir)
		if err == nil || limit.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(poll):
		}
	}
}

// archiveEntry is the catalog entry of the archive of copy l at path, made
// at about now.
func archiveEntry(l Located, path, copyID string, now time.Time) state.ArchiveEntry {
	entry := state.ArchiveEntry{Path: path, Repo: l.Repo, Workspace: l.Workspace, Agent: l.Agent,
		Source: l.Path, Branch: l.Branch, CopyID: copyID, Created: now}
	meta, id, err := gitops.ReadArchive(path)
	if err != nil {
		return entry
	}
	entry.ID, entry.Work, entry.Created = id, meta.Work, meta.Created
	if meta.Branch != "" {
		entry.Branch = meta.Branch
	}
	return entry
}

// takeLease takes the agent's replica whole for a retirement, stopping its
// runs first when opts allow, and reports whether it stopped any.
func takeLease(ctx context.Context, opts RetireOptions, workspace, agent string) (*agents.Lease, bool, error) {
	if opts.StateDir == "" || opts.Leased {
		return nil, false, nil
	}
	path := agents.LeasePath(opts.StateDir, workspace, agent)
	holder := agents.Holder{PID: os.Getpid(), Command: "gitstead retire", Started: opts.Now()}
	lease, err := agents.Acquire(path, holder)
	if !errors.Is(err, agents.ErrRunning) {
		return lease, false, err
	}
	if !opts.Stop {
		err = fmt.Errorf("%s/%s is running; stop it first (gitstead ws stop %s %s), or retire with --stop", workspace, agent, workspace, agent)
		return nil, false, err
	}
	ended, err := agents.StopAll(ctx, path, opts.StopTimeout, false)
	if err != nil {
		return nil, false, err
	}
	if !ended {
		err = fmt.Errorf("%s/%s is still running after %s; gitstead ws stop --kill ends it", workspace, agent, opts.StopTimeout)
		return nil, false, err
	}
	lease, err = agents.Acquire(path, holder)
	return lease, true, err
}
