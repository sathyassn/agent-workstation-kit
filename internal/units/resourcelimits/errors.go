package resourcelimits

import "errors"

// Sentinel errors returned by the resource-limits unit.
var (
	ErrInvalidConfig          = errors.New("invalid resource-limits configuration")
	ErrInvalidTarget          = errors.New("invalid resource-limits target path")
	ErrInvalidReceipt         = errors.New("invalid or incomplete resource-limits receipt")
	ErrHostTooSmall           = errors.New("host RAM after reserve is below the 2 GiB minimum for an agent-work slice")
	ErrFreezeResearchRequired = errors.New("pressure-based freeze cannot be enabled until the research note records its hang risks")
	ErrPlanUnknown            = errors.New("unknown resource-limits plan")
	ErrPlanDrifted            = errors.New("resource-limits target files or host facts changed since plan or apply")
	ErrBackupMissing          = errors.New("backup or metadata missing for resource-limits revert")
	ErrChecksumMismatch       = errors.New("backup checksum differs from receipt before digest")
	ErrPreconditionFailed     = errors.New("resource-limits live precondition failed")
	ErrUnsupportedPlatform    = errors.New("unsupported platform for resource-limits")
	ErrScopeOccupied          = errors.New("job scope unit name is already occupied")
)
