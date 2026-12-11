package agentctl

import "errors"

// Sentinel errors returned by the agentctl unit.
var (
	// ErrInvalidConfig reports an invalid account, binary path, subcommand, or unknown key.
	ErrInvalidConfig = errors.New("agentctl: invalid configuration")

	// ErrUnsupportedOS reports attempting to run the Linux-only agentctl unit on another OS.
	ErrUnsupportedOS = errors.New("agentctl: supported on Linux only")

	// ErrUntrustedBinary reports a binary or ancestor directory that is not root-owned
	// and non-group/world-writable, or whose basename is not agentctl.
	ErrUntrustedBinary = errors.New("agentctl: untrusted binary or parent directory")

	// ErrInvalidSudoers reports a sudoers rule that violates EPC-019 AC-1 invariants
	// (such as naming wskit or wildcards) or fails visudo -c -f validation.
	ErrInvalidSudoers = errors.New("agentctl: invalid sudoers rule")

	// ErrPlanUnknown reports an unknown or evicted plan ID.
	ErrPlanUnknown = errors.New("agentctl: unknown plan ID")

	// ErrPlanDrifted reports that live state changed since Plan or Apply.
	ErrPlanDrifted = errors.New("agentctl: state drifted since plan")

	// ErrPlanBlocked reports an Apply attempt against a blocked plan.
	ErrPlanBlocked = errors.New("agentctl: plan is blocked")

	// ErrBackupMissing reports a missing backup needed for Revert.
	ErrBackupMissing = errors.New("agentctl: backup missing for revert")

	// ErrChecksumMismatch reports a backup whose digest does not match the receipt.
	ErrChecksumMismatch = errors.New("agentctl: backup digest mismatch")
)
