package packages

import (
	"errors"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Sentinel errors returned by the packages unit.
var (
	ErrInvalidConfig         = errors.New("packages: invalid configuration")
	ErrPinUnavailable        = errors.New("packages: pinned package version unavailable from source")
	ErrMaskFailed            = errors.New("packages: failed to mask S5-guarded service before install")
	ErrPlanUnknown           = errors.New("packages: unknown plan id")
	ErrPlanDrifted           = errors.New("packages: host state drifted since plan")
	ErrBackupMissing         = errors.New("packages: missing revert backup")
	ErrPackageManagerMissing = errors.New("packages: package manager binary not found")
	ErrInstallFailed         = errors.New("packages: pinned package install failed")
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
