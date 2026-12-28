# gitstead: Technical Specification

## Overview

`gitstead` is a CLI tool that discovers, clones, syncs, and backs up git repositories into a structured local directory layout. It is designed to run both interactively (bootstrapping a new machine) and as a background cron job (periodic fetch + transparent backup of uncommitted work).

**Targets**: macOS, Linux, Docker (multi-arch: amd64 + arm64).

## Goals

1. **Discover** repos from multiple GitHub, GitLab, and Gitea/Forgejo instances based on configurable rules (user, org, group, language, topics, tags, etc.)
2. **Clone** repos into a templated directory structure (e.g., `github.com/owner/repo`)
3. **Sync** (fetch-only) all tracked repos periodically -- safe to run every 15 minutes via cron. Optionally auto-discovers new repos before fetching.
4. **Backup** uncommitted changes transparently without interfering with any git operations in progress
5. **Track** all managed repos in a local state file: what gitstead applied to each (path, URL, managed git config, provider ID), what the last run found, workspaces and the archive catalog. It is this machine's; another machine gets the same repos from the shared config and the manifest of repos added by hand (`manifest:`), not by copying state.
6. **Adopt** existing locally-cloned repos into management without re-cloning
7. **Cleanup** stale repos (deleted upstream, removed from org) with configurable policy
8. **Notify** on errors/completion via native OS notifications (macOS/Linux) or log file
9. **Optionally push** backup refs to remotes for offsite safety

## Non-Goals

- The discover/sync/backup subsystem is read-only with respect to your working tree and branches -- it never `git pull`s, merges, or commits -- except that `sync.update: ff-only-clean`, off by default, fast-forwards a clean clone that is behind. (The opt-in **workspace** subsystem is separate and *does* mutate on request; see [Workspaces](#workspaces).)
- Not a replacement for git workflows (no branch management, no PR creation)
- Not a monorepo/subrepo tool (no manifest-based dependency linking)

---

## Architecture Decisions

### git CLI vs go-git

**Decision: Shell out to `git` CLI.**

| Operation | go-git Support | Notes |
|---|---|---|
| Clone + custom SSH key | YES | `ssh.NewPublicKeysFromFile()` |
| Fetch all + prune | PARTIAL | Prune yes; must loop remotes manually |
| `git stash create` | **NO** | Not implemented (issue #606, open since 2022) |
| Update-ref custom namespace | YES | `Storer.SetReference()` |
| `git diff --cached` | PARTIAL | Not directly exposed (issue #700) |
| List untracked files | YES | Via `Status()`, but 70x slower than git on large repos |
| Rev-parse HEAD | YES | `repo.Head()` |
| For-each-ref | YES | `repo.References()` + filter |
| Push custom refspecs | YES | `PushOptions.RefSpecs` |
| Status (clean/dirty) | YES | `IsClean()` |

**Why git CLI wins:**

1. **Temporary-index plumbing** -- backups build trees with `GIT_INDEX_FILE`, `update-index --stdin`, `write-tree` and `commit-tree`, and restore with `git stash apply --index`; go-git has no equivalent
2. **Performance** -- go-git uses ~8x more memory for clone/fetch. Status is 70x slower on large repos. With 100+ repos this matters.
3. **Completeness** -- every operation works perfectly via CLI with zero caveats
4. **git is a hard dependency anyway** -- no portability win from go-git
5. **Simplicity** -- ~20 lines of wrapper code vs managing go-git's API surface

### CLI & Config Framework

**Decision: Kong (CLI) + Koanf (config, through `github.com/ashtonian/pkg/config`)**.

- **Kong** (`github.com/alecthomas/kong`) -- struct-based CLI definition, cleaner than cobra for this scale. Subcommands as struct fields, flags as struct tags.
- **Koanf** (`github.com/knadh/koanf/v2`) -- config loading with layered precedence: defaults -> config file and its fragments, merged by gitstead's own rules ([Config fragments](#config-fragments)) -> env vars -> CLI flags. Supports `koanf:"field"`, `default:"value"`, `validate:"required"` struct tags.
- **slog** (stdlib `log/slog`) -- structured JSON/text logging, no third-party dependency.
- **go-playground/validator** -- struct validation for config.

### Notifications

**Decision: Shell out to OS-native notification commands.** Zero dependencies, same thing libraries like beeep do internally.

```go
func notify(title, msg string) error {
    switch runtime.GOOS {
    case "darwin":
        return exec.Command("osascript", "-e",
            fmt.Sprintf(`display notification %q with title %q`, msg, title)).Run()
    case "linux":
        return exec.Command("notify-send", title, msg).Run()
    }
    return nil // silent on unsupported platforms / Docker
}
```

Notifications are opt-in (`notify.enabled: true`). Failures to notify are logged but never block operations.

---

## CLI Interface

```
gitstead [global flags] <command> [command flags] [args]
```

### Global Flags

| Flag | Default | Description |
|---|---|---|
| `--config` | `~/.config/gitstead/config.yaml` if it exists, else the defaults | Config file path; one given here or by `GITSTEAD_CONFIG` must exist. The `config.d/*.yaml` fragments beside it are read with it ([Config fragments](#config-fragments)) |
| `--state` | `~/.local/share/gitstead/state.yaml` | State file path |
| `--verbose` / `-v` | false | Verbose output |
| `--quiet` / `-q` | false | Suppress non-error output |
| `--concurrency` / `-j` | 8 | Max concurrent git operations: fetches, backups, the clones and other changes of different repos that `sync` and `apply` make, and the copies and replicas a claim inspects |
| `--machine` | this machine's name | The `machines:` section of config to lay over the rest (config `machine`, `GITSTEAD_MACHINE`); see [Per-machine sections](#per-machine-sections) |

### Commands

#### `gitstead setup [flags]` (alias `init`)

Guided, re-runnable setup; `gitstead init` is the same command. It asks on a
terminal and refuses without one unless `--yes` or `--answers` gives the
answers. Detection (package `internal/setup`) reads `gh auth
status --json hosts`, `~/.ssh/config` (with `Include`), the keys in `~/.ssh`,
the global git identity and `includeIf` files, and clones under `~/src`,
`~/code`, `~/projects`, `~/repos`, `~/work`, `~/dev`, `~/git`, `~/go/src` and the
ghq root; with network access it asks each host which account each key signs in
as (`ssh -T`, `BatchMode`, strict known_hosts, never adding to it). Defaults come
from the existing config when there is one, otherwise from detection: the base
dir and layout that place your own repos where they are (deeper layouts weigh
more), one account per gh login with its token pinned
(`gh auth token --hostname H --user U`), its key, and the recommended features.

Asking, each account's owners come from the provider (`discovery.ListOwners`:
the login and its organizations or groups), and each owner's filters are names
(words or globs, `config.NameMatches`), languages and topics. With network
access it then runs discovery for the account's rules (`setup.Account.Discovery`,
the provider and rules that render) and lists, per rule, how many repos match,
with several names how many each matched, and the first dozen names. The user
keeps them all, picks from the list -- a checklist with every match ticked,
the unticked going in the rule's `skip` -- or chooses again; nothing is
written yet. The clone question then names the total, and isn't asked when
nothing matches.

Answers render into the config with `config.Document`: a YAML tree edit of
the main file alone (a change to what a fragment sets is refused, naming it;
[Config fragments](#config-fragments)) that
keeps comments and order, sets `base_dir`, `layout` (dropping `path_template`)
and the feature keys, and upserts by name each account, its provider (same
name, `account:` set) and its rules. A track is one rule: one setup names
(`<account>` for its own repos, `<account>/<org>` per organization), or one
already in config, by its own name -- an owner can have several, such as a
rule `clone --save` added. Setup manages the provider's rules for an
organization, a group or the account's own repos (`setup.Account.Manages`),
removing those no longer tracked; a search, another user's repos or a GitHub
rule widened beyond the token's own stay as they are. Before writing it shows the diff, what it will do
beyond the config, and the checks (`setup.Checker`: tokens, keys, `ssh -T`, a
test signature, which `doctor` also uses offline; with the schedule on,
`setup.ScheduleChecks`: a `token_env` the schedule's captured environment
lacks). After writing it reloads the config and runs, each step reported and
the rest run when one fails: adopt the chosen clones, `accounts gitconfig
--install` (`git_includes`), add the `shell-init` line to the shell's startup
file between markers it replaces on a re-run (`shell`; `setup.ShellRC`: `$SHELL`
picks zsh -> `${ZDOTDIR:-~}/.zshrc`, bash -> `~/.bashrc` or `~/.bash_profile` on
macOS, fish -> `config.fish`; a symlinked file is edited at its target), `discover
--apply` (`clone`), and last `install-agent --interval <schedule_interval>`, or
`install-agent --uninstall` when the schedule is off and one is installed.
When another tool installed the default schedule (`unmanagedSchedules`; see
`install-agent`), setup leaves it alone: it doesn't ask, its answers'
`schedule` is false, it neither installs nor removes one, and its review,
summary and `--json` (`other_schedule`) say so. A gh
login whose token gh has from an environment variable (`tokenSource`) gets
`token_env`, not `gh auth token --user`, which reads only stored logins; when gh
lists both for one login, the stored one wins.

Answers (`setup.Answers`, the `--answers`/`--save-answers` file): `base_dir`,
`layout`, `accounts` (each tracked rule as `track: [{owner, kind, rule,
languages, topics, names, name_pattern, skip}]`, the filters becoming its
rule's), `adopt`, `backups`, `schedule`, `schedule_interval` (divides
an hour or a day; default `15m`, or the installed schedule's), `linger`,
`remote_sync`, `update`, `reconcile_auto`, `cleanup`, `workspaces`, `shell`,
`git_includes`, `clone`. Defaults: the schedule on for a fresh config, else as
installed; `shell` on unless the startup file already has a `gitstead shell-init`
line; `git_includes` on with several accounts, one of them with a key or
identity of its own, or when already included; `clone` on with accounts.
`bootstrap` runs setup leaving the schedule and cloning to its own steps.

| Flag | Description |
|---|---|
| `--yes` | Take the detected and recommended answers without asking |
| `--answers <file>` | Take the answers from a YAML file (`setup.Answers`) |
| `--save-answers <file>` | Also write the answers used |
| `--dry-run` | Show the diff and checks; change nothing |
| `--offline` | No `ssh -T` or provider API calls |

#### `gitstead discover [flags]`

Run discovery rules and show the plan for the repos they find (see
[Reconciliation](#reconciliation)). Without `--apply` it changes nothing and
ends saying so: how many repos would be cloned, how many of the changes
`discover --apply` makes and that `apply` makes them all, `setup` to change
what is tracked and `clone --org ... --save` to track more, and the installed
background syncs (state's `schedules`) with
how many of the changes they make on their next run under `reconcile.auto`, or
that none is installed.

| Flag | Description |
|---|---|
| `--apply` | Make the plan's changes that move and delete nothing: clone new repos, update origin URLs, managed git config and tags (default: preview only). Moves wait for `gitstead apply`. |
| `--rule <name>` | Run only a specific discovery rule |
| `--tag <tag>` | Run only rules with this tag |

```
$ gitstead discover
Discovering repos...
  [github.com] your-login: found 47 repos (3 new, 44 existing, 2 stale)
  [ghes.company.com] my-org: found 23 repos (0 new, 23 existing, 0 stale)
  [gitlab.com] my-group: found 12 repos (1 new, 12 existing, 0 stale)

New repos:
  + github.com/your-login/new-project
  + github.com/your-login/another-thing
  + github.com/your-login/experiment
  + gitlab.com/my-group/new-service

Stale repos (not found in latest discovery):
  ~ github.com/your-login/old-thing (stale since 2026-04-10)
  ~ github.com/your-login/archived-lib (stale since 2026-04-15)

Use --apply to make the changes that move and delete nothing, or `gitstead apply` for all of them.
```

#### `gitstead sync [flags]`

Discover, apply the plan's changes as far as `reconcile.auto` allows (default:
everything that moves and deletes nothing), fetch all tracked repos and back up
uncommitted changes. This is the primary command for cron usage. It never
creates, moves or removes workspace copies; it backs them up.

| Flag | Description |
|---|---|
| `--repos <glob>` | Filter to repos matching glob (e.g., `*/your-login/*`) |
| `--tag <tag>` | Filter to repos with this tag |
| `--no-backup` | Skip the backup step |
| `--no-fetch` | Skip fetching, only backup |
| `--no-discover` | Skip auto-discovery (even if enabled in config) |
| `--no-maintain` | Skip upkeep (`maintenance.enabled`) |
| `--force` | Ignore min_fetch_interval, fetch everything |

```
$ gitstead sync
Discovering repos (auto-discover enabled)...
  [github.com] your-login: 1 new repo
Syncing 83 repos (concurrency: 8)...
  Fetched: 80  Skipped (recent): 0  Skipped (locked): 1  Failed: 1  Stale: 1
  Backed up: 12 dirty repos
  Errors:
    github.com/your-login/private-thing: fetch: ssh: Connection timed out
```

**Cron safety:**
- Takes the sync run lock (`<state_file>.sync.lock`) -- if another sync is running, exits immediately with code 0
- Holds the state lock only to record each change and, at the end, every repo's outcome in one write; clones, fetches and backups run without it
- Backs up each working copy first on `sync.backup_timeout`, then fetches on `sync.timeout_per_repo`; tracked repos run first, then workspace copies, each phase on the `concurrency` pool, and each working copy is visited once
- Workspace clones aren't fetched: once their repo's clone has fetched, their `refs/remotes/origin/*` are refreshed from it (`git fetch <clone> +refs/remotes/origin/*:refs/remotes/origin/*`), without the network; worktrees share their repo's refs
- Respects `min_fetch_interval` -- skips repos fetched within the window
- After the fetches, reads the requests of the workspace copies it covers (each copy's `pr`) from their forges, `concurrency` at a time, and records each as the copy's `request`: not one that is merged, nor one read within `min_fetch_interval`. One that can't be read keeps what was recorded and is logged as a warning, not failed; a URL of a host gitstead can't ask is left out. `--no-fetch` skips it. `requests` under `--json`
- Last in each working copy's job, upkeep (`maintenance.enabled`): the temporary packs in its `objects/pack` older than `maintenance.temp_pack_age` -- `tmp_pack_*`, `tmp_idx_*` and the like from interrupted fetches, `.tmp-<pid>-pack-*` from interrupted repacks -- are deleted, then `git -c maintenance.autoDetach=false -c gc.autoDetach=false maintenance run --auto` runs, all on `maintenance.timeout`. Worktree copies are skipped; their objects are their repo's clone's. A repo with a git lock (`index.lock`, a ref's `.lock`, `gc.pid`) or whose repo lock another gitstead command holds is skipped and reported (`maintain_skipped`), not failed
- After recording the run, archives older than `backup.archive_retention` are pruned as `archives prune` does; each one deleted, or that fails to be, counts as an operation of the run
- All errors are collected, not fatal -- partial success is fine

#### `gitstead backup [flags]`

Run only the backup step (no fetch).

| Flag | Description |
|---|---|
| `--repos <glob>` | Filter to specific repos |
| `--tag <tag>` | Filter by tag |
| `--list` | List existing backups instead of creating new ones |
| `--restore <id>` | Show restore instructions for a specific backup (`latest` for the newest) |

Exits non-zero if any selected repo failed to back up; the failure is also
stored as `last_backup_error` and shown as `failed` in `status`.

```
$ gitstead backup --list --repos '*/gitstead'
github.com/ashtonian/gitstead:
  20261012T150000.000Z  snapshot, patch
  20261012T155117.905Z  snapshot, patch, 1 untracked path(s) left out

$ gitstead backup --restore 20261012T155117.905Z --repos '*/gitstead'
To restore backup 20261012T155117.905Z of github.com/ashtonian/gitstead (onto a clean tree):
  cd ~/projects/github.com/ashtonian/gitstead
  git stash apply --index refs/gitstead/backups/8ed3b5a3e9e769c3/20261012T155117.905Z
  (not in this backup: huge.bin (3.0 MiB is over the 1.0 MiB file limit))
  tar -xzf ~/.local/share/gitstead/patches/.../untracked.tar.gz
```

#### `gitstead maintain [flags]`

Upkeep now, as `sync` gives it under `maintenance.enabled` -- whether or not
that is on -- for every tracked clone and every workspace copy that isn't a
worktree, at most `concurrency` at a time.

| Flag | Description |
|---|---|
| `--repos <glob>`, `--tag <tag>`, `--set <name>` | Only these repos, and their workspace copies |
| `--dry-run` | List the temporary packs that would be deleted; delete nothing and run no maintenance |

A copy whose upkeep fails makes the command exit 1, or 3 when others
succeeded; a busy one is skipped and doesn't count. Each copy that had
temporary packs deleted is logged as a `maintain` event with their count and
size. `--json` prints the copies as `sync --json` does, with `temp_packs`,
`temp_pack_bytes`, `maintained`, `maintain_skipped` and `maintain_error`.

```
$ gitstead maintain
  github.com/acme/monorepo: removed 14 temporary packs, 7.4 GiB
  app/agent-2: skipped, git is busy in it: ~/workspaces/app/agent-2/.git/index.lock exists; if no git command is running there, delete it
Upkeep: 23 copies, 7.4 GiB of temporary packs removed, 22 maintained, 1 skipped (busy), 0 failed.
```

#### `gitstead status [flags]`

Show state of all managed repos.

| Flag | Description |
|---|---|
| `--json` | JSON output |
| `--repos <glob>` | Filter |
| `--tag <tag>` | Filter by tag |
| `--dirty` | Only show repos with uncommitted changes |
| `--stale` | Only show stale repos |
| `--errors` | Only show repos in error state |

```
$ gitstead status
REPO                                  STATUS   BRANCH   LAST FETCH   BACKUP   TAGS
github.com/ashtonian/gitstead         dirty    main     2m ago       2m ago   personal
github.com/your-login/dotfiles       clean    main     2m ago       -        personal
ghes.company.com/org/api             clean    main     15m ago      -        work,backend
ghes.company.com/org/infra           error    main     failed       -        work,infra
gitlab.com/my-group/service          clean    main     2m ago       -        work
github.com/your-login/old-thing      stale    main     3d ago       -        personal
...
83 repos (2 dirty, 1 error, 1 stale, 79 clean)
```

#### `gitstead adopt <path> [flags]`

Import an existing locally-cloned repo into management without re-cloning.

| Flag | Description |
|---|---|
| `--tag <tag>` | Assign tags (comma-separated) |
| `--scan <dir>` | Recursively scan a directory for git repos and adopt all found |
| `--dry-run` | Show what would be adopted without changing state |

```
$ gitstead adopt ~/old-projects/cool-lib
Detected: github.com/someone/cool-lib (from remote origin)
Adopted: github.com/someone/cool-lib -> ~/old-projects/cool-lib

$ gitstead adopt --scan ~/legacy-repos --tag legacy --dry-run
Would adopt 14 repos:
  ~/legacy-repos/api -> github.com/company/api
  ~/legacy-repos/frontend -> github.com/company/frontend
  ...
```

**Adopt logic:**
1. Read the repo's `origin` remote URL to determine host/owner/name
2. Plan it as a repo added by hand at its current path: it is never moved, and its origin URL is kept
3. Write managed git config that isn't already set (a value you set yourself is kept and reported as drift), record its copy ID, add it to state with `manually_added: true`
4. `--scan` walks directory tree looking for `.git` dirs, adopts each

#### `gitstead clone <url> [flags]`, `gitstead clone <selection> [flags]`

With a URL, add a single repo by hand and clone it, at its templated path or
`--path`. It is planned like any other repo, so a clone already at that path
is adopted instead, and it keeps that path and URL from then on.

With a selection instead, clone every repo it finds: the selection becomes a
discovery rule (`config.DiscoveryRule`), validated with the rest of config,
and run once (`discovery.RunDiscovery`) against `--provider`'s provider, the
only configured one, or, with none, a github.com provider whose token is
`gh auth token --hostname github.com --user <login>` when gh is logged in
there and `GITHUB_TOKEN` is unset. The repos it finds that aren't tracked are
planned (`reconcile.Repos`, `Planner.PlanRepos`) and cloned or adopted; nothing else
in the plan runs. On a terminal it asks whether to keep the rule; kept
(`--save <name>`), it is upserted into the config file in place (`config.Document`,
checked to load with its fragments first), with the provider when config lacked it, and the
repos are recorded as that rule's. Otherwise (`--no-save`, or no terminal)
they are recorded as added by hand (`manually_added`, the rule's tags as
their own) and put in the shared manifest when there is one. The rule is
named by `--save`, or after the owner (`mine` for `--mine`, `search` for
`--query`), languages, topics and names, made unique among config's rules.
On a terminal, before cloning, it asks: all of them, pick from the list
(a checklist, everything ticked), or none; repos picked off go in the rule's
`skip`. Without a terminal or with `--json` it clones the whole selection.

| Flag | Description |
|---|---|
| `--tag <tag>` | Assign tags (comma-separated) |
| `--path <override>` | Override the templated path (one repo) |
| `--org`, `--user`, `--group`, `--mine`, `--query` | The selection: an organization, a user, a GitLab group, the token's own repos (`affiliation: [owner]` on GitHub), or a raw search |
| `--language`, `--topic`, `--name`, `--name-pattern`, `--visibility`, `--forks`, `--archived` | Its filters, as a rule's `languages`, `topics`, `names` (globs; repeat or comma-separate), `name_pattern` (a regular expression), `visibility`, `include_forks`, `include_archived` |
| `--provider <name>` | The provider to search |
| `--save <name>`, `--no-save` | Keep the selection as a rule with this name, or don't ask |
| `--dry-run` | List what matches (`{rule, provider, new, tracked}` under `--json`); clone nothing |

```
$ gitstead clone git@github.com:someone/cool-lib.git --tag libs
$ gitstead clone --org acme --language go --topic service --save acme-services
```

#### `gitstead remove <repo-pattern> [flags]`

Stop tracking repos.

| Flag | Description |
|---|---|
| `--delete` | Also delete the clone from disk. Unique work -- including commits only a tag or other ref reaches -- is archived to `backup.archive_dir` first, in a bundle of the repo's whole history; a repo workspace copies' archives lean on -- any in `backup.archive_dir`, on record or not, or one whose description can't be read -- is bundled whole even without unique work. The ignored files `ignored_files.keep` names are archived with it, and the rest deleted, after the prompt says how many go. A clone that can't be inspected or archived, or that git is busy in (a lock file, a running gc, a rebase or merge under way), is kept and stays tracked, and the command exits non-zero. |
| `--archive` | Also move the clone, whole, to `backup.archive_dir/<id>/` and catalog it; `archives restore` puts it back. A clone with linked worktrees is kept and stays tracked, and the command exits non-zero. Exclusive with `--delete`. |
| `--yes` | Skip confirmation prompt |

#### `gitstead hooks post-clone|post-create`

Runs hooks again, printing their output as well as logging it.

| Subcommand | Description |
|---|---|
| `post-clone [<pattern>] [--tag t] [--set s]` | Each selected repo's `post_clone` hooks, in its clone. A repo not on disk is skipped and said so. |
| `post-create <workspace> [<agent>...]` | The `post_create` hooks of the workspace's copies (only these agents'): the repo's, then the workspace's. |

Exits non-zero (3) when any hook fails.

#### `gitstead archives ls|show|restore|rm|prune`

The catalog of archives gitstead made before taking copies and repos away:
verified bundles of unique work, and whole clones moved by `remove --archive`
or `cleanup.policy: archive`. Each archive is `<archive_dir>/<id>.bundle`
or the directory `<archive_dir>/<id>/`, with `<id>.json` describing it and
`<id>.ignored/` holding the ignored files kept. One of ignored files alone has
no bundle.

| Subcommand | Description |
|---|---|
| `ls [--workspace w] [--repo glob]` | ID, when, where it came from, the repo, what it saved. |
| `show <id>` | The description -- for a bundle, whether it holds the repo's whole history or leans on a base -- and the restore steps, by hand as well. |
| `restore <id> [--to path] [--base path]` | Put an archive back where it was (or `--to`). An archived clone is moved back and dropped from the catalog; a bundle is rebuilt into a clone -- branches, tags, remotes, HEAD, stash list, index, working tree, untracked files, LFS objects, submodules' archives, ignored files kept -- and stays in the catalog. A bundle that leans on a base is restored into a clone of it (`--base` names another, such as a restored archive of that repo), or of origin when it is gone. A repo's archive is then tracked by hand (`adopt`), so it is never judged stale again; a workspace copy's is not tracked. Refuses an occupied destination and -- without `--to` -- a repo tracked again meanwhile; with `--to` such a repo's archive is restored untracked. |
| `rm <id>... [--yes]` | Delete archives for good -- bundle or clone, description, LFS objects, ignored files, submodules' archives -- and drop them from the catalog. Only files named for the archive, beside it, are deleted. Asks first; without a terminal, needs `--yes`. |
| `prune [--dry-run]` | Delete, as `rm` does, every archive -- on record or not -- made more than `backup.archive_retention` ago, and drop it from the catalog; `sync` does this every run. Kept past retention, and listed with why: an archive of a repo's whole history (a complete bundle, or an archived clone) while a thin bundle that may lean on it stays -- one of the same repo (`ArchiveMeta.LeansOn`), or based on its clone or a submodule inside it; every such archive while any description in `archive_dir` can't be read; an archive whose description can't be read or that records no creation time. Thin bundles go first, so a whole-history archive goes in the same run as the last archive leaning on it. With `archive_retention: 0`, nothing. Each deletion is an `archive-prune` event. |

#### `gitstead accounts ls|gitconfig`

| Subcommand | Description |
|---|---|
| `ls` | Each account: hosts and owners, email, SSH key, signing mode, and its folders (`reconcile.AccountFolders`: per host and owner, the base_dir-joined leading part of the path template that doesn't depend on the repo name, or for a host-wide account the owner; none under a template starting with one). |
| `gitconfig [--write] [--install]` | Prints, or with `--write` writes, `$XDG_CONFIG_HOME/gitstead/accounts/<name>-<digest>.gitconfig` (`pathutil.FileName` of the name plus 8 hex digits of its SHA-256, so names that map to one file name -- or differ only in case -- get distinct files; a clash anyway is refused; the account's `reconcile.AccountGitConfig`: identity, signing, `core.sshCommand`) and `$XDG_CONFIG_HOME/gitstead/accounts.gitconfig` with an `[includeIf "gitdir:<folder>/"] path = <file>` per folder, shallower folders first, `*?[\` in the folder backslash-escaped. Both are written by `git config --file` and read back with `git config --list -z`, which must give exactly the entries meant, before anything is written. Folders two accounts claim are left out with a warning; accounts setting nothing or with no folders are skipped with the reason. `--install` also runs `git config --global --add include.path <file>` unless it is already there. |

#### `gitstead mirror [--repos g] [--tag t] [--set s] [--force]`

Make or update the mirrors that are due -- of each selected repo mirroring
is on for, not stale, last updated more than `mirror.interval` ago or failing
(all, with `--force`) -- `concurrency` at once. Per repo: a mirror recorded
elsewhere (`mirror_path`, the repo renamed since) is moved to
`<dir>/<key>.git` first; missing, it is made with `git clone --mirror <url>`
in a staging directory, renamed into place; present, it must have
`remote.origin.mirror=true` (else it is left alone and reported), gets the
recorded URL as origin, and fetches `origin` (`+refs/*:refs/*`, with
`--no-prune --no-prune-tags`, overriding `fetch.prune` and the like). A ref
the fetch moved to a commit that doesn't descend from its old tip (a
force-push) keeps that tip as `refs/gitstead-rewritten/<UTC time>/<ref>`, and
such refs older than `mirror.keep_rewritten` are deleted; with `lfs`,
`git lfs fetch --all origin`. Each within
`sync.clone_timeout`, with the repo's SSH key over SSH. Records `mirror_path`,
`last_mirror`, or `last_mirror_error`. `sync` runs the same after its
fetches unless `--no-fetch`. Mirrors are never deleted.

#### `gitstead remote-sync [flags]`

Back up each selected working copy and take it offsite now, under the
`remote_sync` policy it resolves to (enabled or not); with no selection,
workspace copies too.

| Flag | Description |
|---|---|
| `--repos <glob>` | Filter |
| `--tag <tag>` | Filter by tag |
| `--set <name>` | Filter by named set |
| `--dry-run` | Show what would be pushed and deleted, planned from the latest backups; writes nothing |
| `--list` | List the offsite refs every machine and copy left for the selected repos, with restore commands |

Algorithm, per copy (`gitops.PlanOffsite`/`PushOffsite`):

```
namespace = render(remote_sync.namespace, Machine, Copy)   # refs/gitstead/<machine>/<copy>
last      = state's offsite record (reset if remote or namespace changed)
latest    = this run's backup (snapshot commit, backup ID); unknown if none ran
wip: ref     push +<snapshot>:<ns>/wip/<id> unless already pushed;
             delete <ns>/wip/<older id> past keep (never the current one)
wip: branch  push +<commit of W's tree on HEAD>:refs/heads/gitstead/wip/<machine>/<copy>;
             delete it when the copy is clean
unpushed     branches with commits no refs/remotes/* reach (a linked worktree:
             only its own branch; a detached HEAD as "HEAD")
  push       push +<tip>:<ns>/heads/<branch> when changed; delete when gone
  bundle     git bundle create <archive_dir>/unpushed/<copy>.bundle <branches> --not --remotes
one `git push` per copy with every refspec; deletions are checked with
`ls-remote` first; a failed part keeps its old record and is retried next run
submodules   each checked-out submodule (recursively), the same way, as a copy of
             its own: run in the submodule, its own copy ID and namespace, the
             remote named in it or the template filled in from its origin; latest
             is the submodule's backup that went with the parent's (clean when the
             parent's names none). Records in offsite_submodules, by path; a
             submodule gone from the copy drops its record, its refs left
```

A dry run plans from the latest backup and the backups of submodules it
names. `--list` lists each repo's refs and, under `submodules`, each
checked-out submodule's on its own remote.

#### `gitstead config [flags]`

Print resolved configuration.

| Flag | Description |
|---|---|
| `--edit` | Open config in the editor `open` uses -- config's `editor`, else `$VISUAL`, else `$EDITOR`, else `vi` -- run by the shell with the path as an argument of its own, so a path with spaces or shell characters is passed whole |
| `--validate` | Validate config and exit |
| `--path` | Print config file path |
| `--for-repo <key>` | The settings one repo resolves to |
| `--redact` | Blank inline provider tokens |

The full config is printed as it applies on this machine: the config file
and its fragments merged, its `machines:` section laid over the rest,
`machines:` itself left out. Comment lines come first: the files read, in
merge order (`# Files read, in merge order: ~/.config/gitstead/config.yaml,
~/.config/gitstead/config.d/work.yaml`; with none, `# No config file at
<path>: the defaults and environment apply.`), then, when there are sections,
the machine, its aliases when the applied section has any (`# Machine
"My-Mac-Studio", also desktop: its machines: section is applied below (sections:
...)`), whether a section applied, and every section's name. `--json`
adds `files` (the paths read, in order, `[]` for none) and `machine_applied`
when there are sections; `--validate --json` prints `path`, `files` and
`valid`. With `--machine <name>`, another machine's.

#### `gitstead cd|path|open <query>`

Find a tracked repo, workspace, agent's folder or copy from part of its name
(`internal/jump`). Each candidate is matched by key, `owner/name`, name and
folder; a whole name fits best, then a path suffix (`acme/api`), a prefix, a
substring, and last the letters in order. Several words must all fit (`app
2` is workspace app's agent-2). A repo beats a workspace that fits equally
(`--kind` picks one); two of one kind are asked about on a terminal, else
listed with exit 1. `path` prints the folder; `cd` does too, unless the
`shell-init` function runs it, which changes directory; `open` runs `editor`,
else `$VISUAL`, else `$EDITOR`, with the path as its last argument, in that
folder, and `open --web` opens the repo's page on its host.

#### `gitstead shell-init bash|zsh|fish`

Print the shell integration, which the startup file evaluates (`eval "$(gitstead
shell-init zsh)"`; fish: `gitstead shell-init fish | source`): a `gitstead`
function that runs `cd` as `cd "$(command gitstead path ...)"` and hands
everything else to the binary, and tab completion -- `complete -o default -C
<this binary> gitstead` (zsh: through `bashcompinit`, loading `compinit` first
when `compdef` isn't defined; fish: a `complete -c gitstead` function setting
`COMP_LINE`). The binary answers completion requests (`COMP_LINE` set)
through kongplete's predictors: repo keys, tags, sets, workspaces, fleets,
jump targets. `install-completions` prints the completion part alone, for
the login shell kongplete detects.

#### `gitstead version`

Print version, commit, build date.

```
$ gitstead version
gitstead v1.42 (abc1234, built 2026-04-17)
```

### Operate layer

Beyond the discover/sync/backup core, these commands make a fleet of repos and
agent workspaces easy to set up and operate. All repo-selecting commands share
one selector: `--repos <glob>` ∩ `--tag <tag>` ∩ `--set <name>` (named sets from
config). A glob over repo keys, here and in `overrides`, `sets` and workspaces'
`repos`, is `repourl.MatchKey`'s: `*` matches any run of characters, `/`
included, `?` one, `[...]`/`[!...]` one of a class; an exact key matches
itself. A malformed pattern in config fails validation.

| Command | Description |
|---|---|
| `bootstrap` | One-command machine setup: init (if missing) → doctor → discover --apply → sync → install-agent. `--profile` (tag scope; also names the schedule and limits it to the tag), `--no-agent`, `--dry-run`. A schedule of that name another tool installed is left alone: the step is skipped, saying so, and bootstrap still succeeds. |
| `plan [--json]` | Discover and show every change config asks for -- repos and workspaces -- with drift and blocked changes. Changes nothing. |
| `apply [--yes]` | Discover and make every change, including moves and removals; asks before those unless `--yes` (refuses without a terminal). Saves state after each change; non-zero exit if any change failed or was blocked. |
| `doctor` | Offline, read-only preflight: git present and no older than 2.39 (a warning when it is: work that has landed can't be told from work that hasn't), config valid (naming the config file and fragments read, in merge order), base_dir writable, provider tokens resolve, configured SSH keys exist, whether a sync is running, state lock free within 5s (held longer, its holder is reported as stuck), each recorded schedule installed with its binary present and lingering on (systemd), doctor itself passing in each schedule's recorded environment, each schedule another tool installed under gitstead's naming reported at info (`background sync <job> is installed by another tool (<where>); doctor does not check its environment`), never as missing, the last sync's age -- a failure when a schedule is installed and none has run for `sync.stale_after` (or twice the shortest recorded interval, if longer) --, tracked repos on disk with matching origin, each repo and workspace copy with `failed_runs` or a standing fetch, backup or offsite error (longest failing first, ten at most; a warning until it has failed for `sync.stale_after`, then a failure). Non-zero exit on failure. |
| `install-agent` | Install a named background sync (`--name`, default `default`) running `sync --quiet` plus its selection (`--repos`/`--tag`/`--set`) every `--interval` (must divide an hour or a day). Records a stable binary path (refuses `/nix/store`, Cellar and temporary paths), the current `PATH` and a long-lived `SSH_AUTH_SOCK`; runs at nice 10 with idle I/O. launchd: LaunchAgent, or `--daemon` LaunchDaemon with `UserName` via sudo. systemd: `OnCalendar=` + `Persistent=true`; `--linger` enables lingering. cron: refuses to rewrite an unreadable crontab, backs it up first, touches only lines with its marker. Recorded in state under `schedules`; `--list`, `--uninstall`, `--print`. Another tool's schedule: `scheduler.Host.Definitions` finds every schedule defined under gitstead's naming -- launchd agents and daemons labelled `com.ashtonian.gitstead[.<name>]`, systemd user units `gitstead[-<name>].service`/`.timer`, crontab lines with the marker -- and one that state doesn't record by that name, kind and daemon flag is another tool's (`unmanagedSchedules`). Installing or (`--uninstall`) removing a schedule of its name and backend is refused, naming its files, with nothing changed, `--print` included; `--force` replaces it (removing one in another backend) or removes it. A crontab that can't be read fails the check. |
| `exec [--set/--tag/--repos] -- <cmd>` | Run a command in each matching repo (parallel, bounded by concurrency). `--fail-fast`; non-zero exit if any failed. |
| `manifest export [--out]` / `import <file>` | Portable `{url,tags,path,account,ssh_key}` manifest of the tracked set, to rehydrate a new machine (captures manual adoptions). import is idempotent and clones over the url's transport, or a `repo` entry's over `CloneProtocolFor`. An entry naming an account (which must exist) or an SSH key is first kept where config reads it -- the shared `manifest:`, else config's `repos:`, edited in place -- so the clone gets that identity and key, and keeps them; export writes each repo's `repos:` or manifest binding. |
| `manifest save [--dry-run]` | Add each repo tracked by hand that neither `repos:` nor the shared manifest lists to the manifest; with no `manifest:`, print them as `repos:` entries. |

A `repos:` (or manifest) entry names its repo by exactly one of `url` and
`repo` (`config.ManualRepo.Identity`; validation names the entry otherwise).
`url` is parsed by `repourl.Parse` and kept as the repo's only URL, under its
own transport. `repo` is a key, `host/owner/name` with a possibly
multi-segment owner (`repourl.ParseKey`; no scheme, `@`, `:`, whitespace,
`.git` suffix, empty or dot segment, or `local` host), whose repo gets both
`git@<host>:<owner>/<name>.git` and `https://<host>/<owner>/<name>.git`, the
key's case kept, so `reconcile`'s `cloneURL` picks one by
`CloneProtocolFor` as for a discovered repo: a matching override's
`clone_protocol`, else the top-level one. `manifest import` of a `repo` entry clones from the URL that protocol
gives. An entry of either form for a repo a rule found replaces the found
one in discovery, keeping the rule as discoverer and adding its tags
(`addManualRepos`). Every lookup by key -- `RepoEntry`, bindings, the
manifest's `Has`/`Upsert`/`Remove`, `MatchesRepo` -- goes through
`Identity`, so both forms are one repo's entry. New entries gitstead writes
(`manifest export`, `manifest save`, `recordInManifest` after a hand
addition) name the repo by `url`; `manifest import` keeps the imported
entry's form. An update to an existing entry keeps the form that entry has
(`ManualRepo.namedAs`, used by `Manifest.Upsert` and `Document.UpsertRepo`):
a `repo` entry keeps its key and the update's URL is dropped, and a `url`
entry takes a `url` update's URL, or keeps its own against a `repo` update.

The shared manifest (`manifest: <path>`) has the export format (`repos:` of
`url` or `repo`, `tags`, `path`, and `ssh_key`/`account` as in `repos:`). Config loading
reads it after normalizing and appends its entries to `repos:` -- a missing
file is empty, a malformed one or an entry with a credential is a load error
-- so discovery's `_manual` rule finds them on every machine. An entry's
`path` (also allowed in `repos:`) is absolute, `~`-relative, or relative to
the repo's `base_dir`, and replaces `path_template` for it. After a hand
addition is applied (`addByHand`: clone, adopt, manifest import), the repo's
entry is upserted -- URL, user tags, `config.PortablePath` of its path
(`""` when templated) -- and `remove` drops the entries of what it untracked.
Writes hold an flock (30s wait, then exit 75) on a lock file in gitstead's cache directory (`$XDG_CACHE_HOME/gitstead/locks/manifest-<hash of its path>.lock`), never beside the manifest, and replace the file
through a synced temp file and rename. Entries match by repo key, so a URL's
transport may differ. Manifest commands never write config, with one
exception: without `manifest:`, `manifest import` keeps an entry's `account`
or `ssh_key` in config's `repos:`, edited in place (state can't hold them); a
read-only config fails that entry, naming what to add. (`setup` and `clone
--save` also edit config, when asked.)
| `restore <repo> [id]` | Recover a backup: print steps (default), `--into <dir>` (clone+apply to a scratch dir), or `--apply` onto the tree (refuses dirty without `--force`). id defaults to `latest`. |
| `report [--since]` / `log [-n]` | Summarize / list recent activity from the operation log (clone/sync/backup/remove/workspace events and applied changes). |
| `config --redact` | Print the resolved config with inline provider tokens blanked (token_env/token_command kept), safe to share. |

The **operation log** is an append-only JSONL file next to the state file
(`events.jsonl`), written best-effort on every mutation (O_APPEND keeps
concurrent line writes atomic) and bounded to a few MiB by trimming the oldest
entries.

---

## Configuration

**File**: `$XDG_CONFIG_HOME/gitstead/config.yaml`, else `~/.config/gitstead/config.yaml` (overridable with `--config` or `GITSTEAD_CONFIG`), with the fragments in the `config.d` beside it merged in ([Config fragments](#config-fragments)). State, the operation log, backups, archives and mirrors default to `$XDG_DATA_HOME/gitstead`, else `~/.local/share/gitstead`; workspace caches to `$XDG_CACHE_HOME/gitstead`, else `~/.cache/gitstead`.

**Loading precedence** (koanf, highest wins): CLI flags -> env vars (`GITSTEAD_*`) -> config file and fragments, merged -> defaults.

```yaml
# ============================================================================
# gitstead configuration
# ============================================================================

# Accounts: one identity on one or more hosts. Its ssh_key and git identity are
# written into every repo it covers (core.sshCommand, user.name, user.email).
# A repo's account is named by an override, its repos: entry, its rule or the
# rule's provider (`account:`), else matched by hosts and owners.
accounts:
  - name: work
    hosts: [github.com]
    owners: [acme]                 # empty = every owner on these hosts no other account claims
    ssh_key: "~/.ssh/id_work"
    git: {name: "Your Name", email: "you@acme.com"}
    signing:                       # inherit (default) | required | off
      mode: required               # required writes commit/tag.gpgsign, gpg.format,
      key: "~/.ssh/id_work.pub"    # user.signingkey and the signer program; off sets
                                   # commit/tag.gpgsign false; doctor test-signs headless

# Base directory for all cloned repos. Supports ~ expansion.
base_dir: "~/repos"

# Go template for directory structure under base_dir.
# Available fields: {{.Host}}, {{.Owner}}, {{.Name}}, {{.FullName}} (owner/name)
path_template: "{{.Host}}/{{.Owner}}/{{.Name}}"

# Git transport for clone/fetch: "ssh" (default, uses SSH agent/keys) or "https"
# (auth via git's own credential helper; gitstead stores no credentials).
# Overridable per repo set under `overrides:`. Applies to discovered repos and
# repos: entries given by `repo:` key; a `url:` entry keeps its URL's.
clone_protocol: "ssh"

# Max concurrent git operations (clone, fetch, backup). The views that only
# read working trees (ws status, ws overview, status --live, top) read this
# many at once and no more than a third of the CPUs (at least 2).
concurrency: 8

# How long a command waits for another run's state write before exiting 75.
lock_timeout: "2m"

# Named, reusable repo selections for `--set <name>` on status/sync/backup/run/
# remove/remote-sync. In a set: repos globs OR tags OR accounts (the covering
# account) OR rules (the discovering rule) -- all empty = all -- then
# exclude_archived. --set composes (AND) with inline --repos/--tag.
sets:
  - name: core
    repos: ["github.com/acme/*"]
  - name: active-backend
    tags: ["backend"]
    exclude_archived: true

# Agent profiles: commands typed into an interactive shell in an agent's replica.
agents:
  - name: claude
    command: "claude"
    resume: "claude --continue"
    # status: a shell command run in a running agent's replica (its env,
    # sync.inspect_timeout); its first line is the agent's status in ws status
    # and fleet status (agent_status in --json). Optional.

# How new clones are made; also accounts[].clone and overrides[].clone, each
# overriding the one before field by field.
clone:
  filter: ""                 # blob:none | blob:limit=<size> | tree:<depth>
  depth: 0                   # commits per branch (with --no-single-branch); 0 = all
  sparse: []                 # cone-mode directories; [] = everything (an override's [] undoes a default)
  submodules: false          # check out submodules within sparse, recursively, with filter and depth
  lfs: auto                  # auto | skip (managed lfs.fetchexclude=*, so existing clones get it too)

# Settings every workspace starts from; see Workspaces.
workspace_defaults:
  root: "~/workspaces"
  isolation: worktree        # worktree | clone | reference-clone | shared
  agents: 1
  max_agents: 0              # replicas a declared workspace may grow to as runs and subagents claim them; 0 = agents
  reclaim_after: 72h         # a claim with none free retires, archived, the replica holding work idle longest past this; 0 = never
  shrink_after: 72h          # a sync retires a vacant replica made past agents once it is idle this long; 0 = never
  runs_per_replica: one      # one | one_per_profile: each profile's run beside the others'
  agent_name: "agent-{{.N}}"
  branch: "agents/{{.Workspace}}/{{.Agent}}"
  hooks:
    post_create: []          # after the repo's post_create; a workspace's own replaces it
  ports: {base: 41000, count: 10}   # each agent's block; base 0 = none; workspaces[].ports overrides
  env: {}                    # templates of AgentVars; a workspace's env adds to it, name by name
  cache_root: ""             # "" = $XDG_CACHE_HOME/gitstead/workspaces; <cache_root>/<workspace> is shared

workspaces:
  - name: app
    repos: ["github.com/acme/api"]   # keys, globs, local paths or URLs; or set:, or path:
    agents: 4

# ============================================================================
# Provider Instances
# ============================================================================

# Named provider instances. Supports multiple GitHub, GitLab, and Gitea/Forgejo instances
# (e.g., github.com + GitHub Enterprise + self-hosted GitLab + Gitea).
# Each discovery rule references a provider by name.
providers:
  - name: "github.com"            # Unique name, referenced by discovery rules
    type: "github"                # "github", "gitlab", "gitea", or "forgejo"
    # API URL. Leave empty for github.com / gitlab.com defaults.
    url: ""                       # e.g., "https://ghes.company.com" for GitHub Enterprise
    # Auth token. Resolved in order: token field > env var > token_command output.
    token: ""
    # Env var name to check for token. Default: GITHUB_TOKEN / GITLAB_TOKEN.
    token_env: ""                 # e.g., "GHES_TOKEN" for a second GitHub instance
    # Shell command to retrieve token. Useful for credential managers.
    token_command: "gh auth token"
    # Default SSH key for all repos from this provider (overridable per-rule).
    ssh_key: ""                   # e.g., "~/.ssh/id_personal"

  # Example: GitHub Enterprise
  # - name: "ghes.company.com"
  #   type: "github"
  #   url: "https://ghes.company.com"
  #   token_env: "GHES_TOKEN"
  #   token_command: "gh auth token -h ghes.company.com"
  #   ssh_key: "~/.ssh/id_work"

  # Example: Self-hosted GitLab
  # - name: "gitlab.company.com"
  #   type: "gitlab"
  #   url: "https://gitlab.company.com"
  #   token_env: "GITLAB_COMPANY_TOKEN"
  #   token_command: ""
  #   ssh_key: "~/.ssh/id_work"

  # Example: gitlab.com
  # - name: "gitlab.com"
  #   type: "gitlab"
  #   url: ""                     # defaults to https://gitlab.com
  #   token_command: "glab auth token"

# ============================================================================
# Discovery Rules
# ============================================================================

# Each rule discovers repos from a named provider instance.
# Repos matching ANY rule are included. All rules run during `gitstead discover`.
discovery:
  - name: "my-github"
    provider: "github.com"        # References a provider by name from above
    # Exactly one of: user, org
    user: ""                      # GitHub username (uses authenticated user if empty)
    org: ""                       # GitHub organization

    # Raw provider search query. Mutually exclusive with user/org/group and the
    # structured filters below; routed to the provider's native search API.
    # GitHub caps search results at 1000 (discover warns when exceeded).
    query: ""                     # e.g., "org:acme language:go stars:>50"

    # Filters (all optional, empty = no filter)
    include_forks: false
    include_archived: false
    visibility: "all"             # "all", "public", "private", "internal"
    languages: []                 # e.g., ["Go", "Rust"] -- any of the repo's languages, case-insensitive
    topics: []                    # e.g., ["backend"] -- repo must have ALL listed topics
    names: []                     # e.g., ["billing", "svc-*"] -- any of them, ignoring case: a word matches
                                  # whole words of the name (config.NameMatches), a pattern with * ? [...] is a glob
    skip: []                      # e.g., ["billing-legacy"] -- repos left out by exact name
    name_pattern: ""              # Regex filter on repo name (e.g., "^api-"); with names, both must match

    # Tags assigned to repos discovered by this rule. Used for filtering in commands.
    tags: []                      # e.g., ["personal", "oss"]

    # SSH key override for this rule's repos (overrides provider default).
    ssh_key: ""                   # e.g., "~/.ssh/id_work"

  # --- GitHub Enterprise example ---
  # - name: "work-backend"
  #   provider: "ghes.company.com"
  #   org: "backend-team"
  #   topics: ["service"]
  #   tags: ["work", "backend"]
  #   ssh_key: "~/.ssh/id_work"

  # --- GitLab example ---
  # - name: "work-gitlab"
  #   provider: "gitlab.com"
  #   group: ""                   # GitLab group/subgroup path (e.g., "my-company/backend")
  #   user: ""                    # GitLab username
  #   include_forks: false
  #   include_archived: false
  #   visibility: "all"           # "all", "public", "internal", "private"
  #   topics: []
  #   name_pattern: ""
  #   tags: ["work"]
  #   ssh_key: ""

# ============================================================================
# Exclude Rules
# ============================================================================

# Repos matching ANY exclude rule are skipped, even if a discovery rule matched them.
exclude:
  # Regex on the repo's name
  - name_pattern: ""              # e.g., "^deprecated-"
  # Words in the repo's name, or globs, as discovery rules' names
  - names: []                     # e.g., ["sandbox", "*-experiment"]
  # Repo keys, or globs over them as in overrides
  - repos: []                     # e.g., ["github.com/my-org/legacy-*"]

# ============================================================================
# Per-Repo Overrides
# ============================================================================

# Override any setting for specific repos. Matched by full name (host/owner/name)
# or glob pattern. Later entries take precedence over earlier ones, for every
# setting; each value is validated as the setting itself is.
overrides:
  # Override by exact repo
  - repos: ["github.com/company/huge-monorepo"]
    sync:
      timeout_per_repo: "15m"
    backup:
      include_untracked: false

  # Override by glob pattern -- all company repos
  - repos: ["ghes.company.com/*"]
    ssh_key: "~/.ssh/id_work"
    backup:
      strategy: "patch"           # Company policy: no custom refs
    remote_sync:
      enabled: false

  # Override for a personal repo
  - repos: ["github.com/your-login/dotfiles"]
    backup:
      enabled: false
    path_template: "{{.Name}}"

# ============================================================================
# Sync Settings
# ============================================================================

sync:
  # Run discovery before sync (auto-clone new repos). When true, `gitstead sync`
  # also runs the equivalent of `gitstead discover --apply` before fetching.
  auto_discover: true

  # Minimum time between fetches for the same repo. Prevents redundant work on
  # frequent cron runs. Duration string (e.g., "10m", "1h").
  min_fetch_interval: "10m"

  # Deadlines; 0 means none. When one passes, git and everything it started is
  # asked to end, so that git deletes its lock files, and killed 2 s later. The
  # error names the setting.
  timeout_per_repo: "5m"    # one repo's fetch, retries included
  backup_timeout: "2m"      # one working copy's backup and status read
  clone_timeout: "30m"      # one clone; one archive of a clone or copy before it is removed
  inspect_timeout: "1m"     # one look at a working copy while planning
  api_timeout: "60s"        # one provider API request attempt
  discovery_timeout: "5m"   # one discovery rule: lookups, retries and rate-limit waits included

  # Number of retries on transient network failures (per repo).
  retries: 2

  # Retry backoff base duration. Actual delay: base * 2^attempt.
  retry_backoff: "2s"

  # After a successful fetch of a tracked clone: "off", or "ff-only-clean" --
  # git merge --ff-only --no-overwrite-ignore @{upstream} when the branch is
  # behind and not ahead,
  # no tracked file has changes, and git isn't busy (gitops.CheckIdle).
  # Otherwise update_skipped records why. Workspace copies are never updated.
  update: "off"

  # With a schedule installed (gitstead's, or another tool's under gitstead's
  # naming) and last_sync older than max(stale_after, 2 x the shortest recorded
  # schedule interval), doctor fails and status says so. Also the age at which
  # doctor reports a failing repo or copy as a problem, not a warning. 0: off.
  stale_after: "24h"

  # A fetch that finds a git lock file older than this, with no git command
  # working in the repository (any of its worktrees, for a shared lock), fails
  # with gitops.ErrLockAbandoned instead of being passed over. 0: never.
  abandoned_lock_after: "1h"

# ============================================================================
# Config Changes
# ============================================================================

reconcile:
  # What sync and discover --apply change on their own: "safe" (everything that
  # moves and deletes nothing), "all" (also move repos), "none" (only report).
  auto: "safe"
  # Values gitstead set that were changed by hand: "report" or "overwrite".
  drift: "report"

# ============================================================================
# Cleanup Policy (Stale Repos)
# ============================================================================

# Controls what happens when a previously-discovered repo is no longer found
# by any discovery rule (deleted upstream, removed from org, etc.).
cleanup:
  # Policy: "mark_stale" (default), "remove", "archive", "remove_and_delete", "ignore"
  # - mark_stale: set status to "stale" in state. No disk changes. Visible in `gitstead status --stale`.
  # - remove: remove from state after grace_period. Keep files on disk.
  # - archive: remove from state after grace_period and move the clone, whole,
  #   to backup.archive_dir/<id>/, catalogued; `archives restore` puts it back.
  #   A clone with linked worktrees or workspace copies is kept and stays tracked.
  # - remove_and_delete: remove from state AND delete from disk after grace_period.
  #   Unique work is archived to backup.archive_dir first, in a bundle of the
  #   repo's whole history that restores with no upstream; a repo that can't be
  #   archived, or that git is busy in, is kept, stays tracked and is reported.
  # - ignore: never mark stale, never remove; such repos keep syncing. Manual cleanup only.
  # A stale repo is no longer fetched or pushed offsite, but is still backed up.
  policy: "mark_stale"

  # Grace period before "remove", "archive" or "remove_and_delete" take effect.
  # Repo must be continuously stale for this duration. Protects against
  # temporary API failures or org permission changes.
  grace_period: "30d"

  # Never judge repos added by hand: `gitstead clone`, `gitstead adopt` and
  # `repos:` entries (rule "_manual"). They stay tracked until `gitstead remove`.
  protect_manual: true

# ============================================================================
# Backup Settings
# ============================================================================

backup:
  # Enable transparent backup of uncommitted changes during sync.
  enabled: true

  # Strategy: where each snapshot (index, working tree, untracked files) is kept.
  # - stash-ref: a stash-format commit at refs/gitstead/backups/<copy>/<id>.
  # - patch: the same snapshot as patches + a tarball under patch_dir; outlives the repo.
  # - both: both (recommended).
  strategy: "both"

  # Back up untracked files (ignored files never are).
  include_untracked: true
  # Untracked files over these sizes are left out and reported.
  max_untracked_file_mb: 50
  max_untracked_total_mb: 500

  # Retention per working copy: every backup younger than keep_all, then the
  # newest of each day younger than keep_daily, then at most max_per_copy
  # (0 = no cap). The newest backup is always kept.
  keep_all: "24h"
  keep_daily: "336h"
  max_per_copy: 100

  # Directory for patch file storage. Supports ~ expansion.
  # Default: ~/.local/share/gitstead/patches/
  patch_dir: ""

  # Where gitstead archives unique work (a verified git bundle plus a .json
  # restore note) before deleting a clone or worktree.
  # Default: ~/.local/share/gitstead/archive/
  archive_dir: ""

  # How long an archive is kept; sync and `archives prune` delete older ones,
  # except a whole-history archive a kept thin one may need. 0 = forever.
  archive_retention: "4320h"

# ============================================================================
# Upkeep
# ============================================================================

maintenance:
  enabled: true                   # sync clears old temporary packs and runs git maintenance
  temp_pack_age: "24h"            # older ones were left behind (min 1h)
  timeout: "10m"                  # per clone or copy; 0 = none

# ============================================================================
# Mirrors
# ============================================================================

# Full mirrors of upstreams; also accounts[].mirror and overrides[].mirror
# ({enabled, lfs}), the most specific winning.
mirror:
  enabled: false
  dir: ""                         # "" = ~/.local/share/gitstead/mirrors; <dir>/<key>.git
  interval: "24h"                 # sync updates a mirror at most this often (a failing one every sync)
  lfs: false                      # git lfs fetch --all into the mirror
  keep_rewritten: "2160h"         # keep the old tips of rewritten refs; 0 keeps none

# ============================================================================
# Remote Sync Settings
# ============================================================================

remote_sync:
  # Take each working copy offsite during sync: uncommitted work and commits
  # no remote has, pushed under a hidden namespace the copy owns. `gitstead
  # remote-sync` does it on demand either way. Any key below can be set per
  # account (accounts[].remote_sync) or per repo (overrides[].remote_sync).
  enabled: false

  # A remote name, or a URL template ({{.Host}}, {{.Owner}}, {{.Name}},
  # {{.FullName}}) for a separate backup remote, e.g.
  # "git@backup.example:{{.Host}}/{{.FullName}}.git". Hidden refs don't show
  # in branch lists or trigger CI, but anyone who can read the remote can
  # fetch them.
  remote: "origin"

  # Uncommitted work: "ref" pushes each new backup to <namespace>/wip/<id>
  # (untracked files and the staged/unstaged split included); "branch" pushes
  # a visible branch gitstead/wip/<machine>/<copy> (tracked changes only, on
  # top of HEAD); "off" pushes none.
  wip: "ref"

  # Commits no remote has: "push" saves each such branch as
  # <namespace>/heads/<branch> (your branches are never pushed); "bundle"
  # writes them to backup.archive_dir/unpushed/<copy>.bundle (protects against
  # a deleted branch, not a lost disk); "off" does neither.
  unpushed: "push"

  # The hidden ref prefix each copy owns on the remote. Must stay under refs/,
  # outside branches and tags, and include {{.Copy}}.
  namespace: "refs/gitstead/{{.Machine}}/{{.Copy}}"

  # How long a pushed WIP ref stays; the current one always stays.
  keep: "720h"

# ============================================================================
# Hooks
# ============================================================================

# Commands run with /bin/sh -c in a checkout gitstead just made; also
# accounts[].hooks and overrides[].hooks (most specific list wins, [] = none),
# and workspace_defaults.hooks / workspaces[].hooks for post_create.
hooks:
  post_clone: []                  # in a repo's new clone; never in one adopted
  post_create: []                 # in each new workspace copy, then the workspace's own
  timeout: "15m"                  # each command; 0 = none

# ============================================================================
# Ignored files
# ============================================================================

# What becomes of the files git ignores; also overrides[].ignored_files, each
# key replacing the one before. Patterns are gitignore's.
ignored_files:
  carry: []                       # given to workspace copies, besides the repo's .worktreeinclude
  # keep: []                      # archived when their folder is deleted; unset: what is carried
  keep_max_mb: 100                # per archive, smallest first; 0 = no limit
  clean: false                    # clean a replica handed to a new run or subagent

# ============================================================================
# Notifications
# ============================================================================

notify:
  # Enable native OS notifications (macOS Notification Center / Linux notify-send).
  # Notifications fire on: sync errors, sync completion summary, stale repo warnings.
  # Silently ignored in Docker/headless (no error if notification command missing).
  enabled: false

  # When to notify:
  on_error: true                  # Notify when repos fail to fetch/backup
  on_completion: false            # Notify on every sync completion (noisy for cron)
  on_stale: true                  # Notify when new stale repos detected
  on_waiting: true                # Notify when an agent is waiting for you
  on_reclaim: true                # Notify when a claim reclaims an idle replica, archiving its work
  timeout: "10s"                  # how long sending one notification may take
  waiting_after: "30s"            # a tmux pane quiet this long after working is waiting; 0 = off

# ============================================================================
# Logging
# ============================================================================

log:
  # Log level: "debug", "info", "warn", "error"
  level: "info"

  # Log format: "json" or "text"
  format: "json"

  # Log file path. Empty = stderr only. Useful for cron.
  # Logs always go to stderr; this adds a file output in addition.
  # Past 8 MiB it is moved to <file>.1 when gitstead next opens it.
  file: ""                        # e.g., "~/.local/share/gitstead/gitstead.log"

# ============================================================================
# Machines
# ============================================================================

# machine: ""                     # GITSTEAD_MACHINE / --machine; default this machine's name
machines: {}                      # by machine name or alias: aliases, base_dir,
                                  # clone_protocol, workspace_defaults, backup,
                                  # overrides, repos, discovery, workspaces, fleets
```

### Per-machine sections

`config.Load` runs `applyMachines` after `normalize`. With `machines:` empty
it does nothing. Otherwise:

1. The machine is `machine` (file, `GITSTEAD_MACHINE`, `--machine`), else on
   darwin `scutil --get LocalHostName` (bounded by 2 s), else `os.Hostname()`
   up to its first `.`.
2. Every section's name must be a valid name (letters, digits, `-`, `_`, no
   `.`), and every section is merged over the top level and normalized and
   validated as the whole config is -- errors are prefixed `machines.<name>:`
   -- so one machine's mistake fails the load on every machine. Unknown keys
   in a section are rejected by the loader as anywhere else.
3. The section whose name equals the machine's ignoring case (an exact match
   preferred), else the one with the machine's name among its `aliases`
   (ignoring case), replaces the config with its merge, and
   `MachineSection()` reports it, by the section's own name; with none, the
   top level stands. Sections keyed by an alias were folded into their
   machine's by the merge (Config fragments, step 3), so `MachineNames()` and
   `Machines` hold the machines' own names only, each with its `aliases`.

The merge, per key of a section:

| Key | Merge |
|---|---|
| `aliases` | Not laid over the config: the merge and step 3 read it. |
| `base_dir`, `clone_protocol` | Replaces when set; `clone_protocol` is validated `oneof=ssh https`, and `CloneProtocolFor` falls back to it after overrides and the rule's provider. |
| `workspace_defaults` | Pointer fields: each set one replaces; `env` merges by name. |
| `backup` | `MachineBackup`, a pointer field per `BackupCfg` key (`archive_dir` and `archive_retention` included, which overrides can't set), each validated as `BackupCfg`'s is when set: each set one replaces, then `normalize` expands `~`. `ResolveForRepo` applies overrides' `backup` over it. |
| `overrides`, `repos`, `discovery` | Appended; `ResolveForRepo` applies overrides in order, so the section's win. |
| `workspaces` | By name: `Workspace.over` replaces each non-zero key -- `repos`/`set`/`path` as one -- and merges `env`; a new name is appended. |
| `fleets` | By name: `Fleet.over` replaces each non-empty key, and `groups` or `workspaces` replace the fleet's parts (setting one clears the other); a new name is appended. |

A reflection test fills every field of `Workspace`, `Fleet`,
`MachineWorkspaceDefaults` and `MachineBackup` and checks the merge carries
each, so a key added to one of those types without a merge rule fails; for
`MachineBackup` it also requires a field for every `BackupCfg` key, with the
same `koanf` key and `BackupCfg`'s rule made `omitempty`. `machine` here is not the
name offsite refs use: state's `machine`, chosen once on first offsite push.

### Config fragments

`config.Load(ctx, path)` reads the config file at `path` and the fragments in
`FragmentDir(path)` -- `config.d` beside it, whichever path is in effect --
and merges them into the one tree the loader reads:

1. **Discovery** (`fragmentPaths`): `os.ReadDir(config.d)` -- sorted by name in
   byte order -- keeping names ending in `.yaml` or `.yml` that don't start
   with `.`. No `config.d` means no fragments; a `config.d` that can't be
   listed, isn't a directory or is a broken link is an error. Each fragment is
   `os.Stat`ed (following links) and must be a regular file. The main file is
   optional only under `WithOptionalFile` (the default path); missing
   otherwise it is `ErrNotFound`, fragments or not. `FilesFor(path)` lists the
   files that exist, for `bootstrap` (setup only when there are none) and
   `setup` (which loads the existing config when any exists).
2. **Per file** (`readSources`, `parseSource`): each file is read once and
   parsed with koanf's YAML parser into a tree. A fragment with a top-level
   `machine` key (any case) is refused, pointing at `GITSTEAD_MACHINE` and
   `--machine`. The tree is then loaded alone through
   `github.com/ashtonian/pkg/config` as a base provider with validation
   skipped, so the loader's strict decode reports unknown keys (with
   suggestions) and values of the wrong type against that file. Errors are
   `config <file> does not parse: ...` and `config <file> is invalid: ...`.
   The decode's machine `aliases`, by declaring section, ride along in the
   file's `source`, decoded as the loader decodes them (a list, or a
   comma-separated string).
3. **Merge** (`mergeSources`): first `machineAliases` reads every file's
   machine aliases into one map, alias (lowercased) to the machine's name as
   the declaring file spells it, so a section keyed by an alias merges into
   its machine's whichever file comes first. It refuses, as `config <file> is
   invalid: machines.<name>.aliases: ...` naming the declaring file, an alias
   that isn't a valid section name (`validMachineName`), one equal to its own
   section's name, one another machine already claims (naming that file), and
   a declaring section whose name is itself another machine's alias. Then the
   trees, main first, merge into an empty one by `merger`, walking `Config`'s
   types. `kindOf` is the one statement of the rules:

   | Type | Kind | Merge |
   |---|---|---|
   | struct (not a `TextUnmarshaler`), through pointers | `mergeFields` | Key by key; keys matched to fields ignoring case and rewritten to the field's spelling. |
   | `[]struct` whose struct has a `name` key | `mergeByName` | Appended in file order; an entry's `name` defined in two different files is a `ConflictError`. Two of one name in one file stay validation's to judge, as before. |
   | other `[]struct` | `mergeAppend` | Appended in file order. |
   | any other slice | `mergeOnce` | One setting's value. |
   | `map[string]Machine` | `mergeMachines` | By machine name: an exact match, else a case-insensitive match with a section an earlier file gave (keeping its spelling); each merged as `Machine`, by these rules. One file's sections stay as written, except that a section keyed by an alias joins its machine's -- by an exact match, else a case-insensitive one from any file, this one included -- with the alias recorded as where its keys came from. |
   | other maps | `mergeEntries` | Key by key; a key two files set is a `ConflictError`. |
   | anything else | `mergeOnce` | The first file to set the key keeps it; a second is a `ConflictError`, whatever its value. |

   A null section, list or map adds nothing. A value whose shape doesn't fit
   its kind -- a shorthand the decoder expands, such as one mapping for a list
   or `k=v` text for a map -- merges as `mergeOnce`. Keys are visited in
   sorted order, so the conflict reported is the same every run. A single
   file merges into a tree equal to its own (`TestMergeSources_OneFileIsItself`)
   unless it keys a section by an alias. The merger records each key's
   `origin`: the file, and the alias whose section set it, if one did.
   `ConflictError{Key, Files, Aliases}` names what both set -- `sync.update`,
   `workspace_defaults.env.EDITOR`, `machines.desktop.base_dir` (under the
   machine's name, whichever section set it), `accounts entry "work"` -- and
   the two files, each followed by `(as machines.<alias>)` when it set the key
   in an alias's section, and says each setting may be set in only one file.
   One file setting a key in a machine's section and its alias's, or a named
   entry there, is the same error with the file twice: `... is set twice in
   <file>, in the machine's section and as machines.<alias>, its alias: each
   setting may be set once`. Two entries of one name in one section, alias or
   none, stay validation's. `TestMergeKinds` lists every list and map key of `Config`
   and `Machine` with its kind, so a new one's rule is chosen on purpose.
4. **Load**: one `pkgconfig.Load[Config]` with the merged tree as a base
   provider, then `GITSTEAD_*` variables and flags above it, the tag
   validator, and the post-load steps: record the files (`Config.Files()`),
   `loadManifest`, `normalize`, `applyMachines` -- so every machine checks
   every section of the merged document. Errors here name every file read:
   `config <main>, <fragment>, ... is invalid: ...`.

**Writes** (`config.Document`): `OpenDocument(path)` reads the main file for
editing and each fragment's YAML tree beside it. Writes change the main file
only, and a fragment's content guards them:

| Call | Refused (`*FragmentError{What, Fragment, Config}`) when | No-op when |
|---|---|---|
| `Set(key, v)` | a fragment has a value at the dotted key | that value decodes equal to `v` |
| `Delete(key)` | a fragment has a value at the dotted key | -- |
| `Upsert(seq, match, v)` | a fragment's top-level `seq` holds an entry `match` selects | that entry decodes equal to `v` |
| `Remove(seq, match)` | a fragment's top-level `seq` holds an entry `match` selects | -- |
| `SetEntryField(seq, match, field, v)` | a fragment's `seq`, a dotted key such as `machines.<m>.workspaces`, holds an entry `match` selects (the main file must hold it) | -- |

`Check(ctx)` loads the edited document with the fragments on disk
(`Load` with the main file's bytes given). `Save` renders the document once,
checks those bytes and writes them, so neither a refused merge (a
`ConflictError` the guards can't see, such as a machine section spelled
another way) nor an invalid config is ever written, and what is written is
what was checked. The document is rendered indented as the file was: the
fewest leading spaces of any indented line other than a comment, or 4 for a
file with none. `setup` loads its candidate config with `Check` for its
review and checks; it, `clone --save`, `SaveWorkspace` (`ws create --save`),
`manifest import`'s binding and `ws run`'s raise of `max_agents`
(`Config.RaiseMaxAgents`, which writes the key spelled as the file that sets
it spells it, a machine's alias included) write with `Save`.

---

## State File

**File**: `~/.local/share/gitstead/state.yaml` (XDG-compliant, overridable with `--state` or `GITSTEAD_STATE` env var)

The state file records what gitstead applied to each repo and workspace -- what
the reconciler compares with config to turn a config edit into moves, URL and
git config changes -- and what the last run found, which `status` shows without
touching any repo. It is one YAML file, read and written atomically under flock.
Every write rewrites the whole file, so its cost grows with the number of
tracked repos (about 60 ms at 1,000 and 400 ms at 5,000 on an M2 Pro; nearly all
of it YAML encoding); apply shares writes between actions to keep their number
small (see [Reconciliation](#reconciliation)).

```yaml
# State schema version. Older files are migrated on load; a file newer than the
# running gitstead is refused rather than rewritten.
version: 4

# Last time any sync operation completed.
last_sync: "2026-04-17T10:30:00Z"

# Names this machine in offsite refs; set on first use.
machine: mac-1a2b3c

# Map of repos, keyed by canonical identifier (host/owner/name). The host
# never carries a port, whether it came from a provider's URL or a clone's
# origin, so a repo discovered and the same repo adopted share one key.
repos:
  github.com/ashtonian/gitstead:
    # --- What gitstead applied ---
    clone_url: "git@github.com:ashtonian/gitstead.git"
    host: "github.com"
    owner: "your-login"
    name: "gitstead"
    full_name: "ashtonian/gitstead"
    provider_id: "4242"            # the host's repo ID; survives renames and transfers
    copy_id: "8ed3b5a3e9e769c3"    # the working copy's ID (also in .git/gitstead-copy-id)
    local_path: "/Users/me/repos/github.com/ashtonian/gitstead"
    cloned: true
    discovered_by: "my-github"     # the rule that finds it; absent for one added by hand
    tags: ["personal", "oss"]      # rule tags + user_tags
    user_tags: ["oss"]             # given by hand (clone/adopt --tag, manifest)
    manually_added: false          # added by hand (clone, adopt, manifest import): path and URL are pinned
    managed_config:                # repo-local keys gitstead set, and the values it set
      core.sshcommand: "ssh -i '/Users/me/.ssh/id_work' -o IdentitiesOnly=yes"
      user.email: "you@acme.com"
    is_archived: false             # for repo sets with exclude_archived
    stale_since: ""                # when discovery first missed it; cleanup's grace period runs from here

    # --- What the last run found ---
    status: "dirty"                # clean, dirty, conflict, empty (no commits yet), error, missing, stale
    current_branch: "feat/backup"
    last_fetch: "2026-04-17T10:30:00Z"
    last_fetch_error: ""
    failed_runs: 0                 # runs of sync, backup or the offsite push in a row that failed for it
    failing_since: ""              # when the first of them ran
    last_failure: ""               # what the latest said: one line, at most 300 bytes
    mirror_path: "/Volumes/backup/git-mirrors/github.com/ashtonian/gitstead.git"   # where its mirror is
    last_mirror: "2026-10-13T06:00:00Z"
    last_mirror_error: ""
    last_backup: "2026-04-17T10:30:00Z"   # last time the current state was known to be saved
    last_backup_error: ""
    offsite_remote: origin                # what remote_sync last left offsite, so the next push
    offsite_namespace: refs/gitstead/mac-1a2b3c/8ed3b5a3e9e769c3   # sends only what changed and
    offsite_wip: ["20260417T103000.000Z"]                         # deletes only refs it made
    offsite_heads: {feat/backup: 0123abcd...}
    last_offsite: "2026-04-17T10:30:00Z"
    last_offsite_error: ""
    offsite_submodules:                   # the same, for each checked-out submodule, by path
      lib:
        offsite_remote: origin            # the submodule's own origin
        offsite_namespace: refs/gitstead/mac-1a2b3c/1f2e3d4c5b6a7980
        offsite_heads: {HEAD: 4567cdef...}   # a commit on its detached HEAD no remote has

# Workspaces. declared: true means config declares it, so removing the
# declaration removes the workspace; workspaces created from flags or adopted
# are kept as recorded. Version 2's workgroups are migrated to workspaces: each
# member becomes an agent's replica with one copy. Version 3's run, a
# replica's latest of any profile, becomes the one entry of its runs.
workspaces:
  app:
    name: app
    dir: "/Users/me/workspaces/app"
    isolation: worktree          # worktree | clone | reference-clone | shared
    base_ref: ""                 # "" = the upstream's default branch
    declared: true
    created_at: 2026-10-12T14:00:00Z
    replicas:                    # one per agent, in name order (agent-9 before agent-10)
      - agent: agent-1
        path: "/Users/me/workspaces/app/agent-1"
        copies:                  # one per repo; the replica itself when there is one repo
          - repo: github.com/ashtonian/gitstead   # the tracked repo it is made from; "" if untracked
            path: "/Users/me/workspaces/app/agent-1"
            branch: agents/app/agent-1
            copy_id: "1f2e3d4c5b6a7980"
            pending: false       # recorded before it was made and not made yet (a workspace made from flags records its copies first); doesn't keep its repo from being removed
            url: ""              # a clone's origin, as gitstead set it
            managed_config: {}   # a clone's managed git config
            published: 2026-10-12T17:00:00Z    # when ws publish last pushed the branch
            pr: https://github.com/ashtonian/gitstead/pull/42
            request:             # what its forge last said of pr; absent until read, and after a publish until read again
              state: open        # open | merged | closed
              draft: false
              conflict: false    # with its base branch
              checks: running    # "" (none) | running | passed | failed
              review: approved   # "" | approved | changes_requested | review_required
              queued: false      # the forge is to merge it later
              read: 2026-10-12T17:10:00Z
            last_backup: 2026-10-12T14:00:00Z   # backup and offsite status, and failed_runs, failing_since and last_failure, as for repos
        retiring: ""             # when a retire began; set until it finishes
        port: 41000              # the agent's block of ports, given on first need, kept for the replica's life
        ports: 10
        runs:                    # the agent's latest run of each profile, the latest last; whether one runs now is its lease's to say
          - profile: claude
            command: "claude --continue"
            pid: 61060
            launcher: tmux
            session: "%3"
            started: 2026-10-12T15:00:00Z
            stop_requested: ""   # when `ws stop` asked it to end
            waiting: ""          # when it was last seen waiting for you; zero once it works again
            waiting_for: ""      # what it said it waits for
            ended: 2026-10-12T17:30:00Z
            exit_code: 0

# What each fleet's last open left: the launcher, and the Muxy projects made.
# One per fleet, per group of a fleet of several (<fleet>-<group>) and per
# workspace `ws open` opened; a sync drops those of fleets and groups config
# no longer has and of workspaces that are gone.
fleets:
  daily: {name: daily, launcher: muxy, opened: 2026-10-12T15:00:00Z, muxy_projects: {app: "8f2c..."}}

# The Muxy projects kept for this machine's workspaces (launchers.muxy.
# sync_projects): one per workspace, plus any whose workspace went or moved
# while terminals ran in it (pending), until a sync removes it.
muxy_projects:
  - {workspace: app, id: "8f2c...", dir: /Users/me/workspaces/app}
  - {workspace: old-app, id: "51d0...", dir: /Users/me/workspaces/old-app, pending: true}

# Archives made before copies and repos were taken away: bundles of unique
# work, and whole clones (clone: true; path is the clone's directory).
archives:
  - id: github.com_acme_old-lib-20261013T060000.000000000Z
    path: /Users/me/.local/share/gitstead/archive/github.com_acme_old-lib-20261013T060000.000000000Z
    clone: true
    repo: github.com/acme/old-lib
    source: /Users/me/repos/github.com/acme/old-lib
    branch: main
    work: the whole clone, with 1 unpushed commit
    created: 2026-10-13T06:00:00Z
  - id: app-agent-3-gitstead-20261012T170000.000000000Z
    path: /Users/me/.local/share/gitstead/archive/app-agent-3-gitstead-20261012T170000.000000000Z.bundle
    repo: github.com/ashtonian/gitstead
    workspace: app
    agent: agent-3
    source: /Users/me/workspaces/app/agent-3
    branch: agents/app/agent-3
    work: 2 changed files, 1 untracked file
    created: 2026-10-12T17:00:00Z

# Copies retired, newest last (the newest 500 are kept).
tombstones:
  - {workspace: app, agent: agent-3, repo: github.com/ashtonian/gitstead, path: /Users/me/workspaces/app/agent-3,
     branch: agents/app/agent-3, pr: "", retired: 2026-10-12T17:00:00Z, archive: app-agent-3-gitstead-20261012T170000.000000000Z}

# Background syncs `install-agent` installed, so doctor can check them,
# --uninstall can remove them by name, and both tell them from one another
# tool installed under the same name.
schedules:
  work:
    name: work
    kind: launchd
    interval: 5m0s
    bin: /opt/homebrew/bin/gitstead
    global: [--config, /Users/me/.config/gitstead/config.yaml, --state, /Users/me/.local/share/gitstead/state.yaml]
    sync: [--tag, work]
    env: {PATH: "/opt/homebrew/bin:/usr/bin:/bin"}
    log_path: /Users/me/.local/share/gitstead/gitstead.log
    installed: 2026-10-12T14:00:00Z
```

## Reconciliation

Package `internal/reconcile` brings tracked repos on disk and in state in line
with config, `internal/workspace` does the same for workspaces (see
[Workspaces](#workspaces)), and `internal/converge` plans across both and
applies the result. All three build on `internal/plan`, the engine that holds a
plan's actions and runs them. Each run compares, for every repo and workspace:

- **desired** -- `reconcile.Repos` derives it from config and this run's
  discovery through one resolver: path (`base_dir`/`path_template` after
  overrides), origin URL (`clone_protocol`), SSH key (override, `repos:` entry,
  rule, provider), tags (rule tags ∪ `user_tags`), rule, provider ID, managed
  git config; `workspace.Desired` derives each workspace's replicas and copies;
- **recorded** -- what gitstead set, from state;
- **on disk** -- `reconcile.Observe`: whether the path exists and is a repo,
  and with one `git config --local --list` its origin and local config, plus its
  copy ID and common git dir.

Desired against recorded gives the plan's actions; on disk against recorded
gives drift (a value gitstead set was changed by hand), which is reported and
left unless `reconcile.drift: overwrite`.

| Action | Disruptive | Effect |
|---|---|---|
| `clone` | no | Clone a new repo, or one gone from disk; write managed config; record. |
| `adopt` | no | Record a clone already at the desired path (an interrupted clone, or `adopt`). |
| `rename` | no | A tracked repo with the same provider ID on the same host that discovery no longer finds under its key: rekey it and the workspace copies made from it. |
| `url` | no | `git remote set-url origin`. |
| `config`, `copy-config` | no | Set or unset a managed key (`core.sshcommand`, `user.name`, `user.email`, the signing keys) in a repo or workspace clone, or start/stop managing one already set to the wanted value. |
| `tags` | no | Update tags and discovering rule in state. |
| `move` | yes | Rename the directory (same filesystem only), remove now-empty parents below `base_dir`, then reconnect what was made from it: `git worktree repair`, and each workspace clone's `gitstead` remote and alternates. A move already done by hand or before an interruption is just recorded. |
| `create-workspace` | no | Record a declared workspace (and, shared, its agents). |
| `create-copy` | no | Make an agent's copy from the repo's clone (worktree, local clone or `--shared` clone), write a clone's managed config, record it with its copy ID; or record one already there. |
| `copy` | no | Record which tracked repo a copy is of (a copy migrated or adopted without one). |
| `move-copy` | yes | `git worktree move`, or a rename for a clone. |
| `remove-copy`, `remove-workspace` | yes | Archive unique work to `backup.archive_dir`, then remove; a copy that can't be archived is kept. |
| `forget-copy`, `copy-url`, `copy-source`, `workspace` | no | Drop a copy gone from disk; a clone's origin URL; a clone's `gitstead` remote after its repo moved; a workspace's own settings. |

Repos added by hand are pinned: their path and URL are the recorded ones. A
repo whose rule failed, or that a filtered run didn't cover, is not judged.
Paths wanted by two repos, occupied destinations, an isolation change of a
workspace, and a copy that would move into or out of its own folder are
reported as blocked. A workspace naming an untracked local repo or URL adds an
`adopt` or `clone` of it to the repo part of the plan.

`workspace.Planner.Apply` runs repo actions first, then plans workspaces again against
the updated state, since copies are made from repos (a copy of a repo the same
run clones). The first plan is made against the state as it will be once the
run's clones are done; a disruptive workspace action in the second plan runs
only if the first showed it.

`Plan.Apply` first records observations (copy IDs, provider IDs, the archived
flag), then runs the selected actions. A repo's actions run in plan order --
rename first, move last -- and an action on a target whose earlier action
failed is skipped. Different repos' actions run at once, up to `concurrency`
doing disk work (a clone, a `git config` write). Each action does its disk work
first and then records the result; an action waiting for its record to be saved
gives up its slot, and the records that arrive while one state write runs are
saved together by the next (`state.GroupCommit`), so 1,000 changes cost a
couple of writes rather than 1,000. A move renames its directory, and tidies
the parents it emptied, as it is recorded, under the state lock. Serial
actions -- every workspace action -- run after the others, one at a time, since
a workspace's copies share its record and their repos must be in place. Every action looks at the disk before acting,
so repeating an interrupted run finishes it instead of failing on what the first
run did.

`sync` and `discover --apply` apply repo actions selected by `reconcile.auto`
(`safe`: non-disruptive; `all`; `none`). `ws ensure` applies non-disruptive
workspace actions. `apply` applies everything.

### State File Locking

```
State lock:    <state_file>.lock       (e.g. ~/.local/share/gitstead/state.yaml.lock)
Sync run lock: <state_file>.sync.lock
Muxy projects: <state_file>.muxy-projects.lock
Repo lock:     <repo's git common dir>/gitstead.lock, shared or exclusive
Mechanism:     flock(fd, LOCK_EX | LOCK_NB), retried after 10ms, doubling to 250ms
               (repo lock: every 50ms)
```

The repo lock keeps a tracked repo from being deleted, archived or moved while
a workspace copy is made from it. Making a copy holds it shared until the copy
is recorded in state; `remove --delete`/`--archive`, stale cleanup and `apply`'s
moves hold it exclusive, and after taking it re-read state: a repo a copy was
made from meanwhile, or that moved, is kept. A command waits up to
`lock_timeout` for it, then exits 75. It is a file in the repo's git dir, so it
moves with the repo and is deleted with it; a command that waited on a repo
deleted meanwhile fails rather than copy it. The repo lock is always taken
before the state lock, never while holding it.

The state lock guards one write. Every command that changes state does its slow
work -- clones, fetches, backups, archives, prompts -- without it, then records
the outcome with an update:

1. Acquire the state lock, waiting up to `lock_timeout` (default 2m); past
   that, fail with exit code 75. An interrupt (SIGINT, SIGTERM) ends the wait
   1s later at most: long enough to record what the command had finished, if
   the holder is only writing
2. Re-read the state file
3. Apply the change to what was read, skipping anything that changed meanwhile
   (a repo moved or untracked by another run keeps its new record)
4. Write state to a temporary file beside it, fsync it, rename it over the
   state file (atomic on POSIX) and fsync the directory, so a crash leaves
   the old state or the new one
5. Release the lock

Commands that apply a plan (`sync`, `apply`, `clone`, `adopt`, `discover
--apply`, `manifest import`, `ws create`, `ws ensure`, `setup`) read state
without the lock and record each change with an update, sharing the update with
the changes recorded meanwhile, so two runs' changes never overwrite each
other. The sync run lock keeps syncs from overlapping; it never
waits, and a sync that finds it held exits 0. The Muxy projects lock keeps
two commands from syncing Muxy projects at once: the second waits up to
`lock_timeout`, re-reads state, and finds the first's work done. Locks are per open file
description, so a process never holds the state lock while asking for it again.

Stale cleanup under `remove_and_delete` follows the same protocol: repos are
marked stale under the lock, their files archived and deleted without it, and
untracked under the lock only if still stale at the same path. A repo whose
files cleanup kept stays tracked, is retried next run, and is listed with the
reason; `sync` counts it as a failure.

---

## Transparent Backup: Detailed Algorithm

### Overview

A backup is a **snapshot** of one working copy: its index, the tracked files in
its working tree, and its untracked files (ignored files never). It is built in
temporary index files, so the repository's own index and `index.lock` are never
read for writing or locked: a backup taken while an agent's `git commit` holds
the lock succeeds and leaves the lock alone. Nothing in the working tree, index,
branches or stash list changes.

The snapshot is stored in up to two forms, chosen by `backup.strategy`:

1. **Snapshot ref** (`stash-ref`, `both`) -- a commit in the layout `git stash`
   uses, kept at `refs/gitstead/backups/<copy-id>/<backup-id>`.
2. **Patch backup** (`patch`, `both`) -- the same snapshot exported to files in
   `<patch_dir>/<copy-id>/<backup-id>/`, which outlive the repository.

### Working copies

Every clone and every linked worktree is a **working copy** with its own copy
ID: 16 hex characters stored in the copy's private git directory
(`.git/gitstead-copy-id`, or `.git/worktrees/<name>/gitstead-copy-id`). Linked
worktrees share one ref namespace, so the copy ID keeps their backups, and their
retention, apart. The ID moves with the copy (`git worktree move`, `mv` of a
clone).

### Submodules

Each checked-out submodule (recursively) is a working copy of its own, backed
up first, with its own copy ID, refs (in its own git dir) and patch folder.
The parent's backup records the submodules' backups that go with it, as
`{<path>: {copy_id, id}}`: in `metadata.json` (`submodules`) for a patch
backup, and for a snapshot ref in a blob at
`refs/gitstead/backup-submodules/<copy-id>/<backup-id>`, written before the
snapshot ref and pruned with it. A dirty submodule makes its parent's backup
dirty even when the parent has no work of its own, and a changed submodule
backup makes a new parent backup. A submodule's backups aren't pruned by their
own retention: each lives as long as a retained parent backup names it (plus
the submodule's latest), and they are pruned only after a parent backup
succeeds, so a run that fails after saving a submodule's backup leaves every
earlier parent backup restorable. Restoring the parent applies each recorded
submodule backup in the submodule (`--into`: clones the submodule into its
place in the scratch clone and restores there, shallowest first; a submodule
it sits in that has no backup -- `ignore = all`/`dirty` hiding its work, or
its backup failed -- is cloned from the original at the gitlink its restored
parent records first), found by its recorded copy ID. Untracked paths a submodule's backup left out are reported as
`<path>/<file>`.

### Snapshot layout

```
       W  tracked working tree      <- the snapshot commit; refs point here
     / | \
    B  I  U
       |
       B
```

- **B** = HEAD when the snapshot was taken (absent on an unborn branch, where
  I becomes W's first parent)
- **I** = the index (on unresolved conflicts: B's tree, and `index_unmerged`
  is recorded)
- **U** = untracked files that fit the limits (absent when there are none)

`git stash apply --index W` restores the staged and unstaged changes and the
untracked files exactly. Snapshot commits carry a fixed identity
(`gitstead <gitstead@localhost>`), are never signed, and are dated with B's commit
date, so an unchanged state always produces the same W. A backup whose W equals
the copy's latest backup is not saved again (outcome `unchanged`).

### Algorithm

```
func Backup(copy, cfg) (result, error):
    if `git --no-optional-locks status --porcelain -z` is empty:
        return clean

    I.tree  = write-tree   with GIT_INDEX_FILE=<copy of .git/index>
    W.tree  = add -u; write-tree   with GIT_INDEX_FILE=<another copy>
    U.tree  = update-index --add --stdin <untracked files>; write-tree
              with GIT_INDEX_FILE=<new empty index>
        untracked = ls-files -z --others --exclude-standard
        skipped, with a reason: nested git repositories, files over
        max_untracked_file_mb, files past max_untracked_total_mb, unreadable
        files, sockets and other non-regular files
    I, U, W = commit-tree ...   (fixed identity and date, --no-gpg-sign)

    copyID = CopyID(copy)
    if W == latest backup's W (and it has every form the strategy wants):
        return unchanged(latest.ID)

    id = UTC time "20060102T150405.000Z", later than the latest ID
    stash-ref: update-ref refs/gitstead/backups/<copyID>/<id> W "" (create only)
    patch:     build <patch_dir>/<copyID>/<id>.partial/, rename to <id>/
    prune each form that just succeeded, by retention
    any requested form that failed -> error (the result still names what was saved)
```

### Patch backup layout

```
~/.local/share/gitstead/patches/
└── 8ed3b5a3e9e769c3/                  # copy ID
    ├── copy.json                      # copy ID, path, remotes
    ├── 20261012T155117.905Z/
    │   ├── metadata.json              # id, snapshot W, base B, branch, skipped paths
    │   ├── staged.patch               # git diff --binary B..I (trees)
    │   ├── unstaged.patch             # git diff --binary I..W (trees)
    │   └── untracked.tar.gz           # U's files, written from the object store
    └── 20261012T163000.001Z/
```

Patches are tree-to-tree diffs with fixed options (`--binary --no-renames
--no-ext-diff --no-textconv`, `a/` and `b/` prefixes), so user diff settings
never leak in. The tarball is written in Go from U's blobs: no path quoting, no
argument lists, symlinks and executable bits kept. `copy.json` lets a fresh
clone at the same path find the patch backups of the copy it replaced.

### Retention

Per copy and per form, after a successful backup: keep every backup younger
than `keep_all` (24h), then the newest backup of each UTC day younger than
`keep_daily` (14 days), then at most `max_per_copy` (100). The newest backup is
always kept. A failed backup prunes nothing.

### Restore

| Form | In place (`restore --apply`, `ws restore --apply`) | Scratch (`--into <dir>`) |
|---|---|---|
| Snapshot ref | `git stash apply --index W`; on an unborn branch, `read-tree` + `checkout-index` of W and U, then `read-tree` of I | clone, check out B detached (or an orphan branch), then the same |
| Patch only | `git apply --index staged.patch`, `git apply unstaged.patch`, untar refusing to overwrite or leave the tree | clone, check out the recorded base, then the same |

`--apply` refuses a dirty tree without `--force`; `git stash apply` itself
refuses to overwrite an untracked file and reports merge conflicts when HEAD
has moved since the backup.

### Safety Properties

| Property | Guarantee |
|---|---|
| Working tree, index, branches, stash | Never modified: all trees are built in temporary index files |
| `index.lock` | Never taken; backups run while another git command holds it |
| Optional locks | Every git call runs with `--no-optional-locks` |
| Worktrees | Separate copy IDs, refs and retention |
| Unchanged state | Not saved again; identical snapshots have identical commit IDs |
| Large or odd untracked files | Left out and reported with a reason, never silently dropped |
| Partial failure | Reported as an error and in `last_backup_error`; prunes nothing |
| Atomic writes | Refs via `update-ref`; patch backups via `.partial` + rename; JSON via temp + rename |

---

## Discovery: Provider Interface

```go
// internal/discovery/provider.go

// Repo represents a discovered repository from any provider.
type Repo struct {
    Host          string   // "github.com", "ghes.company.com", "gitlab.com"
    Owner         string   // User or org/group name
    Name          string   // Repository name
    FullName      string   // "owner/name"
    SSHURL        string   // "git@github.com:owner/name.git"
    Description   string
    Language      string
    Topics        []string
    IsFork        bool
    IsArchived    bool
    Visibility    string   // "public", "private", "internal"
    DefaultBranch string
}

// Provider discovers repos from a hosting service instance.
type Provider interface {
    // Name returns the provider instance name (e.g., "github.com", "ghes.company.com").
    Name() string

    // Discover returns all repos matching the given rule.
    // Handles pagination internally.
    Discover(ctx context.Context, rule config.DiscoveryRule) ([]Repo, error)
}
```

### GitHub Provider

```go
// internal/discovery/github.go

// Uses google/go-github/v88 (official Google-maintained SDK).
// Supports github.com and GitHub Enterprise (custom URL).
// Token resolution: provider.Token > provider.TokenEnv env var > provider.TokenCommand output.

func NewGitHubProvider(providerCfg config.Provider) (*GitHubProvider, error):
    // If providerCfg.URL is empty, defaults to https://api.github.com
    // If providerCfg.URL is set, uses github.NewEnterpriseClient(url, url, httpClient)
    // Resolves token via providerCfg.Token / TokenEnv / TokenCommand

func (g *GitHubProvider) Discover(ctx context.Context, rule config.DiscoveryRule) ([]Repo, error):
    // If rule.User is set:
    //   client.Repositories.ListByUser(ctx, user, &ListOptions{PerPage: 100})
    // If rule.User is empty (authenticated user):
    //   client.Repositories.ListByAuthenticatedUser(ctx, &RepositoryListOptions{PerPage: 100})
    // If rule.Org is set:
    //   client.Repositories.ListByOrg(ctx, org, &RepositoryListByOrgOptions{PerPage: 100})
    //
    // Paginate until all pages consumed.
    // Apply client-side filters: fork, archived, visibility, language, topics, name_pattern.
    // Set Host from providerCfg.URL (parsed) or "github.com".
    // Convert to []Repo.
```

### GitLab Provider

```go
// internal/discovery/gitlab.go

// Uses gitlab.com/gitlab-org/api/client-go (official GitLab Go SDK, maintained by GitLab Inc.).
// Supports gitlab.com and self-hosted GitLab (custom URL).
// Token resolution: provider.Token > provider.TokenEnv env var > provider.TokenCommand output.

func NewGitLabProvider(providerCfg config.Provider) (*GitLabProvider, error):
    // If providerCfg.URL is empty, defaults to https://gitlab.com
    // Otherwise uses custom URL

func (g *GitLabProvider) Discover(ctx context.Context, rule config.DiscoveryRule) ([]Repo, error):
    // If rule.User is set:
    //   client.Projects.ListUserProjects(user, &ListProjectsOptions{PerPage: 100})
    // If rule.Group is set:
    //   client.Groups.ListGroupProjects(group, &ListGroupProjectsOptions{PerPage: 100, IncludeSubGroups: true})
    //
    // Paginate, filter, convert to []Repo.
    // Set Host from providerCfg.URL (parsed) or "gitlab.com".
```

### Filter Pipeline

```go
// internal/discovery/filter.go

func FilterRepos(repos []Repo, rule config.DiscoveryRule, excludes []config.ExcludeRule) []Repo:
    var result []Repo
    for _, repo := range repos:
        if !rule.IncludeForks && repo.IsFork: continue
        if !rule.IncludeArchived && repo.IsArchived: continue
        if rule.Visibility != "all" && repo.Visibility != rule.Visibility: continue
        if len(rule.Languages) > 0 && !contains(rule.Languages, repo.Language): continue
        if len(rule.Topics) > 0 && !hasAll(repo.Topics, rule.Topics): continue
        if rule.NamePattern != "" && !regexp.MustCompile(rule.NamePattern).MatchString(repo.Name): continue

        excluded := false
        for _, excl := range excludes:
            if excl.NamePattern != "" && regexp.MustCompile(excl.NamePattern).MatchString(repo.Name): excluded = true
            if contains(excl.Repos, repo.FullName): excluded = true
        if excluded: continue

        result = append(result, repo)
    return result
```

### Stale Repo Detection

During discovery, compare newly-discovered repo set against state. Stale
detection runs only when every rule in the pass succeeded, and only judges repos
the pass could have found: an unfiltered pass covers every tracked repo, a pass
filtered by `--tag` or `--rule` covers only repos whose `discovered_by` rule ran.

```
func DetectStale(state, discovered, scope):
    for key, repo := range state.Repos:
        if repo.ManuallyAdded: continue              // never stale
        if key in discovered:
            repo.StaleSince = ""                      // clear stale flag
            repo.LastDiscovered = time.Now()
        else if !scope.Covers(repo):
            continue                                  // another rule's repo
        else:
            if repo.StaleSince == "":
                repo.StaleSince = time.Now()          // newly stale
            repo.Status = "stale"

    // Apply cleanup policy
    if config.Cleanup.Untracks():                     // remove, archive, remove_and_delete
        for key, repo := range state.Repos:
            if repo.Status == "stale" && time.Since(repo.StaleSince) > config.Cleanup.GracePeriod:
                switch config.Cleanup.Policy:
                case "remove_and_delete":
                    // archive unique work, then delete; keep the repo on any failure
                    if err := gitops.RemoveClone(repo.LocalPath, config.Backup.ArchiveDir); err != nil:
                        repo.Error = err
                        continue
                case "archive":
                    // move the whole clone into the archive; keep the repo on any failure
                    if err := gitops.ArchiveClone(repo.LocalPath, config.Backup.ArchiveDir); err != nil:
                        repo.Error = err
                        continue
                delete(state.Repos, key)
```

---

## Git Operations Layer

```go
// internal/gitops/exec.go

// Git executes a git command in the given repo directory.
func Git(ctx context.Context, repoPath string, args ...string) (string, error) {
    cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repoPath}, args...)...)
    var stdout, stderr bytes.Buffer
    cmd.Stdout = &stdout
    cmd.Stderr = &stderr
    err := cmd.Run()
    if err != nil {
        return "", fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, stderr.String())
    }
    return strings.TrimSpace(stdout.String()), nil
}

// GitWithSSHKey executes a git command with a custom SSH key.
func GitWithSSHKey(ctx context.Context, repoPath, sshKeyPath string, args ...string) (string, error) {
    cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repoPath}, args...)...)
    if sshKeyPath != "" {
        cmd.Env = append(os.Environ(),
            fmt.Sprintf("GIT_SSH_COMMAND=ssh -i %s -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new", sshKeyPath),
        )
    }
    // ... same stdout/stderr capture as Git()
}

// GitExitCode runs a git command and returns just the exit code.
func GitExitCode(ctx context.Context, repoPath string, args ...string) int {
    cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repoPath}, args...)...)
    cmd.Run()
    return cmd.ProcessState.ExitCode()
}
```

### Lock Detection

```go
// internal/gitops/lock.go

var gitLockFiles = []string{
    ".git/index.lock", ".git/HEAD.lock", ".git/config.lock",
    ".git/shallow.lock", ".git/refs/stash.lock", ".git/packed-refs.lock",
}

func IsLocked(repoPath string) (bool, string) {
    for _, lf := range gitLockFiles {
        if _, err := os.Stat(filepath.Join(repoPath, lf)); err == nil {
            return true, lf
        }
    }
    return false, ""
}
```

---

## Sync Orchestrator

```go
// internal/sync/sync.go

func Sync(ctx context.Context, cfg *config.Config, state *state.State, opts SyncOptions) (*SyncResult, error) {
    lock, err := acquireLock(cfg.StateFile + ".lock")
    if err != nil {
        return nil, fmt.Errorf("another gitstead instance is running")
    }
    defer lock.Release()

    // Auto-discover new repos if enabled
    if cfg.Sync.AutoDiscover && !opts.NoDiscover {
        discoverAndApply(ctx, cfg, state)
    }

    result := &SyncResult{}
    sem := make(chan struct{}, cfg.Concurrency)
    var mu sync.Mutex
    g, ctx := errgroup.WithContext(ctx)

    for key, repo := range state.Repos {
        key, repo := key, repo

        // Resolve per-repo overrides
        repoCfg := cfg.ResolveForRepo(key)

        // Filter by glob or tag
        if opts.ReposGlob != "" && !matchGlob(opts.ReposGlob, key): continue
        if opts.Tag != "" && !containsTag(repo.Tags, opts.Tag): continue

        g.Go(func() error {
            sem <- struct{}{}
            defer func() { <-sem }()

            repoCtx, cancel := context.WithTimeout(ctx, repoCfg.Sync.TimeoutPerRepo)
            defer cancel()

            // Fetch
            if !opts.NoFetch {
                if time.Since(repo.LastFetch) < repoCfg.Sync.MinFetchInterval && !opts.Force {
                    mu.Lock(); result.SkippedRecent++; mu.Unlock()
                } else {
                    err := fetchWithRetry(repoCtx, repo, repoCfg)
                    mu.Lock()
                    if err != nil {
                        result.Failed++
                        result.Errors = append(result.Errors, SyncError{Repo: key, Err: err})
                        repo.LastFetchError = err.Error()
                        repo.Status = "error"
                    } else {
                        result.Fetched++
                        repo.LastFetch = time.Now()
                        repo.LastFetchError = ""
                    }
                    mu.Unlock()
                }
            }

            // Backup
            if !opts.NoBackup && repoCfg.Backup.Enabled {
                err := gitops.Backup(repoCtx, repo, repoCfg.Backup)
                mu.Lock()
                if err != nil {
                    result.BackupErrors = append(result.BackupErrors, SyncError{Repo: key, Err: err})
                } else if repo.Status == "dirty" {
                    result.BackedUp++
                }
                mu.Unlock()
            }

            updateRepoStatus(repoCtx, repo)
            return nil
        })
    }

    g.Wait()

    // Notifications
    if cfg.Notify.Enabled {
        sendSyncNotifications(cfg, result)
    }

    if err := state.Save(); err != nil {
        return result, fmt.Errorf("saving state: %w", err)
    }
    return result, nil
}
```

---

## Remote Sync: Push Refs

```go
// internal/remote/git_push.go

func PushBackupRefs(ctx context.Context, repoPath, remoteName, sshKeyPath string) error {
    _, err := gitops.Git(ctx, repoPath, "remote", "get-url", remoteName)
    if err != nil {
        return fmt.Errorf("remote %q not found", remoteName)
    }
    refspec := "refs/gitstead/*:refs/gitstead/*"
    _, err = gitops.GitWithSSHKey(ctx, repoPath, sshKeyPath, "push", remoteName, refspec)
    return err
}
```

---

## Path Template

```go
// internal/pathtemplate/template.go

type RepoData struct {
    Host     string // "github.com", "ghes.company.com"
    Owner    string // "your-login"
    Name     string // "gitstead"
    FullName string // "ashtonian/gitstead"
}

func Resolve(tmpl string, data RepoData) (string, error) {
    t, err := template.New("path").Parse(tmpl)
    if err != nil {
        return "", fmt.Errorf("invalid path template: %w", err)
    }
    var buf bytes.Buffer
    if err := t.Execute(&buf, data); err != nil {
        return "", fmt.Errorf("executing path template: %w", err)
    }
    result := filepath.Clean(buf.String())
    if filepath.IsAbs(result) || strings.Contains(result, "..") {
        return "", fmt.Errorf("path template produced unsafe path: %s", result)
    }
    return result, nil
}
```

---

## Project Structure

```
gitstead/
├── main.go                 # entry point: signal handling, kong wiring
├── config.example.yaml     # annotated reference config (loaded by a test)
├── e2e/                    # end-to-end tests: Forgejo in Docker, plus local ones
└── internal/
    ├── cmd/                # the CLI: one *_impl.go per command family
    ├── config/             # loading (pkg/config), defaults, validation, resolution, edits
    ├── discovery/          # provider clients, filters, stale detection and cleanup
    ├── reconcile/          # desired vs recorded vs on-disk for repos; the plan engine
    ├── workspace/          # workspaces: specs, planning, copies, health (depends on the above)
    ├── state/              # the state file: schema, migrations, locks, GroupCommit
    ├── gitops/             # everything that runs git
    ├── scheduler/          # launchd, systemd, cron
    ├── setup/              # the setup wizard's detection, answers and checks
    ├── repourl/            # remote URL parsing and redaction
    ├── oplog/, notify/     # operation log, desktop notifications
    └── pathtemplate/, pathutil/, shellutil/, ctxutil/
```

The [architecture code map](docs/ARCHITECTURE.md#code-map) says what each package owns.

---

## Dependencies

The direct dependencies, from `go.mod`:

```
# CLI and config
github.com/alecthomas/kong                 # CLI framework
github.com/willabides/kongplete            # shell completion for kong
github.com/posener/complete
github.com/ashtonian/pkg/config                 # config loading (koanf underneath)
github.com/ashtonian/pkg/config/kongprovider    # --concurrency as a config source
github.com/go-playground/validator/v10     # struct validation
gopkg.in/yaml.v3                           # state file, config edits

# Provider APIs
github.com/google/go-github/v88            # GitHub
code.gitea.io/sdk/gitea                    # Gitea / Forgejo
gitlab.com/gitlab-org/api/client-go        # GitLab

# Terminal
charm.land/huh/v2                          # setup wizard and pickers
charm.land/bubbletea/v2                    # gitstead top
charm.land/lipgloss/v2                     # gitstead top's styling
golang.org/x/term                          # is this a terminal, and how wide

# Concurrency and the OS
golang.org/x/sync                          # errgroup
golang.org/x/sys                           # the terminal's foreground job, for ws stop

# Logging
log/slog (stdlib)
```

All dependencies pinned to latest stable versions at build time. No go-git.

---

## Build, Release and CI

- **Go version:** the one in `go.mod`; CI and releases build with it
  (`go-version-file: go.mod`).
- **Version embedding:** `main.version`, `main.commit` and `main.date` are
  set with `-ldflags -X` at build time (`dev`, `none`, `unknown` otherwise)
  and printed by `gitstead version`. Nothing hardcodes a version.
- **Binaries:** `CGO_ENABLED=0`, for linux and darwin on amd64 and arm64
  (`.goreleaser.yaml`).
- **Images:** one `Dockerfile` packages a binary built on the host: its build
  context holds one per platform at `<os>/<arch>/gitstead`, laid out by
  GoReleaser's `dockers_v2` for a release and by `scripts/build-binaries.sh`
  for CI and local builds, so no platform compiles anything inside the image
  build. It is Alpine with `git` and `openssh-client`, which clone and fetch
  need, and runs `gitstead` as the entrypoint.
- **CI** (`.github/workflows/ci.yml`, on pushes and pull requests to
  `master`, nightly at 04:51 UTC and by hand): build, vet, gofmt, race tests;
  the e2e module against a Forgejo container; govulncheck; golangci-lint; and
  the image. A `scope` job ([go-ci-actions scope](https://github.com/ashtonian/go-ci-actions#change-scope))
  runs only the jobs a change needs, over the packages it affects: the
  changed packages plus every package that imports one. e2e and the image
  run when the binary (the root package) is affected or their own files
  (`e2e/`, `Dockerfile`, `scripts/build-binaries.sh`) change. internal/config's
  tests read `examples/*.yaml` and `config.example.yaml`, so those count as
  its files; internal/layers' tests read every package's source, so they run
  when any Go file changes. A pull request is measured from its base, a push
  from the last green run on `master`. A change to `ci.yml`, `go.mod` or
  `go.sum`, a file no package owns, or the `full-ci` label runs everything, as
  do the nightly (skipped when `master` has not moved since the last green
  one) and a manual run. A pull request builds the image for linux/amd64
  only, without provenance or an SBOM; `master` builds linux/amd64 +
  linux/arm64 and pushes `ghcr.io/ashtonian/gitstead:edge` with the
  workflow's own token. The binaries are cross-compiled on the runner with
  its remote build cache. A pull request's run ends by recording a receipt of the tested merge tree and
  the jobs that passed ([go-ci-actions acceptance](https://github.com/ashtonian/go-ci-actions#push-acceptance)).
  The push that merges it skips every check its own scope selects that
  passed on the same tree, when the commit it merges onto has a green run,
  and publishes `:edge` when the image's inputs changed. A red parent, a
  squash or rebase merge, a direct push, a re-run or a pull request run older
  than six hours runs its scoped checks. A newer push to a
  pull request cancels its run in progress.
- **Release** (`.github/workflows/release.yml`, on a `v*` tag): the race
  tests, then GoReleaser publishes the archives and checksums, the Homebrew
  cask and the images on ghcr.io. [docs/RELEASING.md](docs/RELEASING.md) has the
  steps and the secrets.

---

## Cron Integration

```cron
*/15 * * * * /usr/local/bin/gitstead sync --quiet 2>> ~/.local/share/gitstead/gitstead.log
```

The tool is cron-safe because:
1. **flock** prevents concurrent execution -- overlapping runs exit cleanly
2. **min_fetch_interval** makes frequent runs cheap
3. **auto_discover** picks up new repos without a separate command
4. **Non-zero exit code** only on errors (3 for a partial failure), zero on "already running" skip
5. **--quiet** suppresses normal output
6. **Notifications** (optional) fire OS toast on errors so you don't need to watch logs

---

## Error Handling Strategy

1. **Per-repo errors don't abort the run** -- collect all, continue with remaining
2. **Network errors retry** with exponential backoff (configurable)
3. **Lock conflicts skip gracefully** -- log warning, move to next repo
4. **State file lock conflict**: `sync` exits 0 with a message to stderr; every other command exits 75
5. **Exit codes**:

| Code | Meaning |
| --- | --- |
| 0 | Everything succeeded. `sync` also exits 0 when another run holds the lock, since overlapping scheduled runs are routine. |
| 1 | The command failed: bad config, unreadable state, every target failed, or it has no `--json` output or needs `--yes`. |
| 2 | A check ran and found problems: `doctor`, `ws check`. |
| 3 | Partial failure: some repos, copies or changes failed and the rest succeeded. Each failure is printed to stderr. |
| 75 | Another gitstead run holds the state lock, the shared manifest's or a repo's, and every target failed for that reason alone; try again (EX_TEMPFAIL). Commands aggregating targets keep each failure's error (`outcomeOf`): some busy and the rest done is 3, some busy and the rest failed otherwise is 1. |
| 80 | Usage error: unknown command or flag. |

   `--json` (global) prints one document on stdout: `main` gives the
   `Runtime` stdout as `Doc`, which only `Runtime.Emit` writes, and stderr as
   `Out`, where commands print for people (and sets `--quiet`), so nothing
   else reaches it. Commands end with `rt.finish(doc, err)`, printing doc and
   returning err for the exit code;
   plan-applying commands share the change log `noteChanges` fills
   (`{changes: [action + ok/skipped/info/error], drift, blocked, errors}`);
   composite commands run steps through `captured`, which returns each step's
   document for one outer document. Commands without a result refuse
   `--json`; ones that ask first need `--yes`. `doctor` in a schedule's
   environment is run with `--json` and its checks decoded. Before a command
   runs, kong's output goes to stderr: a parse error prints
   `{error, exit_code: 80}` (`UsageError`), and `--help`, which kong ends
   with exit 0 through the `kong.Exit` hook, prints `{help}` with the text
   (`HelpDocument`). A relayed document (a fleet on another host) must decode
   as exactly one value, a second decode reaching EOF.
6. **All errors include repo context** -- `fmt.Errorf("fetching %s: %w", repo.FullName, err)`

---

## Security Considerations

1. **SSH keys** -- per-provider + per-rule key paths support multi-org setups
2. **Token resolution** -- supports `token_command` for credential managers (1Password, Vault, etc.), never requires tokens in config file. Per-provider `token_env` for isolated env vars.
3. **No HTTPS** -- SSH only, avoids credential storage issues with 2FA
4. **State file permissions** -- created with 0600 (contains repo metadata but no secrets)
5. **Config file permissions** -- created with 0600 (may reference key paths)
6. **Patch dir permissions** -- created with 0700 (contains code diffs)
7. **No secrets in state** -- tokens resolved at runtime, never persisted

---

## Workspaces

The workspace subsystem (`internal/workspace`, commands `workspace`, aliases
`ws` and `wg`) manages repos worked on by several agents at once. Unlike
discover/sync/backup (read-only with respect to the working tree), workspace
commands **deliberately mutate** on request — making worktrees and clones and
running commit/pull/push. It depends on the inventory (tracked repos, the
reconcile engine) and never the reverse: inventory code reads workspace records
from state only to keep them consistent (a rename rekeys copies, a move
reconnects them, a repo with copies is never untracked).

### Model

| Concept | What it is |
| --- | --- |
| Workspace | One repo or several related ones (`repos:` keys, globs, local paths, URLs; or `set:`), or a shared folder (`path:`), × `agents`. Its directory is `<root>/<name>`. |
| Replica | One agent's folder: `<dir>/<agent>`; with shared isolation, the shared folder. A declared workspace has `agents` of them always, and grows to `max_agents` as runs and subagents claim them (see [Claims](#claims)). |
| Copy | One checkout of a repo in a replica: the replica itself when the workspace has one repo, `<replica>/<name>` when it has several (by name, or as much of the key as tells repos apart). Its own copy ID, branch, account config and backup history. |
| Source | The repo's tracked clone, which every copy is made from. |

Agent names come from `agent_name` (`agent-{{.N}}`); branches from `branch`
(`agents/{{.Workspace}}/{{.Agent}}`) and must pass git's ref rules. Workspace
names are letters, digits, `-` and `_`, so they are safe in paths, branches,
refs and terminal session names.

### Isolation

- **worktree** — `git worktree add` from the source: on the existing local
  branch, else tracking origin's branch of that name, else a new branch at
  `base_ref` (default `origin/HEAD`, else `HEAD`).
- **clone** — staged like any clone: `git clone --local --no-checkout --origin
  gitstead <source>` (objects hardlinked; git copies them across filesystems),
  `origin` added as the upstream URL, origin's refs fetched from the source with
  the refspec on the command line (`+refs/remotes/origin/*:refs/remotes/origin/*`;
  as a remote's refspec it would make git refuse to track origin's branches),
  `origin/HEAD` copied, the branch checked out as for a worktree, and the
  source's checked-out branch dropped. The `gitstead` remote keeps git's default
  refspec, showing the source's branches as `gitstead/*`.
- **reference-clone** — the same with `--shared` (alternates); the source gets
  `gc.pruneExpire=never` first.
- **shared** — no copies; agents work in `path`, or the one repo's clone.

A new copy is then given ignored files from its source's checkout
(`gitops.CarryIgnored`): those that match the patterns of the copy's own
`.worktreeinclude`, then `ignored_files.carry`, that the source doesn't track,
that git ignores in the copy (`check-ignore`; anything else would show as a
change) and that the copy lacks. Whether the source's checkout ignores them
isn't asked, since it may be of an older commit. Each is written through an
`os.Root` on the copy, so a symlink the repo tracks leads nothing outside it,
with `clonefile` on macOS and as a plain copy elsewhere or when that fails. Submodules
are done one by one, from the same submodule of the source. A failure is a
`gitops.CarryError`: the copy is recorded and the failure reported, as for
submodules that can't be checked out.

A new copy's `post_create` hooks -- the repo's (`hooks`, `accounts[].hooks`,
`overrides[].hooks`, most specific wins), then the workspace's
(`workspaces[].hooks`, else `workspace_defaults.hooks`) -- run after it is
made and its managed config written, as do a new clone's `post_clone` hooks
in the clone action (never on adopt). Each command: `/bin/sh -c` in the
checkout, stdin empty, its own session (no terminal), git's batch
environment plus `GITSTEAD_EVENT`, `GITSTEAD_PATH`, `GITSTEAD_REPO`,
`GITSTEAD_SOURCE`, `GITSTEAD_WORKSPACE`, `GITSTEAD_AGENT`, `GITSTEAD_BRANCH`,
stopped with its process group at `hooks.timeout` (killed 2 s after it is asked
to end); output replaces `<state dir>/hooks/<name>.<event>.log`, and `sync`
removes the logs of checkouts state no longer records once they are a week
old (`hook.Runner.Prune`, `hook.OrphanRetention`), so the folder holds two
logs per recorded checkout and a week of others. The first
failure stops the rest and returns `hook.Error` (command, log path, last 10 lines); the action still
records the checkout and reports the failure with the command that re-runs it.

Every new checkout -- the repo's clone and each copy -- takes the shape the
repo's `clone` config gives, not its source's:

1. With `sparse`, it is made empty (`clone --no-checkout`, `worktree add
   --no-checkout`), `git sparse-checkout set --cone -- <dirs>` is run, and
   only then is it checked out (`checkout`; a copy clone's branch checkout),
   so nothing outside the cone is checked out or, in a partial clone, fetched.
2. With `lfs: skip`, the clone is made with `-c lfs.fetchexclude=*` and every
   checkout step runs with `GIT_LFS_SKIP_SMUDGE=1`, which also covers
   submodules and worktrees of repos cloned before. Otherwise a copy clone
   hardlinks the source's `lfs/objects` before checking out.
3. With `submodules`, the gitlinks the checkout holds (`git ls-files -z -t
   --stage`: mode 160000, not tagged `S`) are checked out with `git submodule
   update --init --recursive [--depth N] [--filter F] -- <paths>`, in place
   after the clone is renamed into its path. `git submodule update` alone
   would clone gitlinks outside the cone. Under `lfs: skip` each submodule
   gets `lfs.fetchexclude=*` too. A failure returns `SubmoduleError`: the
   checkout stays and is recorded, and the action reports the failure, so a
   repo with an unreachable submodule isn't cloned again on every run.

A partial source (a promisor remote, or `clone.filter` set for the repo) only
gets worktrees, and `plan` blocks clones of it: a clone's fetches through it
fail, since upload-pack refuses lazy fetches. A shallow source is
cloned through git's local transport (git ignores `--local`). When a source
moves, the `move` action repairs its worktrees and repoints its clones'
`gitstead` remotes and alternates; `ws fetch` and a refresh read the source's
path from state, never from the remote.

### Desired state vs recorded

`converge.Planner.Everything` plans tracked repos and workspaces, and `Ensure`
only the workspaces it is asked for, both through `workspace.Planner.Compute`:
declared ones, ones given on the command line (`Scope.Extra`, recorded as
undeclared), and recorded undeclared ones, kept as they are. It adds an
`adopt`/`clone` for each untracked path or URL a workspace names, plans repos,
then plans workspaces against the state as it will be. Recorded copies match
wanted ones by agent and repo, or by path for a copy with no repo, judged on
disk by copy ID, else (worktree) a common git dir equal to the source's, else
(clone) a `gitstead` remote at the source or an origin of the repo.

### Health

`ws check` flags (and exits non-zero on) missing copies, a wrong branch, an
in-progress rebase/merge/cherry-pick, a git lock, or being behind the upstream
or, for a branch without one, what it started from: `base_ref`, else origin's
default branch (`origin/HEAD`), else the branch the repo's checkout tracks. A
`base_ref` is named in the copy as a new branch resolves it there: the ref
itself, else origin's branch of that name, so `base_ref: main` is the source's
`main` to a worktree and `origin/main` to a clone, which has no other local
branches. A base that doesn't resolve is flagged; a repo with none of these,
and a shared folder's branch without an upstream, have nothing to compare
with. A worktree reads these refs in its repo's clone; a clone copy reads its
own view of origin, as the last refresh from the source left it. Uncommitted
and untracked work is reported but isn't a failure: agents are expected to
have WIP. `workspace.Spec.Baseline` is this comparison for `ws status`,
`ws check`, `ws overview` and `ws pull` alike.

`workspace.CopyHealth` keeps two lists. `Issues` are what a person should
look at: a missing copy, a git lock, a rebase, merge or cherry-pick under
way, a status that can't be read, a base that doesn't resolve. `Notes` are
how a copy differs from one just set up and brought up to date, as work in
it makes it: on another branch than its agent's, or behind what it is
compared with. `ws status` counts the copies with issues as needing
attention and shows both; `ws check` fails on either (`workspace.Remarked`).
`--json` carries them as `issues` and `notes`.

A copy is read with one `git status --porcelain=v2 --branch
--untracked-files=normal --no-renames` (`gitops.GetStatus`): its branch, what
is staged, changed and untracked, and its upstream with the commits ahead of
and behind it, which is the comparison when the branch has one. A branch
without an upstream costs one `rev-list` against what it started from, and a
linked worktree one `rev-parse` for its git directories. One status reads the
index once and uses git's untracked cache and file system monitor where the
copy has them; gitstead runs git with `--no-optional-locks`, so it updates
neither. Untracked files are asked for by name because
`status.showUntrackedFiles` can hide them. A submodule whose only change is
files it doesn't track is `git diff --quiet`'s to judge, since that follows
`diff.ignoreSubmodules` and `submodule.<name>.ignore` where status always
lists it. A repository with no commit and no files shows as `empty`.
Copies are read `gitops.ScanConcurrency` at a time: `concurrency`, and no
more than a third of the CPUs, at least 2. On a 12-CPU machine with 112
copies, twelve of them of a 76,000-file repository, `ws overview` runs 279
git processes in 8 s; reading more than four at once finished no sooner and
used up to twice the CPU time.

`ws status --idle` also inspects each replica no run or claim is in as a
claim does (`Spec.InspectIdle`): free, or what it holds, when it last showed
work (`Spec.InspectHeld`) and when a claim may reclaim it. That reads each
such copy's files and history again, several times the cost of the rest, so
it is asked for rather than done on every `ws status`.

`ws status` and `ws overview` show each copy's `pr` with its recorded
`request`. `ws status --requests` first reads those not merged from their
forges, as sync does, and records them.

### Pull

`ws pull` brings each copy up to what `ws status` compares it with:

1. With `--backup-first` (the default), back up every copy with uncommitted
   work; a copy whose backup fails is left alone and reported as failed.
2. For each copy without an upstream, fetch what it is compared with as
   `ws fetch` does: the repo's clone once, over the network, then each clone
   copy's view of origin from it, without the network. A copy whose repo
   gitstead can't find fetches its own remotes.
3. Update each copy, a repo's worktrees one at a time (they share its refs,
   and two git commands updating one repository's refs at once fail to lock
   them), copies with refs of their own concurrently:
   - a branch with an upstream: `git pull --ff-only`, or with `--rebase`
     `git pull --rebase`;
   - a branch without one: `git merge --ff-only` to its base, or with
     `--rebase` `git rebase` onto it.

A branch without an upstream is skipped, with the reason and its work left
as it was, when it is detached, git is busy in it (a lock, or a rebase, merge,
cherry-pick or revert under way), it has diverged from its base (without
`--rebase`), or git refuses because a change, an untracked file or an ignored
one is in the way. Uncommitted changes git can carry across stay, as with
`git pull --ff-only`. A rebase git refuses to start (uncommitted changes
without `rebase.autoStash`) is skipped; one that stops on a conflict is
aborted (`git rebase --abort`) and skipped, so no copy is left mid-rebase. A
copy with nothing to compare with is skipped. A missing copy, a fetch that
failed and other git errors are failures: exit 1 when every copy failed, else
3; skipped copies alone leave it 0.

### Runs and leases

`ws run [<workspace> [<agent>]]` is one agent's run, in the terminal it is
called from. Without a workspace, the folder it runs in names it, and the
replica that folder is in names the agent. Without an agent it claims a
replica (see [Claims](#claims)), whose lease it holds from then on, and runs
the profile's `command`; with none to claim, on a terminal, it asks how to
make room (see [Claims](#claims)).

1. Check the agent's copies and print any issue (`--no-check` skips it).
2. Take the lease `<state dir>/runs/<workspace>/<agent>.lease`: an exclusive
   non-blocking flock, holding a JSON record of the run (pid, profile, command,
   launcher, terminal session). Held by another run, refuse. The agent the
   run starts inherits the lease's descriptors (`Lease.Files`, as the
   command's extra files), and the kernel drops the lock only when every
   process holding them has exited: a held lease always means a live run or
   a live agent. A run killed outright therefore leaves its agent holding the
   replica (`Holder.RunGone`: the recorded pid is gone, the lock still held).
   Under `runs_per_replica: one_per_profile` (`Spec.ProfilesShare`,
   `workspace.TakeRun`) a named agent's run takes instead a shared flock on
   that lease and an exclusive one on its profile's,
   `runs/<workspace>/<agent>/<profile>.lease` (`_command` for a `--command`
   run: no profile's name starts with `_`), which holds the record, with
   `profile_lease` naming it (`agents.AcquireShared`). A run or claim
   holding the replica whole (exclusive) and runs sharing it (shared) exclude
   each other; the same profile twice is refused by its own lease; a live
   claim recorded in the replica's lease refuses a shared run too.
   `agents.Holders` reads a replica's holders: the whole one, else each
   profile's, by profile. A shared run holds nothing of the replica's lease
   file's content, so reading it (a shared flock) shows no run; status,
   stop, retire and claims go through `Holders`.
3. Record the run in the replica's `runs:`, replacing the profile's previous
   one (one per profile, the latest last: profile, command, pid, start time,
   and the terminal: launcher from `GITSTEAD_LAUNCHER`, else tmux, Muxy or iTerm
   as their variables show; session from `GITSTEAD_SESSION`, else `TMUX_PANE`,
   `MUXY_SESSION_ID`, `ITERM_SESSION_ID` or `TERM_SESSION_ID`; for tmux the
   server's socket, from `$TMUX`), so `gitstead top` can read its activity.
4. Run `$SHELL -i -c <command>` in the replica, with the profile's `env` and
   then the agent's environment (below). The command is the
   profile's `resume` when the replica has a run of that profile on record
   (unless `--fresh`).
   The interactive shell takes the terminal's foreground process group, so
   Ctrl-C and Ctrl-\ reach the agent; the run catches (never ignores, which
   the agent would inherit) SIGINT and SIGQUIT so they don't end it first, and
   on SIGTERM or SIGHUP hangs up: SIGHUP to the terminal's foreground group
   (the agent's job) and to the shell, which doesn't pass it on itself.
5. Record the end and exit status (128+n for signal n), release the lease --
   an explicit unlock, since something the agent started may still have the
   descriptors open, which ends the claims the run took for subagents -- and
   exec an
   interactive shell in the replica, with the same environment (`--no-shell`
   exits instead). A replica made past `agents` stays for a resume in place
   and the next claim; `ws release` and `ws prune` remove it.

While the agent runs in a tmux pane, a watcher looks at the pane every 2s
(`activity.Watch` over the tracker `top` uses, with its own state handle): 5s
or more of output, then none for `notify.waiting_after`, records `waiting`
("its pane has been quiet for 30s") unless a wait is already recorded; output
again clears it. `ws waiting` -- for agents' own hooks -- takes the workspace
and agent from `--workspace`/`--agent` or `GITSTEAD_WORKSPACE`/`GITSTEAD_AGENT`
(none: exit 0, silently), the message from `--message`, a JSON argument
(Codex: `type: agent-turn-complete`, `last-assistant-message`) or JSON on
stdin, read for at most 2s (Claude Code: `message`, or `hook_event_name:
Stop` with `last_assistant_message`), records it on the running run -- the one
whose pid is `GITSTEAD_RUN`, else the agent's latest -- under a lock wait of at most 5s, and
notifies under `notify.enabled` and `notify.on_waiting` unless the same run
reported a wait within 10s. `--clear` zeroes it. It always exits 0 and
prints nothing on stdout: a hook must never fail its agent, and Claude Code
reads a hook's stdout (a UserPromptSubmit hook's into the prompt). Waiting is an attribute of a running agent, not a
state of its own, so launchers and plugins that look for `running` see it.

### Agent environment

Every command run as an agent -- its run and the shell left after it, `ws
exec`, `post_create` hooks, `ws env` -- gets `workspace.AgentEnv`:
`GITSTEAD_WORKSPACE`, `GITSTEAD_AGENT`, `GITSTEAD_AGENT_N` (its place among the
names `agent_name` gives the workspace, else among its agents by name),
`GITSTEAD_REPLICA`, `GITSTEAD_PORT` and `GITSTEAD_PORTS` when it has ports,
`GITSTEAD_CACHE`; then the workspace's `env` (workspace_defaults' with the
workspace's own added name by name) rendered as Go templates of the same
(`{{add .Port 1}}`), sorted by name. Config validation renders every template
for a sample agent and rejects names that aren't variable names or start with
`GITSTEAD_`. The agent's command alone also gets `GITSTEAD_RUN`, the run's
pid, which the shell left after it doesn't: launchers tell from it that they
run inside a run, under its lease. Every `GITSTEAD_*` context variable is
dropped from gitstead's own environment before an agent's are added, so a
nested run's agent never sees its parent's.

Ports: an agent without a block gets one under the state lock -- the lowest
`count` ports from `base` that overlap no recorded agent's block and that
nothing is listening on (a bind to each) -- recorded on its replica and kept
for the replica's life; a replica removed frees its block. `ws exec` gives its
agents their environment before running anything, since giving ports writes
the state. The shared cache is `<cache_root>/<workspace>`, made on first use
and deleted by `ws rm --delete` and by `remove-workspace` on apply.

### Claims

A replica is free for a claim when no run or claim holds it (`Holders`: whole,
or any profile's run sharing it), it isn't being
retired, and it is vacant (`workspace.Vacant`): every copy is on disk, a full
inspection finds nothing removing it would lose (`UniqueWorkOf`), and no
commit only its agent branch reaches (`gitops.CommitsOnlyOn`: what isn't pushed
and no other branch or tag reaches), which resetting the branch
would orphan -- under worktree isolation removal keeps the branch, so
`UniqueWorkOf` doesn't count those. Pushed, here and wherever gitstead asks what
deleting a copy or a repo would lose, means on a branch of `origin` or of the
repo a clone was made from (its `gitstead` remote). A claim, `ws release` and
`ws prune` bring origin's up to date (`gitops.FetchPushed`,
`RefreshFromSource`), with the remote `base_ref` names a branch of, if any; a
branch on any other remote can be long gone, or the remote the clone itself, so
it doesn't count and isn't fetched. Of the repo a clone was made from, what
counts is the `gitstead/<branch>` commits the clone already has, from when it
was made, a push or a fetch of its own, that a branch of that repo still reaches
(`gitops.keptBy`). gitstead doesn't fetch its branches to find more: it can have
taken a commit from the clone without its LFS objects, or without history or
files where it is shallow or partial. It counts only while it is there and stays whole without the copy
(`gitops.Keeper`): a tracked clone adopted as a copy is its own source, and its
archive doesn't lean on it, and one that borrows the copy's objects
(`git clone --reference`) loses them with it. On the same terms, commits a tag
of that repo reaches aren't the copy's work (`gitops.keptTags`): a clone starts
with all its tags, releases on no branch included, and git doesn't tell them
from tags made in the clone. That repo can have taken a tag from the clone too,
so its tags count only when it has every ancestor, file and LFS object the clone
has of those commits, and a tag for every annotated tag in the clone that isn't
on a commit of its own. Nor do they count where git prunes that repo's tags, by
`fetch.pruneTags` or a fetch refspec into `refs/tags`: the next fetch can delete
them. gitstead's own fetches pass `--no-prune-tags`, which such a refspec
overrides. A submodule goes by the
tags of the same submodule checked out there, and a branch on any of its remotes
counts, as it was last fetched. Commits whose work the copy's base (`Spec.Base`)
already has don't count either (`gitops.Landed`, below).
`workspace.Pick` takes, for
a run's holder or a claim's, the first free replica in name order
(`state.CompareAgents`, a run of digits by its value; state keeps replicas
in that order and sorts what it reads) -- one that
holds nothing before one that is vacant because its work landed -- else the
first name among `agent_name` 1..`max_agents` with no replica, recorded or
being made; for each it takes the lease first and, for an existing replica,
inspects it again under the lease, so concurrent claims never share a replica
and work begun without a lease still counts. A pass looks at each replica no
one holds once (`UniqueWorkOf` per copy, and the commits only its agent
branch has), every copy of every replica at once, `concurrency` copies at a
time, and adds the landed checks, copy by copy, only for those holding
commits. Neither: a `NoneFreeError` naming the replicas
running, claimed for subagents and holding unfinished work, with what holds
each (`Holds`) and which a fetch may free (`Freeable`: commits alone hold
them, or they couldn't be read), as the pass found them. A replica with
unique work and no holder is never handed on as it is: past `reclaim_after`
without work in it, a claim reclaims it (below).

`gitops.Landed` takes the commits a clone's branches, tags, other refs and HEAD
name that aren't pushed, nor reached by a tag of the repo the clone was made
from (a worktree's HEAD, or its agent branch: the repo keeps the rest) nor on
the base when that is a remote's branch, and asks of each whether its work is on
the base: whether some commit on the base's first-parent line since the two
forked stays as it is when the named commit is merged into it (`git merge-tree
--write-tree --stdin`, git 2.39). That holds for a squash, a rebase, a cherry-pick and a
merge commit, whatever landed before or after. Each named commit is asked about
though another is built on it, so a branch or tag left on work that later
commits took out again holds the copy. What was taken out before the merge and
no ref names doesn't: it is in the archive of the branch's commits. Commits that
still have the fork's version of any file the branch changes are ruled out
first, from one walk of the history. One branch left with none settles it, so
each is asked that before any is merged. The rest are tried oldest first from
the branch's last author date, then the earlier ones, at most 100 for a branch,
all by one git process given them at once and stopped at the first that shows
the branch landed: one that landed costs about one merge, and that bounds one
that didn't. Merges write to a temporary object directory, never to the repository, and every merge
driver, git's `union` included, is replaced by one that conflicts: a driver may
keep one side or both, so a merge it leaves unchanged proves nothing, and it is
a command. Conflicts, a branch whose changes cancel out, unrelated histories, a
file name with a line break and errors all count as not landed. A submodule's
own commits always hold its copy.

Landed commits are archived before anything drops them: removing a clone
archives all `UniqueWorkOf` counts, landed or not, and `gitops.StartAfresh`
archives the commits only the agent's branch and HEAD have before it resets
the branch, failing, with the copy as it was, when it can't. A worktree that
is removed leaves its branch, and so its commits, in the repo. Every bundle
leans on `origin`'s default branch in the repo the copy was made from and
nothing else of it: its other remote-tracking branches go when the remote's
do, and an agent's branch is started afresh. One whose repo records no default
branch (`origin/HEAD`), shares none of it with the copy, or wouldn't outlive the
copy, holds all of the history. A shallow repository's archive records the
commits its history stops at (`shallow`), which a restored repository needs
before git fetches the bundle into it.

A new replica's copies are made by the workspace plan with `Scope.Grow`
naming it, applying only that agent's safe actions. They can come with the
name's last agent's branch (a worktree's local branch, or a clone tracking
origin's). The replica, new or reused, is fetched, then
asked again whether it is vacant: the fetch drops remote branches deleted
since the last one, which may be all that showed its commits were pushed. `ws
release` and `ws prune` fetch what they may remove for the same reason, and
keep what they can't fetch. One that isn't vacant is kept, recorded, holding
that work, the claim given up and `Pick` run again, which passes it over, so
the replicas there are and `max_agents` bound the passes. When only replicas
holding work are left, those only commits hold, or that can't be read
(`Freeable`), are fetched, within 30 s altogether, and asked once more before
the claim refuses: their work may have landed after their last fetch. The pass
after the fetch takes the others as the refusal before it found them, since
no fetch frees them. With none `Freeable`, the claim refuses without fetching. The state file is
read for each pass, and again once the lease is held: a replica whose retirement
has begun is left to it. A vacant one has each copy put back on its agent's
branch at its base (its landed commits archived and catalogued, `git
switch --no-track --force-create <branch> <base>`, then `git branch
--unset-upstream` when it has one, then its submodules), then given the ignored
files it lacks, as a new copy is; its copies' recorded
`pr`, `request` and `published` are cleared. With `ignored_files.clean`, a replica an agent
had before is cleaned first (`git clean -d -X`, in each submodule too, which
leaves nested repositories), the ignored files to keep archived with the landed
commits, and its `post_create` hooks run again after. A replica that can't be readied for a reason
of its own, such as git being busy in it (its index, HEAD or branch is locked,
the branch is checked out elsewhere, a rebase is under way), is passed over,
saying why, and the claim goes on to the next. The claim fails, its lease or
claim given up, when the repo can't be fetched or the state lock taken, which
every replica needs, when the submodules its base records can't be checked out,
which would leave each replica tried with changes holding it, when a copy can't
be given its ignored files or a hook run again in it fails, and when the
replica it couldn't ready is one it just made. Each repo's fetch and each
clone's has `sync.timeout_per_repo`.

A claim that would refuse with replicas holding work first reclaims one
(`internal/claims/reclaim.go`), when the workspace is declared, isn't
`shared`, and its `reclaim_after` isn't 0. `Spec.InspectHeld` dates each
replica's last sign of work: its runs' `started`, `ended`, `waiting` and
`stop_requested` and its copies' `published` in state; and in each copy, for
the refs its own work moves (a clone's HEAD, branches and stash; a
worktree's HEAD and agent branch, the repo's others being every worktree's),
the newest reflog entry (`gitops.NewestReflogEntry`) and committer date
(`gitops.NewestCommit`, which outlasts reflogs `git gc` expires), and the
newest modification time of what `git status` reports
(`gitops.NewestChange`). gitstead's own upkeep moves none of these:
fetches write `refs/remotes`, backups `refs/gitstead`. A replica is
reclaimable (`workspace.Reclaimable`) when all of that could be read and
some of it was, it isn't being retired, no linked worktree would be cut off
(any of a clone's; under worktree isolation, those inside the replica's
folder that aren't its copies), and it has been idle at least
`reclaim_after`; the longest idle goes first. For each, the claim takes the
lease (`workspace.TakeHeld`) -- a run or claim that took it first keeps it
-- reads state and asks again under it, marks the replica retiring and
retires it as `ws retire` does, with that lease (`RetireOptions.Leased`),
each copy's unique work archived and catalogued. A copy retiring keeps
leaves the replica marked for `ws retire` to finish, and the claim goes on to
the next. The replica it retired is made again (`Scope.Grow`) and readied as
a new one, always started afresh, since a worktree made again comes back on
its old agent branch. The claim says on stderr, whatever `--quiet` says, which
replica it reclaimed, how long it had been idle and each archive with its
`archives restore` command, logs `ws_reclaim`, and under `notify.enabled`
and `notify.on_reclaim` sends the same as a notification. The held replicas are
inspected once (`Spec.InspectHeld`, `concurrency` replicas at a time) for both
the reclaim and the refusal, and again only when the claim took a candidate's
lease. With none reclaimable the `NoneFreeError` lists each replica holding
work with how long ago it was last active and what holds it (`Holds`, from
`Pick`), or why it can't be reclaimed, and the ways out: `ws run <workspace>
<agent>`, `ws retire <workspace> <agent>`, and whether claims reclaim there.
Only declared workspaces grow; one made from flags has the replicas it has.

`ws run` refused so on a terminal (stdin and stderr, not `--json`) asks
instead (`claimOrAsk`, `workspace_full_impl.go`, through `Context.Pick`: a
`huh` select on stderr): each held replica it can reclaim
(`HeldReplica.CanReclaim`: known, not being retired, no linked worktree),
longest idle first, then raising `max_agents` by one, then quitting. A
replica chosen is taken (`workspace.TakeHeld`), inspected again under its
lease and reclaimed as above only while it can be and shows no work newer
than it was listed with; otherwise it asks again. The raise writes
`max_agents` where it comes from for the workspace on this machine
(`Config.MaxAgentsSetting`): the machine section's workspace entry, the
workspace's entry, the machine section's `workspace_defaults`, then
`workspace_defaults` -- the first that sets one at or above the workspace's
`agents`, else the workspace's own entry -- in the config file
(`Config.RaiseMaxAgents`, through `config.Document`), and reloads config and
claims again. One a fragment holds (`FragmentError`), one at 64 and a
workspace not created from config aren't offered, saying why. Quitting, or
leaving the select, refuses with the `NoneFreeError`. `ws claim` and the
worktree hooks never ask.

A declared workspace also shrinks back to its `agents`. After its fetches,
`sync` (not `--no-fetch`) asks each workspace for the replicas due
(`Spec.Shrinkable`): made past `agents` (`Replica.OnDemand`), in no run or
claim (`workspace.AgentState`), reclaimable in kind
(`HeldReplica.CanReclaim`) and without a sign of work (`Spec.InspectHeld`)
for `shrink_after`. Each is then retired as `ws release` retires one
(`reapOnDemand`): fetched, kept unless vacant, and retired under its lease,
which a run or claim that took it meanwhile keeps. The run reports them as
`retired_replicas`, counts one it couldn't retire among its failures, and
logs `replicas_retired` in its `sync` event. `shrink_after: 0`, a workspace
config doesn't declare and a `shared` one retire none.

`ws claim` takes a claim for a subagent of a running agent: `--for
<workspace>/<agent>`, else `GITSTEAD_WORKSPACE`/`GITSTEAD_AGENT`, else the
replica `--at` (default the current folder) is in. That agent's lease must be
held: by its run, whose pid and start time the claim records, or by a claim,
whose run it records instead. A command started under a run
(`GITSTEAD_RUN`) of that agent claims only for that run: another run holding
the lease now is refused. The claim is the lease file's JSON record with
`parent` (agent, pid, start time) and `label`, written under the flock and
then unlocked. It reads as held while the parent agent's lease is held by a
run with that pid and start time, so it ends with the run however the run
ends, and a later run of that agent doesn't revive it. `Claim` checks the
parent still holds its lease before unlocking, and gives the lease up with
`ErrRunEnded` when it doesn't. `Acquire` refuses a held claim (`ErrClaimed`)
as it refuses a run; `Unclaim` (`ws release`) truncates it under the flock,
refusing a run's lease (`ErrRunning`) and, given a run (`RunRef.Is`: agent,
pid, and start time when known), a claim another run took. A claimer giving
up its claim passes its own run; `ws release` from inside a run passes that
run (`GITSTEAD_AGENT`, `GITSTEAD_RUN`), so a late WorktreeRemove can't end a
claim taken since. `Forget` unlinks a lease file only under its exclusive
lock, and `Acquire` checks after locking that the file it locked is the one
at the path, reopening it when not, so a lease is never held on an unlinked
file. `ws
claim` prints the new replica's counterpart of `--at` (the same relative
path, when it exists; else the replica), or with `--json` the workspace,
agent, path and replica. `ws release` takes a path in the replica or
`<workspace>/<agent>`, then removes a vacant replica made past `agents`,
unless `--keep`. A run's lease covers only what runs under it: a shell or
agent in a replica outside `ws run` holds none, and a claim may start a
vacant replica afresh under it.

`--hook claude-worktree-create` reads Claude Code's WorktreeCreate input on
stdin (`cwd` as `--at`, `name` as `--label`) and prints only the path on
stdout, everything else on stderr; `ws release --hook
claude-worktree-remove` reads WorktreeRemove's `worktree_path`. A failed
claim exits non-zero, which fails the worktree's creation. `ws where [dir]` prints the workspace and agent a folder is in (the agent's
replica, deepest first; none in the workspace's own folder) and exits
non-zero outside every workspace and in a shared folder, where `ws run` needs
names, for shell launchers that route an agent started
in a workspace through `ws run`. A folder is placed by what it is, not how it
is spelled (`pathutil.Within`): a path that differs from a recorded one only
by case is the same folder when the filesystem says the two are one file, as
on macOS's default volumes, so a shell that got to its replica as
`/volumes/data/...` is placed like one that got there as `/Volumes/Data/...`.

`ws stop` reads the holder's pid from the lease, sends SIGTERM, and waits up to
`--timeout` for the lease to be released; with `--kill`, it then SIGKILLs the
holder and every descendant (from `ps`). It records `stop_requested`, so the
agent shows as `stopping` meanwhile. A copy is never removed while its agent
holds the lease, and a removed replica's lease file is deleted. Before it
signals, `agent.Stop` checks that the recorded pid still has the lease file
open (`proclist.HoldingOpen`): when it doesn't, the run is gone and the pid
may be another process's by now, so it signals nothing and fails with
`ErrRunGone`, naming the processes that hold the lease.

Processes are listed without cgo (`internal/proclist`): from `/proc` on
Linux, from `lsof` on macOS, a quarter to half a second a call there, so
only removal and stopping ask, never a claim. `WorkingIn` gives the
processes whose working directory is a folder or below it, leaving out the
asking process and its ancestors; `HoldingOpen`, those with a file open.

`ws stop` refuses a claim (`ErrClaimed`) rather than signal the parent's pid,
and stopping every agent of a workspace passes over claims, which end with
their runs.

Agent states, from the lease and the record: `running`, `claimed` (for a
subagent), `stopping`, `missing` (a copy gone from disk), `stopped` (a run on
record), `ready`. Logs are the
terminal's: an agent's TUI output isn't a useful log, and tmux, iTerm and Muxy
keep scrollback.

### Fleets and launchers

A fleet (`fleets:`) is workspaces opened side by side with one launcher, or
`groups` of them, each with its own launcher and profile (`agent`); `ws open`
is a fleet of one. `Fleet.Parts` is the fleet as one part named `""`, or its
groups, each named by `name`, else `agent`, else `launcher`, else
`group-<n>`; a part's plan, tmux session, Muxy projects and state record go
by `Fleet.PlanName`: the fleet's name, or `<fleet>-<group>`. Validation
refuses `workspaces`, `agent` or `launcher` beside `groups`, a fleet with
neither, and two parts of any fleets with one plan name. `fleet open
[--group g]` does, for each part:

1. Without `host:`, makes what is missing of the declared workspaces, as
   `ws ensure` does (`--no-ensure` skips it).
2. Makes a test signature (`gitops.TestSign`, no terminal, 20 s) for each
   account with `signing.mode: required` covering a repo the workspaces have
   copies of, and refuses to open if one fails. `ws run` makes the same check
   for its agent's copies before taking the lease, unless `--no-check`.
3. Builds the launch plan (`launch.Build`): per workspace its directory, and
   per agent the workspace always has (not one made past `agents`) its replica, title (`launchers.title`), profile, state, and
   command: `<gitstead> --config <c> --state <s> ws run <ws> <agent>
   [--profile p | --command c] [--fresh] [--no-check] [--no-shell]`, quoted
   only where a shell needs it. With `host:`, the plan comes from gitstead on
   the host instead: `ssh -o BatchMode=yes <host> <remote_command> fleet plan
   <name> --json [...]`, over a shared ssh connection (ControlMaster) that the
   launcher's later commands reuse.
4. Opens it with the launcher (`launch.New`): `auto` picks tmux inside tmux
   (`$TMUX`, first, since tmux runs inside the others), Muxy inside Muxy
   (`$MUXY_SESSION_ID`, or `TERM_PROGRAM=muxy`), iTerm inside iTerm
   (`TERM_PROGRAM=iTerm.app` or `LC_TERMINAL=iTerm2`), else tmux on PATH.
   Parts tmux opens go after the rest, and all but the last of them are
   built without attaching: an attach replaces gitstead. The last attaches
   only when every part before it opened, so no error is lost behind it.
5. Records the part's last open (launcher, time, Muxy projects) under
   `fleets:` in state, by plan name.

An agent's state in a plan is `workspace.AgentState`, or where profiles
share replicas `workspace.ProfileState` for the plan's profile: another
profile's run leaves it `ready` or `stopped`, so a launcher starts it beside
that run. `fleet plan --json` prints one part's plan, the plugin protocol and
what a host's gitstead answers; a fleet of several groups needs `--group`.
Under `--json`, `fleet open` prints `{fleet, launcher, agents}`, and for a
fleet of groups `{fleet, agents, groups: [{fleet, group, launcher,
agents}]}`; `--print --json` prints the plan, or a list of plans.

The plan is the plugin protocol: `gitstead-launch-<name>` on PATH gets it as
JSON on stdin, with `options` from `launchers.plugins.<name>`.

| Launcher | Opens | How |
| --- | --- | --- |
| tmux | A session per fleet, a window per workspace (or agent), a pane per agent, spilling past `max_panes` into `<ws>-2`… | `new-session`/`new-window`/`split-window -e GITSTEAD_LAUNCHER=tmux -c <replica> <command>`; each pane gets the option `@gitstead-agent=<ws>/<agent>`, its title (`select-pane -T`, `allow-set-title off`) and `remain-on-exit`. An existing session is attached, filled with the agents it lacks (found by that option), or rebuilt (`on_exists`). Attach replaces gitstead (`tmux attach`, `-CC` in iTerm under `control_mode: auto`), or switches the client inside tmux; with `host:`, both run through `ssh -t`. |
| iTerm | A window, a tab per workspace (or agent), a split per agent | One AppleScript through `osascript`: create the window (or a tab in the current one), split each tab in √n columns read left to right (or `columns`/`rows`), name each session, wait `type_delay`, write the badge escape (`OSC 1337 SetBadgeFormat`) and the command, through `ssh -t <host>` for a remote fleet. |
| Muxy | A project per workspace, a tab per agent | `muxy [--host h] project add <dir> --name <n> --reuse --json`, `project set-color`, then by `open`: `layout` writes `.muxy/layouts/<name>.json` (`{"tabs": [{"name", "command"}]}`) through `muxy exec`; `sessions` runs `session create <project> --directory <replica> -- <command>` for each agent not running; `state` waits for the app to list the projects, quits it (asking under `restart: ask`), adds tabs to projects with none in `~/Library/Application Support/Muxy 2/desktop-state.json` (format 3 only; each pane's command in `startup_commands`), saves the old file beside it, relaunches the app and waits for the sessions. `prune_projects` deletes the projects recorded for workspaces no longer in the fleet, but not one another fleet's or group's last open recorded (`--reuse` gives them one project per workspace); with `sync_projects`, only on another host. `sync_projects` keeps a project on this machine for every workspace here after every command (`muxy server status --json`, `project list --json`, `session list --json`, `project add --reuse`, `project delete <id> --yes`); see below. |
| plugin | Whatever it does | The plan on stdin; its exit status is the launch's. |

**Muxy projects for every workspace** (`launchers.muxy.sync_projects`).
`main` runs `SyncMuxyProjects` after every command, whatever it returned.
It does nothing unless the command loaded config and state. Otherwise it
takes the Muxy projects lock, re-reads state and splits it:

- the workspaces whose directories exist, which should have a project;
- the records of workspaces still in state whose directories are missing,
  which are held unchanged;
- every other record.

When every present workspace has a non-pending record at its directory, and
no non-pending record lacks one, it stops without running muxy. `sync` skips
that check. Otherwise it runs `server status` (exit 1 means no server, so
nothing happens and no server is started), then lists projects and live
sessions, then, workspace by workspace in name order:

- it keeps the record whose project still exists at the workspace's
  directory;
- otherwise it records `project add --reuse` (coloring a new project).

Then it handles each remaining record:

- dropped if its project is kept for another workspace, gone from Muxy, or
  Muxy's home project;
- kept pending while the project has live sessions or child projects
  (`parent_id`), reported only the first time;
- otherwise deleted.

A failed command is logged and noted on stderr. A failed add records
nothing, and a failed delete stays pending, so the next run retries. The
records, plus the held ones, are written with one state update.

### Publish

`ws publish` pushes each selected copy's branch (`git push -u origin
<branch>`, with the repo's SSH key) and records `published`, clearing what was
read of the copy's request. With `--pr` it opens a request per copy, unless
the branch has no commits the base lacks, which fails: `gh pr create --repo
[host/]owner/name --head <branch> --base <base> --title --body [--draft]` for
a GitHub host, `glab mr create --repo owner/name --source-branch
--target-branch --title --description --yes [--draft]` for a GitLab host,
`POST /repos/{owner}/{repo}/pulls` for Gitea and Forgejo (`WIP: ` before the
title makes it a draft), the host's kind and token coming from
`config.ProviderFor`: the provider whose rule discovered the repo, else the
one bound to the repo's account on its host, else the only one on its host not
bound to another account; several candidates and nothing to choose is an
error. The token goes in `GH_TOKEN` (github.com, `*.ghe.com`),
`GH_ENTERPRISE_TOKEN` (GitHub Enterprise Server) or `GITLAB_TOKEN`, with
`GH_HOST`/`GITLAB_HOST`, and the caller's forge token variables are dropped. A
token that doesn't resolve is an error, as is no provider for the host when
several accounts cover it; otherwise gh's or glab's own login is used. An open
request is found (the URL in gh's error, `gh pr view`/`glab mr view`, or after
a 409 the open pulls of Gitea and Forgejo) rather than duplicated. The base
defaults to origin's default branch, the title to the branch's last commit
subject, the body to `git log --format='- %s' origin/<base>..<branch>`. Other
hosts, and a Gitea or Forgejo whose provider has no token, get the compare
URL. The URL is recorded as the copy's `pr`.

### Land

`ws land <workspace> [agent...]` has the forge merge each selected copy's `pr`
(`internal/forge`), as the account `ws publish --pr` acts as. gitstead merges
nothing locally and passes no option that deletes a branch. Copies are landed
one after the other, since merging one request may put another of the same repo
in conflict; each has 3 minutes. A failure is that copy's, and the exit code is
3 when others landed. For each copy:

1. Without a `pr`: nothing to land, or a failure when HEAD has commits
   `origin/<default branch>` lacks.
2. The request is read: `gh pr view --json`, `glab mr view --output json`, or
   the pull, its base branch, the combined status of its commit and its reviews
   from Gitea and Forgejo. While the forge is still working out whether it can be
   merged it is read again, up to five times a second apart.
3. HEAD may have no commit that neither the request's head nor its base has; the
   head is fetched when the copy lacks it. This holds for a merged request too:
   commits made since need a new one. A request that is merged is then done.
4. A closed, draft or conflicting request is refused, and one with a failed
   check, required or not. One the forge has queued already is left so, unless a
   method is given.
5. The merge is asked for at the head that was read, so a push in between fails
   it (a merge Gitea or Forgejo schedules has no such check):
   - GitHub: `gh pr merge <url> --merge|--squash|--rebase --match-head-commit
     <sha>`, with `--auto` when `mergeStateStatus` is `BLOCKED`. gh
     merges a request at once while checks run that no rule requires, so a
     request that nothing holds and whose checks run is refused, as is one
     `BEHIND` its base, which auto-merge would wait on for ever.
   - GitLab: `glab mr merge <id> --sha <sha> --auto-merge --yes
     [--squash|--rebase]`.
   - Gitea, Forgejo: `POST /repos/{owner}/{repo}/pulls/{index}/merge` with
     `head_commit_id`, and `merge_when_checks_succeed` when checks run or the
     base branch requires some; the server merges at once when those it requires
     have passed. It is called without the SDK, which drops the reason a merge is
     refused, and isn't retried.
   The method defaults to the repo's own (`viewerDefaultMergeMethod`,
   `default_merge_style`), and one it doesn't allow is refused; GitLab's project
   settings decide unless `--squash` or `--rebase` is given.
6. The request is read again and recorded: merged, or `queued` when it is still
   open. After a refusal it is read again too, since a merge may have been done
   though its answer was lost.

### Retire

`workspace.Retire` is the one way a copy is deleted -- `ws retire`, `ws rm
--delete`, `ws prune`, `remove-copy` and `remove-workspace` on apply:

1. Take the agent's lease (`gitstead retire` as its holder), so no `ws run`
   starts. Held by a run: with `--stop`, `agent.Stop` it and take the lease;
   otherwise keep every copy.
2. Keep every copy while a process is working in the replica's folder
   (`gitops.CheckUnoccupied`, `ErrOccupied` naming each): deleting it would
   pull the folder from under a shell or a server no lease speaks for. After
   a stop, wait up to `--timeout` again for what the run started to go.
   `gitops.RemoveClone` and `RemoveWorktree` ask the same of each folder
   they delete, tracked repos' included, and a failure to list processes
   counts as occupied. A claim reclaiming an idle replica asks before it
   marks the replica retiring (`workspace.Occupied`), and leaves it unmarked.
3. Per copy, `RemoveCopy`: keep one whose folder `RetireOptions.Guard`
   refuses (`pathutil.Guard`, `ErrProtected`): a folder that is, or holds, one
   gitstead is configured to work in -- `base_dir`, a workspace root, the
   archive, backup, mirror, cache and state folders -- or that holds another
   repo or copy on record that is on disk. A command makes the guard from
   config and state as they are when it deletes (`deletionGuard`; a plan's
   action, `workspace.Planner`'s own), `remove --delete` and stale cleanup from
   state re-read once the repo's lock is held; `ws rm --delete` asks it of
   the workspace's cache folder too. Then `gitops.InspectUniqueWork`
   (working tree, index,
   untracked files, stashes, unpushed commits, detached commits, an
   operation in progress, and each checked-out submodule from `git submodule
   status --recursive`); if anything would be lost, archive it (a verified
   bundle, one per submodule with work, the clone's `lfs/objects` hardlinked
   or copied to `<id>.lfs`, and `<id>.json` describing it all); then `git
   worktree remove` or delete the clone. Any failure keeps the copy.
   Ignored files are not unique work. Those that match `ignored_files.keep`,
   by default what a copy is given, and that the source hasn't alike, are
   copied to `<id>.ignored/`, smallest first up to `keep_max_mb` for the
   copy and its submodules together; without unique work the archive is that
   folder and `<id>.json`, whose `head` and `base` a restore checks out. A
   file that can't be copied keeps the copy. The rest are deleted with the
   folder. `Retired.Ignored` counts them (`gitops.InspectIgnored`), and the
   commands say what was deleted, kept and over the limit; `ws retire`, `ws
   rm --delete` and `ws prune` say it before they ask, and `--dry-run` lists
   them (`would_remove[].ignored` under `--json`). `--force` keeps none.
4. Return a tombstone per copy removed and a catalog entry per archive; the
   caller drops the copies and records both (`State.Bury`, keeping the newest
   500 tombstones), then removes empty directories and the lease files of
   replicas that are gone.

`ws retire` first records `retiring` on each agent; it is cleared with the
replica once every copy is gone, and an agent left with copies shows as
`retiring`. While it is set, `ensure` and `apply` plan nothing for the agent
and report it blocked (`ws retire` finishes it): a retire interrupted after
taking a copy away but before recording that would otherwise have the copy
made again.

### WIP safety

- **`ws backup`** snapshots every copy's uncommitted work, and the scheduled
  `sync` backs copies up too; `--offsite` also takes them offsite under the
  repo's, then the workspace's, `remote_sync`.
- **`ws restore`** restores a copy's latest backup (`--into`, `--apply`).
- **`ws rm`** only forgets the workspace unless `--delete` is given. With
  `--delete` each copy's unique work (changed and untracked files, detached
  commits, and for clones also stashes and unpushed commits) is archived as a
  verified git bundle in `backup.archive_dir` before the copy is removed;
  `--force` discards it instead. A copy that can't be inspected, archived or
  removed stays on disk and in state. **`ws prune`** removes only copies a full
  inspection finds free of unique work, landed commits aside (see
  [Claims](#claims)): of a replica the workspace always
  has, one level with an upstream; of one made past `agents`, one with no
  other commit only its agent branch has. **`ws pull --backup-first`** (default
  on) snapshots dirty copies first, and `ws pull` leaves a copy it can't
  fast-forward or rebase cleanly as it was (see [Pull](#pull)).
- A tracked repo with workspace copies, or with linked worktrees, is never
  untracked or deleted (`remove`, stale cleanup) until they are gone.
- No deletion takes more than the clone or copy it is of: a folder that is,
  or holds, a configured one, or that holds another repo or copy on record,
  is kept (`pathutil.Guard`, see [Retire](#retire)), as is one a process is
  working in.
- Every archive -- of a retired copy, of a repo `remove --delete` or stale
  cleanup deleted, or of a clone `remove --archive` or `cleanup.policy:
  archive` moved whole -- is catalogued under `archives:` in state; `gitstead
  archives ls|show` lists them and prints their restore steps, `archives
  restore` moves an archived clone back, `archives rm` deletes archives.
