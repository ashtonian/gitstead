# How gitstead works

This is the map for someone changing gitstead: what the parts are, how data
moves through them, what each lock protects, and what happens when something
fails. The [user guides](README.md) cover using it; [SPEC.md](../SPEC.md)
is the command-by-command reference and the record of each design detail.

- [Problem and constraints](#problem-and-constraints)
- [Components](#components)
- [Where things live](#where-things-live)
- [A sync run](#a-sync-run)
- [Config changes: plan and apply](#config-changes-plan-and-apply)
- [Backups](#backups)
- [Deleting without losing work](#deleting-without-losing-work)
- [Workspaces](#workspaces)
- [Offsite copies](#offsite-copies)
- [Concurrency and locks](#concurrency-and-locks)
- [Durability](#durability)
- [Failure modes](#failure-modes)
- [Decisions and trade-offs](#decisions-and-trade-offs)
- [Code map](#code-map)

## Problem and constraints

People who work across many repositories -- several forges, several accounts
on each, several machines, and now several coding agents at once -- end up
with clones scattered across the disk, the wrong identity in some of them,
uncommitted work nothing backs up, and agents' copies nobody cleans up
safely. gitstead keeps all of it in one layout and keeps it safe, under these
constraints:

- **Never lose work.** Backups never touch the working tree, the index,
  `index.lock`, branches or the stash. Nothing is deleted until what it holds
  that exists nowhere else has been archived, verified and synced to disk.
- **Run unattended.** The same binary runs from launchd, systemd or cron:
  no prompts (git, ssh and credential helpers are all told not to ask), a
  deadline on every external call, one failing repo or provider never stops
  the rest, and runs that overlap with each other or with you are safe.
- **Use git itself.** gitstead drives the `git` CLI, so linked worktrees,
  partial clones, bundles, credential helpers, `includeIf` and your own git
  and SSH config work as they do for you.
- **No daemon, no database.** One binary and two files you can read: the
  config (what you want) and the state (what gitstead did and found).
- **Declarative config.** Changing config changes nothing until a run brings
  disk in line with it; `plan` shows what that would do.

## Components

The packages under `internal/` form layers. A package imports its own layer or
a lower one, never a higher one:

```
main            main.go: the process -- streams, signals, clock, exit status
  |
CLI             cmd: flags, questions, output, --json; wire.go builds the services
  |
use cases       repos       inventory  mirror
                agents      claims  runs  fleet  requests  retirement
                both        converge  copies  archives  syncrun  view  jump
                machine     setup  health  schedules
  |
workspaces      workspace  agent  launch  activity  forge
  |
repositories    reconcile  discovery
  |
foundation      gitops  config  state  plan  hook  scheduler  oplog  logfile  notify
  |
leaves          pathutil  procutil  proclist  filelock  repourl  human
                shellutil  pathtemplate  ctxutil  gitenv
```

- **Repositories don't depend on workspaces.** `reconcile` and `discovery`
  work out which repos should be on disk, and where. `workspace` puts copies
  of those in front of agents. The lower two read the copies recorded in the
  state only to keep them right when a repo is renamed, moved or removed.
- **A use case is what a command does**, as a rule a method on a service whose
  constructor takes everything it uses. It returns what happened as a value,
  tells a small `Reporter` interface of its own what happens along the way, and
  never prints. What spans repos and workspaces lives here: `converge` plans
  and applies across both, and `syncrun` runs a sync from end to end.
- **The CLI adapts and changes nothing.** A command's `Run` opens a session
  (config, state, log and journal, loaded once), asks `wire.go` for the service
  it needs, calls it and prints the result. Outside `wire.go`, which opens the
  log and builds the services, `cmd` takes no lock, writes no state, config or
  file, and starts no process.

The tests in `internal/layers` read every package's source and fail on an import
that goes up a layer, on a print or a clock reading outside `main`, and on a
command that changes something itself. The [code map](#code-map) lists every
package, those only tests use (`layers`, `testenv`) included.

## Where things live

```
$XDG_CONFIG_HOME/gitstead/              (~/.config/gitstead)
  config.yaml                          what you want; setup edits it in place, keeping comments
  config.d/*.yaml                      fragments merged with it, one per context; never written
  accounts/<name>-<digest>.gitconfig   accounts gitconfig: each account's identity, key, signing
  accounts.gitconfig                   includeIf sections, included from your global git config

$XDG_DATA_HOME/gitstead/                (~/.local/share/gitstead)
  state.yaml                           what gitstead applied and found; machine-local
  state.yaml.lock                      held for each state write
  state.yaml.sync.lock                 held for a whole sync run: one at a time
  state.yaml.muxy-projects.lock        held while Muxy projects are synced after a command
  events.jsonl (+ .lock)               operation log: one JSON line per change (report, log)
  runs/<workspace>/<agent>.lease       held while an agent runs, or naming the run that
                                       claimed the replica for a subagent; held shared
                                       while profiles share the replica
  runs/<workspace>/<agent>/<profile>.lease
                                       held while that profile runs in a replica
                                       profiles share
  hooks/                               output of post_clone and post_create hooks
  patches/<copy-id>/<backup-id>/       patch backups: staged.patch, unstaged.patch,
                                       untracked.tar.gz, metadata.json
  archive/                             what was saved before deleting: bundles and their
                                       .json descriptions, whole archived clones, and
                                       unpushed/<copy-id>.bundle (remote_sync.unpushed: bundle)
  mirrors/<host>/<owner>/<name>.git    full mirrors of upstreams (mirror on)
  gitstead.log (+ .1, .lock)            the scheduled sync's output (launchd, cron); each
                                       sync moves it to .1 past 8 MiB

$XDG_CACHE_HOME/gitstead/               (~/.cache/gitstead)
  workspaces/<workspace>/              agents' shared caches (agent environment)
  locks/manifest-<digest>.lock         held while writing the shared manifest

in each working copy (repo clone or agent's copy)
  .git/gitstead-copy-id                 this working copy's ID, which namespaces its backups
  .git/gitstead.lock                    the repo lock (see below)
  refs/gitstead/backups/<copy-id>/<backup-id>            snapshot commits
  refs/gitstead/backup-submodules/<copy-id>/<backup-id>  which submodule backups go with it

on a remote, with remote_sync
  refs/gitstead/<machine>/<copy-id>/wip/<backup-id>      uncommitted work
  refs/gitstead/<machine>/<copy-id>/heads/<branch>       commits no remote has
  refs/heads/gitstead/wip/<machine>/<copy-id>            wip: branch only
```

Config is portable (the same file on every machine); state is not, since it
records this machine's paths. A shared manifest (`manifest:`) carries the
repos you add by hand from machine to machine.

## A sync run

`gitstead sync` is what the background schedule runs. Everything it does is
safe to repeat, and it holds the state lock only while recording.

```
gitstead sync
  |
  |-- take state.yaml.sync.lock; another sync holds it -> exit 0, nothing done
  |
  |-- discover            each discovery rule against its provider's API
  |                       (a failing rule is reported; the others still count)
  |
  |-- reconcile           desired repos (config + discovery) vs state vs disk
  |                       -> apply what reconcile.auto allows: clone, adopt, rename,
  |                          origin URL, managed git config, tags; moves wait for apply
  |
  |-- stale cleanup       repos no complete rule found any more: mark stale, then
  |                       past the grace period apply cleanup.policy
  |
  |-- each working copy, up to `concurrency` at once
  |     repos first, then agents' copies (refreshed from the repo clone just fetched)
  |
  |       backup --> fetch (or refresh) --> fast-forward --> offsite push --> upkeep --> status
  |       (own        (retries,             (sync.update,    (remote_sync)   (old temp packs,
  |        deadline)   timeout_per_repo)     clean only)                      git maintenance;
  |                                                                           not worktrees)
  |
  |-- record              every outcome in one state write
  |-- archive retention   archives past backup.archive_retention, but not a
  |                       whole-history one a kept thin bundle leans on
  |-- idle replicas       those made past a workspace's agents, idle for
  |                       shrink_after and with no unfinished work are retired
  |-- requests            where the workspace copies' pull and merge requests stand
  |-- mirrors             full mirrors due for an update
  `-- notify, oplog       a desktop notification on failures; one log line
```

A copy whose fetch finds git's own lock taken is skipped, not failed, and
retried next run; so is a copy upkeep finds git or another gitstead command
busy in. The exit code is 0, 3 when some operations failed, and 75
when nothing could run because another command held what it needed.

## Config changes: plan and apply

Config is declarative. `internal/converge` computes what it takes to bring disk
and state in line with it, repos through `internal/reconcile` and workspaces
through `internal/workspace`. `gitstead plan` prints that, `apply` runs it, and
`sync` runs what `reconcile.auto` allows of the repos' part, by default what
moves and deletes nothing. What a plan is and how it is applied is
`internal/plan`, which knows neither repos nor workspaces.

```
config.yaml --+
discovery ----+--> Everything --> Plan { Actions, Drift, Blocked }
state.yaml ---+       ^
disk ---------+       observe each path (outside any lock): exists? repo? which?

Plan.Apply
  targets at once, up to `concurrency` doing disk work; one target's actions in order,
  stopping at its first failure; workspace actions after, one at a time
    each action:
      Run     disk work (a clone, a rename, a copy), taking the repo lock when needed
      Record  its change to state, under the state lock; changes recorded while
              one write runs share the next (state.GroupCommit)
      After   follow-ups that need the record first (reconnect copies, run hooks)
```

An action is **disruptive** if it moves or deletes a directory a shell or
editor may have open; only `apply` runs those, and only after showing them.
`Blocked` lists what can't be planned (a path held by something else, a
partial clone a copy can't be made from), and `Drift` what differs on disk
from what gitstead set (reported, or overwritten with `reconcile.drift`).

## Backups

```
working copy                        temporary index (never the repo's own)
  HEAD ------------------------+
  index ----> read-tree -------+--> commit "index"
  tracked files --> add -u ----+--> commit "worktree" (the snapshot)   parents: HEAD, index,
  untracked (within limits) ---+--> commit "untracked"                 untracked: git stash's
                                                                        layout
snapshot --+--> refs/gitstead/backups/<copy-id>/<id>        (backup.strategy stash-ref)
           +--> patches/<copy-id>/<id>/ patches + tarball   (patch; both by default)
```

- The same state always gives the same commit, so an unchanged copy isn't
  saved again.
- Retention prunes only the kinds of backup the current run added to, after
  it succeeded, so a failed run never pushes out the last good backup.
- Each checked-out submodule is backed up as a working copy of its own, and
  its parent's backup records which of its backups goes with it; a
  submodule's backups live as long as a retained parent backup names them.
- `restore` applies a backup with `git stash apply --index` at the commit it
  was taken on (`--apply`), or into a fresh clone (`--into`), never
  overwriting an untracked file.

## Deleting without losing work

Every path that deletes a working copy -- `remove --delete`, stale cleanup,
`ws retire`, `ws prune`, removals in `apply` -- goes through the same steps:

```
take the repo lock, exclusive  --> wait up to lock_timeout, else keep it (exit 75)
re-read state                  --> a copy made from it meanwhile, or it moved? keep it
check the folder               --> is, or holds, a configured folder, or holds another
                                   repo or copy on record? keep it
check git is idle              --> index.lock, a ref lock, gc, rebase/merge under way? keep it
check nothing works in it      --> a process with its working directory there? keep it
inspect unique work            --> uncommitted, untracked, stash, unpushed refs,
                                   submodules', LFS objects
choose ignored files to keep   --> those ignored_files names, up to keep_max_mb, that
                                   its source hasn't alike; the rest go with the folder
  nothing unique, none to keep --> delete
  otherwise                    --> bundle the work, then verify the bundle; copy the
                                   ignored files; write its .json description; sync it
                                   all to disk; then delete
record the archive             --> catalog in state; `archives ls` also finds any on disk
                                   that a run interrupted before recording
```

The folder check is `pathutil.Guard`, made from the configured folders
(`base_dir`, the workspace roots, the archive, backup, mirror, cache and state
folders) and every folder state records, as state is when the deletion
starts. It runs before anything is archived, and again as the folder is
deleted. Deletions without one -- a staging folder, an archive's own files --
keep the rules that need no configuration: never `/`, the home folder, or a
path of fewer than three components.

A **complete** bundle holds the repo's whole history and restores from
itself alone. A workspace copy's bundle is **thin**: only what the default
branch of the repo it was made from lacks, checked against that repo, falling
back to complete when the repo records no default branch or shares none of it.
A repo that thin bundles lean on -- on record
or found on disk -- is bundled whole when it is deleted, so they stay
restorable. `remove --archive` and `cleanup.policy: archive` move the whole
clone into the archive instead.

Archives are kept for `backup.archive_retention` (180 days), then pruned by
`sync` or `archives prune`. The same rule decides what a thin bundle leans on
for both sides (`ArchiveMeta.LeansOn`): deleting a repo bundles it whole when
one does, and pruning keeps a whole-history archive while one does that
stays.

## Workspaces

```
workspace "app"                     declared in config, or made from flags
 |
 |-- replica agent-1  (its own folder; its own ports, env and lease)
 |     |-- copy of repo A  worktree | clone | reference-clone, on agents/app/agent-1
 |     `-- copy of repo B
 |-- replica agent-2
 |     `-- ...
 `-- shared isolation: every agent in one folder

copies are made from the repo's tracked clone -- nothing is downloaded twice --
holding the repo lock shared until the copy is recorded, so the repo can't be
deleted or moved meanwhile
```

An agent's **lease** (`runs/<workspace>/<agent>.lease`, an flock) is held
while it runs; nothing removes its copies while it is held. `ws run` takes
it and the agent inherits it, so it outlives a `ws run` that is killed for
as long as the agent, or anything the agent started, does; a run that ends
in order unlocks it outright. Separately from the lease, no folder is
deleted while a process has its working directory there
(`gitops.CheckUnoccupied`). Where profiles
share replicas (`runs_per_replica: one_per_profile`), each profile's run holds
its own lease (`runs/<workspace>/<agent>/<profile>.lease`) and a *shared*
flock on the replica's, so runs of different profiles go side by side, the
same profile is refused, and whatever needs the replica whole -- a run of one
per replica, a retire, a claim, which take the replica's lease exclusively --
waits for them all, with no lock of its own to coordinate them. A replica
**claimed** for a subagent has no process of its own to hold an flock: its
lease file records the run that claimed it (agent, pid, start time), and
reads as held while that run holds its own lease with that pid and start
time. So a claim ends exactly when its run does, a later run of the same
agent doesn't revive it, and a claim never names another claim, so reading
one never chains. A lease file is unlinked only under its lock, and a locker
checks it locked the file still at the path, so no lease is ever held on a
file no one else can see. A run started without an agent, or a claim, takes the
first free replica that is vacant -- no unique work, and no commit only its
agent branch has, which starting it afresh would orphan, other than commits
whose work its base already has (`gitops.Landed`), which are archived before
they are dropped -- else the next name
up to `max_agents` (`workspace.Pick`); it takes each lease before checking the
replica again, so concurrent claims never share one, and a new replica's
copies are made by the ordinary plan, scoped to that agent (`Scope.Grow`).
A pass looks at each replica once, all their copies at once, `concurrency`
at a time (`look.go`), and its refusal carries what it found, so the refetch
of replicas only commits hold, the pass after it and the refusal's message
ask git nothing again.
With neither, a claim **reclaims** the replica holding work that has been
idle longest past `reclaim_after` (`Spec.InspectHeld` dates it from state and
its copies' reflogs, commits and changed files; `workspace.Reclaimable`
chooses): it retires it under the claim's lease and makes it again, started
afresh (`internal/claims/reclaim.go`). On a terminal, `ws run` refused so asks
whether to reclaim a held replica now or raise `max_agents` where config sets
it (`internal/claims/room.go`, `config.RaiseMaxAgents`). **Retiring** an
agent marks it retiring, archives each copy's unique work, removes the copies
and records tombstones; an interrupted retire is left for `ws retire` to
finish. `fleet` opens several workspaces' agents side by side through a
launcher: tmux, iTerm, Muxy, or any `gitstead-launch-<name>` on PATH, which
gets the plan as JSON on stdin.

With `launchers.muxy.sync_projects`, every workspace on the machine also has a
Muxy project, fleet or not. Commands don't each remember this: `main` calls
`SyncMuxyProjects` after every command, which compares state's workspaces with
the projects recorded (`muxy_projects`). It calls muxy only when they differ,
or after a command that syncs (`sync`, `bootstrap`), so a new kind of command that changes workspaces is covered
without touching it. A project with live terminals is never removed: it stays
pending until a later sync finds them gone.

## Offsite copies

With `remote_sync`, each working copy -- and each of its checked-out
submodules, as a copy of its own -- pushes to hidden refs it alone owns
(`refs/gitstead/<machine>/<copy-id>/...`): its latest backup as a WIP ref, and
each branch's commits no remote has. One `git push` per copy carries every
change; deletions are checked against the remote first; the record of what
was pushed (in state) means the next run sends only what changed and deletes
only refs it made. No branch is ever pushed, so CI never runs and no one's
branch moves. Restoring needs only the remote (`remote-sync --list` prints
how).

## Concurrency and locks

Several gitstead processes run at once routinely: a scheduled sync, commands
you type, agents' hooks. Every lock is an `flock`, released by the kernel if
its holder dies.

| Lock | File | Held | Protects |
| --- | --- | --- | --- |
| State write | `state.yaml.lock` | for one load-modify-save, up to `lock_timeout` to get it | `state.yaml`: every change re-reads it under the lock, so runs never overwrite each other |
| Sync run | `state.yaml.sync.lock` | a whole `sync` | one sync at a time; another just skips |
| Muxy projects | `state.yaml.muxy-projects.lock` | while a command's Muxy projects are synced; up to `lock_timeout` to get it | one sync of Muxy projects at a time, each from the state the last left |
| Repo | `.git/gitstead.lock` | shared while a copy is made from the repo, until recorded; exclusive while it is deleted, archived or moved | a repo is never deleted or moved from under a copy being made of it |
| Agent lease | `runs/<ws>/<agent>.lease` | while the agent runs, the agent inheriting it from `ws run`; shared while profiles' runs share the replica; for a subagent's claim, no lock, only the claiming run's identity, held while that run's own lease is | its copies aren't removed, and no other run or claim takes the replica, while it works |
| Profile lease | `runs/<ws>/<agent>/<profile>.lease` | while that profile runs in a replica profiles share | the same profile never runs twice in one replica |
| Manifest | `locks/manifest-<digest>.lock` | one manifest write; up to 30s to get it | the shared manifest, written by several machines' runs |
| Operation log | `events.jsonl.lock` | one append or trim; up to 10s to get it, then the event is dropped | no line lost to a concurrent trim |
| Plain-text log | `<log>.lock` (`gitstead.log`, `log.file`) | one rotation | a rotation that sized the log before another rotated it can't move the new, small log over the older generation |
| git's own | `index.lock`, ref locks | never taken by gitstead | checked before deleting (CheckIdle); backups don't need them |

Waiting: the state, Muxy projects, manifest and operation-log locks are taken
through `internal/filelock`. An interrupt ends its waits a second later at
most, rather than at once: a command that has cloned, archived or deleted
something still records it unless another run keeps the lock.

Ordering: the repo lock is always taken before the state lock, never while
holding it, so the two can't deadlock. Slow work -- clones, fetches,
backups, archives, prompts -- happens outside the state lock; only the
recording happens inside, and `state.GroupCommit` folds records that arrive
during one write into the next.

## Durability

- Files that matter -- state, config edits, archive descriptions, the
  manifest -- are replaced atomically: written to a temporary file beside
  them, synced, renamed over, and the directory synced
  (`pathutil.WriteFileAtomic`).
- An archive -- bundle, description, LFS objects, or a whole clone copied
  across filesystems -- is synced to disk (`pathutil.SyncTree`) before its
  source is deleted, and directories made for it are synced into their
  parents (`pathutil.MkdirAll`).
- A move that renamed but couldn't sync afterwards still counts as moved
  (`pathutil.MovedError`): the tree is where it was moved to, and that is what
  gets recorded.
- Clones, mirrors and restored archives are built beside their destination
  and renamed into place, so no process sees a half-made repository; they are
  left to git's own syncing, since each can be made again from its source.

## Failure modes

| What fails | What gitstead does | What you do |
| --- | --- | --- |
| A provider is down or a token is bad | That rule fails; the others run; stale detection is skipped for everything, so nothing is marked stale on partial data | `gitstead doctor`; fix the token (`token_command`, `gh auth login`) |
| The network is flaky | API calls retry on rate limits and 5xx with back-off; fetches retry `sync.retries` times; every call has a deadline | Nothing; the next run catches up |
| git holds a lock in a repo (an agent mid-commit) | The fetch is skipped and retried next run; the backup still runs (temporary index) | Nothing |
| Another command holds a repo or the state | Waits up to `lock_timeout`, then keeps the target and exits 75 | Run it again later |
| A run is killed mid-delete | The archive is already on disk and synced; `archives ls` and `doctor` find one that wasn't recorded | `gitstead archives ls` |
| A run is killed mid-retire | The agent stays marked retiring; `ensure` and `apply` leave it alone | `gitstead ws retire <ws> <agent>` |
| A clone fails partway | Nothing appears at the destination; the staging directory is swept next time | Nothing; the next run retries |
| The disk is full, or a sync fails | Nothing is deleted before its archive is synced; a failed backup keeps the previous ones | Free space; rerun |
| No Muxy server runs, or a muxy command fails (`sync_projects`) | Nothing is started or removed; the command succeeds; a note on stderr and a log entry; a failed delete stays pending | Nothing; the next command, or sync, catches up |
| A workspace's drive isn't mounted (`sync_projects`) | Its Muxy project is held as it is, neither replaced nor removed | Nothing |
| The schedule has no login session | Tokens must come from a store (`token_command`, gh's stored login), not your shell's environment; setup and `install-agent` warn | `gitstead doctor` in the schedule's environment |

## Decisions and trade-offs

The ones that shape the code most:

- **The git CLI, not go-git.** go-git trails git on linked worktrees,
  partial clones, bundles, credential helpers and `includeIf`, and the CLI
  honours your own git and SSH config. The cost is process spawning and
  parsing git's output; every call goes through `gitops` with no prompts and
  a deadline.
- **A YAML state file under an flock, not a database.** Readable, diffable,
  and fast enough at thousands of repos when the lock is held only to record.
  One locked update -- re-read, change, write -- costs about 6 ms at 100
  repos, 60 ms at 1,000 and 390 ms at 5,000, all of it YAML
  (`BenchmarkUpdate` in `internal/state`). What made that matter was the
  number of writes, not the format: the group commit saves the records of
  every change that finishes during one write in the next, so 1,000
  state-only changes take 2 writes and about 50 ms, not 1,000 writes and a
  minute (`BenchmarkApply_Records` in `internal/reconcile`). The cost is
  that every change re-reads the file.
- **Snapshots through a temporary index, not `git stash`.** `git stash
  create` touches the index and fails while `index.lock` is held, which is
  exactly when an agent is working. The cost is building trees by hand.
- **Reconcile, not imperative commands.** Config says what should be; state
  says what gitstead did; each run derives the difference. The cost is a
  planner that must observe disk carefully and record each step as it goes.
- **Hidden refs for offsite copies.** Nothing shows in branch lists or
  triggers CI, and each copy owns its namespace, so force-pushes stay inside
  it. The cost is that anyone who can read the remote can fetch them.
- **Worktrees by default for agents.** Cheap and instant from the repo's
  clone; clones and reference clones are there for tools that need a
  separate `.git`.
- **No daemon.** The host's scheduler runs `gitstead sync`; there is nothing
  to keep alive, and a run that can't finish just waits for the next one.

## Code map

| Package | Owns |
| --- | --- |
| `main.go` | The process: its streams, signals, clock and environment, handed to the command that runs, and the exit status. |
| `internal/cmd` | The CLI: flags, questions, output and `--json`. A command opens its session, calls a use case and prints what it returns; `wire.go` loads the session and builds every service. |
| `internal/config` | Loading (on [`github.com/ashtonian/pkg/config`](https://github.com/ashtonian/pkg/tree/main/config)), config fragments in `config.d` (`fragments.go`: finding and checking each file; `merge.go`: the merge rules, machine aliases included), defaults, validation, per-repo overrides, per-machine sections (`machines.go`), SSH key and protocol resolution, and editing the config file in place (`edit.go`), refusing what a fragment sets. |
| `internal/discovery` | Provider clients (GitHub, GitLab, Gitea/Forgejo), rule filtering, stale detection and cleanup. |
| `internal/forge` | The pull and merge requests workspaces publish: opening, reading and merging them through `gh`, `glab` and the Gitea/Forgejo API, and what keeps one from being merged. |
| `internal/claims` | Giving a run or a subagent a replica of its own: picking a free one, making a new one, reclaiming one idle long enough; ending claims and retiring the replicas made for them. |
| `internal/converge` | Bringing everything in line with config: planning repos and workspaces together, applying a plan and recording each change in the operation log; creating workspaces, declared, undeclared or adopted, and running their hooks again. |
| `internal/archives` | What is saved before a clone or a copy is taken away: the catalog, restoring, deleting and pruning archives, and taking a tracked repo's clone away with its unique work archived first. |
| `internal/copies` | What a run does to one working copy, a tracked repo's clone or a workspace copy: back up, fetch, fast-forward, take offsite, maintain, record; listing and restoring backups; commit, pull, push and exec across a workspace's copies. |
| `internal/fleet` | Opening the agents of several workspaces with a launcher, reaching a fleet's gitstead on another host, and keeping Muxy's projects in step with the workspaces. |
| `internal/inventory` | The repos tracked: cloning, adopting, importing and selecting them, bringing them in line with config and cleaning up what discovery no longer finds, untracking them, running a command or their hooks in each, and git config files for the accounts they belong to. |
| `internal/mirror` | Making and updating the full mirrors of repos' upstreams (`mirror:`). |
| `internal/requests` | The pull and merge requests of workspace copies: publishing branches, opening, reading and merging requests as the account of the provider each repo comes from. |
| `internal/retirement` | Taking agents' copies away without losing work: retiring agents, pruning copies that are finished with, removing and forgetting workspaces. |
| `internal/runs` | An agent's run in its replica: its environment, lease and record, the test signature before it, watching whether it waits for you, its status probe, and ending it. |
| `internal/health` | `gitstead doctor`'s checks, whether the background sync has stopped, and which repos and copies keep failing. |
| `internal/syncrun` | A sync from end to end: the order of its steps, what one's failure means for the next, the sums and failures it ends with, and the notifications it sends. |
| `internal/schedules` | This machine's background syncs: installing, moving, removing and recording them, telling them from another tool's, and rotating their logs. |
| `internal/reconcile` | Desired vs recorded vs on-disk for tracked repos, and the actions that close the gap. |
| `internal/plan` | The plan engine: a plan's actions, drift and blocked changes, and applying them, several repos at once, then serial ones. |
| `internal/state` | The state file: schema, migrations, locking, atomic writes, and `GroupCommit`, which saves concurrent changes in one write. |
| `internal/filelock` | Waiting for the locks on gitstead's own files (on [`github.com/ashtonian/pkg/state`](https://github.com/ashtonian/pkg/tree/main/state)): how long, what an interrupt does, and the error for a lock another run holds. |
| `internal/gitops` | Everything that runs git: clone, fetch, status, snapshots, backups, restore, archives, upkeep (`maintain.go`), copy IDs, worktrees, and telling work merged by squash or rebase from work that isn't (`landed.go`). |
| `internal/workspace` | Workspaces: resolving config into replicas and copies, planning their changes, making, moving and removing copies, health and what a copy is compared with (which `ws pull` brings it up to). |
| `internal/hook` | Running `post_clone` and `post_create` hooks: environment, timeouts, logs. |
| `internal/agent` | Running agents: profile commands, the lease that marks an agent running, subagents' claims, and `ws run` itself. |
| `internal/launch` | Fleets' terminals: the launch plan, and the tmux, iTerm, Muxy and plugin launchers; Muxy projects kept in step with workspaces (`sync_projects`). |
| `internal/activity` | Reading agents' terminal activity (tmux panes, Muxy), and watching a pane for an agent waiting. |
| `internal/view` | `gitstead top` and `gitstead status --live`: collecting every repo and copy's state and terminal activity, and laying `top` out. |
| `internal/jump` | Matching a short query to a repo, workspace, agent or copy, for `cd`, `path` and `open`, and opening it in an editor or its page in a browser. |
| `internal/setup` | `gitstead setup`'s logic: detecting what the machine has, proposing answers, looking up what an account's tracks find, rendering the answers into config, checking and writing it, and the shell's startup-file line. |
| `internal/repourl` | Parsing remote URLs into host/owner/name keys. |
| `internal/human` | Writing values as people read them: ages, sizes, paths, and the one line of a message that matters. |
| `internal/pathtemplate`, `internal/pathutil`, `internal/shellutil`, `internal/ctxutil`, `internal/procutil` | Path templates; deletion guards, renames that never replace, moves across filesystems and durable writes; shell quoting; optional deadlines; commands that never prompt and die with their context. |
| `internal/proclist` | Which processes work in a folder or hold a file open, from `/proc` on Linux and `lsof` on macOS: what keeps a folder from being deleted under them, and what still holds a lease whose run is gone. |
| `internal/gitenv` | Dropping the variables that tie git to the caller's repository (`GIT_DIR` and the rest), before anything is started. |
| `internal/scheduler` | launchd, systemd and cron installation. |
| `internal/oplog`, `internal/logfile`, `internal/notify` | The operation log; rotating the plain-text logs, `log.file` and the scheduled sync's output, past their bound; desktop notifications. |
| `internal/layers` | Which package may import which, and what the CLI may do itself: the rules, and the tests that hold them over every package's source. |
| `internal/testenv` | Isolating each package's tests from the machine: home, XDG directories, git config, the repository a git hook names, temporary directories. |
| `e2e/` | End-to-end tests, a module of their own: the built binary against local remotes and a Forgejo container. |
| `examples/` | Complete configs for common setups, and a config directory with fragments (`examples/fragments`), each loaded by the tests, and [what each one produces](../examples/README.md). |
| `docs/` | [User guides](README.md); [ARCHITECTURE.md](ARCHITECTURE.md), how the parts fit and why; [RELEASING.md](RELEASING.md), cutting a release. |
| `nix/home-manager.nix`, `flake.nix` | The home-manager module: package, config and schedules as systemd timers or launchd agents. |

See [CONTRIBUTING.md](../CONTRIBUTING.md) for the full workflow and
[SECURITY.md](../SECURITY.md) for the security model and how to report issues.
