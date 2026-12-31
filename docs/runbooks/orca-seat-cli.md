# Orca CLI calls for agent seats: orca-seat-cli

[Documentation home](../README.md)

`orca-seat-cli` lets a sandboxed agent seat run six Orca CLI calls outside
Claude Code's sandbox, and nothing else. `orca-seat-cli-install` installs,
verifies and reverts it. Both run on Linux and macOS.

## Purpose

Claude Code's sandbox blocks the Orca CLI's local socket, so the Orca CLI must
run outside it. Excluding `orca *` from the sandbox lets a sandboxed session
run every Orca command unsandboxed: closing terminals, removing worktrees,
starting workers, posting to chat, driving the browser. A seat needs far less.

The managed Claude settings (`internal/units/agentsettings`) now also exclude
`orca-seat-cli *`. `orca *` stays until the owner decides to drop it; while it
stays, the wrapper adds a narrow option but narrows nothing. Each exclusion in
that package carries its reason and undo.

## Allowed commands

The first two arguments must be one of these pairs, exactly. Each flag may
appear once and must be on the pair's list; anything else exits 2 before the
Orca CLI is looked up.

| Call | Flags |
| --- | --- |
| `orchestration check` | `--terminal`, `--run`, `--ack`, `--unread`, `--peek`, `--all`, `--types`, `--format`, `--wait`, `--timeout-ms`, `--retry-request`, `--json`, `--full`, `--help` |
| `orchestration reply` | `--id`, `--body`, `--body-file -` (stdin only), `--run`, `--from`, `--retry-request`, `--json`, `--full`, `--help` |
| `orchestration send` | `--subject`, `--to` (`run:`, `dispatch:`, `orca_session_id:` or `term_` only), `--for`, `--run`, `--from`, `--body`, `--body-file -`, `--type` (not `dispatch`), `--priority`, `--thread-id`, `--task-id`, `--dispatch-id`, `--outcome`, `--files-modified`, `--report-path`, `--phase`, `--retry-request`, `--interrupt`, `--delivery`, `--json`, `--full`, `--help` |
| `terminal create` | `--worktree`, `--title`, `--keep-open`, `--json`, `--help` |
| `terminal send` | `--terminal`, `--text`, `--enter`, `--interrupt`, `--wait-submit`, `--retry-request`, `--json`, `--help` |
| `terminal read` | `--terminal`, `--cursor`, `--limit`, `--screen`, `--json`, `--help` |

Left out on purpose:

- `--pairing-code`, `--environment`, `--on`, `--on-client`: they send the call
  to another Orca server.
- `--file`, and `--body-file` with a path: the Orca CLI would read a file
  outside the sandbox and send it on.
- `--payload`, `--chat`, `--item`, `--dispatch-capability`, `--type dispatch`,
  `--to bot:...` and group addresses such as `@all`.
- `terminal create --command`, `--shell` and `--focus`.
- Every other subcommand, such as `terminal close`, `orchestration
  worker-start`, `bot ...` and `worktree ...`.

Values are checked too: identifiers and numbers by pattern, choices by list.
No value may start with `-`, so a value cannot be read as a flag. The one
exception is `--body-file`, whose only accepted value is a single `-` (read the
body from stdin). Flags before the subcommand, `--flag=value` forms,
positional arguments, `--` and NUL bytes are refused.

## Running the Orca CLI

- It replaces itself with the Orca CLI through `execve`. There is no shell, so
  `$(...)`, `;`, `|` and quotes in a value reach Orca as text.
- `~` below is the home folder in the password database, not `$HOME`. `PATH`,
  `HOME` and `ORCA_CLI_COMMAND` never choose the Orca CLI.
- The Orca CLI is the first of these that resolves to a trusted file:

  | OS | Tried in order | Must resolve directly inside |
  | --- | --- | --- |
  | Linux | `~/.config/orca/linux-orca-cli-shim/orca` (what `orca` is in Orca terminals), `~/.local/bin/orca-ide` (Orca's AppImage launcher link) | `~/.config/orca/linux-orca-cli-shim`, `~/.cache/orca/appimage/launcher` |
  | macOS | `/Applications/Orca.app/Contents/Resources/bin/orca`, `~/Applications/Orca.app/Contents/Resources/bin/orca`, then links at `~/.local/bin/orca`, `/opt/homebrew/bin/orca` and `/usr/local/bin/orca` | `/Applications/Orca.app/Contents/Resources/bin`, `~/Applications/Orca.app/Contents/Resources/bin` |

  Trusted means the real path, links followed, is directly inside one of those
  folders, it is a regular file with the owner execute bit, and the file and
  its folder are owned by the account or root and not writable by group or
  others. The macOS bundle path has not yet been checked on a live Mac.
- The environment passed on drops `ORCA_PAIRING_CODE`, `ORCA_ENVIRONMENT`,
  `ORCA_CLI_COMMAND`, loader and runtime injection variables (`LD_*`,
  `DYLD_*`, `NODE_*`, `ELECTRON_*`, `PYTHON*`, `BASH_ENV`, `ENV`, exported
  shell functions, AppImage variables), and relative or empty `PATH` entries.
- Exit codes: 2 for a refused call, 3 when no trusted Orca CLI is found (a
  person must install or repair Orca), 1 when `execve` fails.

## Install, verify, revert

Build both commands into one folder (`go build -o BIN/ ./cmd/...`; the
trailing `/` makes `go build` write every command into `BIN`), then:

```text
BIN/orca-seat-cli-install plan     # what apply would change
BIN/orca-seat-cli-install apply    # copy to ~/.local/bin/orca-seat-cli, mode 755
BIN/orca-seat-cli-install verify   # PASS or FAIL
BIN/orca-seat-cli-install revert   # remove the copy if this unit manages it
```

`--source PATH` names another `orca-seat-cli` build; by default the installer
uses the one next to itself. Run `plan`, show it, and run `apply` only after a
person approves that preview.

Each command prints one line, `STATUS<TAB>message` (`PASS`, `FAIL` or
`INFO`), and exits 0 on success and 1 otherwise; usage errors exit 2. A file
system error becomes a `FAIL` line. Line breaks, tabs, backslashes and other
control characters in a message are escaped as `\n`, `\r`, `\t`, `\\`,
`\xNN` (an invalid byte or a code point below U+0100), `\uNNNN` (up to
U+FFFF) or `\UNNNNNNNN` (above U+FFFF), always at that fixed width, so a path
cannot split or forge a record.

`plan` runs the same folder checks as `apply`: the safety checks, and whether
this account may create files in `~/.local/bin` (write and search
permission), or in its nearest existing parent when it is missing. So `plan`
reports a refusal whenever `apply` would refuse for those reasons. A preview
cannot rule out every failure: a full disk, a file system error, or a folder
changed after the preview can still make `apply` fail, and it then prints a
`FAIL` line.

The unit replaces or removes only a file it manages: one identical to the
source build, or one that carries the managed marker
(`managed-by: orca-seat-cli-install ...`, built into every `orca-seat-cli`),
such as an older release. Any other file at `~/.local/bin/orca-seat-cli`, a
link or a file another account owns is left untouched by `plan`, `apply`,
`verify` and `revert`; move it away by hand first.

The unit installs a copy, not a link: sandboxed sessions may write inside the
workspace, so a link into a checkout could be edited from the sandbox and then
run outside it. `verify` fails when the copy is missing, differs from the
source build, has another mode, is a link or a foreign file, or sits in a
folder that is a link, is not a folder, or other accounts can write. A missing
`~/.local/bin` is created with mode 755 only when its nearest existing parent
is a folder no other account can write. `verify` does not need write access, so a
current copy in a read-only `~/.local/bin` still passes.

## Limits

- `terminal send` types text into an Orca terminal, and Orca terminals run
  outside the sandbox. A seat that may use `terminal send` can run commands
  there. The wrapper limits which Orca operations a seat can drive; it does
  not stop a seat from running commands in a terminal it may write to.
- The shell finds `orca-seat-cli` through `PATH`. A folder that sandboxed
  sessions can write and that comes before `~/.local/bin` in `PATH` would let a
  session put its own `orca-seat-cli` first.
- On Linux, Orca may create its shim folder group-writable (mode 775). The
  wrapper then skips the shim and uses the AppImage launcher link, or exits 3
  when that is not trusted either.
- The flag lists follow the Orca CLI's help at the time of writing. When Orca
  adds flags, they stay refused until they are added in
  `internal/orcaseat/allowlist.go`.
- The `agent-settings` unit that writes the Claude settings into every config
  home arrives with EPC-009; today `agentsettings.MergeClaudeSettings` renders
  the change and keeps every other key and entry.

Tests: `internal/orcaseat`, `internal/units/agentsettings`,
`cmd/orca-seat-cli` and `cmd/orca-seat-cli-install` (a fake exec and fake
homes under the test's temporary folder; no live Orca runtime).
