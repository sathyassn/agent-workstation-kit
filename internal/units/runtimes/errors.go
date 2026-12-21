package runtimes

import (
	"errors"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Sentinel errors returned by the runtimes unit.
var (
	ErrInvalidConfig    = errors.New("runtimes: invalid configuration")
	ErrPinUnavailable   = errors.New("runtimes: pinned version unavailable from source")
	ErrChecksumMismatch = errors.New("runtimes: checksum mismatch for pinned runtime")
	ErrPlanUnknown      = errors.New("runtimes: unknown plan id")
	ErrPlanDrifted      = errors.New("runtimes: host state drifted since plan")
	ErrBackupMissing    = errors.New("runtimes: missing revert backup")
	ErrMiseMissing      = errors.New("runtimes: mise binary not found")
	ErrInstallFailed    = errors.New("runtimes: locked runtime install failed")
	ErrFileTooLarge     = errors.New("runtimes: file exceeds the size limit")

	ErrRepoPinInvalid     = errors.New("runtimes: invalid repository toolchain pin")
	ErrRepoPinConflict    = errors.New("runtimes: conflicting repository toolchain pins")
	ErrRepoPinUnsupported = errors.New("runtimes: unsupported repository toolchain")
)

// ValidationError describes a rejected configuration value on a specific field.
type ValidationError struct {
	Field   contract.ConfigKey
	Message string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Field, e.Message)
}

func (e *ValidationError) Unwrap() error { return ErrInvalidConfig }
