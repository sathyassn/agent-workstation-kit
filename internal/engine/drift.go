package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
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
// ErrDriftFound covers an apply over live drift and a revert over a target
// that changed after its restore point; both stop for a choice (exit 6).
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

// receiptStatusUnit is an optional interface for units that compare their live
// state against the engine's last verified receipt directly (for example, to
// preserve foreign edits outside marked blocks in shared files while verifying
// kit-owned files against their last verified digests).
type receiptStatusUnit interface {
	StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error)
}

// receiptBackupStatusUnit is an optional interface for receipt-aware units that
// also inspect verified run backups so managed blocks in shared files can be
// distinguished across enable, disable and removal without flagging foreign edits.
type receiptBackupStatusUnit interface {
	StatusWithReceiptBackup(
		ctx context.Context,
		last *contract.Receipt,
		readBackup func(ctx context.Context, run contract.RunID, path string) ([]byte, error),
	) (contract.Status, error)
}

// journalStatusUnit is an optional interface for units that also need the files
// that a run wrote and that an undo then left (see leftFiles).
type journalStatusUnit interface {
	StatusWithJournal(ctx context.Context, last *contract.Receipt, left []string) (contract.Status, error)
}

func validateDriftChoice(choice DriftChoice) error {
	switch choice {
	case "", DriftAdopt, DriftReapply, DriftIgnore:
		return nil
	default:
		return fmt.Errorf("%w: expected adopt, re-apply or ignore", ErrDriftChoice)
	}
}

// Status reports the unit's live state. Units check drift within their owned
// settings, including marked blocks in shared files; receipt-aware units also
// receive the latest verified receipt so manual edits made before planning are
// detected across restarts.
func (e *Engine) Status(ctx context.Context, u contract.Unit) (_ contract.Status, err error) {
	defer redactReturnedError(&err)
	last, err := e.lastVerifiedReceipt(u.ID())
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	var status contract.Status
	switch ru := u.(type) {
	case receiptBackupStatusUnit:
		status, err = ru.StatusWithReceiptBackup(ctx, last, func(rctx context.Context, run contract.RunID, path string) ([]byte, error) {
			if err := rctx.Err(); err != nil {
				return nil, fmt.Errorf("read backup %q: %w", path, err)
			}
			return e.readVerifiedBackup(u.ID(), run, path)
		})
	case journalStatusUnit:
		var left []string
		if left, err = e.leftFiles(u.ID()); err == nil {
			status, err = ru.StatusWithJournal(ctx, last, left)
		}
	case receiptStatusUnit:
		status, err = ru.StatusWithReceipt(ctx, last)
	default:
		status, err = u.Status(ctx)
	}
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if status.Unit != "" && status.Unit != u.ID() {
		return contract.Status{}, fmt.Errorf("%w: status names %s for %s", ErrUnitMismatch, status.Unit, u.ID())
	}
	status.Unit = u.ID()
	if status.LastReceipt == nil && last != nil {
		status.LastReceipt = last
	}
	if status.Drift != nil {
		drift := make([]string, len(status.Drift))
		for i, detail := range status.Drift {
			drift[i] = redact.Line(detail)
		}
		status.Drift = drift
	}
	return status, nil
}

// LastApplied reads a journal folder and returns the last apply of unit, with the
// last change of every target that its runs made. It is nil when no run is
// recorded, or when an undo took them back. Then only left can show that the kit
// wrote what is there now: the files that an undo left, because somebody had
// changed them.
func LastApplied(journalDir string, unit contract.UnitID) (last *contract.Receipt, left []string, err error) {
	if !filepath.IsAbs(journalDir) {
		return nil, nil, fmt.Errorf("%w: the journal folder must be absolute", ErrInvalidOptions)
	}
	dir, err := canonical(journalDir)
	if err != nil {
		return nil, nil, err
	}
	e := &Engine{opts: Options{JournalDir: dir, Scope: contract.ScopeUser}}
	if last, err = e.lastVerifiedReceipt(unit); err == nil {
		left, err = e.leftFiles(unit)
	}
	if err != nil {
		return nil, nil, unusable(err)
	}
	return last, left, nil
}

// LiveDrift returns what an apply of u would refuse as drift. It only reads, and
// takes no lock. journalDir is empty while the unit has no journal.
func LiveDrift(ctx context.Context, journalDir string, u contract.Unit) ([]string, error) {
	e := &Engine{opts: Options{Scope: contract.ScopeUser}}
	if journalDir != "" {
		dir, err := canonical(journalDir)
		if err != nil {
			return nil, err
		}
		e.opts.JournalDir = dir
	}
	status, err := e.Status(ctx, u)
	if err != nil {
		return nil, unusable(err)
	}
	return status.Drift, nil
}

// leftFiles returns the files that a run of unit wrote and that stayed when the run
// was put back, because somebody had changed them. A file is not in the list any
// more when a later run wrote it, or when a later undo was done with it.
func (e *Engine) leftFiles(unit contract.UnitID) ([]string, error) {
	if e.opts.JournalDir == "" {
		return nil, nil
	}
	receipts, err := e.readReceipts()
	if err != nil {
		return nil, err
	}
	left := map[string]bool{}
	for _, r := range receipts {
		if r.Unit != unit {
			continue
		}
		a, err := e.loadAfter(r.RunID)
		if err != nil {
			return nil, err
		}
		if a == nil {
			continue // it changed nothing, or it is from before this record
		}
		for _, target := range a.Done {
			delete(left, target)
		}
		if len(a.Undoes) > 0 {
			continue
		}
		for _, f := range a.Files {
			if r.Outcome != contract.OutcomeFailed {
				delete(left, f.Path)
			} else if a.stayed(f) {
				left[f.Path] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(left)), nil
}

// lastVerifiedReceipt returns the latest verified receipt for unit with its
// Changes carrying forward the latest verified change for each target across
// prior verified runs (including after no-op repeat runs). Runs that a revert
// undid no longer describe the live state and are left out.
func (e *Engine) lastVerifiedReceipt(unit contract.UnitID) (*contract.Receipt, error) {
	if e.opts.JournalDir == "" {
		return nil, nil
	}
	undone, err := e.undoneRuns()
	if err != nil {
		return nil, err
	}
	dir, err := openDir(filepath.Join(e.opts.JournalDir, receiptsDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	names, err := listDir(dir)
	if err != nil {
		return nil, err
	}
	var verified []contract.Receipt
	for _, n := range names {
		base, ok := strings.CutSuffix(n, jsonExt)
		if !ok {
			continue
		}
		id := contract.RunID(base)
		if platform.ValidateRunID(id) != nil || undone[id] != "" {
			continue
		}
		r, err := e.readReceipt(id)
		if err != nil {
			return nil, err
		}
		if r == nil || r.Unit != unit || r.Outcome != contract.OutcomeVerified {
			continue
		}
		verified = append(verified, *r)
	}
	rootReverted := map[contract.RunID]bool{}
	for _, r := range verified {
		for _, id := range e.rootRevertRuns(r) {
			rootReverted[id] = true
		}
	}
	verified = slices.DeleteFunc(verified, func(r contract.Receipt) bool { return rootReverted[r.RunID] })
	if len(verified) == 0 {
		return nil, nil
	}
	var currentRunID contract.RunID
	if rec, recErr := e.readRecord(); recErr == nil && rec != nil {
		currentRunID = rec.RunID
	}
	slices.SortFunc(verified, func(a, b contract.Receipt) int {
		if c := a.Time.Compare(b.Time); c != 0 {
			return c
		}
		if a.RunID == currentRunID && b.RunID != currentRunID {
			return 1
		}
		if b.RunID == currentRunID && a.RunID != currentRunID {
			return -1
		}
		return cmp.Compare(a.RunID, b.RunID)
	})
	// Engine.Revert undoes the latest run that changed anything, so nothing
	// up to its receipt describes the live state.
	for i, r := range slices.Backward(verified) {
		if IsRevertRunID(r.RunID) {
			verified = verified[i+1:]
			break
		}
	}
	if len(verified) == 0 {
		return nil, nil
	}
	byTarget := make(map[string]contract.AppliedChange)
	for _, r := range verified {
		for _, ch := range r.Changes {
			if strings.Contains(ch.Target, "#xattr:") {
				continue
			}
			byTarget[ch.Target] = ch
		}
	}
	effective := verified[len(verified)-1]
	effective.Changes = make([]contract.AppliedChange, 0, len(byTarget))
	for _, target := range slices.Sorted(maps.Keys(byTarget)) {
		effective.Changes = append(effective.Changes, byTarget[target])
	}
	return &effective, nil
}

// undoneRuns maps each run that a revert undid to the run that undid it, read
// from the undo receipts (TSK-020).
func (e *Engine) undoneRuns() (map[contract.RunID]contract.RunID, error) {
	dir, err := openDir(filepath.Join(e.opts.JournalDir, undoDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	names, err := listDir(dir)
	if err != nil {
		return nil, err
	}
	undone := map[contract.RunID]contract.RunID{}
	for _, n := range names {
		base, ok := strings.CutSuffix(n, jsonExt)
		if !ok || platform.ValidateRunID(contract.RunID(base)) != nil {
			continue
		}
		r, err := e.readUndoReceipt(contract.RunID(base))
		if err != nil {
			return nil, err
		}
		if r != nil {
			undone[r.Undoes] = r.RunID
		}
	}
	return undone, nil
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
		return true, nil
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
