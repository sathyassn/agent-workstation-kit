// Package snapshots implements the filesystem snapshots unit (EPC-020,
// contract.UnitSnapshots, root scope on Linux).
//
// It takes best-effort filesystem snapshots at baseline and stable points
// where supported (Btrfs or ZFS). Snapshot results never change the exit code,
// and revert never depends on snapshots.
package snapshots
