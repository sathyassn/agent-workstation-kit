# Agent-settings unit: multi-home CLI settings, trust sync, and placeholders

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The `agent-settings` unit (`EPC-009`, `ScopeUser` on Linux and macOS, stage
`agent`, depends on `tools`) applies declared agent CLI settings across every
configured Claude Code, Codex, Grok, and `agy` config home while leaving the
agent manager's own Codex runtime home untouched.

## Managed defaults and invariants

- **No-prompts defaults (AC-3):**
  - Claude Code (`settings.json`): `permissions.defaultMode = "bypassPermissions"`
    with `skipDangerousModePermissionPrompt = true` (configurable to `default`
    or `plan`), and the user-scope Claude instructions route
    `pluginConfigs["cc-plugin-agents-md@builtin"].options.instructionFiles = "claude-md-and-agents-md"`
    (AC-13, TSK-051). The kit never writes `defaultMode` at project scope (AC-5).
  - Codex (`config.toml`): `approval_policy = "never"` and
    `default_permissions = ":workspace"`.
  - Grok (`config.toml`): `[ui] permission_mode = "auto"` (`always-approve` is
    opt-in only).
  - `agy` (`~/.gemini/antigravity-cli/settings.json`): `agentMode = "auto"` and
    the single narrow allow rule
    `command(regex:orca orchestration (worker-done|check|ask|reply|send)( .*)?)`
    (AC-9). `Verify` checks `agy`'s effective mode (AC-10), tolerating `agy`
    dropping `agentMode` when it still runs in `auto`.
- **Multi-home scope (AC-1, AC-4):** Every configured profile home receives the
  declared settings; the agent manager's own Codex runtime home is
  manager-owned and left unchanged.
- **Owner-allowlisted Codex folder trust (AC-6, helper):** `SyncCodexTrust` is
  an exported helper for `workspace` clone and `doctor` callers that trusts
  only repositories whose owner is in the configured allowlist, excluding
  third-party clones (not invoked automatically inside `Unit.Apply`; CLI and
  clone-hook wiring are tracked under `EPC-003` and `EPC-021`).
- **Claude Linux sandbox placeholders (AC-8, helper):** `ScanClaudePlaceholders`
  matches only 0-byte read-only regular files with the 11 exact protected names
  in `.claude`. `RemoveClaudePlaceholders` is an exported on-demand helper
  (never invoked automatically inside `Unit.Apply`) that refuses cleanup while
  any sandboxed process is active (`ErrSandboxActive`); callers must pass the
  live active-sandbox process count (on-demand CLI command wiring is tracked
  under `EPC-003`).
- **Missing home directory prerequisite:** Because `engine.Engine.Apply` runs
  `backupOne` before `Unit.Apply` (tracked under `EPC-005`), `Plan` reports an
  explicit blocker for any configured home directory that does not exist yet.
- **Undo and `agy` rewrite tolerance:** `Revert` pre-validates all backups and
  metadata before mutating any file and restores existing user files
  byte-for-byte with original mode and owner. When `agy` has rewritten its
  `settings.json` after apply, `Revert` removes only the kit-owned keys (and
  emits a warning) so normal `agy` rewrites never block reverting other homes.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit agent-settings verify` to confirm non-root execution, all managed
  settings files across every home, and effective `agy` mode.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit agent-settings revert` to restore or remove every managed settings
  file with pre-validated backups and metadata (retry-safe if interrupted).
