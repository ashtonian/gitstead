package health

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/archives"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/launch"
	"github.com/ashtonian/gitstead/internal/setup"
)

// stuckLockAfter is how long doctor waits for the state lock before calling
// its holder stuck; a write holds it for milliseconds.
const stuckLockAfter = 5 * time.Second

// Options shape a checkup.
type Options struct {
	// Scheduled is set for the checkup of a schedule's environment, made
	// from inside it; the schedules aren't checked again from there.
	Scheduled bool
}

// Checkup makes every check, telling report of each as it is made.
func (s *Service) Checkup(ctx context.Context, opts Options, report Reporter) Report {
	found := &findings{report: report}
	checkGit(ctx, found)
	s.checkConfig(found)
	s.checkMachine(found)
	s.checkBaseDir(found)
	s.checkAccess(ctx, found)
	s.checkAccounts(found)
	s.checkLocks(ctx, found)
	if !opts.Scheduled {
		s.checkBackgroundSync(ctx, found)
	}
	s.checkRepos(ctx, found)
	s.checkFailing(found)
	s.checkWorkspaces(ctx, found)
	s.checkLaunchers(ctx, found)
	s.checkManifest(found)
	s.checkMirrors(found)
	s.checkArchives(found)
	return found.Report
}

// checkGit reports the git on PATH, and warns of one older than gitstead
// needs.
func checkGit(ctx context.Context, found *findings) {
	path, err := gitops.Find()
	if err != nil {
		found.fail("git not found in PATH")
		return
	}
	text, err := gitops.SaidVersion(ctx, path)
	if err != nil {
		found.ok("git found: " + path)
		return
	}
	version, err := gitops.ParseVersion(text)
	if err != nil {
		found.ok(text)
		return
	}
	if version.Before(gitops.MinVersion) {
		found.warn(fmt.Sprintf("%s is older than git %s, which gitstead needs to tell which work has landed (merge-tree --stdin): a replica holding landed work is kept until git is upgraded", text, gitops.MinVersion))
		return
	}
	found.ok(text)
}

// checkConfig names the files the config was read from.
func (s *Service) checkConfig(found *findings) {
	files := s.cfg.Files()
	if len(files) == 0 {
		found.ok("config valid: no file at " + s.file.Path() + ", the defaults apply")
		return
	}
	found.ok("config valid: " + strings.Join(files, ", "))
}

// checkBaseDir checks repos can be cloned under base_dir.
func (s *Service) checkBaseDir(found *findings) {
	dir := s.cfg.BaseDir
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		found.info("base_dir will be created on first clone: " + dir)
		return
	}
	if !dirWritable(dir) {
		found.warn("base_dir not writable: " + dir)
		return
	}
	found.ok("base_dir writable: " + dir)
}

// checkAccess checks, offline, the providers' tokens, ssh keys and signing.
func (s *Service) checkAccess(ctx context.Context, found *findings) {
	for _, check := range (setup.Checker{}).Check(ctx, s.cfg) {
		found.add(check.Status, check.Message)
	}
}

// checkAccounts says who each account commits as and how many tracked repos
// it covers.
func (s *Service) checkAccounts(found *findings) {
	covered := map[string]int{}
	for key, repo := range s.st.Repos {
		account := s.cfg.AccountFor(key, repo.DiscoveredBy)
		if account != nil {
			covered[account.Name]++
		}
	}
	for _, a := range s.cfg.Accounts {
		identity := "inherits your global git identity"
		if a.Git.Name != "" || a.Git.Email != "" {
			identity = fmt.Sprintf("commits as %s <%s>", cmp.Or(a.Git.Name, "(inherited)"), cmp.Or(a.Git.Email, "(inherited)"))
		}
		msg := fmt.Sprintf("account %q: %s; covers %d tracked repo(s)", a.Name, identity, covered[a.Name])
		if covered[a.Name] == 0 && len(s.st.Repos) > 0 {
			found.warn(msg + " -- check its hosts and owners")
			continue
		}
		found.ok(msg)
	}
}

// checkLocks notes a sync under way, and warns of a stuck state lock. A
// write holds that one for milliseconds; held longer, a run is stuck and
// every command will wait lock_timeout and fail.
func (s *Service) checkLocks(ctx context.Context, found *findings) {
	release, err := s.st.RunLock(ctx, "sync")
	if err != nil {
		found.info("a sync is running")
	} else {
		release()
	}
	err = s.st.Lock(ctx, stuckLockAfter)
	if err != nil {
		found.warn(fmt.Sprintf("state lock: %v -- a gitstead process may be stuck; find it with lsof", err))
		return
	}
	s.st.ReleaseLock()
	found.ok("state lock free")
}

// checkRepos checks every cloned repo is on disk and its origin still is the
// repo tracked.
func (s *Service) checkRepos(ctx context.Context, found *findings) {
	cloned, missing := 0, 0
	for key, repo := range s.st.Repos {
		if !repo.Cloned {
			continue
		}
		cloned++
		if !gitops.HasGitDir(repo.LocalPath) {
			missing++
			found.fail(fmt.Sprintf("repo %s: not on disk (%s); `gitstead apply` clones it again, `gitstead remove %s` stops tracking it", key, repo.LocalPath, key))
			continue
		}
		id, err := gitops.ParseRemoteURL(ctx, repo.LocalPath)
		if err != nil {
			continue
		}
		got := id.Key()
		if got != key {
			found.warn(fmt.Sprintf("repo %s: origin now points to %s", key, got))
		}
	}
	if cloned > 0 && missing == 0 {
		found.ok(fmt.Sprintf("%d tracked repos present on disk", cloned))
	}
}

// checkMachine names the machines: section this machine's config takes, or
// notes that it takes none.
func (s *Service) checkMachine(found *findings) {
	sections := s.cfg.MachineNames()
	if len(sections) == 0 {
		return
	}
	name, applied := s.cfg.MachineSection()
	if applied {
		found.ok(fmt.Sprintf("machine %q: its machines: section applies", name))
		return
	}
	found.info(fmt.Sprintf("machine %q has no machines: section (there are %s), so only the top-level settings apply; set machine: or GITSTEAD_MACHINE to take one", name, strings.Join(sections, ", ")))
}

// checkArchives reports what the archive directory holds and how long it is
// kept, and the archives there not on record.
func (s *Service) checkArchives(found *findings) {
	all := s.archives.Catalog()
	n := archives.Uncatalogued(all)
	if n > 0 {
		found.warn(fmt.Sprintf("%d archives in %s aren't on record, made by a run interrupted before recording them; `gitstead archives ls` lists them", n, s.cfg.Backup.ArchiveDir))
	}
	if len(all) == 0 {
		return
	}
	var size int64
	var oldest time.Time
	for _, e := range all {
		size += gitops.ArchiveSize(e.Path)
		if !e.Created.IsZero() && (oldest.IsZero() || e.Created.Before(oldest)) {
			oldest = e.Created
		}
	}
	kept := "kept forever (backup.archive_retention: 0)"
	retention := s.cfg.Backup.ArchiveRetention
	if retention > 0 {
		kept = fmt.Sprintf("kept %s (backup.archive_retention)", retention)
	}
	msg := fmt.Sprintf("%d archives in %s, %s, %s", len(all), s.cfg.Backup.ArchiveDir, human.Bytes(size), kept)
	if !oldest.IsZero() {
		msg += "; oldest made " + oldest.Local().Format(time.DateOnly)
	}
	found.info(msg)
}

// checkManifest checks the shared manifest can be read and written, and
// names the repos tracked by hand on this machine alone, which other
// machines won't have.
func (s *Service) checkManifest(found *findings) {
	listed := config.Manifest{Repos: s.cfg.Repos} // repos: entries, and the manifest's once loaded
	var local []string
	for key, r := range s.st.Repos {
		if r.ManuallyAdded && !listed.Has(key) {
			local = append(local, key)
		}
	}
	slices.Sort(local)
	if s.cfg.Manifest == "" {
		if len(local) > 0 {
			found.info(fmt.Sprintf("%d repos are tracked by hand on this machine only (%s); set manifest: in config to share them, or add them to repos:", len(local), strings.Join(local, ", ")))
		}
		return
	}
	dir := filepath.Dir(s.cfg.Manifest)
	fi, err := os.Stat(dir)
	switch {
	case err != nil || !fi.IsDir():
		found.warn("manifest: " + dir + " doesn't exist; the first repo added by hand creates it")
	case !dirWritable(dir):
		found.fail("manifest: " + dir + " isn't writable, so repos added by hand won't reach other machines")
	default:
		found.ok("manifest: " + s.cfg.Manifest)
	}
	if len(local) > 0 {
		found.warn(fmt.Sprintf("%d repos tracked by hand aren't in the manifest (%s); `gitstead manifest save` adds them", len(local), strings.Join(local, ", ")))
	}
}

// checkMirrors checks the mirror directory, when any repo is mirrored, and
// names the mirrors failing to update.
func (s *Service) checkMirrors(found *findings) {
	mirrored := 0
	var failing []string
	for key, r := range s.st.Repos {
		mirrorFor := s.cfg.MirrorFor(key, r.DiscoveredBy)
		if mirrorFor.Enabled {
			mirrored++
			if r.LastMirrorError != "" {
				failing = append(failing, key)
			}
		}
	}
	if mirrored == 0 {
		return
	}
	fi, err := os.Stat(s.cfg.Mirror.Dir)
	switch {
	case err != nil && os.IsNotExist(err):
		found.info("mirror.dir " + s.cfg.Mirror.Dir + " will be created by the first mirror")
	case err != nil || !fi.IsDir() || !dirWritable(s.cfg.Mirror.Dir):
		found.fail("mirror.dir " + s.cfg.Mirror.Dir + " isn't a writable directory, so " + fmt.Sprint(mirrored) + " repos can't be mirrored")
	default:
		found.ok(fmt.Sprintf("mirror.dir %s: %d repos mirrored", s.cfg.Mirror.Dir, mirrored))
	}
	slices.Sort(failing)
	for _, key := range failing {
		found.warn(fmt.Sprintf("mirror of %s failing: %s", key, human.FirstLine(s.st.Repos[key].LastMirrorError)))
	}
}

// dirWritable reports whether a directory accepts new files.
func dirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".gitstead-doctor-*")
	if err != nil {
		return false
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return true
}

// checkFailing names the repos and copies sync, backup or the offsite push
// keeps failing for: a problem once one has failed for sync.stale_after, a
// warning until then.
func (s *Service) checkFailing(found *findings) {
	failing := FailingCopies(s.st)
	now := s.now()
	if len(failing) == 0 {
		if !s.st.LastSync.IsZero() {
			found.ok("no repo or copy is failing to sync or back up")
		}
		return
	}
	shown := failing
	if len(shown) > maxFailingShown {
		shown = shown[:maxFailingShown]
	}
	for _, f := range shown {
		msg := f.describe(now) + "; " + f.remedy()
		if f.persistent(s.cfg.Sync.StaleAfter, now) {
			found.fail(msg)
		} else {
			found.warn(msg)
		}
	}
	rest := len(failing) - len(shown)
	if rest > 0 {
		found.warn(fmt.Sprintf("%d more repos and copies are failing; `gitstead status --errors` lists the repos", rest))
	}
}

// checkLaunchers checks the launchers config uses are installed. It stays
// offline, so a fleet's host and iTerm's Automation permission (which macOS
// asks for the first time) aren't tried.
func (s *Service) checkLaunchers(ctx context.Context, found *findings) {
	used := map[string]bool{}
	if s.cfg.Launchers.Default != "auto" {
		used[s.cfg.Launchers.Default] = true
	}
	if s.cfg.Launchers.Muxy.SyncProjects {
		used["muxy"] = true
	}
	for _, f := range s.cfg.Fleets {
		for _, part := range f.Parts() {
			if part.Launcher != "" && part.Launcher != "auto" {
				used[part.Launcher] = true
			}
		}
		if f.Host != "" {
			found.info(fmt.Sprintf("fleet %q opens on %s: gitstead there plans it, so it needs this version, the same fleet (its groups too) and the same workspaces", f.Name, f.Host))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(used)) {
		switch name {
		case "tmux":
			_, err := exec.LookPath("tmux")
			if err != nil {
				found.fail("launcher tmux: tmux isn't on PATH")
			} else {
				found.ok("launcher tmux: installed")
			}
		case "iterm":
			_, err := os.Stat("/Applications/iTerm.app")
			if err != nil {
				found.fail("launcher iterm: iTerm isn't in /Applications")
			} else {
				found.ok("launcher iterm: installed (macOS asks for Automation permission the first time)")
			}
		case "muxy":
			cli := s.cfg.Launchers.Muxy.Command
			if cli == "" {
				cli = "muxy"
				_, err := exec.LookPath(cli)
				if err != nil {
					cli = launch.MuxyApp
				}
			}
			out, err := exec.CommandContext(ctx, cli, "--version").Output()
			if err != nil {
				found.fail(fmt.Sprintf("launcher muxy: %s doesn't run: %v", cli, err))
			} else {
				found.ok("launcher muxy: " + strings.TrimSpace(string(out)))
			}
		default:
			_, err := exec.LookPath(launch.PluginPrefix + name)
			if err != nil {
				found.fail(fmt.Sprintf("launcher %s: no %s%s on PATH", name, launch.PluginPrefix, name))
			} else {
				found.ok(fmt.Sprintf("launcher %s: %s%s found", name, launch.PluginPrefix, name))
			}
		}
	}
}

// checkWorkspaces checks every recorded copy is on disk, and that the clones
// reference clones borrow objects from keep git gc from pruning them.
func (s *Service) checkWorkspaces(ctx context.Context, found *findings) {
	copies, missing := 0, 0
	borrowed := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(s.st.Workspaces)) {
		ws := s.st.Workspaces[name]
		for _, r := range ws.Replicas {
			for _, c := range r.Copies {
				copies++
				if !gitops.HasGitDir(c.Path) {
					missing++
					what := "copy missing"
					if c.Pending {
						what = "copy not made yet"
					}
					found.fail(fmt.Sprintf("workspace %s/%s: %s (%s); `gitstead ws ensure %s` makes it", name, r.Agent, what, c.Path, name))
					continue
				}
				if ws.Isolation == config.IsolationReferenceClone {
					repo := s.st.Repos[c.Repo]
					if repo != nil {
						borrowed[repo.LocalPath] = true
					}
				}
			}
		}
	}
	if copies > 0 && missing == 0 {
		found.ok(fmt.Sprintf("%d workspace copies present on disk", copies))
	}
	for _, src := range slices.Sorted(maps.Keys(borrowed)) {
		v, err := gitops.Git(ctx, src, "config", "--get", "gc.pruneExpire")
		if err != nil || v != "never" {
			found.fail(fmt.Sprintf("%s: reference clones borrow its objects, but gc.pruneExpire isn't never, so git gc there can break them; run `git -C %s config gc.pruneExpire never`", src, src))
		}
	}
}
