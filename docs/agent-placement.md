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

`wskit` remembers the topology and the settings of the last apply in
`~/.local/state/agent-workstation-kit/agent-placement.json`. The later commands
work with them: `status`, `verify`, `plan`, `explain` and an `apply` without
`--topology`, `--config` or `--plan-file`. After an undo the defaults count again.
`wskit doctor` works with them too: it shows `failing` and names each startup file from
which somebody deleted the hook. It does not look at running programs; `verify` does.

If that file is missing or damaged, `wskit` uses the options for a dedicated agent
account when the hook is in place and there is no launcher. Otherwise it cannot tell
what you chose. The next `apply --apply` with the options remembers them again. Until
then:

| Command | Without the options |
|---|---|
| `status` | Names each file that is not as the last apply left it, except for a deleted hook. Without such a file it says `applied, but not fully checked`. It names what is not known, with `--json` in `not_known` |
| `verify` | Checks the same, the wrapper and the running agent programs. The check `agent-placement-options` fails and names what was not checked. The exit status is 3, or 6 when a file was changed |
| `plan`, and `apply` without `--apply` | Say that the changes are not known, and are blocked until you give the options |
| `explain` | Shows the defaults, and says that they are not those of this account |
| `wskit doctor` | Shows `waits-for-person`, or `changed` when a file was changed, except for a deleted hook. Both name what was not checked |
| `apply --apply`, `verify --move` | Change nothing, exit with status 2 and ask for the options |
| `revert` | Needs no options |

In this state `status`, `verify` and `wskit doctor` do not check whether the hook is
still in the startup files, because it can be off on purpose. They do not report a
deleted one, and they say so. They also do not look for the shells of a dedicated agent
account that run outside the ceiling. `status` and `verify` look only for agent programs
and what they started.

## The wrapper

The unit always writes `~/.local/bin/agent-work-shell` (mode 0755). It runs
its arguments, or your login shell with `-l` when it has none, inside the
ceiling:

- Linux: `systemd-run --user --scope --quiet --slice=agent-work.slice -- SHELL`.
- macOS: `taskpolicy -c utility nice -n 5 SHELL`.

On both systems, arguments that are only options, such as the `-l` an agent
manager adds, go to your login shell. When the first argument begins with `-`,
all arguments go to the shell; to start a program whose name begins with `-`,
give it as `./-name`. On Linux the login shell comes from the account database
(`getent passwd`), never from `SHELL`. If that names no program, or names the
wrapper itself, `/bin/bash` starts, or `/bin/sh` without bash, and the wrapper
says so in one line. If it names `nologin` or `false`, the login of the account
is switched off: the wrapper says so and ends with status 1, and nothing starts.
`SHELL` is set to the shell when the wrapper chooses it, the login shell or the
one that starts instead; a program that you name keeps the `SHELL` it was given.

It sets `WSKIT_AGENT_PLACED` so the shell it starts does not place itself
again: `1` means that the shell is inside the ceiling, `0` that it is outside.
`agent-work-shell --inside` only reports whether the caller is already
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
in a plain interactive shell: no command, no script, no arguments and no option
other than interactive and login, also none that begins with `+` (so not in
`zsh -ic CMD`, `bash -lc CMD`, `zsh -ie`, `bash -i +H` or `bash -i script.sh`). It does nothing when
`WSKIT_AGENT_PLACED` is set (the loop guard), and skips the restart when `agent-work-shell --inside` says the
shell is already inside. Otherwise it starts your shell again with
`agent-work-shell SHELL -i`, or `-il` for a login shell. The bash block is
POSIX so `~/.profile` still parses under `sh`, which skips it.

A broken `agent-work-shell` does not end a login. The block works in three steps:

| Step | Time limit | If it does not work |
|---|---|---|
| Ask `agent-work-shell --inside` | 10 seconds | Your normal shell goes on outside the ceiling |
| Let it run one command that only ends with a certain status. An empty file, or one that ends without starting anything, stops here | 10 seconds | The same |
| Start your shell with it, and wait until that shell reads its startup file | 10 seconds | A new normal shell starts outside the ceiling |

Each time the shell says that it runs outside the ceiling, and
`wskit agent-placement verify` names the file if it is damaged. To get it back,
delete `~/.local/bin/agent-work-shell` and run
`wskit agent-placement apply --apply` again.

What this costs:

- One small `sh` waits behind each placed shell until the terminal closes. It
  stays outside the ceiling and does no work, so `verify` does not list it.
- On Linux each new terminal starts one more short scope.
- A tool that asks for the working folder of the first process of a terminal gets
  the one of that `sh`.

What can still happen:

- If the system files `/etc/profile` or `/etc/zshenv`, or your own `~/.zshenv`,
  need more than 10 seconds, your shell starts outside the ceiling.
- A program that `agent-work-shell` started before it was stopped can go on
  running. It has no terminal input from the first two steps.
- The way back needs `/bin/sh` and room for a few new processes. An account at its
  process limit cannot start a shell anyway.
- A terminal of the agent manager starts `agent-work-shell` without the block. If
  the file is broken, that terminal ends. A login is not affected.

This covers every terminal app and SSH logins. A command run over SSH
(`ssh host cmd`) is not interactive, so it is never restarted.

A shell that gets a command, a script or another option, such as `zsh -ic "…"`,
`bash -lc "…"`, `zsh -ie` or `bash -i script.sh`, is left as it is: it runs once,
with its options, exit status and arguments, outside the ceiling unless it was
started inside. To start an agent inside from a program, use `agentctl start` or
`agent-work-shell zsh -ic "…"`. A terminal without a command goes inside as before.

`agentctl start` starts the tool through the work shell, with
`WSKIT_AGENT_INSIDE_ONLY=1`. With that variable the work shell ends with an error
where it would otherwise start the shell outside the ceiling. It holds for this one
start, not for what the tool starts. If the work shell is missing or cannot run,
`agentctl start` says so and starts nothing. If the work shell cannot place the
check or the session, nothing of the tool runs outside. `agentctl start` says
"Started" only when the pane made for the tool still runs a second later, also where
tmux keeps a dead pane (`remain-on-exit`) or a hook of tmux adds another pane.
`agentctl start TARGET SESSION shell` without agent-placement says that the shell
runs without the limits.

### What the hook does not reach

- A shell started with `--norc`, `--noprofile` or `zsh -f`.
- A shell other than zsh or bash, such as `sh`, `dash` or `fish`.
- bash 3, the `/bin/bash` of macOS: it shows neither an option such as `-e` nor a
  script to its startup files, so the block cannot tell a plain shell and leaves it
  alone. zsh, the shell of a new Mac account, and bash 4 or later are placed.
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

Do not list Orca on a Mac here: Orca itself would then run at the lower
priority. The [Orca unit](units/orca.md) starts it at normal priority, and
only its terminals are placed.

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
2. Set the terminal shell to the full path of `~/.local/bin/agent-work-shell`.
   Leave the shell arguments empty or at `-l`. The setup hand-over prints that
   path for your account.
3. Close the settings. Terminals that are already open keep their old shell.
4. Open a new terminal in the agent manager and run `cat /proc/self/cgroup`.
   The path contains `agent-work.slice`.
5. To undo, clear the terminal shell setting so the agent manager uses your
   login shell again.

### macOS

For Orca, `wskit orca verify` prints these steps with the words Orca shows and
checks the result; see the [Orca unit](units/orca.md).

1. Open the agent manager's settings and find the terminal section.
2. Set the terminal shell to the full path of `~/.local/bin/agent-work-shell`.
   Leave the shell arguments empty or at `-l`. The setup hand-over prints that
   path for your account.
3. Close the settings. Terminals that are already open keep their old shell.
4. Open a new terminal in the agent manager and run `ps -o nice=,pri= -p $$`.
   It prints `5` and `20` (nice 5 and utility QoS).
5. To undo, clear the terminal shell setting so the agent manager uses your
   login shell again.

## Files that wskit did not write

`apply` does not replace what the journal of `wskit` does not know and what is not
as `wskit` writes it. It exits with status 2 before any change when there is:

- **a block between `# BEGIN wskit agent-placement` and `# END wskit agent-placement`**
  with other contents, in one of the startup files. The message names the file and
  the lines. Copy what you need to another place in the file, delete these lines
  with both marks, and start again.
- **another `~/.local/bin/agent-work-shell`, or a launcher file with the name or the
  mark of `wskit`.** The message names the file. Move it away first.

It also stops when `wskit` wrote such a file or block itself, you changed it after an
interrupted run, and the undo of that run left it. The message says so, and the way
on is the same.

`plan` and the preview show the same as `blocked`. The message never shows what
stands in your files. What is exactly as `wskit` writes it is taken over, also
without a journal. After an update, `wskit` replaces what an earlier version wrote,
because the journal knows it.

## Folders that others can write in

The journal of `wskit` is below `~/.local/state`. If the group or everybody can
write in one of these folders or in a folder above, `apply` and `revert` change
nothing and exit with status 2, because somebody could replace the journal. The
preview says the same. Both name the command, for example `chmod g-w ~/.local`.
Ubuntu makes such folders with plain `mkdir`. If `~/.local/state` is still missing,
the command makes it too, because another program such as `mise` could make it first
and leave it open.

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

```sh
wskit agent-placement revert
wskit agent-placement revert --apply --approve-plan VALUE
```

The first command shows what goes back and the `VALUE` for the second one. The
value fits only what the preview showed: after an edit to one of the files, make
a new preview.

| Word in the preview | What happens |
|---|---|
| `remove` | The file did not exist before the first apply. It is deleted. For a startup file the preview says `the file PATH, which holds only the block of the kit`. |
| `put back` | The file gets back what it held before the first apply. |
| `take out` | You edited this startup file since the first apply, also between two applies. Only `the block of the kit in PATH` goes out. |

A startup file gets back what it held before the first apply only when nobody
changed it between the applies and since the last one. Otherwise only the block
goes out, and the file is deleted only when the kit made it and nothing but the
block is in it.

Revert removes the hook block from every startup file, the wrapper, the
drop-ins, the desktop overrides and the LaunchAgents. Your own lines in the
startup files stay as they are, including lines you added after apply. A
startup file the unit created and that holds only the block is removed. If
the block itself was edited after apply, the preview and the undo change nothing,
name the file and exit with status 6. Delete the whole block with both marks, and
the undo works. The undo checks its list again right before it starts: if another
command changed something since the preview, it stops with status 3. If
the wrapper or a launcher file was changed, it changes nothing, names the file
and exits with status 6. With nothing to undo it says so and exits with status 0.

Turning the hook off (`agent_placement.shell_hook = false`) removes only the
block on the next apply.

## Platform gap

macOS has no group memory ceiling: placement sets the utility QoS and nice 5
only. `plan` states this gap. See the capability matrix in ADR 0005 section
8a.
