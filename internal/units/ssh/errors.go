package ssh

import (
	"errors"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Sentinel errors returned by the ssh unit.
var (
	ErrInvalidConfig       = errors.New("ssh: invalid configuration")
	ErrDeadManRequired     = errors.New("ssh: dead-man timer must be armed before ssh apply or revert")
	ErrValidationFailed    = errors.New("ssh: sshd -t configuration validation failed")
	ErrPolicyViolation     = errors.New("ssh: effective sshd policy violates hardened requirements")
	ErrMeshListenerSevered = errors.New("ssh: revert would sever the proven mesh-VPN listener")
	ErrPlanUnknown         = errors.New("ssh: unknown plan id")
	ErrPlanDrifted         = errors.New("ssh: host state drifted since plan")
	ErrBackupMissing       = errors.New("ssh: missing revert backup")
	ErrChecksumMismatch    = errors.New("ssh: backup checksum mismatch")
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
