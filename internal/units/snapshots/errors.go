package snapshots

import "errors"

// Sentinel errors returned by the snapshots unit.
var (
	// ErrInvalidConfig reports an invalid backend, label, target, dest_dir, or max_keep.
	ErrInvalidConfig = errors.New("snapshots: invalid configuration")

	// ErrPlanUnknown reports an unknown or evicted plan ID.
	ErrPlanUnknown = errors.New("snapshots: unknown plan ID")

	// ErrPlanDrifted reports that live state changed since Plan or Apply.
	ErrPlanDrifted = errors.New("snapshots: state drifted since plan")

	// ErrPlanBlocked reports an Apply attempt against a blocked plan.
	ErrPlanBlocked = errors.New("snapshots: plan is blocked")

	// ErrBackupMissing reports a missing backup needed for Revert.
	ErrBackupMissing = errors.New("snapshots: backup missing for revert")

	// ErrChecksumMismatch reports a backup whose digest does not match the receipt.
	ErrChecksumMismatch = errors.New("snapshots: backup digest mismatch")
)
