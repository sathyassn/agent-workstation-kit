package accounts

import (
	"errors"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Sentinel errors returned by the accounts unit.
var (
	ErrInvalidConfig          = errors.New("accounts: invalid configuration")
	ErrSignInAccountProtected = errors.New("accounts: refusing to remove the sign-in account")
	ErrArchiveRequired        = errors.New("accounts: home archive must exist and verify before account removal")
	ErrPlanUnknown            = errors.New("accounts: unknown plan id")
	ErrPlanDrifted            = errors.New("accounts: host state drifted since plan")
	ErrBackupMissing          = errors.New("accounts: missing revert backup")
	ErrChecksumMismatch       = errors.New("accounts: checksum mismatch")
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
