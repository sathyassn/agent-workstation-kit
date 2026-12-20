package baseline

import "errors"

// Sentinel errors returned by the baseline unit. They are sentinels for
// errors.Is and are never reassigned.
var (
	// ErrConfig reports invalid baseline unit options or inputs.
	ErrConfig = errors.New("baseline: invalid configuration")
	// ErrBaselineExists reports that a baseline already exists and cannot be
	// overwritten (ADR 0005 section 5).
	ErrBaselineExists = errors.New("baseline: record already exists and cannot be overwritten")
	// ErrBaselineImmutable reports an attempt to revert or remove the baseline
	// through unit revert rather than the documented uninstall.
	ErrBaselineImmutable = errors.New("baseline: record is immutable; remove kit state only via the documented uninstall")
	// ErrCorruptBaseline reports an unreadable, undecodable or digest-mismatched
	// baseline or public receipt record.
	ErrCorruptBaseline = errors.New("baseline: record is corrupt")
	// ErrPlanUnknown reports Apply, Verify or CheckPreconditions called with a
	// plan ID not produced by this unit instance.
	ErrPlanUnknown = errors.New("baseline: unknown plan id")
	// ErrPlanDrifted reports that baseline files changed between Plan and Apply
	// or CheckPreconditions.
	ErrPlanDrifted = errors.New("baseline: state drifted since plan")
)
