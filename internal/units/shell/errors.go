package shell

import (
	"errors"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Sentinel errors returned by the shell unit.
var (
	// ErrUnsupportedOS is returned when an unsupported OS name is supplied.
	ErrUnsupportedOS = errors.New("unsupported operating system")
	// ErrInvalidConfig is returned when shell configuration fails validation.
	ErrInvalidConfig = errors.New("invalid shell configuration")
	// ErrUnknownPlan is returned when Apply or Verify is called with an unknown PlanID.
	ErrUnknownPlan = errors.New("unknown plan")
	// ErrBlocked is returned when Apply is called on a plan with blockers.
	ErrBlocked = errors.New("plan is blocked")
	// ErrBackupMissing is returned when Revert needs a backup that is unavailable.
	ErrBackupMissing = errors.New("backup missing for revert")
	// ErrPlanDrifted is returned when a target changed between Plan and Apply or after Apply.
	ErrPlanDrifted = errors.New("target changed since plan")
	// ErrInvalidMarkers is returned when ~/.zshrc contains corrupt or unbalanced block markers.
	ErrInvalidMarkers = errors.New("corrupt managed block markers in .zshrc")
)

// ValidationError reports a configuration error bound to one exact field path.
type ValidationError struct {
	Field   contract.ConfigKey
	Message string
}

// Error formats the validation error with the exact field path.
func (e *ValidationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Field, e.Message)
}

// Unwrap lets callers match ValidationError with errors.Is(..., ErrInvalidConfig).
func (e *ValidationError) Unwrap() error { return ErrInvalidConfig }
