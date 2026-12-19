package mcp

import (
	"errors"
	"fmt"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Sentinel errors returned by the mcp unit.
var (
	ErrInvalidConfig         = errors.New("mcp: invalid configuration")
	ErrUnknownServer         = errors.New("mcp: unknown server in catalog")
	ErrUnpinnedVersion       = errors.New("mcp: stdio server must be pinned to an exact version")
	ErrChatConnectorDisabled = errors.New("mcp: chat-account connectors are off by default in coding-agent sessions")
	ErrServerCollision       = errors.New("mcp: server id collides with existing user-defined server")
	ErrInvalidMarkers        = errors.New("mcp: invalid managed block markers")
	ErrPlanUnknown           = errors.New("mcp: unknown plan id")
	ErrPlanBlocked           = errors.New("mcp: plan has unresolved blockers")
	ErrPlanDrifted           = errors.New("mcp: host state drifted since plan")
	ErrBackupMissing         = errors.New("mcp: missing revert backup")
	ErrChecksumMismatch      = errors.New("mcp: backup checksum mismatch")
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
