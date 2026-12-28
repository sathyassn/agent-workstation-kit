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
	// ErrBaselineImmutable reports an attempt to remove the baseline without an
	// undo that the engine admitted, or to undo the baseline of an account.
	ErrBaselineImmutable = errors.New("baseline: the record stays; only an approved undo of the administrator baseline removes it")
	// ErrNothingToUndo reports that this machine has no baseline record.
	ErrNothingToUndo = errors.New("baseline: there is no record to undo")
	// ErrReceiptWithoutRecord reports a public receipt whose record is gone.
	// Apply would replace it, and undo could then not put it back.
	ErrReceiptWithoutRecord = errors.New("baseline: there is a public receipt but no baseline record")
	// ErrRecordWithoutReceipt reports a baseline record whose public receipt is
	// gone. The journal refuses to write the receipt again.
	ErrRecordWithoutReceipt = errors.New("baseline: there is a baseline record but no public receipt")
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
