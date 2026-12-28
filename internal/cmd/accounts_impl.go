package cmd

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/ashtonian/gitstead/internal/inventory"
)

// AccountsCmd groups the accounts subcommands.
type AccountsCmd struct {
	List      AccountsListCmd      `cmd:"" name:"ls" help:"List accounts: what they cover, their identity, key and signing, and the folders their repos are in."`
	Gitconfig AccountsGitconfigCmd `cmd:"" help:"Make each account's identity your git's own for repos under its folders, with includeIf: print it, or --write it, or --install it."`
}

// accountJSON is one account as accounts ls and gitconfig print it.
type accountJSON struct {
	Name    string            `json:"name"`
	Hosts   []string          `json:"hosts"`
	Owners  []string          `json:"owners,omitempty"`
	SSHKey  string            `json:"ssh_key,omitempty"`
	Email   string            `json:"email,omitempty"`
	Signing string            `json:"signing"`
	Folders []string          `json:"folders,omitempty"`
	Config  map[string]string `json:"config,omitempty"` // what it sets in git config
	File    string            `json:"file,omitempty"`   // gitconfig: where it is written
	Skipped string            `json:"skipped,omitempty"`
}

func describeAccount(a inventory.Account) accountJSON {
	described := accountJSON{
		Name: a.Name, Hosts: a.Hosts, Owners: a.Owners, SSHKey: a.SSHKey, Email: a.Git.Email,
		Signing: cmp.Or(a.Signing.Mode, "-"), Folders: a.Folders, Config: a.Settings,
	}
	return described
}

// AccountsListCmd lists accounts.
type AccountsListCmd struct{}

func (c *AccountsListCmd) Run(ctx context.Context, rt *Runtime) error {
	s, err := openConfig(ctx, rt)
	if err != nil {
		return err
	}
	cfg := s.cfg
	accounts := []accountJSON{}
	for _, a := range inventory.AccountsOf(cfg) {
		accounts = append(accounts, describeAccount(a))
	}
	if rt.JSON {
		err = rt.Emit(accounts)
		return err
	}
	if len(accounts) == 0 {
		fmt.Fprintln(rt.Out, "No accounts configured; `gitstead setup` adds them.")
		return nil
	}
	tw := tabwriter.NewWriter(rt.Out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ACCOUNT\tCOVERS\tEMAIL\tKEY\tSIGNING\tFOLDERS")
	for _, a := range accounts {
		covers := strings.Join(a.Hosts, ",")
		if len(a.Owners) > 0 {
			covers += ": " + strings.Join(a.Owners, ",")
		}
		folders := make([]string, len(a.Folders))
		for i, f := range a.Folders {
			folders[i] = rt.tildify(f)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", a.Name, covers, cmp.Or(a.Email, "-"), cmp.Or(rt.tildify(a.SSHKey), "-"), a.Signing, cmp.Or(strings.Join(folders, ", "), "-"))
	}
	err = tw.Flush()
	return err
}

// AccountsGitconfigCmd generates includeIf config for accounts.
type AccountsGitconfigCmd struct {
	Write   bool `help:"Write the account files and the includeIf file to gitstead's config directory."`
	Install bool `help:"Write them, and include the includeIf file from your global git config (git config --global --add include.path), if it isn't already."`
}

// gitconfigJSON is what accounts gitconfig prints.
type gitconfigJSON struct {
	File      string        `json:"file"` // the includeIf file
	Text      string        `json:"text"`
	Accounts  []accountJSON `json:"accounts"`
	Written   bool          `json:"written"`
	Installed bool          `json:"installed"`
}

func (c *AccountsGitconfigCmd) Run(ctx context.Context, rt *Runtime) error {
	s, err := openConfig(ctx, rt)
	if err != nil {
		return err
	}
	cfg := s.cfg
	configs, err := inventory.AccountConfigsOf(ctx, cfg)
	if err != nil {
		return err
	}
	doc := gitconfigJSON{File: configs.File, Text: configs.Text, Accounts: []accountJSON{}}
	for _, a := range configs.Accounts {
		described := describeAccount(a.Account)
		described.File, described.Skipped = a.Path, a.Skipped
		doc.Accounts = append(doc.Accounts, described)
	}
	for _, shared := range configs.Shared {
		fmt.Fprintf(rt.Err, "warning: %s is left out: accounts %s all put repos there\n", rt.tildify(shared.Path), strings.Join(shared.Accounts, ", "))
	}

	if !c.Write && !c.Install {
		if rt.JSON {
			err = rt.Emit(doc)
			return err
		}
		printGitconfig(rt.Out, configs)
		return nil
	}

	err = configs.Write(ctx)
	if err != nil {
		return err
	}
	doc.Written = true
	fmt.Fprintf(rt.Out, "Wrote %s and %d account file(s) in %s\n", rt.tildify(doc.File), configs.Included, rt.tildify(configs.Dir))
	if !c.Install {
		fmt.Fprintf(rt.Out, "Include it from your global git config to use it:\n  git config --global --add include.path %s\n", doc.File)
		err = rt.finish(doc, nil)
		return err
	}
	added, err := configs.Install(ctx)
	if err != nil {
		err = rt.finish(doc, err)
		return err
	}
	if added {
		fmt.Fprintln(rt.Out, "Included it from your global git config (include.path).")
	}
	doc.Installed = true
	err = rt.finish(doc, nil)
	return err
}

// printGitconfig prints the files that would be written.
func printGitconfig(out io.Writer, configs inventory.AccountConfigs) {
	fmt.Fprintf(out, "# %s\n%s", configs.File, configs.Text)
	for _, a := range configs.Accounts {
		if a.Skipped != "" {
			fmt.Fprintf(out, "\n# %s: skipped, %s\n", a.Name, a.Skipped)
			continue
		}
		fmt.Fprintf(out, "\n# %s\n", a.Path)
		for _, k := range slices.Sorted(maps.Keys(a.Settings)) {
			fmt.Fprintf(out, "#   %s = %s\n", k, a.Settings[k])
		}
	}
	fmt.Fprintln(out, "\n--write writes these files; --install also includes the first from your global git config.")
}
