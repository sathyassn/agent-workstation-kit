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

Interactive extras (`antidote` plugins, `compinit`, prompt integration,
`SHARE_HISTORY`, and interactive aliases `ll`/`gst`) are wrapped in:

```zsh
if [[ -o interactive && -z "${CLAUDECODE+x}" && -z "${AGENT_NONINTERACTIVE+x}" ]]; then
  ...
fi
```

When `CLAUDECODE` or `AGENT_NONINTERACTIVE` is set in the environment (even to
an empty string such as `CLAUDECODE=`), interactive extras do not load, keeping
agent tool shells fast and predictable.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run `wskit verify shell`
  (checks the managed block, the `CLAUDECODE` guard, and `~/.zsh_plugins.txt`).
  To test the managed block directly in isolation without running unrelated lines
  from your `~/.zshrc`:

  ```zsh
  CLAUDECODE=1 zsh -f -i -c '
    eval "$(awk "/^# BEGIN wskit-shell$/{f=1;next}/^# END wskit-shell$/{f=0}f" ~/.zshrc)"
    alias ll 2>/dev/null
  '
  ```

  This exits non-zero when interactive extras are skipped.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run `wskit revert shell`
  to restore `~/.zshrc` byte-for-byte from its pre-apply backup and remove
  `~/.zsh_plugins.txt` if `apply` created it.
