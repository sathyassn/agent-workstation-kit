package workloads

import "errors"

// Sentinel errors returned by the workloads unit.
var (
	// ErrInvalidConfig reports an invalid account, runtime, boolean, or unknown key.
	ErrInvalidConfig = errors.New("workloads: invalid configuration")

	// ErrDockerGroupForbidden reports that the agent account belongs to the
	// root-equivalent docker group on Linux.
	ErrDockerGroupForbidden = errors.New("workloads: agent account must not belong to the docker group")

	// ErrSubordinateIDsMissing reports missing /etc/subuid or /etc/subgid ranges
	// required for rootless containers on Linux.
	ErrSubordinateIDsMissing = errors.New("workloads: missing subordinate UID/GID ranges")

	// ErrUntrustedBinary reports a runtime binary or parent directory that fails
	// ownership or writability checks.
	ErrUntrustedBinary = errors.New("workloads: untrusted runtime binary or parent directory")

	// ErrPlanUnknown reports an unknown or evicted plan ID.
	ErrPlanUnknown = errors.New("workloads: unknown plan ID")

	// ErrPlanDrifted reports that live state changed since Plan or Apply.
	ErrPlanDrifted = errors.New("workloads: state drifted since plan")

	// ErrPlanBlocked reports an Apply attempt against a blocked plan.
	ErrPlanBlocked = errors.New("workloads: plan is blocked")

	// ErrBackupMissing reports a missing backup needed for Revert.
	ErrBackupMissing = errors.New("workloads: backup missing for revert")

	// ErrChecksumMismatch reports a backup whose digest does not match the receipt.
	ErrChecksumMismatch = errors.New("workloads: backup digest mismatch")
)
