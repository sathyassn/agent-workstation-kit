# Audit-agent unit: S8b agent-account checks and stable gate

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The `audit-agent` unit (`EPC-022`, `ScopeUser` on Linux and macOS, depends on
`shell`, `tools`, `agent-settings`, and `mcp`) runs the S8b agent-account
checks and writes a redacted public-export summary JSON that gates `stable`
tagging (EPC-022 AC-4).

## Security and AC-4 invariants

- **Agent-account boundary:** `Plan`, `Apply`, and `Verify` refuse running as
  `root` (`uid == 0`) or as any user other than `audit_agent.agent_account`
  when configured (`ErrWrongAccount`).
- **Trusted export path:** `VerifyPathTrust` verifies that every existing
  ancestor directory of the export path is non-symlink, not group/world-writable
  (`&0o022 == 0`), and owned by `root` or the executing agent user.
- **Redacted export and `stable` gate:** `Apply` masks token-like patterns
  before writing the `0600` summary JSON (`latest.json`). If any required S8b
  check fails, `Apply` fails closed with `ErrAuditFailed` and rolls back via
  `engine.Engine`. `StableGateReady` returns `true` only after a verified
  passing export is present.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit audit-agent verify` to confirm the agent account, redacted export
  file (`0600`), and AC-4 `stable` gate.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit audit-agent revert` to restore or remove the public export summary
  with pre-validated backups and metadata (retry-safe if interrupted).
