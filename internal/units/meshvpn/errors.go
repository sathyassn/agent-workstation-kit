package meshvpn

import "errors"

// Sentinel errors returned by the mesh-vpn unit.
var (
	// ErrInvalidConfig reports an invalid tailnet, tag, hostname, or boolean setting.
	ErrInvalidConfig = errors.New("meshvpn: invalid configuration")

	// ErrPlanUnknown reports an unknown or evicted plan ID.
	ErrPlanUnknown = errors.New("meshvpn: unknown plan ID")

	// ErrPlanDrifted reports that live config or daemon state changed since Plan or Apply.
	ErrPlanDrifted = errors.New("meshvpn: state drifted since plan")

	// ErrPlanBlocked reports an Apply attempt against a blocked plan.
	ErrPlanBlocked = errors.New("meshvpn: plan is blocked")

	// ErrBackupMissing reports a missing backup needed for Revert.
	ErrBackupMissing = errors.New("meshvpn: backup missing for revert")

	// ErrChecksumMismatch reports a backup whose digest does not match the receipt.
	ErrChecksumMismatch = errors.New("meshvpn: backup digest mismatch")
)
