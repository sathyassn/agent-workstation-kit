# Packages for a Mac: the Homebrew programs of the kit

[Documentation home](README.md) · [macOS setup](03-macos-setup.md) · [All parts](parts.md)

The part `packages-user` installs the Mac programs that the other parts and the
coding agents need, such as `git`, `jq`, `mise`, `tmux` and Colima with `docker`, and
three programs with a window: Ghostty, Google Chrome and Visual Studio Code. The list
is under `[macos]` in [`config/packages.toml`](../config/packages.toml), and nowhere
else.

On Ubuntu this part does nothing. There an administrator installs the programs with
the part [`packages`](packages.md).

## Before the first apply

- **Homebrew must be installed,** and this account must own it. Homebrew works only
  for its owner, never for root. If it is missing, the preview names its page.
- **An administrator records the [baseline](units/baseline.md) first.** Until then the
  preview names the command.
- **This account must be signed in at the screen of the Mac,** or through Screen Sharing,
  while something is installed, because macOS starts its programs only there. While it is,
  you can also run the command over SSH. Otherwise the preview says that the apply is
  blocked, and `apply` changes nothing and exits with status 2. An apply that has nothing
  to install starts no program, so it needs no sign-in.

## Commands

Run them as the account that owns Homebrew:

| Command | What it does |
|---|---|
| `wskit packages-user plan` | Shows what is missing. It changes nothing. |
| `wskit packages-user apply` | Shows the same. With `--apply` it installs. |
| `wskit packages-user verify` | Checks that every program is installed. |
| `wskit packages-user status` | Says whether everything is in place and whether an undo is possible. |
| `wskit packages-user revert` | Shows the undo. With `--apply` and `--approve-plan` it does it. |
| `wskit packages-user explain` | Says what the part is for. |

The part has no options.

## What it changes

- **Only what is missing is installed.** A program that is there already is neither
  changed nor updated. That is also true for Chrome, Ghostty or Visual Studio Code in
  `/Applications` when somebody installed them without Homebrew.
- **The names of what it installed go into `~/.wskit-homebrew`.** If that file exists
  and `wskit` did not write it, nothing is installed.
- **The versions are those that Homebrew offers on that day.** Homebrew keeps one
  version of each program, so there is no fixed one. It also installs what a program
  needs, and with that it can update another program.
- **If Homebrew fails,** what it installed until then stays. Run the same command
  again: it goes on with the rest.

## Undo

The undo removes only `~/.wskit-homebrew`. **It removes no program,** because others
may use it by now. The preview of the undo names the programs that stay. To remove one,
run `brew uninstall NAME`.

Applied again after an undo, the part counts these programs as there already.
