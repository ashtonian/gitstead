# Fleets and launchers

[Documentation](README.md) · [Quick start](../README.md#quick-start)

A *fleet* opens several workspaces' agents side by side, with one launcher
or, in groups, with several:

```yaml
fleets:
  - name: daily
    workspaces: [app, platform, notes]
    agent: claude                     # optional: one profile for every agent
    launcher: tmux                    # tmux | iterm | muxy | auto | a plugin
```

```bash
gitstead fleet open daily              # make what is missing, then open every agent
gitstead fleet open daily --launcher iterm --fresh
gitstead fleet open daily --print      # show the tmux commands / iTerm AppleScript
gitstead fleet ls                      # fleets, running agents, last opened
gitstead fleet status daily            # each workspace's agents and copies
gitstead fleet stop daily              # end every running agent
gitstead ws open app                   # one workspace, as a fleet of one
```

`fleet open` first makes what is missing of the fleet's declared workspaces,
as `ws ensure` does (`--no-ensure` skips it). Each agent's terminal runs
`gitstead ws run <workspace> <agent>` (see [Running agents](WORKSPACES.md#running-agents)),
so an agent that is already running elsewhere says so and leaves a shell.
When an account the workspaces' repos need has `signing.mode: required`, a
test signature is made first, and nothing opens if it fails: an agent that
can't sign headless would stall on its first commit. `ws run` makes the same
check for its agent's copies (`--no-check` skips it, with the copy checks).

**Several launchers in one fleet.** A fleet of `groups` opens each group with
its own launcher and profile. The same workspace can be in several groups;
where its profiles share replicas (`runs_per_replica: one_per_profile`, see
[Several profiles in one replica](WORKSPACES.md#several-profiles-in-one-replica)),
each group's agents run beside the others' in the same replicas:

```yaml
fleets:
  - name: everything
    groups:
      - {workspaces: [home, app, platform], agent: claude, launcher: tmux}
      - {workspaces: [notes, app, platform], agent: codex, launcher: muxy}
```

`fleet open everything` opens every group; `--group codex` opens one, and
`--agent` and `--launcher` apply to each group opened. A group goes by its
`name`, else its `agent`, else its `launcher`; its tmux session, Muxy
projects and record go by `<fleet>-<group>` (`everything-claude`), so the
groups' names must differ. The groups tmux opens go last, and only the last
of them attaches, since attaching takes over the terminal; when a group before
it failed, none attaches, so the failure is reported (`tmux attach -t
<session>` then attaches). `fleet plan` lists
every group's agents, and under `--json` plans the one `--group` names, which
a fleet of several groups needs. `fleet status`, `fleet stop` and `fleet ls`
cover every group's workspaces; `fleet ls --json` lists the groups (`name`,
`workspaces`, `agent`, `launcher`, `opened`) under `groups` in place of the
fleet's `launcher`. Two groups that open one workspace in Muxy share its
project, and `prune_projects` keeps a project any fleet or group still
records. A sync forgets the record of a fleet or group that has left config,
and of a workspace `ws open` opened that is gone, so neither holds a project
after it; under `open: state` only the first fills its tabs, since that mode
adds tabs only to a project with none, so such a fleet wants
`launchers.muxy.open: sessions` or `layout`. `workspaces`, `agent` and `launcher` beside
`groups` are an error: the fleet is one group or several.

**Workspaces on another machine.** With `host:` set, `fleet open` asks gitstead
on that machine for the launch plan (`ssh <host> gitstead fleet plan <name>
--json`, with `--group` for each group; `remote_command:` if gitstead needs
another path or flags there), and
opens it here: tmux runs on the host through ssh, iTerm types `ssh -t <host>
…` into each split, and Muxy talks to the Muxy server on the host. The host
needs this gitstead, the same fleet -- its groups too -- and the same
workspaces. `fleet status` and `fleet stop` run
there too.

## Launchers

Every launcher gets the same plan; `launchers.title` names each terminal
(`{{.Fleet}}`, `{{.Workspace}}`, `{{.Agent}}`, `{{.Profile}}`), `check` makes
it check its copies first and `keep_shell` leaves a shell when the agent
exits. `launchers.default` (`auto`) picks tmux inside tmux, Muxy inside a Muxy
terminal (`MUXY_SESSION_ID` or `TERM_PROGRAM=muxy` set), iTerm inside iTerm,
else tmux. tmux comes first: inside tmux in a Muxy or iTerm window, `auto`
opens tmux.

**tmux**: a session per fleet, a window per workspace (or agent), a pane per
agent. Each pane is marked with its agent, so opening the fleet again adds only
the agents that aren't there (`on_exists: add-missing`); inside tmux it
switches the client to the session, inside iTerm it attaches with `tmux -CC`
so panes are native splits.

| `launchers.tmux` | Default | Effect |
| --- | --- | --- |
| `session` | `gitstead-{{.Fleet}}` | Session name; `.` and `:` become `-`. |
| `window_per` | `workspace` | `workspace` or `agent`. |
| `layout` | `tiled` | `tiled`, `even-horizontal`, `even-vertical`, `main-vertical`, `main-horizontal`. |
| `max_panes` | `4` | Agents past this spill into `<workspace>-2`, `-3`, … |
| `pane_titles` | `true` | Each pane's border shows its title; agents can't retitle it. |
| `control_mode` | `auto` | `tmux -CC` inside iTerm; `always` or `never` to force. |
| `socket` | none | A separate tmux server (`-L`). |
| `on_exists` | `add-missing` | `attach`, `add-missing` or `recreate`. |
| `remain_on_exit` | `true` | Keep a pane whose shell exits. |

**iTerm**: a window per fleet, a tab per workspace (or agent), a split per
agent, driven with AppleScript (`osascript`). Needs macOS, iTerm2, and the
Automation permission for the terminal you run gitstead in, which macOS asks for
the first time.

| `launchers.iterm` | Default | Effect |
| --- | --- | --- |
| `window` | `new` | `new`, or `current` to add tabs to the front window. |
| `tab_per` | `workspace` | `workspace` or `agent`. |
| `split` | `grid` | `grid` (√n columns, in reading order), `columns` or `rows`. |
| `max_panes` | `4` | Agents past this spill into another tab. |
| `profile` | `Default` | iTerm profile for new windows, tabs and splits. |
| `badge` | `{{.Agent}}` | Pane watermark; empty turns it off. |
| `focus` | `true` | Bring iTerm to the front. |
| `type_delay` | `150ms` | Pause before typing into a new split, while its shell starts. |

**Muxy**: a project per workspace (`muxy project add --reuse`) and a tab per
agent, on this machine or a Muxy server over SSH. Muxy has no command that
opens tabs in the desktop app, so `open` picks how agents appear: `layout`
writes `.muxy/layouts/<name>.json` into each project for Apply Layout;
`sessions` starts each agent that isn't running as a server session, listed
under Existing Terminals; `state` quits the desktop app, adds the tabs to
projects that have none in its saved state, and relaunches it, which starts
them. `state` only edits the state format it knows (version 3) and keeps the
previous file as `desktop-state.json.gitstead-backup`.

| `launchers.muxy` | Default | Effect |
| --- | --- | --- |
| `host` | the fleet's host | SSH destination of the Muxy server. |
| `project_name` | `{{.Workspace}}` | Each project's name. |
| `open` | `layout` | `layout`, `sessions` or `state`. |
| `layout_name` | the agents' profile | Layout file name. |
| `restart` | `ask` | With `open: state`: `ask`, `always` or `never` quit the running app. |
| `color` | `auto` | `auto` (one per workspace), `none` or `#RRGGBB`. |
| `prune_projects` | `false` | Remove the projects made for workspaces no longer in the fleet (their files stay). With `sync_projects`, only on another host. |
| `sync_projects` | `false` | Keep a project on this machine's Muxy server for every workspace here, in a fleet or not (below). |
| `command` | `muxy`, else the app's | The muxy CLI. Project commands need Muxy 2.5 or later. |

**Muxy projects for every workspace** (`sync_projects: true`): the desktop
app's sidebar lists every workspace on the machine, so a terminal can be
opened in any of them without opening a fleet. After every command gitstead
compares the workspaces in state with the projects it recorded for them
(`muxy_projects` in state) and, where they differ, brings Muxy in line:

- A workspace without a project gets the one at its directory, made if there
  is none (named by `project_name`, colored by `color`).
- A moved workspace gets a project where it is now; the old one goes.
- A workspace that is removed, retired or pruned loses its project. Its files
  stay: a Muxy project is only the sidebar entry.
- A project with live terminals, or with other projects hanging off it, is
  never removed. gitstead says so once, keeps it recorded as pending, and
  removes it at a later `gitstead sync` after the terminals end.
- A workspace whose directory is missing, such as on a drive that isn't
  mounted, keeps its project as it is.
- Muxy's home project is never removed.

A command that changes no workspace calls no muxy. `gitstead sync` and
`gitstead bootstrap` always ask Muxy, so a project deleted in Muxy by hand
comes back within one sync.
When no Muxy server runs, nothing happens and none is started. The next
command after a server starts catches up. A failed muxy command is noted
on stderr (unless `--quiet`) and logged, and it never fails the gitstead
command. Synced projects are always on this machine: `host` is for fleets.
`project_name` renders with an empty `.Fleet`. To stop, set `sync_projects:
false`; gitstead then leaves the projects as they are.

**Plugins**: any other terminal is a `gitstead-launch-<name>` executable on
`PATH`, named as a fleet's `launcher:`. It gets the launch plan as JSON on
stdin -- `fleet`, `host`, and per workspace its `name`, `dir` and `agents`,
each with `name`, `dir`, `title`, `profile`, `command` (the shell line to run)
and `state` -- plus `options` from `launchers.plugins.<name>`. `gitstead fleet
plan <name> --json` prints the same plan.
