### Added

- `snapshots` unit (`internal/units/snapshots/`, `docs/snapshots.md`, EPC-020): adds the Linux root-scope Go snapshots unit for `contract.UnitSnapshots` resolving the filesystem backend and optional ZFS dataset read-only in `Plan`, running `btrfs`/`zfs` snapshot creation inside `tx.Run` containment in `Apply` (with `Describe.Irreversible`/`Plan.CannotUndo` declarations and idempotent repeat `Apply`), guaranteeing snapshot outcomes never change the exit code and revert never depends on snapshots (with `engine.Engine` apply/verify tests and unit-level interrupted-revert tests until `EPC-005` wires full engine revert).
  ([#83](https://github.com/sathyassn/agent-workstation-kit/pull/83))
