package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/ashtonian/gitstead/internal/converge"
	"github.com/ashtonian/gitstead/internal/copies"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/mirror"
	"github.com/ashtonian/gitstead/internal/plan"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// changesJSON is what the plans a command applied did: each change made,
// failed or skipped, what was changed by hand and left alone, and what
// config asks for that wasn't done.
type changesJSON struct {
	Changes []changeJSON   `json:"changes"`
	Drift   []plan.Drift   `json:"drift,omitempty"`
	Blocked []plan.Blocked `json:"blocked,omitempty"`
	// Errors are failures outside any plan, such as a path adopt couldn't
	// read.
	Errors []targetError `json:"errors,omitempty"`
}

// changeJSON is one change: the action as plan --json prints it, and how it
// went.
type changeJSON struct {
	plan.Action
	OK      bool   `json:"ok"`
	Skipped bool   `json:"skipped,omitempty"`
	Info    string `json:"info,omitempty"`
	Error   string `json:"error,omitempty"`
}

// noteChanges keeps what applying a plan did for --json.
func (rt *Runtime) noteChanges(applied converge.Applied) {
	if rt.changes.Changes == nil {
		rt.changes.Changes = []changeJSON{}
	}
	for _, r := range applied.Results {
		ch := changeJSON{Action: r.Action, OK: r.Err == nil, Info: r.Info}
		switch {
		case errors.Is(r.Err, plan.ErrSkipped):
			ch.Skipped = true
		case r.Err != nil:
			ch.Error = r.Err.Error()
		}
		rt.changes.Changes = append(rt.changes.Changes, ch)
	}
	rt.changes.Drift = append(rt.changes.Drift, applied.Plan.Drift...)
	rt.changes.Blocked = append(rt.changes.Blocked, applied.Plan.Blocked...)
}

// noteError keeps a failure outside any plan for --json.
func (rt *Runtime) noteError(target string, err error) {
	rt.changes.Errors = append(rt.changes.Errors, targetError{target, err.Error()})
}

// finishChanges ends a command that applies plans: under --json it prints
// what they did, then returns err.
func (rt *Runtime) finishChanges(err error) error {
	if rt.changes.Changes == nil {
		rt.changes.Changes = []changeJSON{}
	}
	err = rt.finish(rt.changes, err)
	return err
}

// copyJSON is what a run did to one tracked repo or workspace copy: its
// backup, fetch (or refresh from its repo's clone) and offsite push.
type copyJSON struct {
	Repo      string `json:"repo,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Path      string `json:"path"`
	OK        bool   `json:"ok"`
	// Backup is "clean", "saved" or "unchanged"; "" when it wasn't backed up.
	Backup      string `json:"backup,omitempty"`
	BackupID    string `json:"backup_id,omitempty"`
	BackupError string `json:"backup_error,omitempty"`
	// Submodules maps each submodule backed up with it to its backup's ID.
	Submodules map[string]string `json:"submodules,omitempty"`
	LeftOut    []string          `json:"left_out,omitempty"` // untracked files too big to back up
	Fetched    bool              `json:"fetched,omitempty"`
	FetchError string            `json:"fetch_error,omitempty"`
	// Updated: sync.update fast-forwarded it; UpdateSkipped says why it
	// didn't, for one that was behind.
	Updated       bool   `json:"updated,omitempty"`
	UpdateSkipped string `json:"update_skipped,omitempty"`
	UpdateError   string `json:"update_error,omitempty"`
	// Offsite is what the push did: refs written or deleted; nil when it
	// didn't run.
	Offsite      []string `json:"offsite,omitempty"`
	OffsiteError string   `json:"offsite_error,omitempty"`
	// OffsiteSubmodules is, by path, what each submodule's push did.
	OffsiteSubmodules map[string][]string `json:"offsite_submodules,omitempty"`
	// TempPacks are the temporary packs upkeep removed, TempPackBytes
	// their size; Maintained reports that git's maintenance ran, and
	// MaintainSkipped why upkeep left the copy alone.
	TempPacks       []string `json:"temp_packs,omitempty"`
	TempPackBytes   int64    `json:"temp_pack_bytes,omitempty"`
	Maintained      bool     `json:"maintained,omitempty"`
	MaintainSkipped string   `json:"maintain_skipped,omitempty"`
	MaintainError   string   `json:"maintain_error,omitempty"`
}

func copiesJSON(outcomes []copies.Outcome) []copyJSON {
	out := make([]copyJSON, 0, len(outcomes))
	for _, o := range outcomes {
		c := copyJSON{
			Repo: o.Repo, Workspace: o.Workspace, Agent: o.Agent, Path: o.Path,
			OK: len(o.Failures()) == 0, BackupError: human.ErrText(o.BackupErr),
			Fetched: o.Fetched, FetchError: human.ErrText(o.FetchErr), OffsiteError: human.ErrText(o.OffsiteErr),
			Updated: o.Updated, UpdateSkipped: o.UpdateSkipped, UpdateError: human.ErrText(o.UpdateErr),
			TempPacks: o.Upkeep.Removed, TempPackBytes: o.Upkeep.Bytes, Maintained: o.Upkeep.Maintained,
			MaintainSkipped: o.UpkeepSkipped, MaintainError: human.ErrText(o.UpkeepErr),
		}
		if o.Backup != nil {
			c.Backup, c.BackupID = o.Backup.Outcome.String(), o.Backup.ID
			for path, sub := range o.Backup.Submodules {
				if c.Submodules == nil {
					c.Submodules = map[string]string{}
				}
				c.Submodules[path] = sub.ID
			}
			for _, s := range o.Backup.Skipped {
				c.LeftOut = append(c.LeftOut, s.Path)
			}
		}
		if o.Offsite != nil || len(o.OffsitePlan.Push) > 0 {
			c.Offsite = append([]string{}, o.OffsitePlan.Push...)
		}
		for path, sub := range o.OffsiteSubs {
			if len(sub.Plan.Push) > 0 {
				if c.OffsiteSubmodules == nil {
					c.OffsiteSubmodules = map[string][]string{}
				}
				c.OffsiteSubmodules[path] = sub.Plan.Push
			}
		}
		out = append(out, c)
	}
	return out
}

// remoteRefsJSON are the offsite refs on a working copy's backup remote, and
// on each of its submodules'.
type remoteRefsJSON struct {
	Remote     string                    `json:"remote"`
	Refs       []string                  `json:"refs,omitempty"`
	Submodules map[string]remoteRefsJSON `json:"submodules,omitempty"`
}

func offsiteRefsJSON(refs copies.OffsiteRefs) remoteRefsJSON {
	doc := remoteRefsJSON{Remote: refs.Remote, Refs: refs.Refs}
	for path, sub := range refs.Submodules {
		if doc.Submodules == nil {
			doc.Submodules = map[string]remoteRefsJSON{}
		}
		doc.Submodules[path] = offsiteRefsJSON(sub)
	}
	return doc
}

// mirrorJSON is what a run did to one repo's mirror.
type mirrorJSON struct {
	Repo    string `json:"repo"`
	Path    string `json:"path"`
	OK      bool   `json:"ok"`
	Created bool   `json:"created,omitempty"`
	Error   string `json:"error,omitempty"`
}

func mirrorsJSON(outcomes []mirror.Outcome) []mirrorJSON {
	out := make([]mirrorJSON, 0, len(outcomes))
	for _, o := range outcomes {
		out = append(out, mirrorJSON{Repo: o.Repo, Path: o.Path, OK: o.Err == nil, Created: o.Created, Error: human.ErrText(o.Err)})
	}
	return out
}

// backupJSON is one backup: what it holds and the commands that restore it,
// run in the copy.
type backupJSON struct {
	ID       string   `json:"id"`
	CopyID   string   `json:"copy_id,omitempty"`
	Ref      string   `json:"ref,omitempty"`
	Commit   string   `json:"commit,omitempty"`
	PatchDir string   `json:"patch_dir,omitempty"`
	Branch   string   `json:"branch,omitempty"`
	LeftOut  []string `json:"left_out,omitempty"`
	// Submodules are the submodules' backups restored with it, by path.
	Submodules map[string]gitops.SubmoduleBackup `json:"submodules,omitempty"`
	Restore    []string                          `json:"restore"`
}

func backupInfoJSON(b gitops.BackupInfo) backupJSON {
	j := backupJSON{ID: b.ID, CopyID: b.CopyID, Ref: b.Ref, Commit: b.Commit, PatchDir: b.PatchDir, Submodules: b.Submodules, Restore: b.RestoreCommands()}
	if b.Meta != nil {
		j.Branch = b.Meta.Branch
		for _, s := range b.Meta.Skipped {
			j.LeftOut = append(j.LeftOut, s.Path)
		}
	}
	return j
}

// restoreJSON is what restoring a backup did: printed its steps, restored it
// into a scratch directory, or applied it.
type restoreJSON struct {
	Target  string     `json:"target"`
	Path    string     `json:"path"`
	Backup  backupJSON `json:"backup"`
	Into    string     `json:"into,omitempty"`
	Applied bool       `json:"applied,omitempty"`
	Error   string     `json:"error,omitempty"`
}

// restoredJSON is the document of a restore that had a backup to restore.
func restoredJSON(r copies.Restored) restoreJSON {
	doc := restoreJSON{Target: r.Name, Path: r.Path, Backup: backupInfoJSON(*r.Backup), Into: r.Into, Applied: r.Applied, Error: human.ErrText(r.Err)}
	return doc
}

// retiredJSON is what retiring copies did: the copies removed, those kept
// and why, and the archives of their unique work.
type retiredJSON struct {
	Removed  []copyRefJSON        `json:"removed"`
	Kept     []targetError        `json:"kept,omitempty"`
	Archives []state.ArchiveEntry `json:"archives,omitempty"`
}

// copyRefJSON names a workspace copy.
type copyRefJSON struct {
	Copy string `json:"copy"`
	Path string `json:"path"`
	// Ignored are the ignored files that go with it, when it has some.
	Ignored *gitops.IgnoredFiles `json:"ignored,omitempty"`
}

func (d *retiredJSON) add(spec *workspace.Spec, r workspace.Retired) {
	if d.Removed == nil {
		d.Removed = []copyRefJSON{}
	}
	for _, l := range r.Removed {
		ref := copyRefJSON{Copy: l.Label(spec), Path: l.Path}
		found, held := r.Ignored[l.Path]
		if held {
			ref.Ignored = &found
		}
		d.Removed = append(d.Removed, ref)
	}
	for _, k := range r.Kept {
		d.Kept = append(d.Kept, targetError{k.Label(spec), k.Err.Error()})
	}
	d.Archives = append(d.Archives, r.Archives...)
}

// opJSON is what an operation did to one workspace copy.
type opJSON struct {
	Workspace string `json:"workspace"`
	Agent     string `json:"agent,omitempty"`
	Repo      string `json:"repo,omitempty"`
	Path      string `json:"path"`
	OK        bool   `json:"ok"`
	Skipped   bool   `json:"skipped,omitempty"`
	Output    string `json:"output,omitempty"`
	Error     string `json:"error,omitempty"`
}

func opsJSON(results []workspace.OpResult) []opJSON {
	out := make([]opJSON, 0, len(results))
	for _, r := range results {
		o := opJSON{Workspace: r.Workspace, Agent: r.Agent, Repo: r.Repo, Path: r.Path, OK: r.Err == nil, Skipped: r.Skipped, Output: r.Output}
		if r.Err != nil {
			o.Error = r.Err.Error()
		}
		out = append(out, o)
	}
	return out
}

// finish ends a command: under --json it prints doc first, then returns
// err either way, which sets the exit code.
func (rt *Runtime) finish(doc any, err error) error {
	if rt.JSON {
		eerr := rt.Emit(doc)
		if eerr != nil {
			return eerr
		}
	}
	return err
}

// captured runs a command as a step of another: under --json its document
// is returned rather than printed, so the outer command prints one of them
// all.
func (rt *Runtime) captured(ctx context.Context, run func(context.Context, *Runtime) error) (json.RawMessage, error) {
	if !rt.JSON {
		err := run(ctx, rt)
		return nil, err
	}
	var buf bytes.Buffer
	rt.ownSession() // made first, so what the step loads is the outer command's too
	step := *rt
	step.Doc, step.changes = &buf, changesJSON{}
	err := run(ctx, &step)
	document := json.RawMessage(bytes.TrimSpace(buf.Bytes()))
	return document, err
}

// errNeedsYes is what a command that asks before it changes anything
// returns under --json without --yes: there is no one to ask.
func errNeedsYes(what string) error {
	err := fmt.Errorf("%s asks first; with --json, pass --yes", what)
	return err
}

// targetError is a failure outside any plan, by what it was about.
type targetError struct {
	Target string `json:"target"`
	Error  string `json:"error"`
}

// errorJSON is the document --json prints for a command that failed before
// it printed its result, or a command line that didn't parse.
type errorJSON struct {
	Error    string `json:"error"`
	ExitCode int    `json:"exit_code"`
}

// Conclude ends a run and returns its exit code. Under --json it makes sure
// stdout holds exactly one document: the command's, or, for one that failed
// before printing it, the error.
func Conclude(rt *Runtime, err error) int {
	code := ExitCode(err)
	if rt.JSON && !rt.emitted {
		var doc any = struct{}{}
		if err != nil {
			doc = errorJSON{Error: err.Error(), ExitCode: code}
		}
		_ = rt.Emit(doc)
	}
	return code
}

// WantsJSON reports whether args, which didn't parse, asked for --json: then
// the parse error is the one document on stdout.
func WantsJSON(args []string) bool {
	for _, a := range args {
		switch a {
		case "--":
			return false
		case "--json", "--json=true":
			return true
		}
	}
	return false
}

// HelpDocument writes the document --json prints for --help: help, the text
// printed for people on stderr.
func HelpDocument(w io.Writer, help string) {
	rt := &Runtime{JSON: true, Doc: w}
	_ = rt.Emit(struct {
		Help string `json:"help"`
	}{help})
}

// UsageError writes the document --json prints for a command line that
// didn't parse.
func UsageError(w io.Writer, err error) {
	rt := &Runtime{JSON: true, Doc: w}
	_ = rt.Emit(errorJSON{Error: err.Error(), ExitCode: ExitCode(err)})
}
