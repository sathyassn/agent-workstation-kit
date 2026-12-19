package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/redact"
)

// DriftChoice is the operator's decision for a unit with reported drift.
type DriftChoice string

// Decisions the operator can make when setup finds drift.
const (
	DriftAdopt   DriftChoice = "adopt"
	DriftReapply DriftChoice = "re-apply"
	DriftIgnore  DriftChoice = "ignore"
)

// Drift errors identify a required decision or an invalid choice.
var (
	ErrDriftFound   = errors.New("managed state has drifted")
	ErrAdoptPending = errors.New("adopt the live state into the configuration before applying")
	ErrDriftChoice  = errors.New("invalid drift choice")
)

// DriftError carries the unit's drift details and the available choices.
type DriftError struct {
	Unit    contract.UnitID
	Details []string
}

func (err *DriftError) Error() string {
	return fmt.Sprintf("%s: %s: %s. Choose %s, %s or %s", ErrDriftFound, err.Unit,
		strings.Join(err.Details, "; "), DriftAdopt, DriftReapply, DriftIgnore)
}

func (err *DriftError) Unwrap() error { return ErrDriftFound }

// Status reports the unit's live state. Units check drift within their owned
// settings, including marked blocks in shared files.
func (e *Engine) Status(ctx context.Context, u contract.Unit) (_ contract.Status, err error) {
	defer redactReturnedError(&err)
	status, err := u.Status(ctx)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if status.Unit != "" && status.Unit != u.ID() {
		return contract.Status{}, fmt.Errorf("%w: status names %s for %s", ErrUnitMismatch, status.Unit, u.ID())
	}
	status.Unit = u.ID()
	if status.Drift != nil {
		drift := make([]string, len(status.Drift))
		for i, detail := range status.Drift {
			drift[i] = redact.Line(detail)
		}
		status.Drift = drift
	}
	return status, nil
}

// driftDecision checks live status under the host lock, before the engine
// backs up or mutates unit targets. The caller retries with a fresh plan when
// adopting. An ignore decision leaves the unit's receipts and host alone.
func (e *Engine) driftDecision(ctx context.Context, u contract.Unit, choice DriftChoice) (apply bool, err error) {
	status, err := e.Status(ctx, u)
	if err != nil {
		return false, err
	}
	if len(status.Drift) == 0 {
		return choice != DriftIgnore && choice != DriftAdopt, nil
	}
	report := &DriftError{Unit: u.ID(), Details: status.Drift}
	switch choice {
	case DriftReapply:
		return true, nil
	case DriftAdopt:
		return false, errors.Join(report, ErrAdoptPending)
	case DriftIgnore:
		dir := filepath.Join(e.opts.JournalDir, "accepted-drift")
		if !u.ID().Valid() {
			return false, fmt.Errorf("record accepted drift: %w", ErrUnitMismatch)
		}
		if err := e.mkdirDurable(dir); err != nil {
			return false, err
		}
		run, err := newRunID()
		if err != nil {
			return false, err
		}
		return false, e.writeJSON(filepath.Join(dir, string(run)+jsonExt), struct {
			Unit    contract.UnitID `json:"unit"`
			Choice  DriftChoice     `json:"choice"`
			Details []string        `json:"details"`
		}{Unit: u.ID(), Choice: choice, Details: status.Drift})
	default:
		return false, report
	}
}
