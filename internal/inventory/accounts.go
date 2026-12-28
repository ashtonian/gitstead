package inventory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
	"github.com/ashtonian/gitstead/internal/pathutil"
	"github.com/ashtonian/gitstead/internal/reconcile"
)

// Account is an account config declares, and what it gives the repos it
// covers.
type Account struct {
	*config.Account
	// Folders are where its repos go (reconcile.AccountFolders).
	Folders []string
	// Settings are what it sets in git config.
	Settings map[string]string
}

// AccountsOf are the accounts cfg declares, in order.
func AccountsOf(cfg *config.Config) []Account {
	accounts := make([]Account, len(cfg.Accounts))
	for i := range cfg.Accounts {
		declared := &cfg.Accounts[i]
		accounts[i] = Account{
			Account:  declared,
			Folders:  reconcile.AccountFolders(cfg, declared),
			Settings: reconcile.AccountGitConfig(declared),
		}
	}
	return accounts
}

// AccountConfigs are git config files that give each account's identity,
// signing and SSH key to the repos under its folders: one per account, and one
// that includes them.
type AccountConfigs struct {
	// File is the including file, of includeIf sections, and Text what goes in
	// it; the accounts' files are in Dir.
	File, Text, Dir string
	Accounts        []AccountFile
	// Shared are the folders several accounts put repos in, which are left
	// out: neither's identity would be right for all of them.
	Shared []SharedFolder
	// Included counts the folders File includes a file for.
	Included int
}

// AccountFile is one account's git config file.
type AccountFile struct {
	Account
	// Path is where it goes, "" for an account that gets none, and Skipped
	// then why.
	Path, Skipped string
}

// SharedFolder is a folder several accounts put repos in, and their names.
type SharedFolder struct {
	Path     string
	Accounts []string
}

const includeHeader = "# Written by gitstead accounts gitconfig: each account's git config for repos\n# under its folders. Change accounts in gitstead's config and run it again.\n"

// AccountConfigsOf makes, for each account of cfg with something to set and folders of
// its own, a git config file of its identity, signing and SSH key, and one
// file of includeIf sections that applies each to repos under its folders.
// gitstead writes the same settings into the repos it manages; this covers
// repos you clone yourself there. Deeper folders come last, so the account
// for an owner wins over one for its whole host.
func AccountConfigsOf(ctx context.Context, cfg *config.Config) (AccountConfigs, error) {
	dir := filepath.Join(config.ConfigDir(), "accounts")
	configs := AccountConfigs{File: AccountsIncludeFile(), Dir: dir}
	claims := map[string][]string{}
	for _, account := range AccountsOf(cfg) {
		file := AccountFile{Account: account}
		switch {
		case len(account.Settings) == 0:
			file.Skipped = "it sets nothing: no identity, signing or SSH key"
		case len(account.Folders) == 0:
			file.Skipped = "its repos have no folder of their own (under layout name, every repo is directly in base_dir)"
		default:
			file.Path = filepath.Join(dir, accountFileName(account.Name))
			for _, folder := range account.Folders {
				claims[folder] = append(claims[folder], account.Name)
			}
		}
		configs.Accounts = append(configs.Accounts, file)
	}
	err := checkDistinctFiles(configs.Accounts)
	if err != nil {
		return AccountConfigs{}, err
	}
	for _, folder := range slices.Sorted(maps.Keys(claims)) {
		if len(claims[folder]) > 1 {
			shared := SharedFolder{Path: folder, Accounts: claims[folder]}
			configs.Shared = append(configs.Shared, shared)
		}
	}
	entries := includeEntries(configs.Accounts, claims)
	configs.Included = len(entries)
	configs.Text, err = gitops.ConfigText(ctx, includeHeader, entries)
	if err != nil {
		err = fmt.Errorf("making %s: %w", configs.File, err)
		return AccountConfigs{}, err
	}
	return configs, nil
}

// includeEntries are the settings that include each file for the folders its
// account alone claims.
func includeEntries(files []AccountFile, claims map[string][]string) []gitops.ConfigEntry {
	type include struct{ folder, file string }
	var includes []include
	for _, f := range files {
		for _, folder := range f.Folders {
			if f.Path != "" && len(claims[folder]) == 1 {
				includes = append(includes, include{folder, f.Path})
			}
		}
	}
	separator := string(filepath.Separator)
	slices.SortStableFunc(includes, func(x, y include) int {
		depth := strings.Count(x.folder, separator) - strings.Count(y.folder, separator)
		return depth
	})
	entries := make([]gitops.ConfigEntry, len(includes))
	for i, inc := range includes {
		key := "includeIf.gitdir:" + gitdirPattern(inc.folder) + ".path"
		entries[i] = gitops.ConfigEntry{Key: key, Value: inc.file}
	}
	return entries
}

// Write writes the accounts' files and then the one that includes them.
func (c AccountConfigs) Write(ctx context.Context) error {
	err := os.MkdirAll(c.Dir, 0o700)
	if err != nil {
		return err
	}
	for _, f := range c.Accounts {
		if f.Path == "" {
			continue
		}
		err = f.write(ctx)
		if err != nil {
			err = fmt.Errorf("account %s: %w", f.Name, err)
			return err
		}
	}
	err = pathutil.WriteFileAtomic(c.File, []byte(c.Text), 0o600)
	return err
}

func (f AccountFile) write(ctx context.Context) error {
	var settings []gitops.ConfigEntry
	for _, key := range slices.Sorted(maps.Keys(f.Settings)) {
		settings = append(settings, gitops.ConfigEntry{Key: key, Value: f.Settings[key]})
	}
	text, err := gitops.ConfigText(ctx, "", settings)
	if err != nil {
		return err
	}
	err = pathutil.WriteFileAtomic(f.Path, []byte(text), 0o600)
	return err
}

// Install includes the including file from your global git config, unless it
// is already; added reports that it wasn't.
func (c AccountConfigs) Install(ctx context.Context) (added bool, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return false, err
	}
	have, _ := gitops.Git(ctx, home, "config", "--global", "--get-all", "include.path")
	if slices.Contains(strings.Split(have, "\n"), c.File) {
		return false, nil
	}
	_, err = gitops.Git(ctx, home, "config", "--global", "--add", "include.path", c.File)
	if err != nil {
		err = fmt.Errorf("including %s from your global git config: %w", c.File, err)
		return false, err
	}
	return true, nil
}

// AccountsIncludeFile is the file of includeIf sections AccountConfigsOf makes,
// which your global git config includes.
func AccountsIncludeFile() string {
	path := filepath.Join(config.ConfigDir(), "accounts.gitconfig")
	return path
}

// accountFileName is the name of account name's git config file: the name
// made a file name, which can make two names one, so with a digest of the
// name itself, which keeps them apart -- also where case doesn't.
func accountFileName(name string) string {
	sum := sha256.Sum256([]byte(name))
	fileName := pathutil.FileName(name) + "-" + hex.EncodeToString(sum[:4]) + ".gitconfig"
	return fileName
}

// checkDistinctFiles refuses accounts that would share a git config file,
// on a filesystem that ignores case too: one would overwrite the other.
func checkDistinctFiles(files []AccountFile) error {
	owners := map[string]string{}
	for _, f := range files {
		if f.Path == "" {
			continue
		}
		key := strings.ToLower(f.Path)
		other, ok := owners[key]
		if ok {
			err := fmt.Errorf("accounts %q and %q would share the git config file %s; rename one", other, f.Name, f.Path)
			return err
		}
		owners[key] = f.Name
	}
	return nil
}

// gitdirPattern is the includeIf gitdir pattern for repos under folder: the
// folder with git's wildcard characters escaped, so it matches only itself,
// and a trailing slash, which matches everything under it.
func gitdirPattern(folder string) string {
	var b strings.Builder
	for _, r := range folder {
		if strings.ContainsRune(`\*?[`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('/')
	pattern := b.String()
	return pattern
}
