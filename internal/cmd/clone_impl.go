package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"charm.land/huh/v2"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/human"
	"github.com/ashtonian/gitstead/internal/inventory"
)

func (c *CloneCmd) Run(ctx context.Context, rt *Runtime) error {
	selecting := c.Org != "" || c.User != "" || c.Group != "" || c.Query != "" || c.Mine
	filtering := len(c.Language) > 0 || len(c.Topic) > 0 || len(c.Name) > 0 || c.NamePattern != "" || c.Visibility != "" || c.Forks || c.Archived ||
		c.Provider != "" || c.Save != "" || c.NoSave || c.DryRun
	switch {
	case c.URL != "" && (selecting || filtering):
		err := errors.New("give a repo URL or a selection (--org, --user, --group, --mine, --query), not both")
		return err
	case c.URL == "" && !selecting:
		err := errors.New("give a repo URL, or select repos with --org, --user, --group, --mine or --query")
		return err
	case selecting && c.Path != "":
		err := errors.New("--path places one repo; a selection's repos go where config puts each")
		return err
	case c.Save != "" && c.NoSave:
		err := errors.New("--save and --no-save contradict each other")
		return err
	}
	if selecting {
		err := c.cloneSelection(ctx, rt)
		return err
	}

	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}

	req := inventory.CloneRequest{URL: c.URL, Path: c.Path, Tags: splitTags(c.Tag)}
	added, err := rt.inventory(ctx, cfg, st).Clone(ctx, req, addReporter{rt})
	if err != nil {
		return err
	}
	err = rt.finishChanges(addedOutcome(added, nil))
	return err
}

func splitTags(s string) []string {
	if s == "" {
		return nil
	}
	tags := strings.Split(s, ",")
	return tags
}

// cloneSelection clones every repo the selection finds that isn't tracked
// yet. Saved as a discovery rule, the selection keeps working: every sync
// clones what newly matches. Unsaved, its repos are added by hand -- kept
// where they are, never judged stale, and in the shared manifest when there
// is one -- as if each had been cloned by its URL.
func (c *CloneCmd) cloneSelection(ctx context.Context, rt *Runtime) error {
	cfg, err := rt.LoadConfig(ctx)
	if err != nil {
		return err
	}
	st, err := rt.LoadState()
	if err != nil {
		return err
	}
	service := rt.inventory(ctx, cfg, st)
	selection, err := service.Select(ctx, c.request(rt))
	if err != nil {
		return err
	}
	if !rt.Quiet {
		fmt.Fprintf(rt.Out, "Searching %s on %s...\n", c.what(), selection.Provider.Host())
	}
	results, err := service.Search(ctx, selection)
	for _, r := range results {
		for _, w := range r.Warnings {
			fmt.Fprintf(rt.Err, "warning: %s\n", w)
		}
		for _, why := range r.Incomplete {
			fmt.Fprintf(rt.Err, "warning: the search may be missing repos: %s\n", why)
		}
	}
	if err != nil {
		return err
	}
	printSelection(rt.Out, selection)
	if c.DryRun {
		doc := map[string]any{
			"rule": selection.Rule.Name, "provider": selection.Provider.Name,
			"new": nonNil(selection.New), "tracked": nonNil(selection.Tracked),
		}
		err = rt.finish(doc, nil)
		return err
	}

	save, err := c.decide(rt, selection)
	if errors.Is(err, huh.ErrUserAborted) {
		fmt.Fprintln(rt.Out, "Cancelled; nothing cloned.")
		return nil
	}
	if err != nil {
		return err
	}
	if save {
		cfg, err = service.SaveRule(ctx, selection)
		if err != nil {
			return err
		}
		fmt.Fprintf(rt.Out, "Saved discovery rule %q in %s\n", selection.Rule.Name, rt.tildify(rt.ConfigPath()))
		rt.useConfig(cfg)
		service = rt.inventory(ctx, cfg, st)
	}
	if len(selection.New) == 0 {
		fmt.Fprintln(rt.Out, "Nothing new to clone.")
		err = rt.finishChanges(nil)
		return err
	}
	added := service.CloneSelected(ctx, selection, addReporter{rt})
	err = rt.finishChanges(addedOutcome(added, nil))
	return err
}

// request is the selection the flags describe.
func (c *CloneCmd) request(rt *Runtime) inventory.SelectRequest {
	rule := config.DiscoveryRule{
		Name: c.Save, Provider: c.Provider, Org: c.Org, User: c.User, Group: c.Group, Query: c.Query,
		Languages: c.Language, Topics: c.Topic, Names: c.Name, NamePattern: c.NamePattern, Visibility: c.Visibility,
		IncludeForks: c.Forks, IncludeArchived: c.Archived, Tags: splitTags(c.Tag),
	}
	hasToken := rt.Getenv("GITHUB_TOKEN") != ""
	req := inventory.SelectRequest{Rule: rule, Mine: c.Mine, GitHubToken: hasToken}
	return req
}

// printSelection says how many repos the selection found and lists the new
// ones.
func printSelection(out io.Writer, selection *inventory.Selection) {
	found := len(selection.New) + len(selection.Tracked)
	fmt.Fprintf(out, "%d %s match", found, human.Plural(found, "repo", "repos"))
	if len(selection.Tracked) > 0 {
		fmt.Fprintf(out, ", %d tracked already", len(selection.Tracked))
	}
	fmt.Fprintln(out, ":")
	for _, key := range selection.New {
		fmt.Fprintf(out, "  + %s\n", key)
	}
}

// decide asks, on a terminal, which of the new repos to clone, and whether to
// save the selection as a discovery rule, which --save and --no-save answer.
// huh.ErrUserAborted is choosing none.
func (c *CloneCmd) decide(rt *Runtime, selection *inventory.Selection) (save bool, err error) {
	save = c.Save != ""
	interactive := !rt.JSON && isTerminal(rt.In)
	if !interactive {
		return save, nil
	}
	if len(selection.New) > 0 {
		kept, chooseErr := chooseClones(rt, selection.New)
		if chooseErr != nil {
			return false, chooseErr
		}
		if len(kept) == 0 {
			return false, huh.ErrUserAborted
		}
		selection.Keep(kept)
	}
	if save || c.NoSave {
		return save, nil
	}
	save = true
	err = rt.runField(huh.NewConfirm().
		Title(fmt.Sprintf("Keep this selection, as discovery rule %q?", selection.Rule.Name)).
		Description("Every sync then clones what newly matches. Without it, these repos are tracked as cloned by hand.").
		Value(&save))
	return save, err
}

// what names what the selection searches: acme's repos, your own, or a
// search's results.
func (c *CloneCmd) what() string {
	switch {
	case c.Org != "":
		described := c.Org + "'s repos"
		return described
	case c.User != "":
		described := c.User + "'s repos"
		return described
	case c.Group != "":
		described := c.Group + "'s projects"
		return described
	case c.Mine:
		return "your own repos"
	}
	described := fmt.Sprintf("for %q", c.Query)
	return described
}

// chooseClones asks whether to clone all of keys, some of them, or none, and
// returns the ones to clone.
func chooseClones(rt *Runtime, keys []string) ([]string, error) {
	choice := "all"
	err := rt.runField(huh.NewSelect[string]().
		Title(fmt.Sprintf("Clone %s?", human.Plural(len(keys), "this repo", fmt.Sprintf("these %d repos", len(keys))))).
		Options(
			huh.NewOption("Yes, all of them", "all"),
			huh.NewOption("Pick from the list", "pick"),
			huh.NewOption("No", "none"),
		).Value(&choice))
	if err != nil {
		return nil, err
	}
	switch choice {
	case "all":
		return keys, nil
	case "pick":
		picked, pickErr := pickRepos(rt, "Which to clone", keys)
		return picked, pickErr
	}
	return nil, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
