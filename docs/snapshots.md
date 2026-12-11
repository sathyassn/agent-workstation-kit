# Snapshots unit: best-effort filesystem snapshots on Linux

[Documentation home](README.md) · [Linux setup](02-linux-setup.md)

The `snapshots` unit (`EPC-020`, root scope on Linux, depends on `baseline`)
takes best-effort copy-on-write filesystem snapshots at baseline and stable
points where supported (`btrfs` or `zfs`).

## Design guarantees (EPC-020 AC-1)

- **Snapshot results never change the exit code:** If the target filesystem
  does not support native snapshots (for example `ext4`), or if a best-effort
  snapshot attempt fails, the unit records the outcome (`unsupported` or
  `failed`) in `/etc/wskit/snapshots.toml`, emits an informational or warning
  event, and returns success so setup continues cleanly.
- **Revert never depends on snapshots:** `wskit snapshots revert` restores or
  removes only `/etc/wskit/snapshots.toml` using pre-validated engine backups
  and never invokes `btrfs`, `zfs`, or any snapshot rollback command.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit snapshots verify` to confirm `/etc/wskit/snapshots.toml` records the
  latest baseline or stable-point attempt.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit snapshots revert` to restore or remove `/etc/wskit/snapshots.toml`.
  Revert is retry-safe if interrupted mid-way.
