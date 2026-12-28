package cmd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ashtonian/gitstead/internal/archives"
	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/launch"
	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/schedules"
	"github.com/ashtonian/gitstead/internal/setup"
	"github.com/ashtonian/gitstead/internal/state"
)

// DoctorCmd diagnoses the health of the gitstead setup: tooling, auth, config,
// and whether tracked repos still exist on disk and point where state says.
// It is offline (no provider API calls), changes nothing, and exits non-zero
// if any check fails. `gitstead plan` and `apply` fix what config can.
type DoctorCmd struct {
	// Scheduled is set when doctor checks a schedule's environment from
	// inside it; the schedules aren't checked again from there.
	Scheduled bool `hidden:"" help:"Run as a schedule's environment check."`
}

// stuckLockAfter is how long doctor waits for the state lock before calling
// its holder stuck; a write holds it for milliseconds.
const stuckLockAfter = 5 * time.Second

// doctorReport prints each check as it is made and keeps them for --json.
type doctorReport struct {
	out          io.Writer // where each check is printed as it is made
	home         string    // the home directory, shortened in paths shown
	warns, fails int
	checks       []doctorCheck
}

// doctorCheck is one check: its level -- ok, info, warn or fail -- and what
// it found.
type doctorCheck struct {
	Level   string `json:"level"`
	Message string `json:"message"`
}

// doctorJSON is what doctor --json prints.
type doctorJSON struct {
	Checks   []doctorCheck `json:"checks"`
	Problems int           `json:"problems"`
	Warnings int           `json:"warnings"`
}

func (d *doctorReport) add(level, tag, msg string) {
	d.checks = append(d.checks, doctorCheck{level, msg})
	fmt.Fprintf(d.out, "  %s %s\n", tag, msg)
}

func (d *doctorReport) ok(msg string)   { d.add("ok", "ok  ", msg) }
func (d *doctorReport) info(msg string) { d.add("info", "--  ", msg) }
func (d *doctorReport) warn(msg string) { d.warns++; d.add("warn", "WARN", msg) }
func (d *doctorReport) fail(msg string) { d.fails++; d.add("fail", "FAIL", msg) }

// checkGit reports the git on PATH, and warns of one older than gitstead
// needs.
func checkGit(ctx context.Context, d *doctorReport) {
	path, err := exec.LookPath("git")
	if err != nil {
		d.fail("git not found in PATH")
		return
	}
	said, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		d.ok("git found: " + path)
		return
	}
	text := strings.TrimSpace(string(said))
	version, err := gitops.ParseVersion(text)
	if err != nil {
		d.ok(text)
		return
	}
	if version.Before(gitops.MinVersion) {
		d.warn(fmt.Sprintf("%s is older than git %s, which gitstead needs to tell which work has landed (merge-tree --stdin): a replica holding landed work is kept until git is upgraded", text, gitops.MinVersion))
		return
	}
	d.ok(text)
}

func (c *DoctorCmd) Run(ctx context.Context, rt *Runtime) error {
	d := &doctorReport{out: rt.Out, home: rt.home()}
	s, err := open(ctx, rt)
	if s.cfg == nil {
		d.fail(fmt.Sprintf("config: %v", err))
		err = rt.finish(doctorJSON{Checks: d.checks, Problems: d.fails}, problems(1, "config invalid"))
		return err
	}
	if err != nil {
		return err
	}
	cfg, st := s.cfg, s.st

	// --- Tooling ---
	checkGit(ctx, d)

	files := cfg.Files()
	if len(files) > 0 {
		d.ok("config valid: " + strings.Join(files, ", "))
	} else {
		d.ok("config valid: no file at " + rt.ConfigPath() + ", the defaults apply")
	}
	checkMachine(cfg, d)

	// --- base_dir ---
	fi, serr := os.Stat(cfg.BaseDir)
	if serr == nil && fi.IsDir() {
		if dirWritable(cfg.BaseDir) {
			d.ok("base_dir writable: " + cfg.BaseDir)
		} else {
			d.warn("base_dir not writable: " + cfg.BaseDir)
		}
	} else {
		d.info("base_dir will be created on first clone: " + cfg.BaseDir)
	}

	// --- Auth: provider tokens, SSH keys, signing (offline) ---
	for _, c := range (setup.Checker{}).Check(ctx, cfg) {
		switch c.Status {
		case setup.Pass:
			d.ok(c.Message)
		case setup.Info:
			d.info(c.Message)
		case setup.Warn:
			d.warn(c.Message)
		default:
			d.fail(c.Message)
		}
	}

	// --- Accounts: identity and what each covers ---
	covered := map[string]int{}
	for key, repo := range st.Repos {
		account := cfg.AccountFor(key, repo.DiscoveredBy)
		if account != nil {
			covered[account.Name]++
		}
	}
	for _, a := range cfg.Accounts {
		identity := "inherits your global git identity"
		if a.Git.Name != "" || a.Git.Email != "" {
			identity = fmt.Sprintf("commits as %s <%s>", cmp.Or(a.Git.Name, "(inherited)"), cmp.Or(a.Git.Email, "(inherited)"))
		}
		msg := fmt.Sprintf("account %q: %s; covers %d tracked repo(s)", a.Name, identity, covered[a.Name])
		if covered[a.Name] == 0 && len(st.Repos) > 0 {
			d.warn(msg + " -- check its hosts and owners")
		} else {
			d.ok(msg)
		}
	}

	// --- Locks ---
	release, lerr := st.RunLock(ctx, "sync")
	if lerr != nil {
		d.info("a sync is running")
	} else {
		release()
	}
	// A write holds the state lock for milliseconds; held longer, a run is
	// stuck and every command will wait lock_timeout and fail.
	lerr = st.Lock(ctx, stuckLockAfter)
	if lerr != nil {
		d.warn(fmt.Sprintf("state lock: %v -- a gitstead process may be stuck; find it with lsof", lerr))
	} else {
		st.ReleaseLock()
		d.ok("state lock free")
	}

	if !c.Scheduled {
		// With no way to read the machine's schedules, gitstead's own
		// still say whether a sync is due.
		scheduled := len(st.Schedules) > 0
		service, serviceErr := rt.schedules(st)
		if serviceErr != nil {
			d.warn(fmt.Sprintf("schedules: %v", serviceErr))
		} else {
			scheduled = checkSchedules(ctx, st, service, d)
		}
		checkLastSync(cfg, st, scheduled, rt.Now(), d)
	}

	// --- Tracked repos: present on disk, origin still maps to the key ---
	cloned, missing := 0, 0
	for key, repo := range st.Repos {
		if !repo.Cloned {
			continue
		}
		cloned++
		if !gitops.HasGitDir(repo.LocalPath) {
			missing++
			d.fail(fmt.Sprintf("repo %s: not on disk (%s); `gitstead apply` clones it again, `gitstead remove %s` stops tracking it", key, repo.LocalPath, key))
			continue
		}
		id, perr := gitops.ParseRemoteURL(ctx, repo.LocalPath)
		if perr == nil {
			got := id.Key()
			if got != key {
				d.warn(fmt.Sprintf("repo %s: origin now points to %s", key, got))
			}
		}
	}
	if cloned > 0 && missing == 0 {
		d.ok(fmt.Sprintf("%d tracked repos present on disk", cloned))
	}
	checkFailing(cfg, st, rt.Now(), d)
	checkWorkspaces(ctx, st, d)
	checkLaunchers(cfg, d)
	checkManifest(cfg, st, d)
	checkMirrors(cfg, st, d)
	checkArchives(rt.archives(ctx, cfg, st), cfg, d)

	fmt.Fprintf(rt.Out, "\n%d problem(s), %d warning(s)\n", d.fails, d.warns)
	err = rt.finish(doctorJSON{Checks: d.checks, Problems: d.fails, Warnings: d.warns},
		problems(d.fails, "doctor found %d problem(s)", d.fails))
	return err
}

// checkMachine names the machines: section this machine's config takes, or
// notes that it takes none.
func checkMachine(cfg *config.Config, d *doctorReport) {
	sections := cfg.MachineNames()
	if len(sections) == 0 {
		return
	}
	name, applied := cfg.MachineSection()
	if applied {
		d.ok(fmt.Sprintf("machine %q: its machines: section applies", name))
		return
	}
	d.info(fmt.Sprintf("machine %q has no machines: section (there are %s), so only the top-level settings apply; set machine: or GITSTEAD_MACHINE to take one", name, strings.Join(sections, ", ")))
}

// checkArchives reports what the archive directory holds and how long it is
// kept, and the archives there not on record.
func checkArchives(service *archives.Service, cfg *config.Config, d *doctorReport) {
	all := service.Catalog()
	n := archives.Uncatalogued(all)
	if n > 0 {
		d.warn(fmt.Sprintf("%d archives in %s aren't on record, made by a run interrupted before recording them; `gitstead archives ls` lists them", n, cfg.Backup.ArchiveDir))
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
	retention := cfg.Backup.ArchiveRetention
	if retention > 0 {
		kept = fmt.Sprintf("kept %s (backup.archive_retention)", retention)
	}
	msg := fmt.Sprintf("%d archives in %s, %s, %s", len(all), cfg.Backup.ArchiveDir, human.Bytes(size), kept)
	if !oldest.IsZero() {
		msg += "; oldest made " + oldest.Local().Format(time.DateOnly)
	}
	d.info(msg)
}

// checkManifest checks the shared manifest can be read and written, and
// names the repos tracked by hand on this machine alone, which other
// machines won't have.
func checkManifest(cfg *config.Config, st *state.State, d *doctorReport) {
	listed := config.Manifest{Repos: cfg.Repos} // repos: entries, and the manifest's once loaded
	var local []string
	for key, r := range st.Repos {
		if r.ManuallyAdded && !listed.Has(key) {
			local = append(local, key)
		}
	}
	slices.Sort(local)
	if cfg.Manifest == "" {
		if len(local) > 0 {
			d.info(fmt.Sprintf("%d repos are tracked by hand on this machine only (%s); set manifest: in config to share them, or add them to repos:", len(local), strings.Join(local, ", ")))
		}
		return
	}
	dir := filepath.Dir(cfg.Manifest)
	fi, err := os.Stat(dir)
	switch {
	case err != nil || !fi.IsDir():
		d.warn("manifest: " + dir + " doesn't exist; the first repo added by hand creates it")
	case !dirWritable(dir):
		d.fail("manifest: " + dir + " isn't writable, so repos added by hand won't reach other machines")
	default:
		d.ok("manifest: " + cfg.Manifest)
	}
	if len(local) > 0 {
		d.warn(fmt.Sprintf("%d repos tracked by hand aren't in the manifest (%s); `gitstead manifest save` adds them", len(local), strings.Join(local, ", ")))
	}
}

// checkMirrors checks the mirror directory, when any repo is mirrored, and
// names the mirrors failing to update.
func checkMirrors(cfg *config.Config, st *state.State, d *doctorReport) {
	mirrored := 0
	var failing []string
	for key, r := range st.Repos {
		mirrorFor := cfg.MirrorFor(key, r.DiscoveredBy)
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
	fi, err := os.Stat(cfg.Mirror.Dir)
	switch {
	case err != nil && os.IsNotExist(err):
		d.info("mirror.dir " + cfg.Mirror.Dir + " will be created by the first mirror")
	case err != nil || !fi.IsDir() || !dirWritable(cfg.Mirror.Dir):
		d.fail("mirror.dir " + cfg.Mirror.Dir + " isn't a writable directory, so " + fmt.Sprint(mirrored) + " repos can't be mirrored")
	default:
		d.ok(fmt.Sprintf("mirror.dir %s: %d repos mirrored", cfg.Mirror.Dir, mirrored))
	}
	slices.Sort(failing)
	for _, key := range failing {
		d.warn(fmt.Sprintf("mirror of %s failing: %s", key, human.FirstLine(st.Repos[key].LastMirrorError)))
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

// checkSchedules checks each installed schedule is in place and that its
// environment -- PATH and agent captured at install, nothing else -- can do
// what a sync needs, by running doctor there. A schedule another tool
// installed under gitstead's naming is reported, not checked: what it runs,
// and in what environment, is that tool's. It returns whether any schedule
// is installed, gitstead's or another tool's.
func checkSchedules(ctx context.Context, st *state.State, service *schedules.Service, d *doctorReport) bool {
	others, err := service.Unmanaged(ctx, "")
	if err != nil {
		d.warn(fmt.Sprintf("looking for schedules other tools installed: %v", err))
	}
	for _, other := range others {
		d.info(fmt.Sprintf("background sync %s is installed by another tool (%s); doctor does not check its environment",
			other.Job(), schedules.DefinitionsWhere([]scheduler.Definition{other}, d.home)))
	}
	if len(st.Schedules) == 0 {
		if len(others) == 0 {
			d.info("no background schedule installed (`gitstead install-agent`)")
		}
		scheduled := len(others) > 0
		return scheduled
	}
	for _, name := range slices.Sorted(maps.Keys(st.Schedules)) {
		s := schedules.Recorded(st.Schedules[name])
		where := fmt.Sprintf("schedule %q (%s, every %s)", s.Name, s.Kind, s.Every())
		installed, installedErr := service.Installed(ctx, s)
		switch {
		case installedErr != nil:
			d.warn(fmt.Sprintf("%s: %v", where, installedErr))
			continue
		case !installed:
			d.fail(fmt.Sprintf("%s is recorded but no longer installed; `gitstead install-agent --name %s` puts it back", where, s.Name))
			continue
		}
		info, statErr := os.Stat(s.Bin)
		failed := statErr != nil || info.Mode()&0o111 == 0
		if failed {
			d.fail(fmt.Sprintf("%s runs %s, which is missing; `gitstead install-agent --name %s` again from the gitstead you use", where, s.Bin, s.Name))
			continue
		}
		if s.Kind == scheduler.Systemd {
			u, currentErr := user.Current()
			if currentErr == nil {
				lingering, lingeringErr := service.Lingering(ctx, u.Username)
				if lingeringErr == nil && !lingering {
					d.warn(fmt.Sprintf("%s stops when you log out; `loginctl enable-linger %s` keeps it running", where, u.Username))
				}
			}
		}
		fails, warns, runErr := doctorAsScheduled(ctx, s)
		switch {
		case runErr != nil:
			d.fail(fmt.Sprintf("%s: running doctor in its environment: %v", where, runErr))
		case len(fails) > 0:
			d.fail(fmt.Sprintf("%s would fail; in its environment: %s", where, strings.Join(fails, "; ")))
		case len(warns) > 0:
			d.warn(fmt.Sprintf("%s: in its environment: %s", where, strings.Join(warns, "; ")))
		default:
			d.ok(where + ": its environment passes doctor")
		}
	}
	return true
}

// checkLastSync reports when the last sync ran, and that the background
// sync has stopped when a schedule is installed and none has run for longer
// than a schedule leaves between runs (see syncStoppedAfter). Whatever
// stops a schedule before it reaches gitstead -- a wrapper that fails, a
// volume not mounted -- leaves no other trace here.
func checkLastSync(cfg *config.Config, st *state.State, scheduled bool, now time.Time, d *doctorReport) {
	if st.LastSync.IsZero() {
		if scheduled {
			d.warn("a background sync is installed, but no sync has run yet; `gitstead sync` runs one now")
		}
		return
	}
	last := fmt.Sprintf("last sync %s (%s)", human.Ago(now.Sub(st.LastSync)), st.LastSync.Local().Format("2006-01-02 15:04"))
	limit := syncStoppedAfter(cfg, st)
	if !syncStopped(st, scheduled, limit, now) {
		d.ok(last)
		return
	}
	logs := scheduleLogs(st)
	for i, path := range logs {
		logs[i] = human.Tildify(path, d.home)
	}
	d.fail(fmt.Sprintf("%s, though a background sync is installed: it has stopped, or fails before it reaches gitstead, so nothing is fetched or backed up. `gitstead sync` shows whether a sync works from here; its schedule's output is in %s",
		last, strings.Join(logs, ", ")))
}

// checkFailing names the repos and copies sync, backup or the offsite push
// keeps failing for: a problem once one has failed for sync.stale_after, a
// warning until then.
func checkFailing(cfg *config.Config, st *state.State, now time.Time, d *doctorReport) {
	failing := failingCopies(st)
	if len(failing) == 0 {
		if !st.LastSync.IsZero() {
			d.ok("no repo or copy is failing to sync or back up")
		}
		return
	}
	shown := failing
	if len(shown) > maxFailingShown {
		shown = shown[:maxFailingShown]
	}
	for _, f := range shown {
		msg := f.describe(now) + "; " + f.remedy()
		if f.persistent(cfg.Sync.StaleAfter, now) {
			d.fail(msg)
		} else {
			d.warn(msg)
		}
	}
	rest := len(failing) - len(shown)
	if rest > 0 {
		d.warn(fmt.Sprintf("%d more repos and copies are failing; `gitstead status --errors` lists the repos", rest))
	}
}

// doctorAsScheduled runs the schedule's binary as `doctor` with only the
// environment the scheduler gives it, and returns the problems it reports.
func doctorAsScheduled(ctx context.Context, s scheduler.Schedule) (fails, warns []string, err error) {
	runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	args := append(slices.Clone(s.Global), "doctor", "--scheduled", "--json")
	cmd := exec.CommandContext(runCtx, s.Bin, args...)
	home, _ := os.UserHomeDir()
	env := map[string]string{"HOME": home, "USER": os.Getenv("USER"), "LOGNAME": os.Getenv("LOGNAME")}
	maps.Copy(env, s.Env)
	// A LaunchAgent gets the login session's ssh agent from launchd.
	_, ok := env["SSH_AUTH_SOCK"]
	if !ok && s.Kind == scheduler.Launchd && !s.Daemon {
		sock := os.Getenv("SSH_AUTH_SOCK")
		if sock != "" {
			env["SSH_AUTH_SOCK"] = sock
		}
	}
	_, ok = env["PATH"]
	if !ok {
		env["PATH"] = "/usr/bin:/bin:/usr/sbin:/sbin" // what launchd, systemd and cron default to
	}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		cmd.Env = append(cmd.Env, k+"="+env[k])
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	var report doctorJSON
	unmarshalErr := json.Unmarshal(stdout.Bytes(), &report)
	if unmarshalErr != nil {
		// No report: it couldn't start, or its config didn't load.
		err = fmt.Errorf("%v: %s", errors.Join(runErr, unmarshalErr), strings.TrimSpace(stderr.String()))
		return nil, nil, err
	}
	for _, c := range report.Checks {
		switch c.Level {
		case "fail":
			fails = append(fails, c.Message)
		case "warn":
			warns = append(warns, c.Message)
		}
	}
	return fails, warns, nil
}

// checkLaunchers checks the launchers config uses are installed. It stays
// offline, so a fleet's host and iTerm's Automation permission (which macOS
// asks for the first time) aren't tried.
func checkLaunchers(cfg *config.Config, d *doctorReport) {
	used := map[string]bool{}
	if cfg.Launchers.Default != "auto" {
		used[cfg.Launchers.Default] = true
	}
	if cfg.Launchers.Muxy.SyncProjects {
		used["muxy"] = true
	}
	for _, f := range cfg.Fleets {
		for _, part := range f.Parts() {
			if part.Launcher != "" && part.Launcher != "auto" {
				used[part.Launcher] = true
			}
		}
		if f.Host != "" {
			d.info(fmt.Sprintf("fleet %q opens on %s: gitstead there plans it, so it needs this version, the same fleet (its groups too) and the same workspaces", f.Name, f.Host))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(used)) {
		switch name {
		case "tmux":
			_, err := exec.LookPath("tmux")
			if err != nil {
				d.fail("launcher tmux: tmux isn't on PATH")
			} else {
				d.ok("launcher tmux: installed")
			}
		case "iterm":
			_, err := os.Stat("/Applications/iTerm.app")
			if err != nil {
				d.fail("launcher iterm: iTerm isn't in /Applications")
			} else {
				d.ok("launcher iterm: installed (macOS asks for Automation permission the first time)")
			}
		case "muxy":
			cli := cfg.Launchers.Muxy.Command
			if cli == "" {
				cli = "muxy"
				_, err := exec.LookPath(cli)
				if err != nil {
					cli = "/Applications/Muxy.app/Contents/MacOS/muxy"
				}
			}
			out, err := exec.Command(cli, "--version").Output()
			if err != nil {
				d.fail(fmt.Sprintf("launcher muxy: %s doesn't run: %v", cli, err))
			} else {
				d.ok("launcher muxy: " + strings.TrimSpace(string(out)))
			}
		default:
			_, err := exec.LookPath(launch.PluginPrefix + name)
			if err != nil {
				d.fail(fmt.Sprintf("launcher %s: no %s%s on PATH", name, launch.PluginPrefix, name))
			} else {
				d.ok(fmt.Sprintf("launcher %s: %s%s found", name, launch.PluginPrefix, name))
			}
		}
	}
}

// checkWorkspaces checks every recorded copy is on disk, and that the clones
// reference clones borrow objects from keep git gc from pruning them.
func checkWorkspaces(ctx context.Context, st *state.State, d *doctorReport) {
	copies, missing := 0, 0
	borrowed := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(st.Workspaces)) {
		ws := st.Workspaces[name]
		for _, r := range ws.Replicas {
			for _, c := range r.Copies {
				copies++
				if !gitops.HasGitDir(c.Path) {
					missing++
					what := "copy missing"
					if c.Pending {
						what = "copy not made yet"
					}
					d.fail(fmt.Sprintf("workspace %s/%s: %s (%s); `gitstead ws ensure %s` makes it", name, r.Agent, what, c.Path, name))
					continue
				}
				if ws.Isolation == config.IsolationReferenceClone {
					repo := st.Repos[c.Repo]
					if repo != nil {
						borrowed[repo.LocalPath] = true
					}
				}
			}
		}
	}
	if copies > 0 && missing == 0 {
		d.ok(fmt.Sprintf("%d workspace copies present on disk", copies))
	}
	for _, src := range slices.Sorted(maps.Keys(borrowed)) {
		v, err := gitops.Git(ctx, src, "config", "--get", "gc.pruneExpire")
		if err != nil || v != "never" {
			d.fail(fmt.Sprintf("%s: reference clones borrow its objects, but gc.pruneExpire isn't never, so git gc there can break them; run `git -C %s config gc.pruneExpire never`", src, src))
		}
	}
}
