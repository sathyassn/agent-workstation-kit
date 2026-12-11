package doctor

import (
	"errors"
	"fmt"
)

// Sentinel errors returned by the doctor unit.
var (
	ErrInvalidConfig    = errors.New("invalid doctor configuration")
	ErrUntrustedPath    = errors.New("untrusted doctor path or ancestor")
	ErrPlanUnknown      = errors.New("unknown doctor plan id")
	ErrPlanDrifted      = errors.New("host state drifted since doctor plan")
	ErrPlanBlocked      = errors.New("doctor plan is blocked")
	ErrBackupMissing    = errors.New("doctor revert backup missing")
	ErrChecksumMismatch = errors.New("doctor backup checksum mismatch")
	ErrProviderNotWired = errors.New("doctor audit provider not wired")
	ErrDriftDetected    = errors.New("live state differs from receipts")
)

// ExitCodeDrift is the SPC-001 / EPC-022 AC-1 exit code when live state
// differs from recorded receipts.
const ExitCodeDrift = 6

// DriftAction names an operator choice for resolving per-unit drift (AC-3).
type DriftAction string

// Supported per-unit drift resolution choices (AC-3).
const (
	DriftActionAdopt   DriftAction = "adopt"
	DriftActionReapply DriftAction = "re-apply"
	DriftActionIgnore  DriftAction = "ignore"
)

// AllDriftActions returns the three supported drift choices in canonical order.
func AllDriftActions() [3]DriftAction {
	return [3]DriftAction{DriftActionAdopt, DriftActionReapply, DriftActionIgnore}
}

// UnitDrift describes one difference between recorded receipts and live state.
type UnitDrift struct {
	Unit     string        `json:"unit"`
	Field    string        `json:"field"`
	Expected string        `json:"expected"`
	Actual   string        `json:"actual"`
	Choices  []DriftAction `json:"choices"`
}

// DriftError wraps ErrDriftDetected with exit code 6 and each named difference.
type DriftError struct {
	Differences []UnitDrift
}

// Error summarises the detected drift count.
func (e *DriftError) Error() string {
	return fmt.Sprintf("%s (%d difference(s))", ErrDriftDetected, len(e.Differences))
}

// Unwrap returns ErrDriftDetected so errors.Is matches this error.
func (e *DriftError) Unwrap() error { return ErrDriftDetected }

// ExitCode returns 6 per EPC-022 AC-1.
func (e *DriftError) ExitCode() int { return ExitCodeDrift }
