# Shell unit: managed `.zshrc` block and agent-shell guard

[Documentation home](README.md) · [Development tooling](05-tooling.md)

The `shell` unit (EPC-008) installs the kit's zsh baseline as a marked managed
block in `~/.zshrc` and copies `~/.zsh_plugins.txt` from the embedded dotfiles.

## What `shell` manages

- **`~/.zshrc` (`# BEGIN wskit-shell` .. `# END wskit-shell`):** Added or
  updated via `EnsureBlock`. All pre-existing content and other tools' blocks
  outside the markers stay byte-identical.
- **`~/.zsh_plugins.txt`:** Pinned antidote plugin bundle from
  `dotfiles/zsh_plugins.txt`.
- **`shell.prompt` option:** `default`, `starship` (loads `starship init zsh`
  when installed, inside the interactive guard), or `none`. Today `default` and
  `none` render identical managed blocks (neither loads `starship`); both are
  accepted so profiles can distinguish the kit default from an explicit no-prompt
  override.

## Agent-shell guard (`CLAUDECODE`)

Core environment lines (Homebrew `shellenv` on macOS, `$HOME/.local/bin` on
`PATH`, `EDITOR`/`PAGER`, and `mise activate zsh`) always load so agent tool
shells find installed runtimes and CLIs.

Interactive extras (`antidote` plugins, `compinit`, prompt integration, the
history settings of a `~/.zshrc` that wskit makes, and interactive aliases
`ll`/`gst`) are wrapped in:

```zsh
if [[ -o interactive && -z "${CLAUDECODE+x}" && -z "${AGENT_NONINTERACTIVE+x}" ]]; then
  ...
fi
```

When `CLAUDECODE` or `AGENT_NONINTERACTIVE` is set in the environment (even to
an empty string such as `CLAUDECODE=`), interactive extras do not load, keeping
agent tool shells fast and predictable.

## History

The block in a `~/.zshrc` of yours sets nothing about the history: your
`HISTFILE`, its entries and your history options stay as they are, and an update
takes the history lines of an earlier block out. A `~/.zshrc` that wskit makes, or
that holds only its block, keeps the history in a `HISTFILE` that you set before,
for example in `~/.zshenv`, else in `~/.zsh_history` when that file is there, and
otherwise in `~/.zsh_history.desktop`, or in one file for each operator of
`agentctl`. It only raises `HISTSIZE` and `SAVEHIST`, never lowers them. The preview
says which of the two applies. When it replaces the block of an earlier version,
which used `~/.zsh_history.desktop`, the preview names that file too: it stays
where it is, and nothing is moved. wskit no longer sets `HISTFILE` in your own
`~/.zshrc`. If neither this file nor the system sets it, zsh saves no history: add
`HISTFILE=~/.zsh_history` and `SAVEHIST=10000`. wskit never opens `~/.zsh_history`, also not to see
whether it is there.

## Commands

Run them as the account that you want to change, not as root:

| Command | What it does |
|---|---|
| `wskit shell plan` | Shows what would change |
| `wskit shell apply` | The same preview; with `--apply` it makes the changes and checks them |
| `wskit shell verify` | Checks the block, the guard and the plugin list |
| `wskit shell status` | Says whether the part is in place and whether it can be undone |
| `wskit shell revert` | Shows what goes back; with `--apply --approve-plan VALUE` it does that |
| `wskit shell explain` | Says what the part does and why |

- **Options:** This version always uses the default of `shell.prompt`. The
  commands refuse `--config` with exit status 2.
- **Your own plugin list:** If `~/.zsh_plugins.txt` exists with other content and
  `wskit` did not write it, `apply` changes nothing and exits with status 2. Move
  the file away first.
- **A block that `wskit` did not write:** If `~/.zshrc` already holds a block with
  the marks of the kit, no journal of the kit knows it, and it is not exactly what
  `wskit` would write, `apply` changes nothing and exits with status 2. The message
  names the lines and does not show what is in them. Copy what you need to another
  place in the file, delete the lines with both marks, and start again. A block that
  is exactly as `wskit` writes it is taken over. An undo then leaves it.
- **An edited block:** If you changed a line inside the block, `apply` changes
  nothing and exits with status 6. Your own lines outside the block stay.
- **A file that an undo left:** When an apply fails, `wskit` puts the files back. A
  file that you changed in the meantime stays as it is. The next `apply` does not
  take it for its own: it changes nothing, exits with status 6, names the file and
  says why. Move the plugin list away, or delete the block with both marks, and
  start again.
- **A link:** If `~/.zshrc` or `~/.zsh_plugins.txt` is a symbolic link, `apply`
  changes nothing and exits with status 2.
- **A folder that others can write in:** If the group or everybody can write in
  `~/.local`, in `~/.local/state` or in a folder above, `apply` and the undo
  change nothing and exit with status 2, because somebody could replace the
  journal. The preview and the message name the command, for example
  `chmod g-w ~/.local`. Ubuntu makes such folders with plain `mkdir`. If
  `~/.local/state` is still missing, the command makes it too, because another
  program such as `mise` could make it first and leave it open.

## How to undo

`wskit shell revert` brings back exactly what was there before the first apply:
content, permissions, owner and attributes. `VALUE` comes from the preview:

```sh
wskit shell revert
wskit shell revert --apply --approve-plan VALUE
```

**If you edited `~/.zshrc` since,** it does not bring the old file back. It takes
out only the block from `# BEGIN wskit-shell` to `# END wskit-shell`. Every other
line, the permissions and the owner stay as they are now. The preview says so:
`take out`, with the lines. If you deleted the whole block yourself, the file
stays as it is, and the undo removes only the plugin list.

It changes nothing, names the file and exits with status 6 when:

- **the block was changed:** The message names its lines. Repair them, or delete
  the block yourself. Then run the undo again.
- **`~/.zshrc` is a link now, has a second name or is gone.**
- **the plugin list was changed:** Move your version away, then run the undo
  again.
- **`agent-placement` wrote into `~/.zshrc` later:** The message names the
  command that undoes `agent-placement`. Run that first.

`wskit revert --to baseline` undoes `shell` too. With changes of more than one
part it names a command for each, in the order in which they work.

## How to test the block

- **In isolation:** To test the managed block without running unrelated lines
  from your `~/.zshrc`:

  ```zsh
  CLAUDECODE=1 zsh -f -i -c '
    eval "$(awk "/^# BEGIN wskit-shell$/{f=1;next}/^# END wskit-shell$/{f=0}f" ~/.zshrc)"
    alias ll 2>/dev/null
  '
  ```

  This exits non-zero when interactive extras are skipped.
