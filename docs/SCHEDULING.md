# Running on a schedule

[Documentation](README.md) · [Quick start](../README.md#quick-start)

- [Logging and notifications](#logging-and-notifications)
- [Installing a schedule](#installing-a-schedule)
- [A schedule another tool manages](#a-schedule-another-tool-manages)
- [With Nix: home-manager](#with-nix-home-manager)

`gitstead sync` is built to run unattended. Only one sync runs at a time; a
second one exits 0 at once. Clones, fetches and backups run without the state
lock, which a run takes only for the milliseconds it needs to record a result,
so `gitstead ws create` or `gitstead clone` work normally while a long sync is
running. `min_fetch_interval` skips recently-fetched repos, and `auto_discover`
picks up new repos. It never merges, it updates a branch only if you ask
(`sync.update`, below), and it moves or deletes a repo only if you configure
it to (`reconcile.auto: all`, `cleanup.policy: remove_and_delete` or
`archive`).

With `sync.update: ff-only-clean` (off by default; `setup` offers it), sync
fast-forwards each tracked clone it fetched to its upstream, when that loses
nothing: the branch is behind and not ahead, no tracked file has changes, and
no git command, rebase or merge is under way in it. Untracked and ignored
files stay: git refuses rather than overwrite one, an ignored file the
upstream starts tracking included. A clone left behind is reported with
why (`update_skipped` under `--json`); workspace copies, on agents' own
branches, are never updated. `overrides[].sync.update` sets it per repo.

Nothing waits on a person or hangs forever:

- git runs with no terminal: `GIT_TERMINAL_PROMPT=0`, `GCM_INTERACTIVE=never`,
  `SSH_ASKPASS_REQUIRE=never`, and in a session of its own, so ssh can't ask
  for a passphrase or to trust a host key. A credential that needs typing
  fails with git's own message instead. Load keys into an agent, or use a
  credential helper.
- Every external call has a deadline, and the error names the setting that
  ran out. When one passes, git and everything it started is asked to end, so
  that git deletes its lock files, and killed 2 seconds later.

| Setting | Default | Bounds |
| --- | --- | --- |
| `sync.backup_timeout` | `2m` | One working copy's backup (taken before its fetch, on its own budget) and status read. |
| `sync.timeout_per_repo` | `5m` | One repo's fetch, retries included, and its fast-forward under `sync.update`. |
| `sync.clone_timeout` | `30m` | One clone; one archive of a clone or copy, and its deletion, before it is removed (stale cleanup, `remove --delete`/`--archive`, `ws retire`, `ws prune`). |
| `sync.inspect_timeout` | `1m` | One look at a working copy -- its git config and identity -- while planning (`plan`, `apply`, `sync`, `ws ensure`). |
| `sync.api_timeout` | `60s` | One provider API request attempt. |
| `sync.discovery_timeout` | `5m` | One discovery rule: listing plus language/topic lookups, retries and rate-limit waits. |
| `sync.retries` | `2` | Further attempts at a failed fetch (0 to 10), within `sync.timeout_per_repo`. A fetch that finds git's lock taken isn't retried; the next run tries again, until the lock counts as [left behind](#when-the-sync-stops-or-keeps-failing). |
| `sync.retry_backoff` | `2s` | The wait before the first retry, doubling before each one after. |
| `lock_timeout` | `2m` | How long a command waits for another run's state write, or for a repo another command is deleting, moving or making a workspace copy of, before exiting 75. |
| `token_command` | `30s` (fixed) | Running a provider's `token_command`. |
| `notify.timeout` | `10s` | Sending one desktop notification, which can hang without a desktop session. |

A clone is made in a hidden `.gitstead-clone-*` directory beside its
destination and renamed into place when complete. A failed or killed clone
never leaves half a repository where the repo belongs, and the next clone of
the same repo removes what a killed run left behind.

## Logging and notifications

Logs go to stderr as JSON (`slog`), and to `log.file` as well when it is set;
the operation log, `events.jsonl` beside the state file, is what `gitstead
report` and `gitstead log` read. `--verbose` logs debug on the terminal and in
the file; `--quiet` (and `--json`) keeps only errors on the terminal, while the
file keeps `log.level`.

| Setting | Default | Meaning |
| --- | --- | --- |
| `log.level` | `info` | `debug`, `info`, `warn` or `error`. |
| `log.format` | `json` | `json` or `text`. |
| `log.file` | `""` | Also append logs here (made `0600`, its directory `0700`); empty for stderr only. A file that can't be opened leaves logging on stderr and says so. Past 8 MiB it is moved to `<file>.1`, replacing the one there, when gitstead next opens it. |
| `log.events` | `true` | Write the operation log. |
| `notify.enabled` | `false` | Desktop notifications (`osascript` on macOS, `notify-send` on Linux); nothing elsewhere. |
| `notify.on_error` | `true` | When a sync has failures: it names up to three of what failed, and what has failed for the most runs in a row. |
| `notify.on_stale` | `true` | When a sync finds repos gone upstream and marks them stale. |
| `notify.on_completion` | `false` | After every sync, with what it fetched, backed up and failed. |
| `notify.on_waiting` | `true` | When an agent is waiting for you (see [When an agent is waiting](WORKSPACES.md#when-an-agent-is-waiting-for-you)). |
| `notify.on_reclaim` | `true` | When a claim reclaims an idle replica, with where its work is archived (see [Reclaiming idle replicas](WORKSPACES.md#reclaiming-idle-replicas)). |
| `notify.waiting_after` | `30s` | How long a working agent's pane must be quiet to count as waiting. |
| `notify.timeout` | `10s` | How long a notification may take to send; a notification is never worth stalling a run. |

## Installing a schedule

```bash
gitstead install-agent                                   # every 15m: launchd (macOS) / systemd timer (Linux)
gitstead install-agent --name work --tag work --interval 5m
gitstead install-agent --list
gitstead install-agent --uninstall --name work
gitstead install-agent --print                           # show the unit files and commands; change nothing
```

Each schedule has a name (`default` unless you give one) and its own
selection of repos, so a work schedule and a personal one live side by side;
installing a name again replaces it. `bootstrap --profile work` installs a
`work` schedule that syncs `--tag work`. Schedules are recorded in the state
file, and `gitstead doctor` checks each one. One of the name that another
tool installed is left alone ([A schedule another tool
manages](#a-schedule-another-tool-manages)).

| Flag | Default | Meaning |
| --- | --- | --- |
| `--name` | `default` | Schedule name: lowercase letters, digits, dashes. |
| `--interval` | `15m` | Must divide an hour or a day (5m, 10m, 15m, 20m, 30m, 1h, 2h, 3h, 4h, 6h, 8h, 12h, 24h), so every backend runs it exactly. |
| `--repos`, `--tag`, `--set` | all repos | What the schedule syncs. |
| `--kind` | per OS | `launchd`, `systemd` or `cron`. |
| `--bin` | the `gitstead` on PATH | Binary the schedule runs. |
| `--daemon` | off | macOS: a LaunchDaemon that runs as you while nobody is logged in. Installed with `sudo`. |
| `--linger` | off | Linux: `loginctl enable-linger`, so the timer runs while you are logged out. |
| `--log` | `~/.local/share/gitstead/gitstead.log` | Output of launchd and cron runs; systemd runs log to the journal (`journalctl --user -u gitstead`). Past 8 MiB each sync moves it to `<file>.1`, replacing the one there ([The background sync's log](#the-background-syncs-log)). |
| `--force` | off | Replace a schedule of this name another tool installed, or with `--uninstall` remove it. |

What install does, so a background run behaves like one from your shell:

- **Binary:** the `gitstead` on your PATH when it is the binary you ran,
  because a package manager's link there (`/opt/homebrew/bin`,
  `~/.nix-profile/bin`) survives upgrades. A path an upgrade or garbage
  collection removes -- `/nix/store`, a Homebrew `Cellar`, a temporary build
  -- is refused; put `gitstead` on PATH or pass `--bin`.
- **Environment:** your current `PATH` is recorded, so `gh`, credential
  helpers and `ssh` are found. `SSH_AUTH_SOCK` is recorded when the agent's
  socket outlives your login (1Password, `$XDG_RUNTIME_DIR`); a per-login one
  isn't, and on macOS a LaunchAgent gets the session's agent from launchd. No
  other variable is recorded: tokens stay out of unit files, so use
  `token_command` rather than a `token_env` set only in your shell.
- **Priority:** runs at `nice 10` with idle/low-priority I/O.
- **Missed runs:** systemd schedules with `OnCalendar=` and `Persistent=true`,
  so a run missed while the machine was off happens at boot; launchd runs a
  missed interval on wake.
- **Without a login:** a systemd user timer stops at logout unless lingering
  is on (`--linger`, which the setup wizard offers); a macOS LaunchAgent runs
  only while you are logged in, so a Mac nobody logs in to needs `--daemon`.
  Before anyone logs in the login keychain is locked, so a `token_command`
  such as `gh auth token` fails there; read the token from a file instead.
- **crontab:** never rewritten if it can't be read (only "no crontab" counts
  as empty), and backed up to `backups/crontab-<time>.bak` beside the state
  file before each change; the ten newest backups are kept. Only lines ending in the schedule's own marker
  (`# com.ashtonian.gitstead[.<name>]`) are touched.

## The background sync's log

launchd and cron append a background sync's output to its log file and never
trim it, so each sync bounds it: once the file passes 8 MiB, the sync moves it
to `<file>.1`, replacing the older generation there, before it runs. A log
takes about 16 MiB at most: years of a quiet 15-minute sync, or about two weeks
of one failing on every run. The run in progress goes on writing to `<file>.1`,
which its scheduler opened before the move, and the next run starts a new
`<file>`; after a rotation, read both for the latest runs. Rotations take turns
under `<file>.lock`.

The sync bounds the file its schedule names in `GITSTEAD_SCHEDULE_LOG`, which
`install-agent` and the home-manager module set to `--log` and `logFile`;
`~/.local/share/gitstead/gitstead.log`; and every schedule's `--log` the state
file records. A schedule another tool installed is bounded too when it writes
the default file or sets `GITSTEAD_SCHEDULE_LOG` to its own. systemd runs log
to the journal, which journald bounds. `log.file` is bounded the same way, when
gitstead opens it.

## When the sync stops, or keeps failing

Nobody reads a background sync's log, so a sync that stops, or fails for the
same repo on every run, goes unnoticed until something is missing. gitstead
records what each run found, and `doctor`, `status`, `sync` and the
notification say when it adds up to a problem.

- **The sync has stopped.** The state file records when a sync last finished
  (`last_sync`). With a background schedule installed -- gitstead's or
  [another tool's](#a-schedule-another-tool-manages) -- and no sync for
  `sync.stale_after`, or for twice the interval of gitstead's most frequent
  schedule when that is longer, `doctor` fails:
  `last sync 3d ago (2026-10-07 09:15), though a background sync is
  installed: it has stopped, or fails before it reaches gitstead, so nothing
  is fetched or backed up. 'gitstead sync' shows whether a sync works from
  here; its schedule's output is in ~/.local/share/gitstead/gitstead.log`,
  and `status` ends with the same in short. Whatever stops a schedule before
  gitstead starts -- a wrapper that exits, a volume that isn't mounted, a
  permission the scheduler's session lacks -- leaves nothing else to go by.
  Run `gitstead sync` in a terminal: when it works there, the schedule's
  environment is what differs. Read the log `doctor` names, and ask the
  scheduler (`launchctl print gui/$(id -u)/com.ashtonian.gitstead`,
  `systemctl --user status gitstead.timer`). With no schedule installed,
  `doctor` only says when the last sync was.
- **A repo or copy fails run after run.** Every run of `sync`, `backup`,
  `ws backup` and the offsite push counts, for each tracked repo and
  workspace copy, the runs in a row that failed for it (`failed_runs`), when
  the first of them ran (`failing_since`) and what the latest said
  (`last_failure`: one line, at most 300 bytes, with git's own reason). A run
  that finds nothing wrong ends the count; one that didn't try the part that
  failed -- a backup-only run after a failed fetch -- leaves it. From the
  second failing run, `sync` adds `(failed 4 runs in a row, since 2026-10-07
  09:15)` to the failure's line. `doctor` lists what is failing, the longest
  first, ten at most and a count of the rest: a warning until one has failed
  for `sync.stale_after`, a problem from then on. `status` counts what has
  failed more than once. For a repo, `gitstead sync --repos <key>` tries it
  again, and `gitstead remove <key>` stops tracking one whose upstream is
  gone; for a copy, `gitstead ws backup <workspace>`.
- **A git lock was left behind.** A git command that is killed leaves its
  lock file (`index.lock`, `HEAD.lock`, `config.lock`, `packed-refs.lock`,
  `shallow.lock`, `refs/stash.lock`), and git refuses to work in the
  repository until someone deletes it. A sync passes a locked repository over
  without failing, since a lock usually means a command at work. Once the
  file is older than `sync.abandoned_lock_after` and no git command is
  running in the repository -- in any of its worktrees, for a lock they share
  -- the run fails for it instead, naming the file:
  `a git lock was left behind: <repo>/.git/index.lock has been there since
  2026-10-07 09:15:02 and no git command is running in the repository; delete
  it`. When the file's age or the machine's processes can't be read, the
  repository is passed over as before.

| Setting | Default | Meaning |
| --- | --- | --- |
| `sync.stale_after` | `24h` | How long after the last sync, with a background schedule installed, `doctor` and `status` say the sync has stopped; and how long a repo or copy must have been failing for `doctor` to call it a problem rather than a warning. `0` turns both off. |
| `sync.abandoned_lock_after` | `1h` | How old a git lock file must be, with no git command running in the repository, for a sync to fail for the repository instead of passing it over. `0` never fails for one. |

## A schedule another tool manages

A config manager -- a dotfiles repo, home-manager, Ansible -- may own the
background sync instead of `install-agent`: it writes the launchd agent,
systemd units or crontab line itself, often to run sync through a wrapper
(`flock -n /tmp/gitstead.lock gitstead sync --quiet`, say). gitstead knows
such a job by the names `install-agent` gives its own, and knows its own from
the state file's `schedules:`:

| Scheduler | `default` schedule | Schedule `<name>` |
| --- | --- | --- |
| launchd agent | `~/Library/LaunchAgents/com.ashtonian.gitstead.plist` | `~/Library/LaunchAgents/com.ashtonian.gitstead.<name>.plist` |
| launchd daemon | `/Library/LaunchDaemons/com.ashtonian.gitstead.plist` | `/Library/LaunchDaemons/com.ashtonian.gitstead.<name>.plist` |
| systemd user units | `~/.config/systemd/user/gitstead.service`, `gitstead.timer` | `gitstead-<name>.service`, `gitstead-<name>.timer` |
| crontab | a line ending `# com.ashtonian.gitstead` | a line ending `# com.ashtonian.gitstead.<name>` |

A job at one of these that state doesn't record as gitstead's -- of that name
and scheduler -- is another tool's, and gitstead leaves it alone:

- **`install-agent`** refuses, naming it, and changes nothing:
  `background sync com.ashtonian.gitstead is installed by another tool
  (~/Library/LaunchAgents/com.ashtonian.gitstead.plist), which manages it:
  gitstead has no record of installing it, so it leaves it alone; --force
  replaces it`. With `--force` it is replaced -- written over, or, in another
  scheduler, removed -- and the new one is gitstead's. `install-agent
  --uninstall` refuses the same way; `--force` removes it.
- **`setup`** doesn't ask about a background sync, installs none and removes
  none, and says it left the other tool's alone. **`bootstrap`** skips its
  `install-agent` step, saying why, and finishes without it.
- **`doctor`** reports it, and checks nothing of it -- what it runs and in
  what environment are its owner's:
  `-- background sync com.ashtonian.gitstead is installed by another tool
  (~/Library/LaunchAgents/com.ashtonian.gitstead.plist); doctor does not
  check its environment`. Check it with the scheduler (`launchctl print
  gui/$(id -u)/com.ashtonian.gitstead`, `systemctl --user status
  gitstead.timer`) and its own log. It does say when that sync has
  [stopped](#when-the-sync-stops-or-keeps-failing): the state file records
  every sync, whoever scheduled it.
- **`discover`**'s preview counts it among the background syncs that apply
  changes on their next run.
- **`sync`** bounds its log when it writes the default file or names its own
  in `GITSTEAD_SCHEDULE_LOG` ([The background sync's log](#the-background-syncs-log)).

Give the job one of these names so gitstead sees it; under another name
gitstead knows nothing of it, and `install-agent` would add a second sync
beside it. To hand the job back to gitstead, remove it from the tool that
owns it and run `gitstead install-agent`.

## With Nix: home-manager

`install-agent` refuses a binary in `/nix/store`; with home-manager, declare
the schedules instead, and they are rebuilt with the package on every switch.
The flake exposes the module as `homeManagerModules.default`:

```nix
{
  inputs.gitstead.url = "github:ashtonian/gitstead";
  # in your home-manager configuration:
  imports = [ inputs.gitstead.homeManagerModules.default ];
  programs.gitstead = {
    enable = true;
    package = pkgs.gitstead;                       # your build of gitstead
    path = with pkgs; [ git openssh gh ];         # what the background sync runs
    sshAuthSock = "%t/ssh-agent";                 # optional
    schedules.default.interval = "15m";
    schedules.work = { interval = "5m"; tag = "work"; };
    settings = { base_dir = "~/projects"; layout = "owner/name"; };   # optional
    fragments.work = { accounts = [ { name = "work"; hosts = [ "github.com" ]; owners = [ "acme" ]; } ]; };  # optional
  };
}
```

| `programs.gitstead` | Default | Meaning |
| --- | --- | --- |
| `enable` | `false` | Install gitstead and its schedules. |
| `package` | required | The gitstead package. |
| `settings` | `{}` | Written to `~/.config/gitstead/config.yaml` when set; the file is then read-only, so `setup` and `ws create --save` can't edit it. |
| `fragments.<name>` | none | Written to `~/.config/gitstead/config.d/<name>.yaml` and merged with `config.yaml` ([Config fragments](CONFIGURATION.md#config-fragments)). Names are letters, digits, `.`, `-` and `_`, starting with a letter or digit. Read only beside the default config file, not one `configFile` names elsewhere. |
| `configFile`, `stateFile` | gitstead's defaults | Passed to the schedules as `--config`, `--state`. |
| `path` | `[ git openssh ]` | The schedules' `PATH`, with gitstead itself. |
| `sshAuthSock` | none | The schedules' `SSH_AUTH_SOCK` (systemd specifiers work). |
| `logFile` | `~/.local/share/gitstead/gitstead.log` | launchd agents' output, which each sync moves to `<logFile>.1` past 8 MiB; systemd logs to the journal. |
| `schedules.<name>` | none | A background sync: `interval` (`15m`; dividing an hour or a day), `repos`, `tag`, `set`, `extraArgs`, `environment`. |

Each schedule is a systemd user service and timer (`gitstead` for `default`,
else `gitstead-<name>`) with `OnCalendar=`, `Persistent=true`, `Nice=10` and
idle I/O on Linux, and a launchd agent labelled `com.ashtonian.gitstead` (else
`com.ashtonian.gitstead.<name>`) with the same priority on macOS: the units
`install-agent` writes, under the same names, so gitstead treats them
as [another tool's](#a-schedule-another-tool-manages): `install-agent` and
`setup` leave them alone, and `gitstead doctor` reports them without checking
them; check them with `systemctl --user list-timers` or `launchctl list`.

`gitstead doctor` checks each recorded schedule: still installed, its binary
present, lingering on (systemd), and it runs its own checks again in the
schedule's environment -- recorded PATH and agent, nothing else -- so a `gh`
that isn't on the recorded PATH or a token that only your shell can read
shows up there instead of as silent failures in the log.
