# Agent placement unit: agent work inside the ceiling from any terminal or app

[Documentation home](README.md) · [Security and resource controls](07-security-and-resources.md)

The `agent-placement` unit (`EPC-010`, TSK-046, agent scope, depends on
`shell`) puts agent work inside the agent-work ceiling whatever starts it: a
terminal app, an SSH login, the agent manager, or a GUI app. On Linux the
ceiling is `agent-work.slice` under the account's user manager. On macOS there
is no group memory ceiling, so placement means the utility QoS and nice 5
only.

The ceiling itself (its memory and CPU limits) belongs to the
`resource-limits` unit. Placement only decides which processes run in it.
Until `resource-limits` has applied, `agent-work.slice` exists without
limits.

## Layers and their defaults

Each layer is a setting. `plan` shows its value, whether it is the default,
and the reason.

| Setting | Default | What it does |
|---|---|---|
| `agent_placement.shell_hook` | on for a dedicated agent account (`separate` topology); off in the `single` topology | A marked block at the top of the zsh and bash startup files that restarts an interactive shell inside the ceiling |
| `agent_placement.launchers` | off (empty list) | Starts chosen apps inside the ceiling |
| agent-manager terminal shell | guided step | The agent manager's terminal shell setting points at `~/.local/bin/agent-work-shell` |

In the `single` topology your own shells share the account with agent work,
so the hook is off by default and your terminals stay outside the ceiling.
`plan` offers it with that reason. Set `agent_placement.shell_hook = true`
to start every interactive shell inside the ceiling. Terminals the agent
manager opens through `agent-work-shell` are placed either way.

## The wrapper

The unit always writes `~/.local/bin/agent-work-shell` (mode 0755). It runs
its arguments, or your login shell with `-l` when it has none, inside the
ceiling:

- Linux: `systemd-run --user --scope --quiet --slice=agent-work.slice -- SHELL`.
- macOS: `taskpolicy -c utility nice -n 5 SHELL`.

It sets `WSKIT_AGENT_PLACED=1` so the shell it starts does not place itself
again. `agent-work-shell --inside` only reports whether the caller is already
inside: by its cgroup path on Linux, by both a nice level of 5 or more and a
lowered Mach priority of 20 or lower (utility or background QoS via `ps -o
nice=,pri= -p $$`) on macOS. When the Linux user manager is not reachable or
refuses scope startup before the shell starts, or `taskpolicy` is missing on
macOS, the wrapper still starts the shell and prints that it runs outside the
ceiling, so a terminal or an SSH login never fails because of placement. A
placed shell that already ran and exited non-zero is never relaunched.

## The shell hook

When the hook is on, the unit puts one marked block at the top of each file
that login and interactive non-login shells read:

- zsh: `~/.zprofile` (login) and `~/.zshrc` (interactive);
- bash: the login file bash reads (the first of `~/.bash_profile`,
  `~/.bash_login` and `~/.profile` that exists, or a new `~/.profile`), and
  `~/.bashrc`.

The block is at the top so nothing in your own lines (a tmux auto-start, a
prompt framework) runs outside the ceiling first or runs twice. It acts only
in an interactive shell, does nothing when `WSKIT_AGENT_PLACED` is set (the
loop guard), and skips the restart when `agent-work-shell --inside` says the
shell is already inside. Otherwise it replaces the shell with
`agent-work-shell SHELL -i`, or `-il` for a login shell. The bash block is
POSIX so `~/.profile` still parses under `sh`, which skips it.

This covers every terminal app and SSH logins. A command run over SSH
(`ssh host cmd`) is not interactive, so it is never restarted.

### What the hook does not reach

- A shell started with `--norc`, `--noprofile` or `zsh -f`.
- A shell other than zsh or bash, such as `sh`, `dash` or `fish`.
- A zsh whose `ZDOTDIR` points its startup files away from the home folder.
- Processes already running when you apply; see [Moving running work](#moving-running-agent-work).

## App launchers

Launchers are off by default. List apps in `agent_placement.launchers`:

| Platform | Entry | File the unit writes |
|---|---|---|
| Linux | `NAME.service` (a user unit) | `~/.config/systemd/user/NAME.service.d/50-wskit-agent-placement.conf` with `Slice=agent-work.slice` |
| Linux | `NAME.desktop` (an installed desktop file) | `~/.local/share/applications/NAME.desktop`: a copy whose `Exec` lines start with `systemd-run --user --scope --quiet --slice=agent-work.slice --`, with D-Bus activation turned off |
| macOS | `/Applications/NAME.app/Contents/MacOS/NAME` | `~/Library/LaunchAgents/wskit.agent-placement.NAME.plist`, which starts the app at login at the utility QoS and nice 5 |

A desktop file override you made yourself is never replaced: `plan` refuses
it. Removing an app from the list removes its file on the next apply.

After apply:

- for a user unit, run `systemctl --user daemon-reload` and restart the
  service;
- for a desktop file, start the app again from the launcher;
- for a macOS LaunchAgent, log out and in, or run
  `launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/wskit.agent-placement.NAME.plist`.

## Agent-manager terminal shell (guided step)

The agent manager keeps its terminal shell setting internally and has no
settings command, so you set it by hand. The setup run prints this as a
hand-over. Screenshots for both platforms come with TSK-049.

### Linux

1. Open the agent manager's settings and find the terminal section.
2. Set the terminal shell to the full path of `~/.local/bin/agent-work-shell`
   with no arguments. The setup hand-over prints that path for your account.
3. Close the settings. Terminals that are already open keep their old shell.
4. Open a new terminal in the agent manager and run `cat /proc/self/cgroup`.
   The path contains `agent-work.slice`.
5. To undo, clear the terminal shell setting so the agent manager uses your
   login shell again.

### macOS

1. Open the agent manager's settings and find the terminal section.
2. Set the terminal shell to the full path of `~/.local/bin/agent-work-shell`
   with no arguments. The setup hand-over prints that path for your account.
3. Close the settings. Terminals that are already open keep their old shell.
4. Open a new terminal in the agent manager and run `ps -o nice=,pri= -p $$`.
   It prints `5` and `20` (nice 5 and utility QoS).
5. To undo, clear the terminal shell setting so the agent manager uses your
   login shell again.

## Moving running agent work

`verify` lists the account's agent processes still outside the ceiling: by
cgroup path on Linux, by nice level and Mach priority on macOS. Agent processes
are the baseline agent CLIs and everything they started; on a dedicated agent
account, its shells count too. In the `single` topology your own shells and
terminals are never listed.

Nothing moves unless you choose to (`wskit agent-placement verify --move`).
When you do:

- Linux: the processes of each listed cgroup go into one new scope in
  `agent-work.slice` through the user manager's `StartTransientUnit`. Memory
  these processes already use stays charged to their old group until it is
  freed. The user manager can move only processes in cgroups it manages, so
  processes in an SSH or console login session (`session-N.scope`) stay
  where they are and the move says so; start a new shell instead, which the
  hook places.
- macOS: Apple's `taskpolicy -p` does not support `-c utility`, so each listed
  process gets `taskpolicy -b -p PID` (`PRIO_DARWIN_BG`, Mach priority 4) and
  `renice 5 -p PID`. Newly started terminals and LaunchAgents use
  `taskpolicy -c utility` (Mach priority 20) and nice 5.

## Revert

Revert removes the hook block from every startup file, the wrapper, the
drop-ins, the desktop overrides and the LaunchAgents. Your own lines in the
startup files stay as they are, including lines you added after apply. A
startup file the unit created and that holds only the block is removed. If
the block itself was edited after apply, revert refuses rather than guess.

Turning the hook off (`agent_placement.shell_hook = false`) removes only the
block on the next apply.

## Platform gap

macOS has no group memory ceiling: placement sets the utility QoS and nice 5
only. `plan` states this gap. See the capability matrix in ADR 0005 section
8a.
