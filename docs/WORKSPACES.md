# Workspaces

[Documentation](README.md) · [Quick start](../README.md#quick-start)

- [Running agents](#running-agents)
- [Claiming replicas: runs and subagents](#claiming-replicas-runs-and-subagents)
- [Several profiles in one replica](#several-profiles-in-one-replica)
- [Agent environment: ports, env and shared caches](#agent-environment-ports-env-and-shared-caches)
- [When an agent is waiting for you](#when-an-agent-is-waiting-for-you)
- [Publishing and retiring](#publishing-and-retiring)

A *workspace* is a repo, or several related ones, worked on by several agents
at once. Each agent gets a *replica*: its own folder holding a *copy* of each of
the workspace's repos, on a branch of its own. Workspaces are independent of
each other; open several side by side when you work on unrelated repos at the
same time.

```yaml
agents:
  - name: claude
    command: claude
    resume: "claude --continue"

workspace_defaults:
  root: ~/workspaces
  agents: 4

workspaces:
  - name: app                       # ~/workspaces/app/agent-1 .. agent-4
    repos: [github.com/me/app]
  - name: platform                  # ~/workspaces/platform/agent-N/{api,web}
    repos: [github.com/me/api, github.com/me/web]
    agents: 2
  - name: notes                     # every agent works in ~/notes
    path: ~/notes
```

`gitstead apply` (or `gitstead ws ensure`) makes them. A workspace's repos are
tracked repo keys, globs over them, a named `set:`, local paths or URLs; a
local repo or URL gitstead doesn't track yet is adopted where it is, or cloned
where config puts repos, first. Every copy is made from the repo's tracked
clone, its *source*, so nothing is downloaded twice:

| `isolation` | Each copy is | Disk | Notes |
| --- | --- | --- | --- |
| `worktree` (default) | a linked worktree of the source | the checkout only | Shares the source's objects, branches and fetches. Works with partial and shallow sources. |
| `clone` | a clone with objects of its own | hardlinked from the source (copied across filesystems) | Independent history; refreshed from the source without the network. |
| `reference-clone` | a clone borrowing the source's objects | the checkout and its own new objects | gitstead sets `gc.pruneExpire=never` in the source so `git gc` there can't prune objects a copy uses; `doctor` checks it. |
| `shared` | none: every agent works in one folder | — | The workspace's `path`, or its one repo's clone. |

A clone's `origin` is the repo's upstream, and a `gitstead` remote points at the
source (its branches show as `gitstead/<branch>`). `gitstead sync` fetches each
repo once and then brings its clones' view of origin up to date from the
source, without the network; `ws fetch` does the same for one workspace. A
source made with a partial clone filter (`clone.filter`) can only have
worktrees: a clone can't fetch the objects it lacks through it.

Each new copy gets the branch `agents/<workspace>/<agent>` (`branch:`), made at
the upstream's default branch (`base_ref:` to change it). A branch the remote
already has is checked out tracking it, so a copy made again resumes where its
agent left off. Existing copies keep their branch when the template changes.

Create one from the command line without editing config:

```bash
gitstead ws create app --repo github.com/me/app --agents 4
gitstead ws create review --set backend                 # every repo in a set, one agent
gitstead ws create spike --repo ~/code/spike --agents 2 --isolation clone
gitstead ws create app --repo github.com/me/app --agents 4 --save   # write it to config
gitstead ws open app --agent claude                     # tmux session, a pane per agent
```

## Running agents

`gitstead ws run <workspace> <agent>` runs an agent in its replica, in the
current terminal; every pane `ws open` makes runs it. Without the agent it
claims a replica (see [Claiming replicas](#claiming-replicas-runs-and-subagents));
without either it works out both from the folder it is in. It checks the agent's
copies, then types the agent profile's command into an interactive shell there
(`$SHELL -i -c`), so shell functions such as a wrapper around `claude` work, with
the profile's `env` and then the agent's environment set (see below). When the
profile ran in the replica before, its `resume` command
is typed instead (`--fresh` to start over). When the agent exits, its exit
status is recorded and a shell is left in the replica (`--no-shell` to exit
too).

While it runs, the agent holds a *lease*: a lock on
`<state dir>/runs/<workspace>/<agent>.lease` that `ws run` takes and hands to
the agent it starts, and releases when the agent exits. If `ws run` itself is
killed -- its terminal's process ended, the machine short of memory -- the
lease stays with the agent, and with whatever the agent started that is still
running, until the last of them exits: a replica is never free while its
agent still works in it. A second `ws run` of the same agent is refused --
of the same profile, where profiles share replicas (see
[below](#several-profiles-in-one-replica)) -- and no command removes a copy
whose agent holds its lease, or that is claimed for a subagent (`ws rm
--delete`, `ws prune`, `remove-copy` on apply). `gitstead ws stop <workspace>
[agent]` ends runs the way closing their terminal would -- SIGHUP to the agent
and its shell -- waiting up to `--timeout` (30s); `--kill` then kills what is
left. `--profile` ends only that profile's runs. When a run's own process is
gone and what it started still holds the replica, `ws stop` signals nothing:
it fails, naming those processes, and the replica is free once they have
ended.

Nor is a copy removed while any process is working in it, lease or not: a
shell left open in a replica, a server an agent started and left behind. The
copy is kept and the processes are named (`a process is working in it: zsh
(pid 4127)`); once they have exited or changed folder, the same command
removes it. The command asking, and the shells it was started from, don't
count, so `ws retire` typed inside a replica still retires it. A claim that
would reclaim an idle replica leaves one a process is working in, says so,
and takes the next.

`ws status` shows each agent's state: `ready` (copies made, never run),
`running` (and since when it has been waiting for you, if it is), `claimed`
(for a subagent of which agent, since when, and its label), `stopping`,
`stopped` (with its last exit status), `missing` (a copy gone from disk) or
`retiring` (a retire that didn't finish) -- a row for each profile running in
it -- then the pull requests its copies opened and the agents recently
retired. Under `--json` each copy carries its agent's `runs`: the latest run
of each profile, each `running` or not, with its status probe's
`agent_status`. A run whose own process is gone while the agent it started
still holds the replica is shown as that (`run_gone` under `--json`);
`ws stop` names what holds it.

Each copy's row notes what is unusual about it, and the last line counts the
copies that need someone: one missing, holding a git lock, in the middle of a
rebase, merge or cherry-pick, or that can't be read or compared. A copy on
another branch than its agent's, or behind what it is compared with, is noted
and not counted: that is what work in a copy looks like, and `ws pull` brings
it up to date when you want it to be. Under `--json` the first are a copy's
`issues` and the second its `notes`, in `ws overview` and `top` too.
`ws check` asks the stricter question, whether every copy is as it was set up
and up to date, and fails on either.

With `--idle`, `ws status` also says what the replica of each agent no run
or claim is in is to a claim: `free`, or holding work, with when it last
showed work and when a claim that finds none free may reclaim it (after
`reclaim_after`) -- or why none will: a linked worktree depends on it, how
long it has been idle can't be told, or `reclaim_after` is 0. It reads those
replicas as a claim does, their files and their history, which takes several
times as long as the rest of `ws status`; without it, `ws status` says how
many agents are idle and names the option. Under `--json` what it finds is
each copy's `replica`: `free`, `holds`, `last_active`, `reclaimable_at`,
`kept` and `retiring`.

`ws ls` lists each workspace's isolation, its agents as `N of MAX` (those it
has, of the most it may have: `max_agents`), how many are in use (`R running,
C claimed`), its copies, status and folder. `--json` carries `max_agents`,
`running` and `claimed`.

`ws status`, `ws overview`, `status --live` and `top` read each copy with one
`git status`, several copies at once: `concurrency` of them, and no more than
a third of the machine's CPUs, since git spreads a large tree's file checks
over threads of its own and more only contend. They read through git's
untracked cache and file system monitor where you have turned those on
(`core.untrackedCache`, `core.fsmonitor`) and update neither, so a large copy
your own `git status` has visited is read several times faster than one it
hasn't.

## Claiming replicas: runs and subagents

Agents started whenever they are needed -- a terminal opened in the
workspace's folder, a subagent an agent hands work to -- each need a replica
no other agent is in. A workspace hands each one its own, growing past its
`agents` up to `max_agents`:

```yaml
workspace_defaults:
  agents: 2          # agent-1 and agent-2 always exist
  max_agents: 8      # agent-3 .. agent-8 are made when every other one is busy
  reclaim_after: 72h # past that, a replica holding work idle this long is reclaimed
  shrink_after: 72h  # and a vacant one made past agents, idle this long, is retired
```

`gitstead ws run` without an agent *claims* one: in the workspace's own
folder, or with only the workspace named. It takes the first replica, in name
order (`agent-9` before `agent-10`, whichever was made first), that no run or
claim holds and that is *vacant* -- nothing changed,
untracked, stashed or unpushed, and no commit only its agent branch has,
whatever the isolation -- and starts it afresh: fetched, back on the agent's
branch at its base with no upstream, as a new copy starts, its last pull
request forgotten, running the profile's `command` rather than `resume`. With
none free it makes the next one, up to `max_agents`, and starts that afresh
too. Past that it fetches the replicas only commits hold, for up to 30 seconds,
in case theirs have landed since, and looks at those again; what holds the
others no fetch changes. It looks at each replica once a pass, every copy of
every replica at once, `concurrency` at a time. Each replica's lease is taken
before it is checked again, so runs started at once never share one.

### Reclaiming idle replicas

A replica its agent left holding work -- uncommitted changes, a stash, a
branch no remote has -- is never handed to another agent as it is. Left
alone, such replicas would fill every seat `max_agents` allows. So when a
claim finds nothing free, it *reclaims* the one that has gone longest without
any work in it, once that is `reclaim_after` (72h by default):

- **What counts as idle.** The time since the last sign of work in the
  replica: a run of it starting, ending or waiting; a copy published; a
  commit, checkout, reset, stash or other move of its HEAD or its own
  branches; an edit to a file `git status` reports. Any of these starts the
  time over, and a replica with a run or claim in it is never reclaimed.
  gitstead's own upkeep counts for nothing: `sync` and claims only fetch.
- **What happens to the work.** The replica is retired as `ws retire` retires
  it, each copy's unique work -- commits, stashes, changed and untracked
  files -- archived and catalogued, then made again and started afresh at its
  base. The claim says which replica it reclaimed, how long it had been idle,
  and for each archive the command that brings the work back:
  `gitstead archives restore <id> --to <dir>`. It says so where it ran, which
  is usually an agent's screen, and with `notify.enabled` in a desktop
  notification too (`notify.on_reclaim`, on by default).
- **What it leaves alone.** A replica being retired, one whose copies can't be
  read, and one with a linked worktree retiring it would remove -- any of a
  clone of its own, or under worktree isolation one made inside its folder.

With nothing to reclaim, the claim refuses, naming each replica holding work
with how long ago it was last active and what holds it, and the ways out:
`gitstead ws run <workspace> <agent>` resumes one, `gitstead ws retire
<workspace> <agent>` archives its work and frees the seat. `reclaim_after: 0`
never reclaims.

On a terminal -- stdin and stderr both, as when you start an agent yourself --
`ws run` asks instead of refusing, offering:

- **Reclaim a held replica now**, longest idle first, each with how long ago
  it was last active and what it holds. It is reclaimed as above, its work
  archived where `gitstead archives restore` brings it back, however recently
  it was active -- unless it showed work after it was listed, when `ws run`
  asks again. A replica being retired, one whose copies can't be read and one
  with a linked worktree are named under the question, not offered.
- **Raise `max_agents` by one** and start a new replica. The setting is written
  where it comes from for this workspace on this machine, in the config file:
  the machine section's entry for the workspace, the workspace's own entry,
  the machine section's `workspace_defaults` or `workspace_defaults`, the
  first that sets it -- or the workspace's own entry, when that one is below
  its `agents`. `workspace_defaults.max_agents` is every workspace's that
  doesn't set its own, which the choice says. One a fragment sets is its
  owner's to change, so it isn't offered, nor past 64, nor for a workspace not
  created from config.
- **Quit**, which refuses as above.

A subagent's claim (`ws claim`, the worktree hooks), a run without a terminal
and `--json` refuse as above, never asking.

Commits are pushed once a branch on `origin` has them. So are those a clone
started with, pushed to or fetched from the repo it was made from, while a
branch there has them. One that repo fetched from the clone isn't, until the
clone fetches it back: it can have come without its LFS objects. A branch on any other remote, such as a fork an agent added,
doesn't count: gitstead doesn't follow when it is deleted there. Nor do
the branches of a tracked clone that `ws adopt` made a copy itself: deleting it
would delete them. What is already on `base_ref` isn't an agent's work,
whichever remote that is on.

Commits whose work has *landed* don't hold a replica, though they aren't
pushed: a pull request merged by squash or rebase puts the work on the default
branch (or `base_ref`) as new commits, and deleting its branch leaves the
agent's originals unpushed. gitstead tells by merging: the work has landed
when some commit on the base already has every change the branch makes. Such
a replica is claimed when no untouched one is free, before another is made.
Its old commits are [archived](ARCHIVES.md) first, as a removed clone's are;
a removed worktree leaves them on its branch, in the repo.

Every local branch and tag of a clone with commits of its own is asked about by
itself. Commits under a tag of the repo it was made from aren't its own, unless
git prunes that repo's tags (`fetch.pruneTags`, or a fetch refspec into
`refs/tags`): a fetch can then delete them, so every copy of a repo with a
release on no branch is held. A tag or branch left on an experiment that was
taken out before the merge still holds the replica, and so does a backup of
lines that changed again: delete the ones you don't need. A branch merged only
in part, or with conflicts resolved on the way or by a merge driver, still
counts as unfinished too. Telling needs git 2.39 or later. For a clean copy level with its
upstream, or of a replica made past `agents`, `ws prune --dry-run` says what
work keeps it.

A replica holding work that no one runs in is never handed on: it
is its agent's to resume by name (`ws run <workspace> <agent>`), publish or
retire. A worktree's branch outlives the worktree, so a replica made again
under a name whose branch still holds commits only it has is kept, holding
them for its agent to find, and the claim moves on to the next name. So is a
replica whose commits were on a branch that the claim's fetch finds deleted
from `origin`, unless they landed. `ws release` and `ws prune` fetch before
they decide too, and keep what they can't fetch.

A claim passes over a free replica that has something wrong with it, says
what, and takes the next. Put right what it names: delete a lock a crashed git
command left (`index.lock`) once no git command is running there, or finish or
abort a rebase. When the repo itself can't be fetched, or submodules its base
records can't be checked out, the claim fails instead of trying the others.

A run's lease covers what runs under it. A shell or an agent working in a
replica outside `ws run` -- the shell a run leaves behind included -- holds
none, so once the replica is vacant a claim may start it afresh under it.
Its folder is never deleted from under it, though (see
[Running agents](#running-agents)).

A running agent claims a replica for a subagent with `gitstead ws claim`. It
finds the agent from the environment `ws run` sets, else from the replica it
runs in (`--for <workspace>/<agent>` names one), and prints the claimed
replica's counterpart of where it was: in a workspace of several repos, the
same repo's copy. The claim lasts as long as the run that took it: the lease
file records that run, so the claim ends when the run does, however it ends,
and a later run of the same agent doesn't inherit it; a claim from a command
whose run has ended (`GITSTEAD_RUN`) is refused rather than given to the
agent's next run. A claim taken from a subagent's replica is its parent
run's. `gitstead ws release [path]` ends one sooner: from inside a run, only
that run's own claims. `ws stop` leaves claims alone: a subagent runs inside
its parent.

A replica made past `agents` stays when its run ends, so a session resumed in
place finds its folder and the next claim reuses it; `ws release` removes it
once it is vacant, and so does `ws prune`. One holding a subagent's commits
its agent hasn't taken in yet stays, released or not, until a claim reclaims it
idle past `reclaim_after`, archiving those commits. A workspace never has
more than `max_agents` replicas, and `ws open` and fleets open only the ones
it always has.

### Shrinking back

A workspace that grew for a burst of work goes back to its `agents` by
itself. A replica made past them that was not vacant when its claim was
released, or whose claim ended with its run, stays until its work lands;
from then on nothing would remove it but `ws prune`. So each `gitstead sync`
retires the ones that are due:

- **Which.** A replica made past `agents`, with no run or claim in it, that
  has shown no work for `shrink_after` (72h by default) -- the same signs of
  work as [reclaiming](#reclaiming-idle-replicas) counts -- and that, fetched
  afresh, is vacant. The agents a workspace always has are never retired,
  nor is a replica holding work, one being retired, or one with a linked
  worktree retiring it would remove.
- **What happens.** It is retired as `ws release` retires a vacant one: its
  copies removed, its branch's merged commits and the ignored files worth
  keeping archived, its seat free for the next claim to make again. The sync's
  summary names the replicas it retired (`retired_replicas` under `--json`),
  and one it could not retire is one of the run's failures.
- **Keeping one.** `ws release --keep` keeps a vacant replica only until
  `shrink_after` passes without work in it. To keep replicas for good, raise
  `agents`; `shrink_after: 0` never retires one. `sync --no-fetch` retires
  none, since it can't ask the remote what a replica still holds.

Claude Code's subagents and `--worktree` sessions get claimed replicas through
its worktree hooks, which replace the worktrees it makes itself. The claim
needs a running agent, so set them only for sessions `ws run` starts -- in a
settings file the profile's command passes with `--settings`, say:

```json
{
  "hooks": {
    "WorktreeCreate": [{"hooks": [{"type": "command", "command": "gitstead ws claim --hook claude-worktree-create"}]}],
    "WorktreeRemove": [{"hooks": [{"type": "command", "command": "gitstead ws release --hook claude-worktree-remove"}]}]
  }
}
```

`ws claim --hook claude-worktree-create` reads the hook's input, claims a
replica labelled with the worktree's name and prints the path Claude Code
works in; when none is free it fails, and the subagent doesn't start. Claude
Code doesn't run a hook when a subagent finishes, so its replica stays claimed
until the session ends or the agent runs `gitstead ws release <path>` once it
has taken in the subagent's work. Agents without such hooks, such as Codex,
run `gitstead ws claim` themselves and hand the subagent the path.

## Several profiles in one replica

A replica holds one run at a time, whatever its profile. A workspace can
instead let each profile run once in each replica, side by side -- Claude
Code and Codex working on the same branch, say:

```yaml
workspace_defaults:
  runs_per_replica: one_per_profile   # default: one
```

`ws run <workspace> <agent> --profile codex` then starts beside the `claude`
run there; a second `codex` run is refused. Each run holds its profile's own
lease (`<state dir>/runs/<workspace>/<agent>/<profile>.lease`) and a shared
lock on the replica's, so nothing that needs the replica to itself -- a
retire, a run of a workspace whose replicas hold one run, a claim -- takes it
while any profile runs there. Two agents writing to one checkout can step on
each other's changes; that is the trade this setting makes.

What changes and what doesn't:

- Each profile's latest run is recorded on its own, and resumes only its own
  session (`resume`).
- A run claiming a replica (`ws run` without an agent) and a subagent's claim
  take a free replica whole: they start it afresh, so no other profile may be
  in it. A claim made from inside a run that shares its replica is that run's
  (`GITSTEAD_RUN`); with several runs there and none named, `ws claim`
  refuses rather than guess.
- `ws status` shows a row for each running profile; `gitstead top` shows each
  one's terminal activity on the copy's row; `ws stop --profile` ends one.
- A launcher opening a fleet group or `ws open` treats an agent as running
  only when its own profile runs there, so a second launcher opens the other
  profile beside the first (see [Fleets](LAUNCHERS.md#fleets-and-launchers)).

## Agent environment: ports, env and shared caches

Agents working side by side collide on the same port, database and build
output. Each agent's commands -- the agent `ws run` starts, the shell it
leaves, `ws exec`, `post_create` hooks -- run with an environment of its own:

| Variable | Value |
| --- | --- |
| `GITSTEAD_WORKSPACE`, `GITSTEAD_AGENT`, `GITSTEAD_AGENT_N`, `GITSTEAD_REPLICA` | The workspace, the agent, its number (from 1) and its folder |
| `GITSTEAD_PORT`, `GITSTEAD_PORTS` | The first of the agent's own block of ports, and how many |
| `GITSTEAD_CACHE` | A directory the workspace's agents share for build caches |
| `GITSTEAD_RUN` | The run's pid: set for the agent `ws run` starts, not for the shell it leaves, so a launcher can tell it is inside a run, under its lease |

Then comes the workspace's `env`, whose values are templates of the same:
`{{.Workspace}}`, `{{.Agent}}`, `{{.N}}`, `{{.Replica}}`, `{{.Port}}`,
`{{.Ports}}`, `{{.Cache}}`, and `{{add .Port 1}}` for the next port.

```yaml
workspace_defaults:
  ports: {base: 41000, count: 10}       # agent-1 41000-41009, agent-2 41010-41019, ...
  env:
    PORT: "{{.Port}}"                   # the dev server
    API_PORT: "{{add .Port 1}}"
    DATABASE_URL: "postgres://localhost/app_{{.N}}"
    TURBO_CACHE_DIR: "{{.Cache}}/turbo"
    SCCACHE_DIR: "{{.Cache}}/sccache"
workspaces:
  - name: app
    repos: [github.com/acme/app]
    agents: 4
    env: {NODE_ENV: test}               # added to the defaults', name by name
```

| Key | Default | Meaning |
| --- | --- | --- |
| `workspace_defaults.ports.base` | `41000` | The lowest port handed out; 0 hands out none. |
| `workspace_defaults.ports.count` | `10` | Ports per agent. `workspaces[].ports` overrides either. |
| `workspace_defaults.env` | `{}` | Env templates for every agent; a workspace's `env` adds to them, name by name. `GITSTEAD_*` names are gitstead's. |
| `workspace_defaults.cache_root` | `$XDG_CACHE_HOME/gitstead/workspaces` | Holds `<workspace>/`, the cache its agents share. |

An agent gets its block the first time it needs one, the lowest block from
`base` that no other agent on the machine holds and nothing is listening on,
and keeps it for its folder's life, so a dev server's URL doesn't change
between runs. The shared cache directory goes when the workspace does
(`ws rm --delete`, or a declared workspace removed on apply); point
tools that share a cache safely between concurrent builds at it -- ccache,
sccache, Turborepo, Nx -- rather than at a build output directory.

`gitstead ws env` prints an agent's environment as shell exports, for a shell
or editor of your own in its folder: `eval "$(gitstead ws env)"` in an agent's
folder works out which agent it is (`ws env <workspace> <agent>` names one;
`--json` for an object). With direnv, `.envrc` in a replica can hold that
line.

## When an agent is waiting for you

gitstead notices an agent waiting for you two ways, records it for `ws status`
and `gitstead top`, and with `notify.enabled` sends a desktop notification
(`notify.on_waiting`, on by default).

- **The agent says so.** Agents can run a command when they need you; point
  it at `gitstead ws waiting`, which reads which agent from the environment
  `ws run` sets and does nothing outside one, so it is safe in your global
  agent settings. Claude Code, in `~/.claude/settings.json`:

  ```json
  {
    "hooks": {
      "Notification": [{"hooks": [{"type": "command", "command": "gitstead ws waiting"}]}],
      "Stop": [{"hooks": [{"type": "command", "command": "gitstead ws waiting"}]}],
      "UserPromptSubmit": [{"hooks": [{"type": "command", "command": "gitstead ws waiting --clear"}]}]
    }
  }
  ```

  Codex, at the top of `~/.codex/config.toml`, before any `[table]`:
  `notify = ["gitstead", "ws", "waiting"]`. The message comes from what the
  agent passes (Claude's on stdin, Codex's as an argument): "Claude needs your
  permission to use Bash", or "finished: …" and the first line of its last
  reply when it ends its turn. `--message` sets one yourself. `ws waiting`
  prints nothing on stdout -- Claude Code would add it to the prompt -- and
  always exits 0, so it never blocks an agent.
- **Its pane goes quiet.** For agents in tmux, `ws run` watches its own pane:
  output for 5s or more -- working -- then none for `notify.waiting_after`
  (30s) counts as waiting, and output again clears it. The screen an agent
  prints as it starts doesn't count. `waiting_after: 0` turns watching off.
  Muxy tracks and notifies about its agents itself.

A wait the agent reported isn't reported again by its pane, and one reported
twice within 10 seconds notifies once.

## Publishing and retiring

When an agent's work is ready, `gitstead ws publish <workspace> [agent...]`
pushes each of its copies' branches to origin, tracking them, and with `--pr`
opens a pull request per repo -- one per copy, against the repo's default
branch (`--base`), titled after the branch's last commit and listing its
commits (`--title`, `--body`, `--draft`). It runs `gh` for GitHub and `glab`
for GitLab, and calls the API of Gitea and Forgejo, with the token of the
provider that acts for the repo, so the request is opened by the right account: the provider whose rule discovered
the repo, else the one bound to the repo's account on its host
(`providers[].account`), else the only one on its host.

| Host | gh/glab gets |
| --- | --- |
| github.com, `*.ghe.com` | `GH_TOKEN` (and `GH_HOST` for `*.ghe.com`) |
| GitHub Enterprise Server | `GH_ENTERPRISE_TOKEN`, `GH_HOST` |
| GitLab | `GITLAB_TOKEN`, `GITLAB_HOST` |

The token is the only one gh or glab sees: `GH_TOKEN`, `GITHUB_TOKEN`,
`GH_ENTERPRISE_TOKEN`, `GITHUB_ENTERPRISE_TOKEN`, `GITLAB_TOKEN`,
`GITLAB_ACCESS_TOKEN` and `OAUTH_TOKEN` from your shell are left out. Nothing
is opened -- the copy reports why -- when that provider's token doesn't
resolve, when several providers serve the host and nothing says which acts
for the repo, or when no provider serves the host but several accounts cover
it, since gh's or glab's own login may be another account's. With one
account, or none, and no provider, their own login is used. A request that is
already open is found instead. For other hosts, and a Gitea or Forgejo whose
provider has no token, it prints the compare URL. The request's URL is recorded
and shown by `ws status`.

### Landing requests

`gitstead ws land <workspace> [agent...]` has the forge merge the request
recorded for each copy, so one command lands the work an agent did in several
repos. The forges do it under the same accounts as `publish --pr`; gitstead
merges nothing itself, and deletes no branch, copy or replica. `--merge`,
`--squash` or `--rebase` says how, where the repo allows it; without one the
repo's own default is used. On GitLab the project's settings decide between a
merge commit and a fast-forward, and `--merge` changes nothing.

Each copy is landed on its own, one after the other, and one that can't be
leaves the others to land (exit 3). A copy is refused, with the reason, when:

- its branch has commits the request lacks, which are named: publish them
  first;
- it has commits and no request;
- the request is a draft, was closed, conflicts with its base branch, or is
  behind it where the repo requires branches to be up to date;
- a check failed, whether the repo requires it or not;
- the forge refuses the merge: its own words are given.

A request that waits for something is left for the forge to merge, and reported
as queued:

| Forge | Merged later when |
| --- | --- |
| GitHub | A required check, a review or another rule holds it, and the repo allows auto-merge |
| GitLab | Its pipeline runs |
| Gitea, Forgejo | Its checks run, or its base branch requires checks that haven't passed |

GitHub waits only for checks the repo requires, and would merge at once while
others run, so there a request with only such checks running is refused: land it
once they pass.

`ws status`, `ws overview` and `top` show where each request stands beside its
URL -- open, a draft, queued, in conflict, its checks and reviews, merged or
closed -- as `gitstead sync` last read it, at most once per
`sync.min_fetch_interval`. `ws status --requests` asks the forges first. Under
`--json` that is a copy's `request`. A forge that can't be asked is a warning in
the sync's log, not a failed sync.

Once everything in a replica has landed, the replica is vacant and the next
claim [starts it afresh](#claiming-replicas-runs-and-subagents).

### Retiring agents

When an agent is done, `gitstead ws retire <workspace> <agent...>` (or
`--all`) removes its copies and keeps the work in them
([what that covers](#what-removal-keeps)):

1. It takes the agent's lease, so no run starts meanwhile; a running agent is
   kept unless `--stop` ends its run first. A replica a process is still
   working in is kept too, with the process named; after `--stop` ended a
   run, what the run started has `--timeout` again to leave the replica.
2. Each copy is inspected afresh -- changed and untracked files, stashes,
   unpushed commits, a detached HEAD, an unfinished rebase or merge, and
   the same inside each submodule -- and what would be lost is written to a
   verified bundle in `backup.archive_dir`, each submodule's to its own; a
   clone's Git LFS objects, which a bundle only points to, are kept beside it,
   as are the [ignored files](#what-removal-keeps) worth keeping.
3. The copy is removed, and a tombstone (where it was, its branch, its pull
   request, its archive) and the archive's catalog entry are kept in state.

`--dry-run` lists the copies, and the ignored files that would go with each,
and removes nothing. `--force` discards the unique work, and every ignored
file, instead of archiving it. A copy that can't be inspected or archived is
kept, and its agent shows as `retiring` until a retire finishes; meanwhile `ws
ensure` and `apply` leave the agent alone and report it, so a retire cut short
is never undone by making its copies again.
`ws rm --delete`, `ws prune` and removals on `gitstead apply` retire copies the
same way. `gitstead archives ls` lists what was saved, from copies and from
repos `remove --delete`, `remove --archive` or stale cleanup took away;
`gitstead archives show <id>` prints the restore steps.

### What removal keeps

Retiring a copy keeps what git can tell is the copy's own: changed and
untracked files, stashes, commits no remote has, an unfinished rebase or
merge, and the same in its submodules.

Of the files git ignores, it keeps those worth having: the ones the repo's
`.worktreeinclude`, or [`ignored_files.keep`](CONFIGURATION.md#ignored-files),
names, unless the repo's clone has them alike. The rest -- build output, a
dependency folder, a local database nothing names -- go with the folder, and
no backup has them. That holds however a copy goes: `ws retire`,
`ws rm --delete`, `ws prune`, `ws release` of a replica made past `agents`, a
claim [reclaiming](#reclaiming-idle-replicas) an idle replica, a sync
[shrinking](#shrinking-back) a workspace, and removals on `gitstead apply`.
Each says how many ignored files it deleted and which it couldn't keep;
`ws retire`, `ws rm --delete` and `ws prune` say so before they ask, and list
them with `--dry-run`.

A workspace created from flags or adopted is kept as recorded: `ws ensure`
makes its missing copies again, including those `ws create` couldn't make
(recorded first, as not made yet; such a copy doesn't keep its repo from being
removed), and only `ws rm` removes it. Declared
workspaces follow config: agents or repos removed from a declaration, a new
`root`, or a removed declaration are moves and removals that wait for
`gitstead apply`; each removed copy's unique work is archived first. Commands
that act on copies take `--agent` to pick one agent's.

| `ws` subcommand | Description |
|---|---|
| `create <name>` | Create a workspace from flags (`--repo`, `--set` or `--path`; `--agents`, `--isolation`, `--branch`, `--base-ref`, `--root`), or the one config declares. `--save` (`--force`) writes it to config; `--open` with `--agent`/`--cmd` opens it. |
| `ensure [name]` | Make what is missing of one workspace or all of them; list moves and removals for `gitstead apply`. Idempotent. |
| `open <name>` | Open the agents with a launcher, as a fleet of one (see [Fleets](LAUNCHERS.md#fleets-and-launchers)), after making missing copies. `--launcher`, `--agent`, `--cmd`, `--fresh`, `--no-attach`, `--print`, `--no-ensure`. |
| `run [name [agent]]` | Run the agent in its replica in this terminal, under its lease, then leave a shell there. Without the agent, claim a free replica, or make one up to `max_agents`, or reclaim one idle past `reclaim_after`; with none of those on a terminal, ask whether to reclaim a held replica now or raise `max_agents` ([Reclaiming idle replicas](#reclaiming-idle-replicas)). `--profile`, `--command`, `--fresh`, `--no-check`, `--no-shell`. |
| `claim` | Claim a replica for a running agent's subagent, for as long as the agent runs, and print its path. `--for`, `--at`, `--label`, `--hook claude-worktree-create`, `--json`. |
| `release [path]` | Release a subagent's claim (from inside a run, only that run's); a vacant replica made past `agents` is removed (`--keep` keeps it). `--hook claude-worktree-remove`. |
| `stop <name> [agent]` | End running agents as closing their terminals would; subagents' claims end with them. `--profile` (only that profile's runs), `--timeout`, `--kill`. |
| `where [dir]` | Print where `ws run` started in a folder would run: the workspace, and the agent whose replica the folder is in (none in the workspace's own folder, where it claims one); exit non-zero where `ws run` needs names, outside every workspace and in a shared folder. For shell functions that start agents: in a workspace's folder, start them with `ws run` so each gets a replica of its own. `--json`. |
| `publish <name> [agent...]` | Push agents' branches; `--pr` opens a pull request per repo (`--draft`, `--base`, `--title`, `--body`). |
| `land <name> [agent...]` | Have the forge merge the copies' requests, now or once their checks pass ([Landing requests](#landing-requests)). `--merge`, `--squash`, `--rebase`. |
| `retire <name> <agent...>` | Archive the agents' copies' unique work, remove the copies, keep tombstones. `--all`, `--dry-run`, `--stop`, `--timeout`, `--force`, `--yes`. |
| `check <name>` | Exit non-zero when a copy is missing, on the wrong branch, mid-rebase or merge, or behind. `--agent`. |
| `status <name>` / `overview` | Agents' states and copies' status for one workspace / across all of them (`--json`). `status --requests` asks the forges where the requests stand first; `status --idle` also inspects the replicas no run or claim is in: which are free, what the others hold and when a claim may reclaim them. |
| `fetch <name>` | Fetch each source once, then refresh the clones from it. |
| `pull <name>` | Bring every copy up to what `status` compares it with: its upstream (`git pull`), or for an agent branch without one what it started from (`base_ref`, else origin's default branch), fetched first as `fetch` fetches it. Fast-forwards only, unless `--rebase`; a copy that has diverged, has a change in the way, or whose rebase stops is left as it was, with the reason. Backs up dirty copies first (`--backup-first`, on by default). |
| `commit`, `push`, `exec` | Run across copies. |
| `backup <name>` / `restore <name>` | Back up / restore each copy's WIP (`--offsite`; `restore --into`/`--apply`). |
| `prune <name>` | Remove copies with no unique work: clean, no stash, nothing unpushed but commits whose work has [landed](#claiming-replicas-runs-and-subagents), verified by a full inspection. A clone's landed commits are archived; a worktree's stay on its branch. A copy of a replica the workspace always has needs an upstream it is level with; one made past `agents` doesn't, but needs no commit only its agent branch has, landed ones aside. `--dry-run`, `--all`. |
| `ls` | List workspaces, created and declared: isolation, agents of the most each may have, how many are in use, copies, status and folder (`--json`). |
| `rm <name>` | Forget the workspace, leaving its files. `--delete` retires every copy; `--dry-run` lists them and their ignored files instead; `--force` discards unique work; `--offsite` takes each copy offsite first and keeps any it can't; `--stop` ends running agents first. |
| `adopt <name> <dir>` | Record a directory of existing checkouts as a workspace, one agent per checkout. |

`gitstead sync` backs up every copy (and, with `remote_sync`, takes it
offsite) under the policy of the repo it is a copy of, then the workspace's
own `remote_sync`, after its repos are fetched.

| Key | Default | Meaning |
| --- | --- | --- |
| `agents[].name`, `.command` | `claude`, `codex` when on PATH | An agent profile. The command is typed into an interactive shell in the replica, so shell functions and aliases work. Declaring any replaces the detected ones. |
| `agents[].resume` | none | Typed instead of `command` when the agent ran in the replica before. |
| `agents[].env` | none | Extra environment for the agent. |
| `agents[].status` | none | A status probe: a shell command run in a running agent's replica, with its environment, within `sync.inspect_timeout`, whose first line of output `ws status` and `fleet status` show as the agent's status (`runs[].agent_status` under `--json`) -- what it is working on, say. A probe that prints nothing and fails, or runs out of time, shows why; one that prints shows its first line whatever its exit status. |
| `workspace_defaults.root` | `~/workspaces` | Holds a directory per workspace. |
| `workspace_defaults.isolation` | `worktree` | `worktree`, `clone`, `reference-clone` or `shared`. |
| `workspace_defaults.agents` | `1` | Agents per workspace (1–64), each with a replica made up front. |
| `workspace_defaults.max_agents` | `agents` | Replicas a declared workspace may grow to (0–64) as runs and subagents claim them; 0, or less than `agents`, is `agents`. `ws run` raises it by one when you choose to, on a full workspace ([Reclaiming idle replicas](#reclaiming-idle-replicas)). |
| `workspace_defaults.reclaim_after` | `72h` | How long a replica holding work no one runs in stays its last agent's after the last sign of work in it: a claim that finds no replica free, and no room for another, retires the one idle longest past it, its work archived, and starts it afresh ([Reclaiming idle replicas](#reclaiming-idle-replicas)). A Go duration (`36h`, `90m`); `0` never reclaims. Applies to declared workspaces that aren't `shared`. |
| `workspace_defaults.shrink_after` | `72h` | How long a vacant replica made past `agents` stays after the last sign of work in it: the `sync` that finds it idle that long, with no run or claim in it, retires it ([Shrinking back](#shrinking-back)). A Go duration; `0` never retires one. Applies to declared workspaces that aren't `shared`. |
| `workspace_defaults.runs_per_replica` | `one` | Runs a replica holds at once: `one`, of any profile, or `one_per_profile`, each profile's beside the others' (see [Several profiles in one replica](#several-profiles-in-one-replica)). A claimed replica is held whole either way. |
| `workspace_defaults.agent_name` | `agent-{{.N}}` | Names agent N (`{{.N}}`, `{{.Workspace}}`). |
| `workspace_defaults.branch` | `agents/{{.Workspace}}/{{.Agent}}` | A new copy's branch (`{{.Workspace}}`, `{{.Agent}}`, `{{.N}}`, `{{.Repo}}`). |
| `workspace_defaults.base_ref` | upstream's default branch | Where new branches start. |
| `workspace_defaults.agent` | the first profile | The agent profile workspaces' agents run. |
| `workspaces[].name` | required | Letters, digits, `-` and `_`. |
| `workspaces[].repos` / `.set` / `.path` | one required | The repos, or the shared folder. |
| `workspaces[].root`, `.isolation`, `.agents`, `.max_agents`, `.reclaim_after`, `.shrink_after`, `.runs_per_replica`, `.agent_name`, `.branch`, `.base_ref`, `.agent` | `workspace_defaults` | Per-workspace settings. |
| `workspaces[].remote_sync` | the repo's | `remote_sync` for the workspace's copies. |
