package cmd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/huh/v2"
	"gopkg.in/yaml.v3"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/discovery"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/inventory"
	"github.com/ashtonian/gitstead/internal/scheduler"
	"github.com/ashtonian/gitstead/internal/schedules"
	"github.com/ashtonian/gitstead/internal/setup"
)

// SetupCmd walks through setting gitstead up, or changing an existing setup.
type SetupCmd struct {
	Yes         bool   `help:"Accept the detected and recommended answers without asking."`
	Answers     string `help:"Read the answers from this YAML file instead of asking." type:"path"`
	SaveAnswers string `help:"Also write the answers to this file, to repeat this setup elsewhere." name:"save-answers" type:"path"`
	DryRun      bool   `help:"Show the config changes and checks; change nothing." name:"dry-run"`
	Offline     bool   `help:"Skip network checks: ssh -T and provider API calls."`

	// Set by bootstrap, which clones and installs the agent itself.
	noSchedule, noClone bool
}

func (c *SetupCmd) Run(ctx context.Context, rt *Runtime) error {
	interactive := !c.Yes && c.Answers == ""
	if interactive && (rt.JSON || !isTerminal(rt.In)) {
		err := errors.New("setup asks questions, so it needs a terminal; use --yes to accept the recommended answers, or --answers <file>")
		return err
	}
	home := setup.HomeDir()
	configPath := rt.ConfigPath()
	existing, err := existingConfig(ctx, configPath)
	if err != nil {
		return err
	}
	// The file to write may not exist yet, so a config that doesn't load is no
	// error here; existingConfig refused one that is there and invalid.
	s, _ := open(ctx, rt)
	if s.st == nil {
		return s.stErr
	}
	st := s.st
	tracked := map[string]bool{}
	for _, r := range st.Repos {
		tracked[r.LocalPath] = true
	}

	fmt.Fprintln(rt.Out, "Looking at this machine: gh accounts, SSH keys and config, git identities, existing clones...")
	det := (&setup.Detector{Home: home, Run: setup.ExecRunner, RunCombined: setup.ExecCombinedRunner, Probe: !c.Offline,
		AccountsInclude: inventory.AccountsIncludeFile()}).Detect(ctx)
	installed := st.Schedules[scheduler.DefaultName]
	if installed != nil {
		det.Schedule = &setup.InstalledSchedule{Interval: installed.Interval}
	}
	service, err := rt.schedules(st)
	if err != nil {
		err = fmt.Errorf("looking for a background sync another tool installed: %w", err)
		return err
	}
	others, err := service.Unmanaged(ctx, scheduler.DefaultName)
	if err != nil {
		err = fmt.Errorf("looking for a background sync another tool installed: %w", err)
		return err
	}
	if len(others) > 0 {
		det.OtherSchedule = fmt.Sprintf("%s (%s)", others[0].Job(), schedules.DefinitionsWhere(others, rt.home()))
	}

	var answers setup.Answers
	switch {
	case c.Answers != "":
		answers, err = readAnswers(c.Answers)
		if err != nil {
			return err
		}
	case interactive:
		answers, err = askSetup(ctx, rt, det, setup.Defaults(det, existing, home), tracked, home, !c.Offline)
		if err != nil {
			if errors.Is(err, huh.ErrUserAborted) {
				fmt.Fprintln(rt.Out, "Setup cancelled; nothing changed.")
				return nil
			}
			return err
		}
	default:
		answers = setup.Defaults(det, existing, home)
		for _, clone := range setup.AdoptCandidates(det, answers, tracked, home) {
			if setup.UnderBaseDir(clone, answers, home) {
				answers.Adopt = append(answers.Adopt, clone.Path)
			}
		}
	}

	answers.Adopt = slices.DeleteFunc(answers.Adopt, func(p string) bool { return tracked[p] })
	if c.noSchedule || det.OtherSchedule != "" {
		answers.Schedule, det.Schedule = false, nil // left alone
	}
	if c.noClone {
		answers.Clone = false
	}
	if det.ShellRC == nil {
		answers.Shell = false
	}

	doc, err := config.OpenDocument(configPath)
	if err != nil {
		return err
	}
	before, _ := os.ReadFile(configPath)
	err = setup.Render(doc, answers)
	if err != nil {
		return err
	}
	after, err := doc.Bytes()
	if err != nil {
		return err
	}
	candidate, err := doc.Check(ctx)
	if err != nil {
		err = fmt.Errorf("the answers make an invalid config: %w", err)
		return err
	}

	printSetupReview(rt.Out, rt.home(), configPath, before, after, answers, det)
	checks := (setup.Checker{Probe: !c.Offline, RunCombined: setup.ExecCombinedRunner}).Check(ctx, candidate)
	if answers.Schedule {
		checks = append(checks, setup.ScheduleChecks(candidate, rt.Getenv)...)
	}
	failed := printChecks(rt.Out, rt.home(), checks)
	// What setup did, as --json prints it: the config it wrote, or would.
	result := struct {
		Config  string        `json:"config"`
		Written bool          `json:"written"`
		Text    string        `json:"text"`
		Checks  []doctorCheck `json:"checks"`
		// Schedule is install-agent's result, when setup installed or
		// removed the background sync; Steps are the results of the other
		// steps after the config was written, by name.
		Schedule json.RawMessage            `json:"schedule,omitempty"`
		Steps    map[string]json.RawMessage `json:"steps,omitempty"`
		// OtherSchedule is the background sync another tool installed,
		// which setup left alone.
		OtherSchedule string `json:"other_schedule,omitempty"`
	}{Config: configPath, Text: string(after), Checks: []doctorCheck{}, OtherSchedule: det.OtherSchedule}
	for _, ch := range checks {
		result.Checks = append(result.Checks, doctorCheck{Level: string(ch.Status), Message: ch.Message})
	}
	if c.DryRun {
		fmt.Fprintln(rt.Out, "\nDry run: nothing written.")
		err = rt.finish(result, nil)
		return err
	}
	if interactive {
		write := true
		title := "Write this config and continue?"
		if failed > 0 {
			title = fmt.Sprintf("%d check(s) failed. Write this config anyway?", failed)
		}
		err = rt.runForm(huh.NewForm(huh.NewGroup(huh.NewConfirm().Title(title).Value(&write))))
		if err != nil || !write {
			fmt.Fprintln(rt.Out, "Nothing written.")
			return nil
		}
	}

	err = doc.Save(ctx)
	if err != nil {
		return err
	}
	result.Written = true
	fmt.Fprintf(rt.Out, "Wrote %s\n", rt.tildify(configPath))
	// What follows runs on the config just written, not the one this
	// command started with.
	_, err = rt.ReloadConfig(ctx)
	if err != nil {
		return err
	}
	if c.SaveAnswers != "" {
		err = writeAnswers(config.ExpandHome(c.SaveAnswers), answers)
		if err != nil {
			return err
		}
		fmt.Fprintf(rt.Out, "Answers saved to %s; repeat this setup with `gitstead setup --answers %s`.\n", c.SaveAnswers, c.SaveAnswers)
	}

	done, err := afterSetup(ctx, rt, candidate, answers, det)
	result.Schedule, result.Steps = done.schedule, done.steps
	printSetupDone(rt.Out, rt.home(), configPath, answers, det, done)
	err = rt.finish(result, errors.Join(err, outcome(failed, len(checks), "setup checks failed")))
	return err
}

// setupDone is what afterSetup did: the steps it ran and those that failed,
// by name, each one's result under --json, and the background sync's.
type setupDone struct {
	ran, failed []string
	steps       map[string]json.RawMessage
	schedule    json.RawMessage
}

// afterSetup carries out the answers beyond the config: it adopts the chosen
// clones, makes each account's identity git's own under its folders, adds the
// shell integration, clones, and installs or removes the background sync --
// last, so its first run doesn't race the clone. A step that fails is
// reported and the rest still run; the error names each one.
func afterSetup(ctx context.Context, rt *Runtime, cfg *config.Config, a setup.Answers, det setup.Detected) (setupDone, error) {
	done := setupDone{steps: map[string]json.RawMessage{}}
	var errs []error
	step := func(name, title string, run func(context.Context, *Runtime) error) json.RawMessage {
		fmt.Fprintf(rt.Out, "\n==> %s\n", title)
		done.ran = append(done.ran, name)
		doc, err := rt.captured(ctx, run)
		if len(doc) > 0 {
			done.steps[name] = doc
		}
		if err != nil {
			done.failed = append(done.failed, name)
			errs = append(errs, fmt.Errorf("%s: %w", title, err))
			fmt.Fprintf(rt.Err, "  %s failed: %v\n", title, err)
		}
		return doc
	}

	if len(a.Adopt) > 0 {
		step("adopt", fmt.Sprintf("Tracking %d existing clone(s) where they are", len(a.Adopt)), func(ctx context.Context, rt *Runtime) error {
			st, err := rt.LoadState()
			if err != nil {
				return err
			}
			service := rt.inventory(ctx, cfg, st)
			failed := 0
			for _, path := range a.Adopt {
				added, adoptErr := service.Adopt(ctx, path, inventory.AdoptOptions{}, addReporter{rt})
				err = addedOutcome(added, adoptErr)
				if err != nil {
					fmt.Fprintf(rt.Err, "  %s: %v\n", rt.tildify(path), err)
					failed++
				}
			}
			err = outcome(failed, len(a.Adopt), "clones could not be adopted")
			return err
		})
	}
	if a.GitIncludes {
		step("git_includes", "Giving each account's identity to repos you clone yourself under its folders",
			(&AccountsGitconfigCmd{Install: true}).Run)
	}
	if a.Shell && det.ShellRC != nil {
		rc := *det.ShellRC
		step("shell", "Adding gitstead to "+rt.tildify(rc.Path), func(ctx context.Context, rt *Runtime) error {
			err := rc.Install()
			if err != nil {
				return err
			}
			fmt.Fprintf(rt.Out, "  %s\n", rc.Line())
			err = rt.finish(map[string]string{"shell": rc.Shell, "file": rc.Path, "line": rc.Line()}, nil)
			return err
		})
	}
	if a.Clone && len(cfg.Discovery) > 0 {
		step("clone", "Cloning what your accounts track", (&DiscoverCmd{Apply: true}).Run)
	}
	switch {
	case a.Schedule:
		agent := &InstallAgentCmd{Interval: a.Interval(), Linger: a.Linger}
		done.schedule = step("schedule", "Installing the background sync, every "+human.Interval(a.Interval()), agent.Run)
	case det.Schedule != nil:
		agent := &InstallAgentCmd{Uninstall: true}
		done.schedule = step("schedule", "Removing the background sync", agent.Run)
	}
	err := errors.Join(errs...)
	return done, err
}

// printSetupDone says what setup set up and what to do next.
func printSetupDone(out io.Writer, home, configPath string, a setup.Answers, det setup.Detected, done setupDone) {
	ok := func(step string) bool {
		succeeded := slices.Contains(done.ran, step) && !slices.Contains(done.failed, step)
		return succeeded
	}
	fmt.Fprintln(out, "\nSetup done:")
	fmt.Fprintf(out, "  config             %s\n", human.Tildify(configPath, home))
	if ok("clone") {
		fmt.Fprintf(out, "  repos              cloned under %s\n", a.BaseDir)
	}
	switch {
	case det.OtherSchedule != "":
		fmt.Fprintf(out, "  background sync    another tool's, left alone: %s\n", det.OtherSchedule)
	case a.Schedule && ok("schedule"):
		fmt.Fprintf(out, "  background sync    every %s; `gitstead install-agent --list` shows it\n", human.Interval(a.Interval()))
	case !a.Schedule:
		fmt.Fprintln(out, "  background sync    off; `gitstead install-agent` turns it on")
	}
	if ok("git_includes") {
		fmt.Fprintln(out, "  git identities     each account's, under its folders (`gitstead accounts ls` lists them)")
	}
	if ok("shell") {
		fmt.Fprintf(out, "  shell              open a new terminal (or `exec %s`) for `gitstead cd` and tab completion\n", det.ShellRC.Shell)
	}
	if len(done.failed) > 0 {
		fmt.Fprintf(out, "  not done           %s (above); run setup again once fixed\n", strings.Join(done.failed, ", "))
	}
	fmt.Fprintln(out, "\nNext:")
	if !ok("clone") {
		fmt.Fprintln(out, "  gitstead plan              what config would clone and change; `gitstead apply` does it")
	}
	fmt.Fprintln(out, "  gitstead status            what gitstead tracks, and how each repo is")
	fmt.Fprintln(out, "  gitstead cd <name>         jump to a repo (`gitstead open <name>` opens it in your editor)")
	if a.Workspaces != nil {
		fmt.Fprintln(out, "  gitstead ws create <name> --repo <repo> --save, then gitstead ws open <name>   give a repo its agents")
	}
	fmt.Fprintln(out, "  gitstead doctor            if anything looks wrong")
}

// existingConfig loads the config at path, with its fragments, or nil if
// there is none yet. It is the top level, without this machine's machines:
// section: setup writes its answers to the top level.
func existingConfig(ctx context.Context, path string) (*config.Config, error) {
	files, err := config.FilesFor(path)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}
	cfg, err := config.Load(ctx, path, config.WithOptionalFile())
	if err != nil {
		err = fmt.Errorf("%s is invalid; fix it or move it aside before running setup: %w", path, err)
		return nil, err
	}
	topLevel := cfg.TopLevel()
	return topLevel, nil
}

func readAnswers(path string) (setup.Answers, error) {
	var a setup.Answers
	data, err := os.ReadFile(config.ExpandHome(path))
	if err != nil {
		return a, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err = dec.Decode(&a)
	if err != nil {
		err = fmt.Errorf("reading answers %s: %w", path, err)
		return a, err
	}
	err = a.Validate()
	return a, err
}

func writeAnswers(path string, a setup.Answers) error {
	data, err := yaml.Marshal(a)
	if err != nil {
		return err
	}
	err = os.WriteFile(path, data, 0o600)
	return err
}

func printSetupReview(out io.Writer, home, path string, before, after []byte, a setup.Answers, det setup.Detected) {
	fmt.Fprintf(out, "\nChanges to %s:\n", human.Tildify(path, home))
	d := configDiff(before, after)
	if d != "" {
		fmt.Fprintln(out, d)
	} else {
		fmt.Fprintln(out, "  (none)")
	}
	if len(a.Adopt) > 0 {
		fmt.Fprintf(out, "\nTrack %d existing clone(s) where they are:\n", len(a.Adopt))
		for _, p := range a.Adopt {
			fmt.Fprintf(out, "  + %s\n", human.Tildify(p, home))
		}
	}
	var then []string
	if a.GitIncludes {
		then = append(then, fmt.Sprintf("give each account's identity to repos you clone yourself under its folders: write %s and include it from your global git config", human.Tildify(inventory.AccountsIncludeFile(), home)))
	}
	if a.Shell && det.ShellRC != nil {
		then = append(then, fmt.Sprintf("add `gitstead cd` and tab completion to %s", human.Tildify(det.ShellRC.Path, home)))
	}
	if a.Clone {
		then = append(then, "clone what your accounts track (gitstead discover --apply)")
	}
	switch {
	case det.OtherSchedule != "":
		then = append(then, "leave the background sync alone: another tool installed it, "+det.OtherSchedule)
	case a.Schedule:
		then = append(then, "install the background sync: `gitstead sync` every "+human.Interval(a.Interval()))
	case det.Schedule != nil:
		then = append(then, "remove the background sync")
	}
	if len(then) > 0 {
		fmt.Fprintln(out, "\nThen:")
		for _, t := range then {
			fmt.Fprintf(out, "  - %s\n", t)
		}
	}
}

func printChecks(out io.Writer, home string, checks []setup.Check) (failed int) {
	if len(checks) == 0 {
		return 0
	}
	fmt.Fprintln(out, "\nChecks:")
	for _, c := range checks {
		label := map[setup.Status]string{setup.Pass: "ok  ", setup.Info: "--  ", setup.Warn: "WARN", setup.Fail: "FAIL"}[c.Status]
		fmt.Fprintf(out, "  %s %s\n", label, human.Tildify(c.Message, home))
		if c.Status == setup.Fail {
			failed++
		}
	}
	return failed
}

// configDiff renders the change from before to after as a unified diff,
// using git so no diff library is needed.
func configDiff(before, after []byte) string {
	dir, err := os.MkdirTemp("", "gitstead-diff-")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(dir)
	a, b := filepath.Join(dir, "now"), filepath.Join(dir, "after")
	_ = os.WriteFile(a, before, 0o600)
	_ = os.WriteFile(b, after, 0o600)
	out, _ := exec.Command("git", "--no-pager", "diff", "--no-index", "--no-color", "--", a, b).Output()
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "@@") {
			changes := strings.Join(lines[i:], "\n")
			return changes
		}
	}
	return ""
}

// askSetup asks the setup questions, starting from defaults.
func askSetup(ctx context.Context, rt *Runtime, det setup.Detected, a setup.Answers, tracked map[string]bool, home string, online bool) (setup.Answers, error) {
	err := askLayout(rt, det, &a, home)
	if err != nil {
		return a, err
	}
	found := map[string]int{}
	err = askAccounts(ctx, rt, det, &a, online, found)
	if err != nil {
		return a, err
	}
	err = askFeatures(rt, &a, det)
	if err != nil {
		return a, err
	}
	err = askWorkspaces(rt, det, &a)
	if err != nil {
		return a, err
	}
	if a.Schedule {
		err = askSchedule(rt, &a)
		if err != nil {
			return a, err
		}
	}
	err = askAdopt(rt, det, &a, tracked, home)
	if err != nil {
		return a, err
	}
	err = askFinish(rt, det, &a, found)
	return a, err
}

// askSchedule asks how often the background sync runs, and on Linux whether
// it keeps running while you are logged out.
func askSchedule(rt *Runtime, a *setup.Answers) error {
	interval := human.Interval(a.Interval())
	intervals := []string{"5m", "10m", "15m", "30m", "1h", "2h", "6h"}
	if !slices.Contains(intervals, interval) {
		intervals = append(intervals, interval)
	}
	fields := []huh.Field{huh.NewSelect[string]().Title("How often should it sync?").
		Description("Each run fetches what changed, backs up uncommitted work and clones what's new; a quiet repo costs little.").
		Options(huh.NewOptions(intervals...)...).Value(&interval)}
	if scheduler.DefaultKind() == scheduler.Systemd {
		fields = append(fields, huh.NewConfirm().Title("Keep syncing while you are logged out?").
			Description("Enables lingering (loginctl enable-linger); without it the timer stops at logout. Recommended.").
			Value(&a.Linger))
	}
	err := rt.runForm(huh.NewForm(huh.NewGroup(fields...)))
	if err != nil {
		return err
	}
	a.ScheduleInterval = interval
	return nil
}

// askFinish asks about what setup does beyond the config: your shell, your
// global git config, and cloning now. found is how many repos each account's
// rules found, for the accounts whose rules were looked up.
func askFinish(rt *Runtime, det setup.Detected, a *setup.Answers, found map[string]int) error {
	var fields []huh.Field
	switch {
	case det.ShellRC != nil && det.ShellIntegrated:
		a.Shell = false
	case det.ShellRC != nil:
		fields = append(fields, huh.NewConfirm().
			Title("Add `gitstead cd` and tab completion to your shell?").
			Description(fmt.Sprintf("Adds one line to %s: %s", rt.tildify(det.ShellRC.Path), det.ShellRC.Line())).
			Value(&a.Shell))
	}
	if len(a.Accounts) > 0 && !det.GitIncludes {
		fields = append(fields, huh.NewConfirm().
			Title("Use each account's identity in repos you clone yourself?").
			Description("gitstead sets it in the repos it clones. This covers the rest, under each account's folders, "+
				"with includeIf: one include.path line in your global git config. Recommended with several accounts.").
			Value(&a.GitIncludes))
	}
	total, known := foundTotal(a.Accounts, found)
	nothingToClone := known && total == 0
	if nothingToClone {
		a.Clone = false
	}
	if len(a.Accounts) > 0 && !nothingToClone {
		title := "Clone the repos your accounts track now?"
		if known {
			title = fmt.Sprintf("Clone the %d %s your accounts track now?", total, human.Plural(total, "repo", "repos"))
		}
		later := "Otherwise `gitstead apply` does it, or `gitstead sync`."
		if a.Schedule {
			later = "Otherwise the first background sync does it, or `gitstead apply`."
		}
		fields = append(fields, huh.NewConfirm().
			Title(title).
			Description("Repos already here are left as they are. "+later).
			Value(&a.Clone))
	}
	if len(fields) == 0 {
		return nil
	}
	err := rt.runForm(huh.NewForm(huh.NewGroup(fields...)))
	return err
}

func askLayout(rt *Runtime, det setup.Detected, a *setup.Answers, home string) error {
	found := fmt.Sprintf("Found %d gh %s, %d SSH %s, %d git %s and %d %s.",
		len(det.GH), human.Plural(len(det.GH), "account", "accounts"), len(det.SSHKeys), human.Plural(len(det.SSHKeys), "key", "keys"),
		len(det.Identities), human.Plural(len(det.Identities), "identity", "identities"), len(det.Clones), human.Plural(len(det.Clones), "clone", "clones"))
	if det.Layout.Matches > 0 {
		found += fmt.Sprintf("\n%d of your clones already sit in %s as %s.", det.Layout.Matches, rt.tildify(det.Layout.BaseDir), det.Layout.Layout)
	}
	layouts := []huh.Option[string]{
		huh.NewOption("owner/name       e.g. acme/api", "owner/name"),
		huh.NewOption("host/owner/name  e.g. github.com/acme/api", "host/owner/name"),
		huh.NewOption("name             e.g. api (two repos with one name can't both live there)", "name"),
	}
	if a.Layout == "custom" {
		layouts = append(layouts, huh.NewOption("keep my path_template", "custom"))
	}
	err := rt.runForm(huh.NewForm(huh.NewGroup(
		huh.NewNote().Title("gitstead setup").Description(found+"\n\nEach answer starts at what was found; nothing is written until you confirm the review."),
		huh.NewInput().Title("Where should repos live?").Value(&a.BaseDir).Validate(nonEmpty),
		huh.NewSelect[string]().Title("How are they laid out under it?").Options(layouts...).Value(&a.Layout),
	)))
	return err
}

// foundTotal is how many repos the accounts' rules found, and whether every
// account's were looked up.
func foundTotal(accounts []setup.Account, found map[string]int) (int, bool) {
	total := 0
	for _, acct := range accounts {
		n, ok := found[acct.Name]
		if !ok {
			return 0, false
		}
		total += n
	}
	return total, true
}

func askAccounts(ctx context.Context, rt *Runtime, det setup.Detected, a *setup.Answers, online bool, found map[string]int) error {
	if len(a.Accounts) > 0 {
		var keep []string
		var opts []huh.Option[string]
		for _, acct := range a.Accounts {
			opts = append(opts, huh.NewOption(fmt.Sprintf("%s on %s", cmp.Or(acct.Login, acct.Name), acct.Host), acct.Name).Selected(true))
			keep = append(keep, acct.Name)
		}
		err := rt.runForm(huh.NewForm(huh.NewGroup(huh.NewMultiSelect[string]().
			Title("Which accounts should gitstead manage?").
			Description("Each one gets its own token, SSH key and commit identity in the repos it covers.").
			Options(opts...).Value(&keep))))
		if err != nil {
			return err
		}
		a.Accounts = slices.DeleteFunc(a.Accounts, func(acct setup.Account) bool {
			dropped := !slices.Contains(keep, acct.Name)
			return dropped
		})
	}
	for {
		add := false
		description := "For GitLab, Gitea/Forgejo, or a GitHub account gh isn't logged in to."
		if len(a.Accounts) == 0 {
			description = "None found. Without an account gitstead still manages the clones you adopt; add one to discover repos from a provider."
		}
		err := rt.runForm(huh.NewForm(huh.NewGroup(huh.NewConfirm().
			Title("Add an account by hand?").
			Description(description).
			Value(&add))))
		if err != nil {
			return err
		}
		if !add {
			break
		}
		acct, err := askNewAccount(rt)
		if err != nil {
			return err
		}
		a.Accounts = append(a.Accounts, acct)
	}
	for i := range a.Accounts {
		err := askAccount(ctx, rt, det, &a.Accounts[i], online, found)
		if err != nil {
			return err
		}
	}
	return nil
}

func askNewAccount(rt *Runtime) (setup.Account, error) {
	acct := setup.Account{Type: "github", Host: "github.com", Protocol: "ssh"}
	var token string
	err := rt.runForm(huh.NewForm(huh.NewGroup(
		huh.NewSelect[string]().Title("Provider").Options(
			huh.NewOption("GitHub or GitHub Enterprise", "github"),
			huh.NewOption("GitLab", "gitlab"),
			huh.NewOption("Gitea or Forgejo", "gitea")).Value(&acct.Type),
		huh.NewInput().Title("Host").Description("github.com, gitlab.com, or your server's name").Value(&acct.Host).Validate(nonEmpty),
		huh.NewInput().Title("Your login there").Value(&acct.Login).Validate(nonEmpty),
		huh.NewInput().Title("API token").
			Description("An environment variable holding it (MY_TOKEN), or a command that prints it (op read ..., glab auth token ...).").
			Value(&token).Validate(nonEmpty),
	)))
	acct.Name = acct.Login
	if acct.Host != "github.com" && acct.Host != "gitlab.com" {
		acct.URL = "https://" + acct.Host
	}
	if strings.ContainsAny(token, " /") {
		acct.TokenCommand = token
	} else {
		acct.TokenEnv = token
	}
	acct.Track = []setup.Track{{Owner: acct.Login, Kind: "self"}}
	return acct, err
}

func askAccount(ctx context.Context, rt *Runtime, det setup.Detected, acct *setup.Account, online bool, found map[string]int) error {
	title := fmt.Sprintf("Account %s on %s", cmp.Or(acct.Login, acct.Name), acct.Host)
	err := rt.runForm(huh.NewForm(huh.NewGroup(
		huh.NewNote().Title(title),
		huh.NewInput().Title("Name for this account in gitstead").Value(&acct.Name).Validate(nonEmpty),
	)))
	if err != nil {
		return err
	}
	// Choose what to track until what it finds is what you want.
	for {
		err = askTrack(ctx, rt, acct, online)
		if err != nil {
			return err
		}
		if !online || len(acct.Track) == 0 {
			break
		}
		n, keep, previewErr := previewTrack(ctx, rt, acct)
		if previewErr != nil {
			return previewErr
		}
		if keep {
			if n >= 0 {
				found[acct.Name] = n
			}
			break
		}
	}

	keyChoice := acct.SSHKey
	if acct.Protocol == "https" {
		keyChoice = "https"
	}
	keyOpts := []huh.Option[string]{huh.NewOption("ssh with your agent or default keys", "")}
	for _, k := range det.SSHKeys {
		label := rt.tildify(k.Path)
		login := k.Logins[acct.Host]
		if login != "" {
			label += "  (signs in as " + login + ")"
		} else if k.Comment != "" {
			label += "  (" + k.Comment + ")"
		}
		keyOpts = append(keyOpts, huh.NewOption(label, k.Path))
	}
	keyOpts = append(keyOpts, huh.NewOption("https, through git's credential helper", "https"))

	identity := identityKey(acct.Git)
	idOpts := []huh.Option[string]{huh.NewOption("your global git identity", "")}
	for _, id := range det.Identities {
		idOpts = append(idOpts, huh.NewOption(fmt.Sprintf("%s <%s>  (%s)", id.Name, id.Email, id.Where), identityKey(config.GitIdentity{Name: id.Name, Email: id.Email})))
	}
	if identity != "" && !slices.ContainsFunc(idOpts, func(o huh.Option[string]) bool {
		same := o.Value == identity
		return same
	}) {
		idOpts = append(idOpts, huh.NewOption(fmt.Sprintf("%s <%s>", acct.Git.Name, acct.Git.Email), identity))
	}
	idOpts = append(idOpts, huh.NewOption("enter another", "other"))

	signing := cmp.Or(acct.Signing.Mode, "inherit")
	err = rt.runForm(huh.NewForm(huh.NewGroup(
		huh.NewSelect[string]().Title("How should git reach "+acct.Host+"?").Options(keyOpts...).Value(&keyChoice),
		huh.NewSelect[string]().Title("Commit as").Description("Written into each repo the account covers, so you and your agents commit as this account.").Options(idOpts...).Value(&identity),
		huh.NewSelect[string]().Title("Signing").Options(
			huh.NewOption("leave it to your global git config", "inherit"),
			huh.NewOption("sign every commit and tag", "required"),
			huh.NewOption("never sign in these repos (agents never wait for a passphrase)", "off")).Value(&signing),
		huh.NewInput().Title("Put this account's repos somewhere else? (optional)").Placeholder("e.g. ~/work").Value(&acct.BaseDir),
	)))
	if err != nil {
		return err
	}

	acct.SSHKey, acct.Protocol = keyChoice, "ssh"
	if keyChoice == "https" {
		acct.SSHKey, acct.Protocol = "", "https"
	}
	acct.SSHKey = rt.tildify(acct.SSHKey)
	switch identity {
	case "":
		acct.Git = config.GitIdentity{}
	case "other":
		err = rt.runForm(huh.NewForm(huh.NewGroup(
			huh.NewInput().Title("Commit name").Value(&acct.Git.Name),
			huh.NewInput().Title("Commit email").Value(&acct.Git.Email).Validate(nonEmpty),
		)))
		if err != nil {
			return err
		}
	default:
		name, email, _ := strings.Cut(identity, "\x00")
		acct.Git = config.GitIdentity{Name: name, Email: email}
	}

	acct.Signing.Mode = signing
	if signing == "required" {
		if acct.Signing.Key == "" && acct.SSHKey != "" {
			acct.Signing.Key = acct.SSHKey + ".pub"
		}
		err = rt.runForm(huh.NewForm(huh.NewGroup(huh.NewInput().
			Title("Signing key").
			Description("An SSH public key (.pub or key::...) signs with SSH; a GPG key ID signs with GPG.").
			Value(&acct.Signing.Key).Validate(nonEmpty))))
		if err != nil {
			return err
		}
	} else if signing == "inherit" {
		acct.Signing = config.Signing{}
	}
	return nil
}

// askTrack chooses which owners' repos an account tracks, from the
// provider's list when it can be fetched.
func askTrack(ctx context.Context, rt *Runtime, acct *setup.Account, online bool) error {
	var owners []discovery.Owner
	if online {
		owners, _ = discovery.ListOwners(ctx, config.Provider{Name: acct.Name, Type: acct.Type, URL: acct.URL,
			TokenCommand: acct.TokenCommand, TokenEnv: acct.TokenEnv}, config.Defaults().Sync.APITimeout)
	}
	if len(owners) == 0 {
		list := strings.Join(acct.Owners(), ", ")
		err := rt.runForm(huh.NewForm(huh.NewGroup(huh.NewInput().
			Title("Whose repos should this account track?").
			Description("Your login for your own repos, plus any organizations or groups, comma-separated.").
			Value(&list).Validate(nonEmpty))))
		if err != nil {
			return err
		}
		previous := acct.Track
		acct.Track = nil
		for _, o := range strings.Split(list, ",") {
			o = strings.TrimSpace(o)
			if o == "" {
				continue
			}
			kind := "org"
			if acct.Type == "gitlab" {
				kind = "group"
			}
			if strings.EqualFold(o, acct.Login) || acct.Login == "" && len(acct.Track) == 0 {
				kind = "self"
			}
			acct.Track = append(acct.Track, tracksFor(o, kind, previous)...)
		}
		err = askFilters(rt, acct)
		return err
	}

	var opts []huh.Option[string]
	var chosen []string
	for _, o := range owners {
		label := o.Login + "  (organization)"
		if o.Kind == "self" {
			label = o.Login + "  (your own repos, private ones included)"
			if acct.Login == "" {
				acct.Login = o.Login
			}
		} else if o.Kind == "group" {
			label = o.Login + "  (group)"
		}
		selected := acct.Tracks(o.Login) || o.Kind == "self" && len(acct.Track) == 0
		opts = append(opts, huh.NewOption(label, o.Login).Selected(selected))
		if selected {
			chosen = append(chosen, o.Login)
		}
	}
	err := rt.runForm(huh.NewForm(huh.NewGroup(huh.NewMultiSelect[string]().
		Title("Whose repos should this account track?").
		Description("Each one becomes a discovery rule; untick one later to stop tracking it.").
		Options(opts...).Filterable(true).Value(&chosen))))
	if err != nil {
		return err
	}
	previous := acct.Track
	acct.Track = nil
	for _, o := range owners {
		if slices.Contains(chosen, o.Login) {
			acct.Track = append(acct.Track, tracksFor(o.Login, o.Kind, previous)...)
		}
	}
	err = askFilters(rt, acct)
	return err
}

// tracksFor is what owner is tracked by: the tracks it had in previous --
// each a rule of its own, with its filters, so a re-run starts from them --
// or a new one when it had none.
func tracksFor(owner, kind string, previous []setup.Track) []setup.Track {
	var out []setup.Track
	for _, p := range previous {
		if strings.EqualFold(p.Owner, owner) {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		out = append(out, setup.Track{Owner: owner, Kind: kind})
	}
	return out
}

// previewTrack looks up what an account's rules find, shows it, and asks
// whether to track that, pick from the list, or choose again; picking off
// repos adds them to their rule's skip. It returns how many repos are
// tracked (-1 when the lookup failed) and false to choose again.
func previewTrack(ctx context.Context, rt *Runtime, acct *setup.Account) (int, bool, error) {
	provider, rules := acct.Discovery()
	cfg := config.Defaults()
	cfg.Providers, cfg.Discovery = []config.Provider{provider}, rules
	fmt.Fprintf(rt.Out, "Looking up what %s tracks...\n", acct.Name)
	lctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	results, discovered, err := discovery.RunDiscovery(lctx, cfg, "", "")
	cancel()
	if err != nil {
		fmt.Fprintf(rt.Out, "  Couldn't look it up (%v); `gitstead discover` shows it once the config is written.\n", err)
		return -1, true, nil
	}
	byRule := map[string][]string{}
	for _, r := range discovered {
		byRule[r.DiscoveredBy] = append(byRule[r.DiscoveredBy], r.Name)
	}
	type found struct {
		track int // index in acct.Track
		label string
		names []string
	}
	var lists []found
	failed := false
	for i, r := range results {
		label := r.Rule
		if i < len(acct.Track) {
			label = trackLabel(acct.Track[i])
		}
		if r.Err != nil {
			failed = true
			fmt.Fprintf(rt.Out, "  %s: couldn't list them: %v\n", label, r.Err)
			continue
		}
		names := byRule[r.Rule]
		slices.SortFunc(names, func(a, b string) int {
			order := strings.Compare(strings.ToLower(a), strings.ToLower(b))
			return order
		})
		fmt.Fprintf(rt.Out, "  %s: %d %s\n", label, len(names), human.Plural(len(names), "repo", "repos"))
		if i < len(acct.Track) && len(acct.Track[i].Names) > 1 && len(names) > 0 {
			fmt.Fprintf(rt.Out, "    by name: %s\n", matchCounts(acct.Track[i].Names, names))
		}
		if len(names) > 0 {
			fmt.Fprintf(rt.Out, "    %s\n", sample(names, 12))
			if i < len(acct.Track) {
				lists = append(lists, found{track: i, label: label, names: names})
			}
		}
		for _, w := range r.Warnings {
			fmt.Fprintf(rt.Out, "    warning: %s\n", w)
		}
	}
	n := len(discovered)
	choice, title := "keep", fmt.Sprintf("Track these %d repos with %s?", n, acct.Name)
	options := []huh.Option[string]{
		huh.NewOption("Yes, all of them", "keep"),
		huh.NewOption("Pick from the list", "pick"),
		huh.NewOption("No, change whose repos or the filters", "change"),
	}
	switch {
	case n == 1:
		title = "Track this repo with " + acct.Name + "?"
	case n == 0 && !failed:
		choice, title = "change", "Nothing matches. Keep it anyway?"
		options = slices.Delete(options, 1, 2)
	}
	err = rt.runField(huh.NewSelect[string]().
		Title(title).
		Description("Nothing is cloned yet: you choose that at the end.").
		Options(options...).Value(&choice))
	if err != nil {
		return n, false, err
	}
	switch choice {
	case "change":
		return n, false, nil
	case "pick":
		n = 0
		for _, l := range lists {
			kept, pickErr := pickRepos(rt, l.label, l.names)
			if pickErr != nil {
				return n, false, pickErr
			}
			t := &acct.Track[l.track]
			for _, name := range l.names {
				if !slices.Contains(kept, name) {
					t.Skip = append(t.Skip, name)
				}
			}
			n += len(kept)
		}
		fmt.Fprintf(rt.Out, "Tracking %d of %d. The ones you left out are skipped by name from now on; new matches are still found on every sync.\n",
			n, len(discovered))
	}
	if failed {
		return -1, true, nil
	}
	return n, true, nil
}

// pickRepos asks which of names to keep, every one ticked to start with.
func pickRepos(rt *Runtime, what string, names []string) ([]string, error) {
	kept := slices.Clone(names)
	opts := make([]huh.Option[string], len(names))
	for i, name := range names {
		opts[i] = huh.NewOption(name, name).Selected(true)
	}
	err := rt.runField(huh.NewMultiSelect[string]().
		Title(what).
		Description("Untick the ones to leave out; / filters the list.").
		Options(opts...).Filterable(true).Height(min(len(names)+2, 20)).
		Value(&kept))
	return kept, err
}

// matchCounts says how many of names each pattern matches, so a pattern
// that matches far more than meant stands out.
func matchCounts(patterns, names []string) string {
	counts := make([]string, len(patterns))
	for i, p := range patterns {
		n := 0
		for _, name := range names {
			if config.NameMatches([]string{p}, name) {
				n++
			}
		}
		counts[i] = fmt.Sprintf("%s %d", p, n)
	}
	summary := strings.Join(counts, ", ")
	return summary
}

// trackLabel names what a tracked owner covers: whose repos, and the filters.
func trackLabel(t setup.Track) string {
	label := t.Owner
	if t.Kind == "self" {
		label += " (your own repos)"
	}
	var filters []string
	if len(t.Names) > 0 {
		filters = append(filters, "named "+strings.Join(t.Names, " or "))
	}
	if t.NamePattern != "" {
		filters = append(filters, "matching "+t.NamePattern)
	}
	if len(t.Languages) > 0 {
		filters = append(filters, "in "+strings.Join(t.Languages, " or "))
	}
	if len(t.Topics) > 0 {
		filters = append(filters, "with topics "+strings.Join(t.Topics, " and "))
	}
	if len(t.Skip) > 0 {
		filters = append(filters, fmt.Sprintf("skipping %d by name", len(t.Skip)))
	}
	if len(filters) > 0 {
		label += ", " + strings.Join(filters, ", ")
	}
	return label
}

// sample is names joined, up to max of them, with how many more there are.
func sample(names []string, max int) string {
	if len(names) <= max {
		listed := strings.Join(names, ", ")
		return listed
	}
	shortened := fmt.Sprintf("%s, and %d more", strings.Join(names[:max], ", "), len(names)-max)
	return shortened
}

// askFilters offers to narrow each owner an account tracks to the repos
// whose names match some globs, in some languages, or with some topics; the
// answers become the filters of the owner's discovery rule.
func askFilters(rt *Runtime, acct *setup.Account) error {
	if len(acct.Track) == 0 {
		return nil
	}
	narrow := slices.ContainsFunc(acct.Track, setup.Track.Narrowed)
	err := rt.runField(huh.NewConfirm().Title("Track only some of their repos?").
		Description("Narrow each owner by name, language or topics. Otherwise every repo they own is tracked.").
		Value(&narrow))
	if err != nil {
		return err
	}
	for i := range acct.Track {
		t := &acct.Track[i]
		if !narrow {
			t.Languages, t.Topics, t.Names, t.NamePattern, t.Skip = nil, nil, nil, "", nil
			continue
		}
		names, languages, topics := strings.Join(t.Names, ", "), strings.Join(t.Languages, ", "), strings.Join(t.Topics, ", ")
		namesHelp := "Any of them, comma-separated. A word matches whole words of the name -- billing matches " +
			"billing-api and team-billing, not rebilling; with * it's a pattern over the whole name -- svc-* starts with svc-. Blank for any name."
		if t.NamePattern != "" {
			namesHelp += fmt.Sprintf(" Your config's name_pattern %q applies too.", t.NamePattern)
		}
		title := t.Owner + "'s repos"
		if t.Rule != "" && slices.ContainsFunc(acct.Track, func(o setup.Track) bool {
			sameOwner := o.Owner == t.Owner && o.Rule != t.Rule
			return sameOwner
		}) {
			title += " (rule " + t.Rule + ")"
		}
		err = rt.runForm(huh.NewForm(huh.NewGroup(
			huh.NewNote().Title(title),
			huh.NewInput().Title("Only names like").Description(namesHelp).Value(&names).Validate(validNameGlobs),
			huh.NewInput().Title("Only in these languages").Description("Any of them, comma-separated: Go, Rust. Blank for any language.").Value(&languages),
			huh.NewInput().Title("Only with these topics").Description("All of them, comma-separated. Blank for any topics.").Value(&topics),
		)))
		if err != nil {
			return err
		}
		t.Names, t.Languages, t.Topics = splitList(names), splitList(languages), splitList(topics)
	}
	return nil
}

// splitList splits a comma-separated answer, dropping blanks.
func splitList(s string) []string {
	var out []string
	for _, item := range strings.Split(s, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			out = append(out, item)
		}
	}
	return out
}

func validNameGlobs(s string) error {
	for _, g := range splitList(s) {
		err := config.CheckNameGlob(g)
		if err != nil {
			return err
		}
	}
	return nil
}

func askFeatures(rt *Runtime, a *setup.Answers, det setup.Detected) error {
	note := "Recommended answers are preselected; everything else stays off until you turn it on."
	var schedule []huh.Field
	if det.OtherSchedule != "" {
		note += " The background sync is another tool's, which setup leaves alone: " + det.OtherSchedule + "."
	} else {
		schedule = append(schedule, huh.NewConfirm().Title("Run sync in the background?").
			Description("Installs a launchd agent, systemd timer or cron entry that runs `gitstead sync`; you choose how often next. Recommended.").Value(&a.Schedule))
	}
	fields := []huh.Field{
		huh.NewNote().Title("Features").Description(note),
		huh.NewConfirm().Title("Back up uncommitted work during sync?").
			Description("Snapshots that never touch your working tree or the index lock. Recommended.").Value(&a.Backups),
	}
	fields = append(fields, schedule...)
	fields = append(fields,
		huh.NewConfirm().Title("Push backup refs to each repo's remote?").
			Description("Offsite copies of your backups under refs/gitstead/*; visible to anyone who can read the remote.").Value(&a.RemoteSync),
		huh.NewConfirm().Title("Fast-forward clones that are behind during sync?").
			Description("Only a branch with no local commits and no uncommitted changes, while no git command runs in it; anything else is left as it is.").Value(&a.Update),
		huh.NewSelect[string]().Title("When config changes, what may sync change by itself?").Options(
			huh.NewOption("everything except moving or deleting directories (recommended)", "safe"),
			huh.NewOption("everything, moves included", "all"),
			huh.NewOption("nothing; I'll run gitstead apply", "none")).Value(&a.ReconcileAuto),
		huh.NewSelect[string]().Title("When a repo disappears upstream").Options(
			huh.NewOption("mark it stale and keep it (recommended)", "mark_stale"),
			huh.NewOption("stop tracking it after 30 days; keep the files", "remove"),
			huh.NewOption("after 30 days, stop tracking it and move its clone into the archive", "archive"),
			huh.NewOption("after 30 days, archive its unique work and delete it", "remove_and_delete"),
			huh.NewOption("ignore it", "ignore")).Value(&a.Cleanup),
	)
	err := rt.runForm(huh.NewForm(huh.NewGroup(fields...)))
	return err
}

// askWorkspaces asks whether to run coding agents in workspaces and, if so,
// with which agents, how many per workspace, where, and opened by what.
func askWorkspaces(rt *Runtime, det setup.Detected, a *setup.Answers) error {
	on := a.Workspaces != nil
	desc := "Each agent works in a copy of its own -- a worktree of the repo on a branch of its own -- and gitstead opens them side by side in tmux, iTerm or Muxy."
	if len(det.Agents) > 0 {
		var names []string
		for _, p := range det.Agents {
			names = append(names, p.Name)
		}
		desc += " Found " + strings.Join(names, " and ") + " on your PATH."
	}
	err := rt.runField(huh.NewConfirm().Title("Run coding agents in workspaces?").Description(desc).Value(&on))
	if err != nil {
		return err
	}
	if !on {
		a.Workspaces = nil
		return nil
	}
	w := a.Workspaces
	if w == nil {
		w = &setup.Workspaces{Root: "~/workspaces", Agents: 2, Launcher: "auto"}
	}
	known := slices.Clone(w.Profiles)
	for _, p := range det.Agents {
		if !slices.ContainsFunc(known, func(k config.AgentProfile) bool {
			matched := k.Name == p.Name
			return matched
		}) {
			known = append(known, p)
		}
	}
	var chosen []string
	var profileOpts []huh.Option[string]
	for _, p := range known {
		selected := len(w.Profiles) == 0 || slices.ContainsFunc(w.Profiles, func(k config.AgentProfile) bool {
			matched := k.Name == p.Name
			return matched
		})
		profileOpts = append(profileOpts, huh.NewOption(fmt.Sprintf("%s  (%s)", p.Name, p.Command), p.Name).Selected(selected))
		if selected {
			chosen = append(chosen, p.Name)
		}
	}
	agents := strconv.Itoa(w.Agents)
	launcherOpts := []huh.Option[string]{huh.NewOption("auto: tmux inside tmux, Muxy inside Muxy, iTerm inside iTerm, else tmux (recommended)", "auto")}
	for _, l := range det.Launchers {
		launcherOpts = append(launcherOpts, huh.NewOption(l, l))
	}
	if w.Launcher != "auto" && !slices.Contains(det.Launchers, w.Launcher) {
		launcherOpts = append(launcherOpts, huh.NewOption(w.Launcher, w.Launcher))
	}
	var customName, customCommand string
	fields := []huh.Field{
		huh.NewInput().Title("Where should workspaces live?").Value(&w.Root).Validate(nonEmpty),
		huh.NewSelect[string]().Title("How many agents per workspace?").Options(huh.NewOptions("1", "2", "3", "4", "6", "8")...).Value(&agents),
	}
	if len(profileOpts) > 0 {
		fields = append(fields, huh.NewMultiSelect[string]().Title("Which agents?").Options(profileOpts...).Value(&chosen))
	}
	fields = append(fields,
		huh.NewInput().Title("Another agent command?").
			Description("Typed into an interactive shell, so a shell function or alias such as a claude wrapper works. Blank for none.").
			Value(&customCommand),
		huh.NewInput().Title("Its name").Description("How fleets and `ws open --agent` refer to it.").Value(&customName),
		huh.NewSelect[string]().Title("What opens the agents' terminals?").Options(launcherOpts...).Value(&w.Launcher),
	)
	err = rt.runForm(huh.NewForm(huh.NewGroup(fields...)))
	if err != nil {
		return err
	}

	w.Profiles = slices.DeleteFunc(known, func(p config.AgentProfile) bool {
		matched := !slices.Contains(chosen, p.Name)
		return matched
	})
	cmd := strings.TrimSpace(customCommand)
	if cmd != "" {
		name := strings.TrimSpace(customName)
		if name == "" {
			name = strings.Fields(cmd)[0]
		}
		w.Profiles = append(slices.DeleteFunc(w.Profiles, func(p config.AgentProfile) bool {
			matched := p.Name == name
			return matched
		}),
			config.AgentProfile{Name: name, Command: cmd})
	}
	if len(w.Profiles) == 0 {
		err = errors.New("workspaces need an agent: pick one, or give a command")
		return err
	}
	w.Agents, _ = strconv.Atoi(agents)
	if !slices.ContainsFunc(w.Profiles, func(p config.AgentProfile) bool {
		matched := p.Name == w.Agent
		return matched
	}) {
		w.Agent = ""
	}
	if len(w.Profiles) > 1 {
		if w.Agent == "" {
			w.Agent = w.Profiles[0].Name
		}
		var opts []huh.Option[string]
		for _, p := range w.Profiles {
			opts = append(opts, huh.NewOption(p.Name, p.Name))
		}
		err = rt.runField(huh.NewSelect[string]().Title("Which agent runs unless a workspace says otherwise?").Options(opts...).Value(&w.Agent))
		if err != nil {
			return err
		}
	}
	a.Workspaces = w
	return nil
}

func askAdopt(rt *Runtime, det setup.Detected, a *setup.Answers, tracked map[string]bool, home string) error {
	candidates := setup.AdoptCandidates(det, *a, tracked, home)
	if len(candidates) == 0 {
		return nil
	}
	var opts []huh.Option[string]
	for _, c := range candidates {
		opts = append(opts, huh.NewOption(fmt.Sprintf("%s  (%s)", rt.tildify(c.Path), c.Key), c.Path).Selected(setup.UnderBaseDir(c, *a, home)))
	}
	a.Adopt = nil
	err := rt.runForm(huh.NewForm(huh.NewGroup(huh.NewMultiSelect[string]().
		Title("Track these existing clones where they are?").
		Description("They aren't where your layout puts them, or no account tracks their owner; the ones under your base dir are preselected. Tracking fetches and backs them up; nothing moves.").
		Options(opts...).Filterable(true).Value(&a.Adopt))))
	return err
}

func identityKey(id config.GitIdentity) string {
	if id.Name == "" && id.Email == "" {
		return ""
	}
	key := id.Name + "\x00" + id.Email
	return key
}

func nonEmpty(s string) error {
	if strings.TrimSpace(s) == "" {
		err := errors.New("required")
		return err
	}
	return nil
}
