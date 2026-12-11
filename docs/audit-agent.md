# Audit-agent unit: S8b agent-account checks and summary export

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The `audit-agent` unit (`EPC-022`, `ScopeUser` on Linux and macOS, depends on
`shell`, `tools`, `agent-settings`, and `mcp`) runs the S8b agent-account
checks via a dependency-unit verifier and writes a redacted, non-authoritative
summary JSON under the agent account.

## Security and trust invariants

- **Agent-owned records are never authority for root steps:** The summary JSON
  written by `audit-agent` (`latest.json`) is strictly informational and must
  never gate `stable` tagging or any root-owned action. Root-scope verification
  (`EPC-023`) checks unit receipts live.
- **Fail-closed dependency verification:** `OSHost.RunAgentChecks` requires a
  wired `DependencyVerifier` for upstream S8b units (`shell`, `tools`,
  `agent-settings`, `mcp`) and never passes on bare file existence; when no
  verifier is wired, every required check reports unverified and fails closed.
- **Agent-account boundary:** `Plan`, `Apply`, and `Verify` refuse running as
  `root` (`uid == 0`) or as any user other than `audit_agent.agent_account`
  when configured (`ErrWrongAccount`).
- **Trusted export path and parent directory prerequisite:** `VerifyPathTrust`
  verifies that every existing ancestor directory of the export path is
  non-symlink, not group/world-writable (`&0o022 == 0`), and owned by `root` or
  the executing agent user. Because `engine.Engine.Apply` currently runs
  `backupOne` before `Unit.Apply` and requires the parent directory of each
  owned path to exist, `Plan` reports an explicit blocker when
  `~/.local/share/wskit/audit-agent` is absent (asking the operator to create it
  with mode `0700` first) so `Plan` and real-engine `Apply` agree. Automatic
  missing-parent handling in `backupOne` is tracked under `EPC-005`.
- **Redacted export and rollback:** `Apply` masks token-like patterns before
  writing `latest.json` (`0600`). If any required S8b check fails, `Apply` fails
  closed with `ErrAuditFailed` and rolls back via `engine.Engine`.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit audit-agent verify` to confirm the agent account, redacted export
  file (`0600`), and passing non-authoritative summary record.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit audit-agent revert` to restore or remove the summary file with
  pre-validated backups and metadata (retry-safe if interrupted).
