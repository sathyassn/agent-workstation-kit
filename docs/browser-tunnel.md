# Browser tunnel unit: finish a remote sign-in in your own browser

[Documentation home](README.md) · [Network, remote access, and files](08-network-remote-access-and-files.md)

A program on a remote workstation often wants to finish its sign-in in a browser on
the same machine. There is none, or nobody sits in front of it. With the
`browser-tunnel` unit the program prints a command instead. You run that command on
your own machine, and the sign-in opens in your own browser. The answer of the
sign-in goes back to the program through a tunnel over SSH. The tunnel listens only
on your own machine and closes itself.

The unit is newer than `1.0.0-alpha.1`: in that version its commands change nothing.

## What you need

- A workstation with Ubuntu that you reach with SSH.
- Your own machine, a Mac or Ubuntu, with a browser and `wskit`.
- The same account on the workstation for you and for the program. If the agents have
  an account of their own, the unit does nothing there and says so: the address of a
  sign-in is private to their account, and you connect with yours.

## Set it up

1. **On the workstation,** write the name that you use for it into a file, for
   example `~/wskit.toml`:

   ```toml
   [browser_tunnel]
   alias = "lab"
   ```

2. **On your own machine,** write where SSH finds the workstation:

   ```toml
   [browser_tunnel]
   workstations = ["lab=agent@example.com"]
   ```

   Leave this step out if `ssh lab` works already. The tunnel uses your own entry.

3. On each of the two, look at the preview, and then apply it:

   ```sh
   wskit browser-tunnel apply --config ~/wskit.toml
   wskit browser-tunnel apply --config ~/wskit.toml --apply
   ```

4. Open a new session on the workstation. A session that is open already does not
   know the change.

| Option in `[browser_tunnel]` | Where | Meaning |
|---|---|---|
| `alias` | workstation, only Ubuntu | The name of this workstation on your own machine: lowercase letters, digits and hyphens |
| `timeout_seconds` | workstation, only with `alias` | How long the address of a sign-in is kept, from 30 to 3600. Without it, 600 |
| `workstations` | your own machine | A list of `NAME=ACCOUNT@ADDRESS` or `NAME=ADDRESS`. The address is a DNS name and not a number |

Without any of these options and without an earlier apply, there is nothing to set
up. `apply` then says so and exits with status 2, and `wskit setup` goes on with the
next part.

## Sign in

1. Start the sign-in on the workstation, in a session over SSH. The program prints
   two lines. The first one is the command for you:

   ```text
   wskit tunnel auth --host lab --handle ABCDEFGHIJKLMNOPQRSTUVWXYZ
   WSKIT-TUNNEL v1 host=lab handle=ABCDEFGHIJKLMNOPQRSTUVWXYZ port=8400
   ```

2. Run the first line on your own machine. It names the page that asks for the
   sign-in, and opens it in your browser. Check that name before you sign in.
3. Sign in. The command ends when a connection to the tunnel was made and has ended.
   `wskit` does not see more than that. The program on the workstation says whether the
   sign-in worked.

## Open a page of the workstation

A program on the workstation can show a page that only the workstation itself
reaches, for example a preview on port 3000. Run this on your own machine:

```sh
wskit tunnel open --host lab 3000
```

It opens a tunnel to that port and then `http://127.0.0.1:3000/` in your browser. The
tunnel stays open while you use the page. Ctrl-C closes it, and so does the time limit.
If the browser cannot load the page, no program listens on this port of the
workstation.

- The port is the same on both machines, from 1024 to 65535.
- You need no file of this unit for it. It is enough that `ssh lab` works.

## Commands for a tunnel

| Command | What it does |
|---|---|
| `wskit tunnel auth --host NAME --handle HANDLE` | Opens a sign-in |
| `wskit tunnel open --host NAME PORT` | Opens a page of the workstation |
| `wskit tunnel status` | Shows the open tunnels of your account |
| `wskit tunnel close PORT` | Closes a tunnel, also what a crash left of one |
| `wskit tunnel hook`, `wskit tunnel fetch` | The workstation uses these two itself |

`auth` and `open` take `--time-limit SECONDS`, from 30 to 3600. It sets when the tunnel
closes at the latest. Without it, that is after 600 seconds.

## What is open, and for how long

- **Only your own machine can use the tunnel.** It listens on `127.0.0.1`, on `::1`, or
  on both when the sign-in goes back to `localhost`. It uses the one port that the
  sign-in or you name. On the workstation nothing new listens. Every program and every
  account on your own machine can use the port while the tunnel is open.
- **For a sign-in, a tunnel opens only when it needs one.** That is so when its
  `redirect_uri` names `localhost`, `127.0.0.1` or `::1` with a port from 1024 to
  65535. For every other sign-in only the browser opens.
- **The browser opens last.** Before that, `wskit` checks that its own `ssh` listens
  on this port and nowhere else. If another program uses the port, nothing opens.
- **Your own SSH settings cannot open more.** If they hold another forward for the
  workstation, `wskit` names it and opens nothing. Take it out, or use another name.

The tunnel closes at the first of these:

| When | How fast |
|---|---|
| Only for a sign-in: a connection to the port was made and has ended | After three quiet seconds, because a page can load more. That is also so when the program on the workstation refused the connection |
| Ctrl-C, or `wskit tunnel close PORT` in another window | At once |
| The command is killed, or its window is closed | Within a few seconds |
| The connection to the workstation breaks | Within about a minute |
| The time limit | At the latest then. While your machine sleeps, nothing can use the tunnel. It closes when the machine wakes up |

A job of systemd or launchd holds the tunnel, not the command itself. If that job is
killed, systemd or launchd ends its `ssh` too. When you sign out of your own machine, the
tunnel ends as well. The exception is an account on Ubuntu with lingering switched on
(`loginctl enable-linger`): its jobs go on after the sign-out, and the tunnel can live
until its time limit.

While the tunnel is open, `wskit` checks every second where its `ssh` listens and, for a
sign-in, who is connected. If a check fails, the command says so. The tunnel then stays
open, and closes at its time limit at the latest.

The address of a sign-in can hold a secret. So the workstation keeps it in a file
that only your account can read, hands it over once and deletes it. No command prints
it, except `wskit tunnel fetch`, which gives it to your own machine over SSH. For a
moment, other accounts on the same machine can read it in the list of processes: on the
workstation where the program calls the hook, and on your own machine where `open` or
`xdg-open` gets it. `wskit` cannot avoid that.

## What it writes

| File | Where | Content |
|---|---|---|
| `~/.local/bin/wskit-browser-hook` | workstation | A small program that starts `wskit`. It belongs to the kit |
| `~/.zshenv` | workstation | One marked block. It sets `BROWSER` in sessions over SSH |
| `~/.ssh/config.d/agent-workstations` | your own machine | One entry for each workstation. It belongs to the kit |
| `~/.ssh/config` | your own machine | One marked block at the end. It makes SSH read the file above |

Your own lines stay as they are. In `~/.ssh/config` your entries come first, and they
win. If you have an entry for one of the `workstations` already, `apply` names its
line and changes nothing.

The hook works in zsh, and only for programs that use `BROWSER`.

## Commands of the unit

Run them as your own account, not as root:

| Command | What it does |
|---|---|
| `wskit browser-tunnel plan` | Shows what would change |
| `wskit browser-tunnel apply` | The same preview; with `--apply` it makes the changes and checks them |
| `wskit browser-tunnel verify` | Checks the files against the last apply in the journal |
| `wskit browser-tunnel status` | Says whether the unit is in place and whether it can be undone |
| `wskit browser-tunnel revert` | Shows what goes back; with `--apply --approve-plan VALUE` it does that |
| `wskit browser-tunnel explain` | Says what the unit does and why |

`plan`, `apply` and `verify` take `--config`. Without it they use the options of the
last apply. To take one half away, apply an empty value for it, for example
`workstations = []`.

## When it changes nothing

`apply` exits with status 2 and says why, when:

- **an option is not valid,** or `alias` is set on a Mac.
- **something is there that `wskit` did not write:** one of the two files of the kit,
  or a block with its marker lines. Keep what you need from it, and take it away.
- **SSH would connect a workstation to another address or account,** because an entry of
  yours such as `Host *` comes first. The preview says so too. Change that entry, or
  leave the workstation out of `workstations`.
- **one of the files is a symbolic link.**

It exits with status 6 when somebody changed one of its files or blocks since the
last apply. The message names the file.

## How to undo

`wskit browser-tunnel revert` brings back exactly what was there before the first
apply. `VALUE` comes from the preview:

```sh
wskit browser-tunnel revert
wskit browser-tunnel revert --apply --approve-plan VALUE
```

- **If you edited `~/.zshenv` or `~/.ssh/config` since,** it takes only the block out.
- **If you changed a block or a file of the kit,** it changes nothing, names the file
  and exits with status 6.
- **It does not close an open tunnel.** The preview names its port. Close it first
  with `wskit tunnel close PORT`.
- **Folders that it made stay,** such as `~/.ssh/config.d`.
- **After an interruption,** `wskit resume` names the saved copies and the steps to
  go on by hand. Until then every change exits with status 4.

`wskit revert --to baseline` undoes this unit too.

The protocol is in `project-management/specs/SPC-002.md`.
