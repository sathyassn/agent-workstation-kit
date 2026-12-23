package machineidentity

import (
	"errors"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Sentinel errors returned by the machine-identity unit.
var (
	ErrInvalidConfig    = errors.New("machine-identity: invalid configuration")
	ErrHostsConflict    = errors.New("machine-identity: conflicting non-loopback entry in /etc/hosts")
	ErrInvalidMarkers   = errors.New("machine-identity: invalid managed block markers")
	ErrPlanUnknown      = errors.New("machine-identity: unknown plan id")
	ErrPlanDrifted      = errors.New("machine-identity: host state drifted since plan")
	ErrBackupMissing    = errors.New("machine-identity: missing revert backup")
	ErrChecksumMismatch = errors.New("machine-identity: backup checksum mismatch")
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
