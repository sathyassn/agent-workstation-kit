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
- **`shell.prompt` option:** `default` (built-in prompt), `starship` (loads
  `starship init zsh` when installed, inside the interactive guard), or `none`.

## Agent-shell guard (`CLAUDECODE`)

Core environment lines (Homebrew `shellenv` on macOS, `$HOME/.local/bin` on
`PATH`, `EDITOR`/`PAGER`, and `mise activate zsh`) always load so agent tool
shells find installed runtimes and CLIs.

Interactive extras (`antidote` plugins, `compinit`, prompt integration,
`SHARE_HISTORY`, and interactive aliases `ll`/`gst`) are wrapped in:

```zsh
if [[ -o interactive && -z "${CLAUDECODE:-}" && -z "${AGENT_NONINTERACTIVE:-}" ]]; then
  ...
fi
```

When `CLAUDECODE` (or `AGENT_NONINTERACTIVE`) is set, interactive extras do not
load, keeping agent tool shells fast and predictable.

## How to verify and undo

- **Verify:** Run `wskit verify shell` (checks the managed block, the
  `CLAUDECODE` guard, and `~/.zsh_plugins.txt`), or test directly with
  `CLAUDECODE=1 zsh -f -i -c 'source ~/.zshrc; alias ll'` (exits non-zero when
  extras are skipped).
- **Undo:** Run `wskit revert shell` to restore `~/.zshrc` byte-for-byte from
  its pre-apply backup and remove `~/.zsh_plugins.txt` if `apply` created it.
