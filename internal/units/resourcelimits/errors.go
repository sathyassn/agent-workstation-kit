package resourcelimits

import "errors"

// Sentinel errors returned by the resource-limits unit.
var (
	ErrInvalidConfig    = errors.New("resource-limits: invalid configuration")
	ErrHostTooSmall     = errors.New("resource-limits: host memory is too small for an agent-work slice")
	ErrSmallReserve     = errors.New("resource-limits: override leaves less than the required memory reserve")
	ErrPrecondition     = errors.New("resource-limits: host precondition not met")
	ErrPlanUnknown      = errors.New("resource-limits: unknown plan id")
	ErrPlanDrifted      = errors.New("resource-limits: host state drifted since plan")
	ErrBackupMissing    = errors.New("resource-limits: missing revert backup")
	ErrChecksumMismatch = errors.New("resource-limits: backup checksum mismatch")
	ErrUnsafeTarget     = errors.New("resource-limits: target path is a symbolic link or unsafe")
)
