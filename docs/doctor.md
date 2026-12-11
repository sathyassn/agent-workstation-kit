# Doctor unit: read-only host audit, drift detection, and reboot plan

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The `doctor` unit (`EPC-022`, `ScopeRoot` on Linux and macOS, stage `audit`,
`depends = []`) runs read-only host and unit checks, detects drift against
recorded receipts, evaluates OS end-of-support windows and declared fleet
policies, writes a `0600` masked full report to the root log folder and a
`0600` redacted summary to the public export, and builds read-only coordinated
reboot plans.

## Checks and invariants

- **Drift and exit code 6 (AC-1, AC-3):** When live state differs from recorded
  receipts, `Apply` returns `*DriftError` wrapping `ErrDriftDetected` with
  `ExitCode() == 6`, naming each difference and listing the `adopt`, `re-apply`,
  and `ignore` choices without overwriting manual changes.
- **90-day OS end-of-support warning (AC-2):** `EvaluateOSLifecycle` warns
  within 90 days of an OS end-of-support date and fails once past it.
- **Dual output and masking (AC-7):** `Apply` masks token and password patterns
  before writing the `0600` full report (`/var/log/agent-workstation-kit/doctor/latest.json`
  on Linux; `/Library/Logs/agent-workstation-kit/doctor/latest.json` on macOS)
  and the `0600` redacted public export summary (`/var/lib/agent-workstation-kit/export/doctor-latest.json`
  on Linux; `/Library/Application Support/agent-workstation-kit/export/doctor-latest.json`
  on macOS).
- **Declared-policy and health diagnostics (AC-8 to AC-12):**
  - Recognises configured remote-desktop services and declared grants while
    failing undeclared ones.
  - Reports Linux outside-ceiling processes by scope count with a restart hint
    and macOS agent-work QoS status.
  - Treats cold swap without memory pressure as clean on Linux and warns on
    long uptime with pressure.
  - Diagnoses slow DNS (`>= 1s` warning; `>= 2s` Codex proxy risk) only when
    timing evidence is present, reporting `insufficient_evidence` otherwise.
  - `BuildRebootPlan` produces a read-only coordinated reboot plan that
    overrides inhibitors only after the pause steps.
- **Fail-closed default host and root path trust:** `OSHost.CollectHostAudit`
  fails closed with `ErrProviderNotWired` until an `AuditProvider` is wired.
  `VerifyRootPathTrust` requires every existing ancestor directory of the
  report and export paths to be non-symlink, not group/world-writable, and
  strictly root-owned (`uid == 0`). Because `engine.Engine.Apply` runs
  `backupOne` before `Unit.Apply` (tracked under `EPC-005`), `Plan` reports an
  explicit blocker when either parent directory does not exist yet.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit doctor verify` to confirm root path trust, `0600` permissions, and
  valid redacted JSON on both the full report and public export.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit doctor revert` to restore or remove both files with pre-validated
  backups and metadata (retry-safe if interrupted).
