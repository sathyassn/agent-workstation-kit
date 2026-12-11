package auditagent

import "errors"

// Sentinel errors returned by the audit-agent unit.
var (
	// ErrInvalidConfig reports an invalid config value or unknown config key.
	ErrInvalidConfig = errors.New("audit-agent: invalid configuration")

	// ErrWrongAccount reports running audit-agent as root or as a different user
	// than the configured agent account.
	ErrWrongAccount = errors.New("audit-agent: wrong executing account")

	// ErrUntrustedPath reports a symlinked, non-owned, or group/world-writable
	// export path or ancestor directory.
	ErrUntrustedPath = errors.New("audit-agent: untrusted export path or directory")

	// ErrAuditFailed reports that one or more required S8b agent checks failed.
	ErrAuditFailed = errors.New("audit-agent: one or more agent checks failed")

	// ErrPlanUnknown reports an unknown or evicted plan ID.
	ErrPlanUnknown = errors.New("audit-agent: unknown plan ID")

	// ErrPlanDrifted reports that live state changed since Plan or Apply.
	ErrPlanDrifted = errors.New("audit-agent: state drifted since plan")

	// ErrPlanBlocked reports an Apply attempt against a blocked plan.
	ErrPlanBlocked = errors.New("audit-agent: plan is blocked")

	// ErrBackupMissing reports a missing backup needed for Revert.
	ErrBackupMissing = errors.New("audit-agent: backup missing for revert")

	// ErrChecksumMismatch reports a backup whose digest does not match the receipt.
	ErrChecksumMismatch = errors.New("audit-agent: backup digest mismatch")
)
