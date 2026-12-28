package agentsettings

import "errors"

// Sentinel errors returned by the agent-settings unit.
var (
	ErrInvalidConfig = errors.New("invalid agent-settings configuration")
	ErrWrongAccount  = errors.New("agent-settings must run as the non-root agent account")
	ErrUntrustedPath = errors.New("untrusted agent-settings path or ancestor")
	// ErrSettingsUnreadable marks a settings file that wskit cannot read or
	// cannot edit safely.
	ErrSettingsUnreadable = errors.New("cannot use this settings file, and nothing was changed")

	ErrPlanUnknown      = errors.New("unknown agent-settings plan id")
	ErrPlanDrifted      = errors.New("host state drifted since agent-settings plan")
	ErrPlanBlocked      = errors.New("agent-settings plan is blocked")
	ErrBackupMissing    = errors.New("agent-settings revert backup missing")
	ErrChecksumMismatch = errors.New("agent-settings backup checksum mismatch")
	ErrSandboxActive    = errors.New("refusing placeholder cleanup while sandboxed process is active")
)
