package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Runner runs a command and returns its standard output; a failure's error
// includes what it printed on standard error.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Host installs schedules on this machine: it writes their files and runs
// launchctl, systemctl, loginctl, crontab and, for a daemon, sudo.
type Host struct {
	Home string
	UID  int
	Run  Runner
	// BackupDir receives a copy of the crontab before gitstead changes it,
	// and keeps the newest crontabBackups of them.
	BackupDir string
	Now       func() time.Time
	// DaemonDir holds LaunchDaemons: /Library/LaunchDaemons unless set.
	DaemonDir string
}

// Files are where s's definition lives on this host; cron keeps it in the
// crontab instead.
func (h Host) Files(s Schedule) []string {
	switch {
	case s.Kind == Launchd && s.Daemon:
		plist := filepath.Join(h.daemonDir(), s.Label()+".plist")
		files := []string{plist}
		return files
	case s.Kind == Launchd:
		plist := filepath.Join(h.agentDir(), s.Label()+".plist")
		files := []string{plist}
		return files
	case s.Kind == Systemd:
		service := filepath.Join(h.unitDir(), s.unit()+".service")
		timer := filepath.Join(h.unitDir(), s.unit()+".timer")
		files := []string{service, timer}
		return files
	}
	return nil
}

func (h Host) agentDir() string {
	dir := filepath.Join(h.Home, "Library", "LaunchAgents")
	return dir
}

func (h Host) unitDir() string {
	dir := filepath.Join(h.Home, ".config", "systemd", "user")
	return dir
}

func (h Host) daemonDir() string {
	if h.DaemonDir != "" {
		return h.DaemonDir
	}
	return "/Library/LaunchDaemons"
}

// CrontabWhere is a Definition's Where for one in the crontab.
const CrontabWhere = "crontab"

// Definition is a schedule defined on this host under gitstead's naming --
// the launchd label, systemd unit or crontab marker install-agent gives it --
// whoever wrote it.
type Definition struct {
	Name   string
	Kind   Kind
	Daemon bool
	// Where defines it: its files, or CrontabWhere.
	Where []string
}

// Job is what the scheduler calls it, as Schedule.Job.
func (d Definition) Job() string {
	s := Schedule{Name: d.Name, Kind: d.Kind}
	job := s.Job()
	return job
}

// Definitions are the schedules defined on this host under gitstead's
// naming, by name and then kind, whether gitstead or another tool -- a
// dotfiles repo, home-manager -- wrote them: launchd agents and daemons,
// systemd user units and crontab lines. A crontab that can't be read is an
// error, with the definitions found elsewhere; no crontab command is none.
func (h Host) Definitions(ctx context.Context) ([]Definition, error) {
	var defs []Definition
	for _, dir := range []struct {
		path   string
		daemon bool
	}{{h.agentDir(), false}, {h.daemonDir(), true}} {
		for _, path := range glob(dir.path, labelPrefix+"*.plist") {
			base := filepath.Base(path)
			label := strings.TrimSuffix(base, ".plist")
			name, ok := nameOfID(labelPrefix, ".", label)
			if ok {
				defs = append(defs, Definition{Name: name, Kind: Launchd, Daemon: dir.daemon, Where: []string{path}})
			}
		}
	}
	units := map[string][]string{}
	for _, path := range glob(h.unitDir(), unitPrefix+"*") {
		base := filepath.Base(path)
		unit := strings.TrimSuffix(base, ".service")
		unit = strings.TrimSuffix(unit, ".timer")
		if unit == base {
			continue
		}
		name, ok := nameOfID(unitPrefix, "-", unit)
		if ok {
			units[name] = append(units[name], path)
		}
	}
	for name, files := range units {
		defs = append(defs, Definition{Name: name, Kind: Systemd, Where: files})
	}
	tab, err := h.crontab(ctx)
	if errors.Is(err, exec.ErrNotFound) {
		tab, err = nil, nil
	}
	inTab := map[string]bool{}
	for _, line := range tab {
		i := strings.LastIndex(line, "# "+labelPrefix)
		if i < 0 {
			continue
		}
		label := strings.TrimSpace(line[i+2:])
		name, ok := nameOfID(labelPrefix, ".", label)
		if ok && !inTab[name] {
			inTab[name] = true
			defs = append(defs, Definition{Name: name, Kind: Cron, Where: []string{CrontabWhere}})
		}
	}
	slices.SortFunc(defs, func(a, b Definition) int {
		byName := strings.Compare(a.Name, b.Name)
		byKind := strings.Compare(string(a.Kind), string(b.Kind))
		byPlace := strings.Compare(a.Where[0], b.Where[0])
		order := cmp.Or(byName, byKind, byPlace)
		return order
	})
	return defs, err
}

// glob is dir's entries matching pattern, sorted; none when dir is missing.
func glob(dir, pattern string) []string {
	matching := filepath.Join(dir, pattern)
	paths, _ := filepath.Glob(matching) // only a malformed pattern fails
	return paths
}

// Install installs s, replacing a schedule of the same name and kind. With
// dryRun it changes nothing. Either way it returns what it does.
func (h Host) Install(ctx context.Context, s Schedule, dryRun bool) ([]string, error) {
	err := s.Validate()
	if err != nil {
		return nil, err
	}
	var actions []string
	switch {
	case s.Kind == Launchd && s.Daemon:
		actions, err = h.installDaemon(ctx, s, dryRun)
	case s.Kind == Launchd:
		actions, err = h.installAgent(ctx, s, dryRun)
	case s.Kind == Systemd:
		actions, err = h.installSystemd(ctx, s, dryRun)
	default:
		actions, err = h.installCron(ctx, s, dryRun)
	}
	return actions, err
}

// Uninstall removes s. Removing one that isn't installed is not an error. An
// interrupt before the scheduler has let go of s leaves its files, so the job
// is still there to remove.
func (h Host) Uninstall(ctx context.Context, s Schedule, dryRun bool) ([]string, error) {
	switch {
	case s.Kind == Launchd && s.Daemon:
		path := h.Files(s)[0]
		actions := []string{
			"sudo launchctl bootout system/" + s.Label(),
			"sudo rm -f " + path,
		}
		if dryRun {
			return actions, nil
		}
		_, _ = h.Run(ctx, "sudo", "launchctl", "bootout", "system/"+s.Label())
		_, err := h.Run(ctx, "sudo", "rm", "-f", path)
		if err != nil {
			return actions, err
		}
		return actions, nil
	case s.Kind == Launchd:
		path := h.Files(s)[0]
		actions := []string{"launchctl bootout " + h.gui() + "/" + s.Label(), "remove " + path}
		if dryRun {
			return actions, nil
		}
		_, _ = h.Run(ctx, "launchctl", "bootout", h.gui()+"/"+s.Label())
		err := ctx.Err()
		if err != nil {
			return actions, err
		}
		err = removeIfPresent(path)
		return actions, err
	case s.Kind == Systemd:
		files := h.Files(s)
		actions := []string{
			"systemctl --user disable --now " + s.unit() + ".timer",
			"remove " + strings.Join(files, " and "),
			"systemctl --user daemon-reload",
		}
		if dryRun {
			return actions, nil
		}
		_, _ = h.Run(ctx, "systemctl", "--user", "disable", "--now", s.unit()+".timer")
		err := ctx.Err()
		if err != nil {
			return actions, err
		}
		for _, f := range files {
			err = removeIfPresent(f)
			if err != nil {
				return actions, err
			}
		}
		_, err = h.Run(ctx, "systemctl", "--user", "daemon-reload")
		if err != nil {
			return actions, err
		}
		return actions, nil
	default:
		actions := []string{"remove the crontab line marked " + s.marker()}
		if dryRun {
			return actions, nil
		}
		err := h.editCrontab(ctx, func(lines []string) []string {
			kept := withoutMarker(lines, s.marker())
			return kept
		})
		return actions, err
	}
}

// Installed reports whether s's definition is still in place.
func (h Host) Installed(ctx context.Context, s Schedule) (bool, error) {
	if s.Kind == Cron {
		tab, err := h.crontab(ctx)
		if err != nil {
			return false, err
		}
		others := withoutMarker(tab, s.marker())
		installed := len(others) != len(tab)
		return installed, nil
	}
	for _, f := range h.Files(s) {
		_, err := os.Stat(f)
		if err != nil {
			return false, nil
		}
	}
	return true, nil
}

func (h Host) gui() string {
	domain := fmt.Sprintf("gui/%d", h.UID)
	return domain
}

func (h Host) installAgent(ctx context.Context, s Schedule, dryRun bool) ([]string, error) {
	path := h.Files(s)[0]
	actions := []string{
		fmt.Sprintf("write %s:\n%s", path, indent(s.Plist())),
		fmt.Sprintf("launchctl bootout %s/%s (if loaded)", h.gui(), s.Label()),
		fmt.Sprintf("launchctl bootstrap %s %s", h.gui(), path),
	}
	if dryRun {
		return actions, nil
	}
	err := writeFile(path, s.Plist())
	if err != nil {
		return nil, err
	}
	_, _ = h.Run(ctx, "launchctl", "bootout", h.gui()+"/"+s.Label())
	_, err = h.Run(ctx, "launchctl", "bootstrap", h.gui(), path)
	if err != nil {
		return actions, err
	}
	return actions, nil
}

// installDaemon installs a LaunchDaemon, which only root can: the plist is
// written to a private file first and installed with sudo.
func (h Host) installDaemon(ctx context.Context, s Schedule, dryRun bool) ([]string, error) {
	path := h.Files(s)[0]
	actions := []string{
		fmt.Sprintf("sudo install -m 0644 <plist> %s:\n%s", path, indent(s.Plist())),
		fmt.Sprintf("sudo launchctl bootout system/%s (if loaded)", s.Label()),
		"sudo launchctl bootstrap system " + path,
	}
	if dryRun {
		return actions, nil
	}
	tmp, err := os.CreateTemp("", "gitstead-*.plist")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(s.Plist())
	if err != nil {
		tmp.Close()
		return nil, err
	}
	err = tmp.Close()
	if err != nil {
		return nil, err
	}
	_, err = h.Run(ctx, "sudo", "install", "-m", "0644", "-o", "root", "-g", "wheel", tmp.Name(), path)
	if err != nil {
		return actions, err
	}
	_, _ = h.Run(ctx, "sudo", "launchctl", "bootout", "system/"+s.Label())
	_, err = h.Run(ctx, "sudo", "launchctl", "bootstrap", "system", path)
	if err != nil {
		return actions, err
	}
	return actions, nil
}

func (h Host) installSystemd(ctx context.Context, s Schedule, dryRun bool) ([]string, error) {
	files := h.Files(s)
	service, timer := files[0], files[1]
	actions := []string{
		fmt.Sprintf("write %s:\n%s", service, indent(s.Service())),
		fmt.Sprintf("write %s:\n%s", timer, indent(s.Timer())),
		"systemctl --user daemon-reload",
		"systemctl --user enable --now " + s.unit() + ".timer",
	}
	if dryRun {
		return actions, nil
	}
	err := writeFile(service, s.Service())
	if err != nil {
		return nil, err
	}
	err = writeFile(timer, s.Timer())
	if err != nil {
		return nil, err
	}
	_, err = h.Run(ctx, "systemctl", "--user", "daemon-reload")
	if err != nil {
		return actions, err
	}
	_, err = h.Run(ctx, "systemctl", "--user", "enable", "--now", s.unit()+".timer")
	if err != nil {
		return actions, err
	}
	return actions, nil
}

func (h Host) installCron(ctx context.Context, s Schedule, dryRun bool) ([]string, error) {
	line := s.CronLine()
	actions := []string{"back up the crontab to " + h.BackupDir, "add crontab line:\n    " + line}
	if dryRun {
		return actions, nil
	}
	err := h.editCrontab(ctx, func(lines []string) []string {
		others := withoutMarker(lines, s.marker())
		edited := append(others, line)
		return edited
	})
	return actions, err
}

// editCrontab rewrites the crontab through edit. It never writes over a
// crontab it couldn't read, and saves a copy of a non-empty one first.
func (h Host) editCrontab(ctx context.Context, edit func([]string) []string) error {
	lines, err := h.crontab(ctx)
	if err != nil {
		return err
	}
	if len(lines) > 0 {
		err = h.backupCrontab(lines)
		if err != nil {
			err = fmt.Errorf("backing up the crontab, so leaving it alone: %w", err)
			return err
		}
	}
	edited := edit(lines)
	content := strings.Join(edited, "\n")
	if content != "" {
		content += "\n"
	}
	f, err := os.CreateTemp("", "gitstead-crontab-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(content)
	if err != nil {
		f.Close()
		return err
	}
	err = f.Close()
	if err != nil {
		return err
	}
	_, err = h.Run(ctx, "crontab", f.Name())
	return err
}

// crontab returns the current crontab's lines. Having none is an empty
// crontab; any other failure is an error, so a transient one can't make an
// edit drop everyone else's jobs.
func (h Host) crontab(ctx context.Context) ([]string, error) {
	out, err := h.Run(ctx, "crontab", "-l")
	if err != nil {
		if strings.Contains(err.Error(), "no crontab for") {
			return nil, nil
		}
		err = fmt.Errorf("reading the crontab: %w", err)
		return nil, err
	}
	text := strings.TrimRight(string(out), "\n")
	if text == "" {
		return nil, nil
	}
	lines := strings.Split(text, "\n")
	return lines, nil
}

func (h Host) backupCrontab(lines []string) error {
	err := os.MkdirAll(h.BackupDir, 0o700)
	if err != nil {
		return err
	}
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	stamp := now().UTC().Format("20060102T150405Z")
	path := filepath.Join(h.BackupDir, "crontab-"+stamp+".bak")
	content := strings.Join(lines, "\n") + "\n"
	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		return err
	}
	err = h.pruneCrontabBackups()
	return err
}

// crontabBackups is how many copies of the crontab BackupDir keeps. Every
// edit saves one and nothing else removes them.
const crontabBackups = 10

// pruneCrontabBackups removes all but the newest crontabBackups copies. A
// copy's name carries its UTC time, so name order is age order.
func (h Host) pruneCrontabBackups() error {
	backups := glob(h.BackupDir, "crontab-*.bak")
	slices.Sort(backups)
	excess := len(backups) - crontabBackups
	if excess <= 0 {
		return nil
	}
	for _, path := range backups[:excess] {
		err := removeIfPresent(path)
		if err != nil {
			return err
		}
	}
	return nil
}

func withoutMarker(lines []string, marker string) []string {
	var kept []string
	for _, l := range lines {
		if !strings.HasSuffix(strings.TrimSpace(l), marker) {
			kept = append(kept, l)
		}
	}
	return kept
}

// Lingering reports whether systemd keeps user's timers running while they
// are logged out.
func (h Host) Lingering(ctx context.Context, user string) (bool, error) {
	out, err := h.Run(ctx, "loginctl", "show-user", user, "--property=Linger", "--value")
	if err != nil {
		return false, err
	}
	lingering := strings.TrimSpace(string(out)) == "yes"
	return lingering, nil
}

// EnableLingering makes systemd keep user's timers running while they are
// logged out.
func (h Host) EnableLingering(ctx context.Context, user string) error {
	_, err := h.Run(ctx, "loginctl", "enable-linger", user)
	return err
}

func writeFile(path, content string) error {
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		return err
	}
	err = os.WriteFile(path, []byte(content), 0o644)
	return err
}

func removeIfPresent(path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		err = fmt.Errorf("removing %s: %w", path, err)
		return err
	}
	return nil
}

func indent(s string) string {
	var b strings.Builder
	body := strings.TrimRight(s, "\n")
	for _, l := range strings.Split(body, "\n") {
		b.WriteString("    " + l + "\n")
	}
	indented := b.String()
	return indented
}
