package copies

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/reconcile"
	"github.com/ashtonian/gitstead/internal/repourl"
	"github.com/ashtonian/gitstead/internal/state"
	"github.com/ashtonian/gitstead/internal/workspace"
)

// offsiteSpec is how one copy goes offsite, and each of its checked-out
// submodules as a working copy of its own. A copy's ID completes it when its
// job runs.
type offsiteSpec struct {
	policy     config.RemoteSyncConfig
	machine    string
	id         repourl.Identity // fills in a remote URL template
	sshKey     string
	archiveDir string
	last       gitops.OffsiteRecord
	// lastSubs is what earlier pushes left of each submodule, by path.
	lastSubs map[string]gitops.OffsiteRecord
	dryRun   bool
	// patchDir is where a dry run, which backs nothing up, finds the latest
	// patch backups to plan from.
	patchDir string
}

// offsiteFor is the offsite spec for a copy under policy, or nil when there
// is nothing to push and nothing earlier runs left to clean up.
func (s *Service) offsiteFor(policy config.RemoteSyncConfig, machine string, id repourl.Identity, sshKey string, last state.OffsiteStatus) *offsiteSpec {
	spec := &offsiteSpec{policy: policy, machine: machine, id: id, sshKey: sshKey, archiveDir: s.cfg.Backup.ArchiveDir,
		last: offsiteRecord(last), lastSubs: map[string]gitops.OffsiteRecord{}}
	leftovers := !spec.last.Empty()
	for path, sub := range last.OffsiteSubmodules {
		spec.lastSubs[path] = offsiteRecord(sub)
		leftovers = leftovers || !spec.lastSubs[path].Empty()
	}
	if policy.WIP == "off" && policy.Unpushed == "off" && !leftovers {
		return nil
	}
	return spec
}

// resolve fills in the namespace, branch and bundle of the copy with copyID,
// a copy of repo id.
func (s offsiteSpec) resolve(id repourl.Identity, copyID string) (gitops.Offsite, error) {
	ns, err := config.OffsiteNamespace(s.policy.Namespace, s.machine, copyID)
	if err != nil {
		return gitops.Offsite{}, err
	}
	remote, err := config.OffsiteRemote(s.policy.Remote, id)
	if err != nil {
		return gitops.Offsite{}, err
	}
	off := gitops.Offsite{
		Remote: remote, Namespace: ns, WIP: s.policy.WIP, Unpushed: s.policy.Unpushed, Keep: s.policy.Keep,
		Branch: "refs/heads/gitstead/wip/" + s.machine + "/" + copyID,
		Bundle: filepath.Join(config.ExpandHome(s.archiveDir), "unpushed", copyID+".bundle"),
		SSHKey: s.sshKey,
	}
	return off, nil
}

// OffsitePush is what taking one working copy offsite did: the record it
// left (nil when it didn't run) and its plan, or the plan alone on a dry run.
type OffsitePush struct {
	Record *gitops.OffsiteRecord
	Plan   gitops.OffsitePlan
	Err    error
}

// run pushes the working copy at path offsite under off, or plans it on a
// dry run.
func (s offsiteSpec) run(ctx context.Context, path string, latest *gitops.Latest, off gitops.Offsite, last gitops.OffsiteRecord) OffsitePush {
	if s.dryRun {
		planned, err := gitops.PlanOffsite(ctx, path, latest, off, last)
		push := OffsitePush{Plan: planned, Err: err}
		return push
	}
	rec, planned, err := gitops.PushOffsite(ctx, path, latest, off, last)
	push := OffsitePush{Record: &rec, Plan: planned, Err: err}
	return push
}

// pushOffsite pushes the copy offsite, or plans it on a dry run, and then
// each of its checked-out submodules, to its own remote. The WIP state comes
// from this run's backup; without one it is unknown and the WIP refs are left
// as they are, except on a dry run, which plans from the latest backup there
// is.
func (o *Outcome) pushOffsite(ctx context.Context, j job) {
	spec := j.offsite
	var latest *gitops.Latest
	var dryBackup *gitops.BackupInfo
	copyID := ""
	switch {
	case o.Backup != nil && o.BackupErr == nil:
		latest, copyID = &gitops.Latest{Snapshot: o.Backup.Snapshot, BackupID: o.Backup.ID}, o.Backup.CopyID
	case spec.dryRun:
		b, err := gitops.FindBackup(ctx, j.Path, spec.patchDir, "latest")
		if err == nil {
			latest, dryBackup = &gitops.Latest{Snapshot: b.Snapshot(), BackupID: b.ID}, &b
		}
	}
	if copyID == "" {
		var err error
		copyID, err = gitops.CopyID(ctx, j.Path)
		if err != nil {
			o.OffsiteErr = err
			return
		}
	}
	off, err := spec.resolve(spec.id, copyID)
	if err != nil {
		o.OffsiteErr = err
		return
	}
	top := spec.run(ctx, j.Path, latest, off, spec.last)
	o.Offsite, o.OffsitePlan, o.OffsiteErr = top.Record, top.Plan, top.Err
	o.pushSubmodulesOffsite(ctx, j, latest != nil, dryBackup)
}

// pushSubmodulesOffsite takes each checked-out submodule of the copy offsite
// as a working copy of its own: its uncommitted work, from the backup of it
// that went with the copy's, and its unpushed commits, to its own remote --
// remote_sync.remote named in it, or the template filled in with its origin
// -- under its own copy's namespace. known says whether the copy's WIP state
// is known (see pushOffsite); dryBackup is the backup a dry run plans from.
func (o *Outcome) pushSubmodulesOffsite(ctx context.Context, j job, known bool, dryBackup *gitops.BackupInfo) {
	spec := j.offsite
	paths, err := gitops.Submodules(ctx, j.Path)
	if err != nil {
		o.OffsiteErr = errors.Join(o.OffsiteErr, fmt.Errorf("listing submodules: %w", err))
		return
	}
	o.OffsiteSubs = map[string]OffsitePush{}
	for _, path := range paths {
		subPath := filepath.Join(j.Path, path)
		var latest *gitops.Latest
		copyID := ""
		switch {
		case dryBackup != nil:
			sub, ok, subErr := dryBackup.Submodule(ctx, j.Path, path)
			switch {
			case subErr != nil:
			case ok:
				latest = &gitops.Latest{Snapshot: sub.Snapshot(), BackupID: sub.ID}
			default:
				latest = &gitops.Latest{}
			}
		case known:
			latest = &gitops.Latest{}
			r := o.Backup.Submodules[path]
			if r != nil {
				latest, copyID = &gitops.Latest{Snapshot: r.Snapshot, BackupID: r.ID}, r.CopyID
			}
		}
		push := o.pushSubmoduleOffsite(ctx, spec, subPath, copyID, latest, spec.lastSubs[path])
		if push.Err != nil {
			o.OffsiteErr = errors.Join(o.OffsiteErr, fmt.Errorf("submodule %s: %w", path, push.Err))
		}
		o.OffsiteSubs[path] = push
	}
}

func (o *Outcome) pushSubmoduleOffsite(ctx context.Context, spec *offsiteSpec, subPath, copyID string, latest *gitops.Latest, last gitops.OffsiteRecord) OffsitePush {
	if copyID == "" {
		var err error
		copyID, err = gitops.CopyID(ctx, subPath)
		if err != nil {
			push := OffsitePush{Err: err}
			return push
		}
	}
	var id repourl.Identity
	parsed, err := gitops.ParseRemoteURL(ctx, subPath)
	if err == nil {
		id = *parsed
	} else if config.IsRemoteURL(spec.policy.Remote) {
		push := OffsitePush{Err: fmt.Errorf("remote_sync.remote is a URL template, which its origin can't fill in: %w", err)}
		return push
	}
	off, err := spec.resolve(id, copyID)
	if err != nil {
		push := OffsitePush{Err: err}
		return push
	}
	push := spec.run(ctx, subPath, latest, off, last)
	return push
}

// recordOffsite stores what the offsite push left: the copy's record, and
// each submodule's. A submodule that couldn't be pushed keeps its record; one
// gone from the copy is dropped, with what was pushed of it left where it is.
func (o Outcome) recordOffsite(s *state.OffsiteStatus) {
	if o.Offsite == nil {
		return
	}
	setOffsite(s, *o.Offsite, o.OffsiteErr, o.at)
	if o.OffsiteSubs == nil {
		return
	}
	subs := map[string]state.OffsiteStatus{}
	for path, push := range o.OffsiteSubs {
		sub := s.OffsiteSubmodules[path]
		if push.Record != nil {
			setOffsite(&sub, *push.Record, push.Err, o.at)
		} else {
			sub.LastOffsiteError = human.ErrText(push.Err)
		}
		if !offsiteRecord(sub).Empty() || sub.LastOffsiteError != "" {
			subs[path] = sub
		}
	}
	s.OffsiteSubmodules = nil
	if len(subs) > 0 {
		s.OffsiteSubmodules = subs
	}
}

func setOffsite(s *state.OffsiteStatus, r gitops.OffsiteRecord, err error, at time.Time) {
	s.OffsiteRemote, s.OffsiteNamespace = r.Remote, r.Namespace
	s.OffsiteWIP, s.OffsiteBranch, s.OffsiteHeads, s.OffsiteBundled = r.WIP, r.Branch, r.Heads, r.Bundled
	s.LastOffsite, s.LastOffsiteError = at, human.ErrText(err)
}

func offsiteRecord(s state.OffsiteStatus) gitops.OffsiteRecord {
	record := gitops.OffsiteRecord{
		Remote: s.OffsiteRemote, Namespace: s.OffsiteNamespace,
		WIP: s.OffsiteWIP, Branch: s.OffsiteBranch, Heads: s.OffsiteHeads, Bundled: s.OffsiteBundled,
	}
	return record
}

// WentOffsite reports whether the copy's push, or that of one of its
// submodules, changed anything or would.
func (o Outcome) WentOffsite() bool {
	if !o.OffsitePlan.Empty() {
		return true
	}
	for _, sub := range o.OffsiteSubs {
		if !sub.Plan.Empty() {
			return true
		}
	}
	return false
}

// offsiteWanted reports whether remote_sync is enabled anywhere: at the top,
// for an account, by an override or for a workspace.
func offsiteWanted(cfg *config.Config) bool {
	if cfg.RemoteSync.Enabled {
		return true
	}
	for _, a := range cfg.Accounts {
		if a.RemoteSync != nil && a.RemoteSync.Enabled != nil && *a.RemoteSync.Enabled {
			return true
		}
	}
	for _, o := range cfg.Overrides {
		if o.RemoteSync != nil && o.RemoteSync.Enabled != nil && *o.RemoteSync.Enabled {
			return true
		}
	}
	for _, w := range cfg.Workspaces {
		if w.RemoteSync != nil && w.RemoteSync.Enabled != nil && *w.RemoteSync.Enabled {
			return true
		}
	}
	return false
}

// Machine returns this machine's name in offsite refs, choosing it the first
// time: the host name, plus a random suffix so two machines that share a host
// name never share refs.
func (s *Service) Machine(ctx context.Context) (string, error) {
	if s.st.Machine != "" {
		return s.st.Machine, nil
	}
	host, _ := os.Hostname()
	suffix := make([]byte, 3)
	_, err := rand.Read(suffix)
	if err != nil {
		return "", err
	}
	name := machineSlug(host) + "-" + hex.EncodeToString(suffix)
	err = s.update(ctx, func(st *state.State) error {
		if st.Machine == "" {
			st.Machine = name
		}
		return nil
	})
	return s.st.Machine, err
}

var notSlug = regexp.MustCompile(`[^a-z0-9]+`)

// machineSlug turns a host name into a ref-safe word: "Ash's MacBook-Pro.local"
// becomes "ash-s-macbook-pro".
func machineSlug(host string) string {
	host, _, _ = strings.Cut(strings.ToLower(host), ".")
	slug := strings.Trim(notSlug.ReplaceAllString(host, "-"), "-")
	if len(slug) > 24 {
		slug = strings.TrimRight(slug[:24], "-")
	}
	if slug == "" {
		return "machine"
	}
	return slug
}

// identityOf is a tracked repo's identity, for a remote URL template.
func identityOf(r *state.RepoState) repourl.Identity {
	if r == nil {
		return repourl.Identity{}
	}
	id := repourl.Identity{Host: r.Host, Owner: r.Owner, Name: r.Name, FullName: r.FullName}
	return id
}

// addCopyJobs appends build's job for each workspace copy the selection
// covers -- copies of selected repos, or every copy when nothing is selected
// -- skipping a working copy jobs already has: a copy adopted from a tracked
// repo's directory is that repo, and two jobs on one copy at once would race
// on its refs. build returns nil to leave a copy out.
func (s *Service) addCopyJobs(jobs []job, sel reconcile.Selection, pass func(string, *state.RepoState) bool, build func(ws *state.WorkspaceState, agent string, c state.CopyState) *job) []job {
	queued := make(map[string]bool, len(jobs))
	for _, j := range jobs {
		queued[j.Path] = true
	}
	all := sel.Empty()
	for _, name := range slices.Sorted(maps.Keys(s.st.Workspaces)) {
		ws := s.st.Workspaces[name]
		for _, r := range ws.Replicas {
			for _, c := range r.Copies {
				repo := s.st.Repos[c.Repo]
				if !all && (repo == nil || !pass(c.Repo, repo)) {
					continue
				}
				if queued[c.Path] || !gitops.HasGitDir(c.Path) {
					continue
				}
				j := build(ws, r.Agent, c)
				if j != nil {
					queued[c.Path] = true
					jobs = append(jobs, *j)
				}
			}
		}
	}
	return jobs
}

// remoteSyncFor is remote_sync for a workspace copy: its repo's, then its
// workspace's.
func (s *Service) remoteSyncFor(ws string, c state.CopyState) config.RemoteSyncConfig {
	rule := s.ruleOf(c)
	policy := s.cfg.RemoteSyncInWorkspace(c.Repo, rule, ws)
	return policy
}

// ruleOf is the discovery rule that found the repo c is a copy of, "" when
// none did.
func (s *Service) ruleOf(c state.CopyState) string {
	repo := s.st.Repos[c.Repo]
	if repo == nil {
		return ""
	}
	return repo.DiscoveredBy
}

// copyJob is the job for a workspace copy, under the policy of the repo it
// is a copy of, so overrides and accounts apply to copies as to repos.
func (s *Service) copyJob(ws *state.WorkspaceState, agent string, c state.CopyState, backup bool) job {
	rule := s.ruleOf(c)
	copyCfg := s.cfg.ResolveForRepo(c.Repo)
	name := workspace.LabelOf(ws, agent, c.Path)
	made := job{
		Copy:          Copy{Name: name, Workspace: ws.Name, Agent: agent, Path: c.Path},
		backupTimeout: copyCfg.Sync.BackupTimeout, sync: copyCfg.Sync,
		sshKey: s.cfg.ResolveSSHKey(c.Repo, rule),
	}
	if backup && copyCfg.Backup.Enabled {
		b := s.backupConfigFor(copyCfg)
		made.backup = &b
	}
	return made
}

// copyOffsite is a workspace copy's offsite spec, enabled or not.
func (s *Service) copyOffsite(machine, ws string, c state.CopyState, sshKey string) *offsiteSpec {
	policy := s.remoteSyncFor(ws, c)
	id := IdentityOf(s.st, c)
	spec := s.offsiteFor(policy, machine, id, sshKey, c.OffsiteStatus)
	return spec
}

// IdentityOf is the identity of the repo a workspace copy is of.
func IdentityOf(st *state.State, c state.CopyState) repourl.Identity {
	repo := st.Repos[c.Repo]
	if repo != nil {
		id := identityOf(repo)
		return id
	}
	id, err := repourl.Parse(c.URL)
	if err == nil {
		return *id
	}
	return repourl.Identity{}
}

// PushOffsite backs up each copy sel covers and takes it offsite, whether or
// not remote_sync is on for it: that only decides whether sync does it on its
// own. With dryRun it changes nothing: each outcome holds what would be
// pushed, planned from the copy's latest backup.
func (s *Service) PushOffsite(ctx context.Context, sel reconcile.Selection, dryRun bool) ([]Outcome, error) {
	pass, err := sel.Predicate(s.cfg)
	if err != nil {
		return nil, err
	}
	machine, err := s.Machine(ctx)
	if err != nil {
		return nil, err
	}
	jobs := s.offsiteJobs(sel, pass, machine)
	if dryRun {
		// A dry run writes no backup; it plans from the latest one.
		for i := range jobs {
			jobs[i].offsite.dryRun = true
			if jobs[i].backup != nil {
				jobs[i].offsite.patchDir = jobs[i].backup.PatchDir
			}
			jobs[i].backup = nil
		}
	}
	outcomes := s.run(ctx, jobs)
	if dryRun {
		return outcomes, nil
	}
	err = s.update(ctx, func(st *state.State) error {
		Record(st, outcomes)
		return nil
	})
	if err != nil {
		err = fmt.Errorf("recording what went offsite: %w", err)
		return nil, err
	}
	return outcomes, nil
}

// offsiteJobs back up and push each copy sel covers that has anything to
// push, or anything an earlier push left to clean up.
func (s *Service) offsiteJobs(sel reconcile.Selection, pass func(string, *state.RepoState) bool, machine string) []job {
	var jobs []job
	for _, key := range slices.Sorted(maps.Keys(s.st.Repos)) {
		repo := s.st.Repos[key]
		if !pass(key, repo) || !repo.Cloned {
			continue
		}
		repoCfg := s.cfg.ResolveForRepo(key)
		var backup *gitops.BackupConfig
		if repoCfg.Backup.Enabled {
			b := s.backupConfigFor(repoCfg)
			backup = &b
		}
		j := s.repoJob(key, repo, backup)
		policy := s.cfg.RemoteSyncFor(key, repo.DiscoveredBy)
		j.offsite = s.offsiteFor(policy, machine, identityOf(repo), j.sshKey, repo.OffsiteStatus)
		jobs = append(jobs, j)
	}
	jobs = s.addCopyJobs(jobs, sel, pass, func(ws *state.WorkspaceState, agent string, c state.CopyState) *job {
		j := s.copyJob(ws, agent, c, true)
		j.offsite = s.copyOffsite(machine, ws.Name, c, j.sshKey)
		return &j
	})
	jobs = slices.DeleteFunc(jobs, func(j job) bool {
		none := j.offsite == nil
		return none
	})
	return jobs
}

// TakeOffsite backs up one workspace copy and pushes it offsite as machine's,
// whether or not remote_sync is on for it. It records nothing: it is for a
// copy about to be removed.
func (s *Service) TakeOffsite(ctx context.Context, machine string, ws *state.WorkspaceState, agent string, c state.CopyState) error {
	j := s.copyJob(ws, agent, c, true)
	j.offsite = s.copyOffsite(machine, ws.Name, c, j.sshKey)
	outcome := s.runOne(ctx, j)
	failures := outcome.Failures()
	err := errors.Join(failures...)
	return err
}

// RepoOffsite is what every machine and copy left on one tracked repo's
// backup remote, or why it couldn't be read.
type RepoOffsite struct {
	Repo string
	Refs OffsiteRefs
	Err  error
}

// ListOffsite reads what each selected repo has offsite, telling report of
// each as its remote answers.
func (s *Service) ListOffsite(ctx context.Context, sel reconcile.Selection, report Reporter) ([]RepoOffsite, error) {
	keys, err := s.clones(sel)
	if err != nil {
		return nil, err
	}
	var listed []RepoOffsite
	for _, key := range keys {
		found := s.repoOffsite(ctx, key, s.st.Repos[key])
		report.OffsiteListed(found)
		listed = append(listed, found)
	}
	return listed, nil
}

func (s *Service) repoOffsite(ctx context.Context, key string, repo *state.RepoState) RepoOffsite {
	limit := s.cfg.ResolveForRepo(key).Sync.TimeoutPerRepo
	lctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	policy := s.cfg.RemoteSyncFor(key, repo.DiscoveredBy)
	sshKey := s.cfg.ResolveSSHKey(key, repo.DiscoveredBy)
	refs, err := offsiteRefsOf(lctx, repo.LocalPath, policy.Remote, identityOf(repo), sshKey)
	found := RepoOffsite{Repo: key, Refs: refs, Err: err}
	return found
}

// OffsiteRefs are the offsite refs on a working copy's backup remote, and on
// each of its submodules', by path.
type OffsiteRefs struct {
	Remote     string
	Refs       []string
	Submodules map[string]OffsiteRefs
}

// offsiteRefsOf lists the offsite refs on the backup remote of the working
// copy at path, a copy of repo id -- remoteTmpl names it, or is its URL
// template -- and on each of its checked-out submodules' remotes.
func offsiteRefsOf(ctx context.Context, path, remoteTmpl string, id repourl.Identity, sshKey string) (OffsiteRefs, error) {
	refs, err := offsiteRefsAt(ctx, path, remoteTmpl, id, sshKey)
	if err != nil {
		return refs, err
	}
	subs, err := gitops.Submodules(ctx, path)
	if err != nil {
		err = fmt.Errorf("listing submodules: %w", err)
		return refs, err
	}
	for _, sub := range subs {
		subPath := filepath.Join(path, sub)
		var subID repourl.Identity
		parsed, parseErr := gitops.ParseRemoteURL(ctx, subPath)
		if parseErr == nil {
			subID = *parsed
		} else if config.IsRemoteURL(remoteTmpl) {
			err = fmt.Errorf("submodule %s: remote_sync.remote is a URL template, which its origin can't fill in: %w", sub, parseErr)
			return refs, err
		}
		subRefs, subErr := offsiteRefsAt(ctx, subPath, remoteTmpl, subID, sshKey)
		if subErr != nil {
			err = fmt.Errorf("submodule %s: %w", sub, subErr)
			return refs, err
		}
		if len(subRefs.Refs) > 0 {
			if refs.Submodules == nil {
				refs.Submodules = map[string]OffsiteRefs{}
			}
			refs.Submodules[sub] = subRefs
		}
	}
	return refs, nil
}

// offsiteRefsAt lists the offsite refs on the backup remote of the working
// copy at path alone.
func offsiteRefsAt(ctx context.Context, path, remoteTmpl string, id repourl.Identity, sshKey string) (OffsiteRefs, error) {
	remote, err := config.OffsiteRemote(remoteTmpl, id)
	if err != nil {
		return OffsiteRefs{}, err
	}
	out, err := gitops.GitWithSSHKey(ctx, path, sshKey, "ls-remote", remote, "refs/gitstead/*", "refs/heads/gitstead/wip/*")
	if err != nil {
		return OffsiteRefs{}, err
	}
	refs := OffsiteRefs{Remote: remote}
	for _, line := range strings.Split(out, "\n") {
		_, ref, ok := strings.Cut(line, "\t")
		if ok {
			refs.Refs = append(refs.Refs, ref)
		}
	}
	return refs, nil
}
