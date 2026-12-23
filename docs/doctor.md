# Doctor unit: read-only host audit, drift detection, and reboot plan

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The `doctor` unit (`EPC-022`, `ScopeRoot` on Linux and macOS, stage `audit`,
`depends = []`) runs read-only host and unit checks, detects drift against
recorded receipts, evaluates OS end-of-support windows and declared fleet
policies, writes a `0600` masked full report to the root log folder and a
`0600` redacted summary to the public export, and builds read-only coordinated
reboot plans.

## What `wskit doctor` checks in this version

`wskit doctor` and `wskit doctor verify` run one read-only check: whether
`/var/crash` on Linux holds `*.crash` reports. The checks described in the
sections below are built in the unit but not yet reachable from the command.

| Result | Plain line | JSON `status` | JSON `ok` | Exit |
|---|---|---|---|---|
| No crash reports | `PASS` | `ok` | `true` | 0 |
| Crash reports found | `FAIL` | `alarm` | `false` | 1 |
| Not checked (not Linux, or no `/var/crash`) | `SKIP` | `skipped` | `null` | 0 |

The JSON result has `schema_version` 2. Version 1 had no `status`, `scope` or
`host_audit`, and gave `"ok": true` for a skipped check.

A skipped check says nothing about the machine's health. For the full host
audit on Linux or macOS, a person runs the existing script, which the command
also names in its output:

```bash
sudo /bin/bash /opt/agent-workstation-kit/scripts/validate-host.sh AGENT_ACCOUNT
```

## Checks and invariants

- **Drift and exit code 6 (AC-1, AC-3):** When live state differs from recorded
  receipts, `Apply` commits the `0600` full report and redacted public export
  on disk (never rolling back the report) and records each difference with the
  `adopt`, `re-apply`, and `ignore` choices. Drift is surfaced through
  `Verify` (`doctor.drift`), `Status().Drift`, and `ReadDriftError` (returning
  `*DriftError` wrapping `ErrDriftDetected` with `ExitCode() == 6` for
  `EPC-003` CLI wiring).
- **90-day OS end-of-support warning (AC-2):** `EvaluateOSLifecycle` warns
  within 90 days of an OS end-of-support date and fails once past it.
- **Dual output and masking (AC-7, partial):** `Apply` runs `RedactString`
  over the final serialised bytes of both reports and the emitted summary event
  (masking bearer, GitHub, GitLab, Slack, Tailscale, AWS, API-key, password,
  and PEM private-key patterns) before writing `0600` files at
  `/var/log/agent-workstation-kit/doctor/latest.json` and
  `/var/lib/agent-workstation-kit/export/doctor-latest.json` on Linux (or
  `/Library/Logs/agent-workstation-kit/doctor/latest.json` and
  `/Library/Application Support/agent-workstation-kit/export/doctor-latest.json`
  on macOS). AC-7 per-run `<run-id>/` directory layout and `latest` pointer
  are deferred to a follow-up task.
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
  `VerifyRootPathTrust` requires every existing ancestor directory to be
  non-symlink, root-owned (`uid == 0`), and not world-writable (allowing stock
  `0775` OS log roots such as `/var/log` and `/Library/Logs`), while enforcing
  strict non-group/world-writable permissions (`0755`/`0700`) on the kit-owned
  directory itself. Because `engine.Engine.Apply` runs `backupOne` before
  `Unit.Apply` (tracked under `EPC-005`), `Plan` reports an explicit blocker
  when either parent directory does not exist yet.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit doctor verify` to confirm root path trust, `0600` permissions, and
  valid redacted JSON on both the full report and public export.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit doctor revert` to restore or remove both files with pre-validated
  backups and metadata (retry-safe if interrupted).
