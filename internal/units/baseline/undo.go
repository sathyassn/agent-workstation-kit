package baseline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// The undo of the administrator baseline removes the two files that apply
// wrote. The engine allows it only while no other administrator part is
// applied, because every other part needs the baseline.

// approvedUndo is what the engine's checks under the locks admitted.
type approvedUndo struct {
	digests  map[string]contract.Digest
	resuming bool
}

// undoOrder returns the files in the order of their removal. The public
// receipt goes first: without it no other administrator part can start.
func (u *Unit) undoOrder() []string {
	return []string{u.publicReceiptPath, u.baselinePath}
}

// Planned returns the record that this unit planned under id.
func (u *Unit) Planned(id contract.PlanID) (contract.BaselineRecord, bool) {
	b, ok := u.cachedPlan(id)
	return b.record, ok
}

// PlanRevert plans the removal of the baseline record and its public receipt.
func (u *Unit) PlanRevert(ctx context.Context, r contract.Receipt) (contract.Plan, map[string][]byte, error) {
	if u.scope != contract.ScopeRoot {
		return contract.Plan{}, nil, fmt.Errorf("undo %s: %w", u.ID(), ErrBaselineImmutable)
	}
	if r.Unit != u.ID() {
		return contract.Plan{}, nil, fmt.Errorf("undo %s: %w: the receipt is for %q", u.ID(), ErrConfig, r.Unit)
	}
	files := map[string][]byte{}
	for _, path := range u.undoOrder() {
		state, err := u.host.ReadFile(ctx, path)
		if err != nil {
			return contract.Plan{}, nil, fmt.Errorf("undo %s: %w", u.ID(), err)
		}
		if !state.Exists {
			continue
		}
		if !state.Regular || state.Symlink {
			return contract.Plan{}, nil, fmt.Errorf("undo %s: %w: %s is not a regular file", u.ID(), ErrCorruptBaseline, path)
		}
		files[path] = state.Data
	}
	raw, ok := files[u.baselinePath]
	if !ok {
		return contract.Plan{}, nil, fmt.Errorf("undo %s: %w", u.ID(), ErrNothingToUndo)
	}
	if _, err := decodeAndVerifyBaseline(raw); err != nil {
		return contract.Plan{}, nil, fmt.Errorf("undo %s: %w", u.ID(), err)
	}
	changes := u.undoChanges(files)
	return contract.Plan{
		ID: undoPlanID(changes), Unit: u.ID(), Changes: changes,
		NonDefaults: []contract.ConfigKey{}, BlockedBy: []string{}, CannotUndo: []string{},
	}, files, nil
}

func (u *Unit) undoChanges(files map[string][]byte) []contract.Change {
	changes := make([]contract.Change, 0, len(files))
	for _, path := range u.undoOrder() {
		if data, ok := files[path]; ok {
			changes = append(changes, contract.Change{
				Target: path, Action: contract.ActionRemove, Before: digestBytes(data), Risk: contract.RiskLow,
			})
		}
	}
	return changes
}

func undoPlanID(changes []contract.Change) contract.PlanID {
	h := sha256.New()
	for _, ch := range changes {
		_, _ = h.Write([]byte(ch.Target + "\x00" + string(ch.Before) + "\x00"))
	}
	return contract.PlanID("baseline-undo-" + hex.EncodeToString(h.Sum(nil))[:16])
}

// CheckRevertPreconditions compares the approved undo with the files under the
// engine's locks. A resumed undo accepts files that its first attempt removed,
// in the order in which it removes them.
func (u *Unit) CheckRevertPreconditions(ctx context.Context, p contract.Plan, r contract.Receipt, resuming bool, _ []string) error {
	if u.scope != contract.ScopeRoot {
		return fmt.Errorf("undo %s: %w", u.ID(), ErrBaselineImmutable)
	}
	if p.Unit != u.ID() || r.Unit != u.ID() || p.StagedInputs == nil {
		return fmt.Errorf("undo %s: %w: %s", u.ID(), ErrPlanUnknown, p.ID)
	}
	want := u.undoChanges(p.StagedInputs.Files)
	if len(want) != len(p.StagedInputs.Files) || !slices.Equal(want, p.Changes) || p.ID != undoPlanID(want) ||
		!slices.ContainsFunc(want, func(ch contract.Change) bool { return ch.Target == u.baselinePath }) {
		return fmt.Errorf("undo %s: %w: %s", u.ID(), ErrPlanUnknown, p.ID)
	}
	approved := approvedUndo{digests: map[string]contract.Digest{}, resuming: resuming}
	for _, ch := range want {
		approved.digests[ch.Target] = ch.Before
	}
	if _, err := u.stillThere(ctx, approved); err != nil {
		return err
	}
	u.mu.Lock()
	u.undo = &approved
	u.mu.Unlock()
	return nil
}

// stillThere returns the approved files that the undo must still remove. Every
// one of them must be exactly as approved.
func (u *Unit) stillThere(ctx context.Context, approved approvedUndo) ([]string, error) {
	var left []string
	for _, path := range u.undoOrder() {
		want, ok := approved.digests[path]
		state, err := u.host.ReadFile(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("undo %s: %w", u.ID(), err)
		}
		switch {
		case !state.Exists && (!ok || (approved.resuming && len(left) == 0)):
			// Not part of this undo, or gone since its first attempt.
		case !ok || !state.Regular || state.Symlink || digestBytes(state.Data) != want:
			return nil, fmt.Errorf("undo %s: %w: %s changed since the preview", u.ID(), ErrPlanDrifted, path)
		default:
			left = append(left, path)
		}
	}
	return left, nil
}

// removeApproved removes the approved files. It looks at both of them before
// it removes the first one.
func (u *Unit) removeApproved(ctx context.Context, tx contract.Tx) error {
	u.mu.Lock()
	approved := u.undo
	u.mu.Unlock()
	if u.scope != contract.ScopeRoot || approved == nil {
		return fmt.Errorf("undo %s: %w", u.ID(), ErrBaselineImmutable)
	}
	left, err := u.stillThere(ctx, *approved)
	if err != nil {
		return err
	}
	for _, path := range left {
		if err := tx.Remove(ctx, path); err != nil {
			return fmt.Errorf("undo %s: remove %s: %w", u.ID(), path, err)
		}
	}
	return nil
}

// VerifyCurrent checks the baseline on this machine without a plan: the record
// is complete and unchanged, and the public receipt belongs to it.
func (u *Unit) VerifyCurrent(ctx context.Context) (contract.Result, error) {
	record, recordDetail, err := u.readRecord(ctx)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	checks := []contract.CheckResult{{Name: CheckBaselineRecord, OK: recordDetail == "", Detail: orOK(recordDetail)}}
	if u.publicReceiptPath != "" {
		detail, err := u.receiptProblem(ctx, record, recordDetail == "")
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		checks = append(checks, contract.CheckResult{Name: CheckPublicReceipt, OK: detail == "", Detail: orOK(detail)})
	}
	outcome := contract.OutcomeVerified
	if slices.ContainsFunc(checks, func(c contract.CheckResult) bool { return !c.OK }) {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

func orOK(detail string) string {
	if detail == "" {
		return "ok"
	}
	return detail
}

func (u *Unit) readRecord(ctx context.Context) (contract.BaselineRecord, string, error) {
	state, err := u.host.ReadFile(ctx, u.baselinePath)
	if err != nil {
		return contract.BaselineRecord{}, "", fmt.Errorf("read the record: %w", err)
	}
	if !state.Exists || !state.Regular || state.Symlink {
		return contract.BaselineRecord{}, u.baselinePath + " is missing or not a regular file", nil
	}
	record, err := decodeAndVerifyBaseline(state.Data)
	if err != nil {
		return contract.BaselineRecord{}, err.Error(), nil
	}
	if record.Scope != u.scope {
		return contract.BaselineRecord{}, fmt.Sprintf("%s has scope %q, want %q", u.baselinePath, record.Scope, u.scope), nil
	}
	return record, "", nil
}

// PublicReceipt returns the public receipt, which every account can read. ok
// is false when there is none.
func (u *Unit) PublicReceipt(ctx context.Context) (export contract.BaselineReceiptExport, ok bool, err error) {
	if u.publicReceiptPath == "" {
		return contract.BaselineReceiptExport{}, false, nil
	}
	state, err := u.host.ReadFile(ctx, u.publicReceiptPath)
	if err != nil {
		return contract.BaselineReceiptExport{}, false, fmt.Errorf("read the public receipt: %w", err)
	}
	if !state.Exists {
		return contract.BaselineReceiptExport{}, false, nil
	}
	if !state.Regular || state.Symlink {
		return contract.BaselineReceiptExport{}, false, fmt.Errorf("%w: %s is not a regular file", ErrCorruptBaseline, u.publicReceiptPath)
	}
	export, err = decodePublicReceipt(state.Data)
	return export, err == nil, err
}

// LoneFileError reports that one of the two files of the administrator baseline is
// there without the other. An apply that ends right after it wrote a file can leave
// one: the recovery cannot tell then who made the file, so it stays.
type LoneFileError struct {
	// Kind is ErrReceiptWithoutRecord or ErrRecordWithoutReceipt.
	Kind error
	// Advice says what a person does about it. Every command that stops because of
	// the file repeats this, because the recovery says it only once.
	Advice string
}

func (e *LoneFileError) Error() string { return e.Kind.Error() + ": " + e.Advice }
func (e *LoneFileError) Unwrap() error { return e.Kind }

// LoneFile returns the error for a file without the other one, or nil. err says
// that a file or the journal cannot be read.
func (u *Unit) LoneFile(ctx context.Context) (lone *LoneFileError, err error) {
	if u.publicReceiptPath == "" {
		return nil, nil
	}
	record, err := u.host.ReadFile(ctx, u.baselinePath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", u.baselinePath, err)
	}
	receipt, err := u.host.ReadFile(ctx, u.publicReceiptPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", u.publicReceiptPath, err)
	}
	if record.Exists == receipt.Exists {
		return nil, nil
	}
	journal := JournalNothing
	if u.journal != nil {
		if journal, err = u.journal(ctx); err != nil {
			return nil, fmt.Errorf("read what the journal says about the baseline: %w", err)
		}
	}
	if record.Exists {
		return &LoneFileError{ErrRecordWithoutReceipt, loneAdvice(u.baselinePath, "its public receipt "+u.publicReceiptPath, journal)}, nil
	}
	return &LoneFileError{ErrReceiptWithoutRecord, loneAdvice(u.publicReceiptPath, "its record "+u.baselinePath, journal)}, nil
}

// loneAdvice depends on the journal. Once an apply has finished, the journal holds
// both files for good. Deleting the second one too would then end every way on.
func loneAdvice(path, gone string, journal JournalState) string {
	text := path + " is there, but " + gone + " is not. "
	switch journal {
	case JournalOpen:
		return text + "A change of an administrator part is not closed. Close it first, and do not delete the file"
	case JournalApplied:
		return text + "An apply had finished, so the missing file was deleted later. Put it back unchanged from a backup of this machine. " +
			"Do not delete the other file: wskit can record or undo a baseline only when both are there"
	default:
		return text + "An interrupted apply can leave it. No baseline can be recorded while it is there. " +
			"Look at the file. If nobody needs it, delete it with: sudo rm " + shellPath(path)
	}
}

// shellPath quotes a path with a space, as the kit has them on macOS.
func shellPath(path string) string {
	if strings.ContainsAny(path, " \t'\"\\$&;()<>|*?[]`") {
		return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
	}
	return path
}

func (u *Unit) receiptProblem(ctx context.Context, record contract.BaselineRecord, recordOK bool) (string, error) {
	if lone, err := u.LoneFile(ctx); err != nil {
		return "", err
	} else if lone != nil {
		return lone.Advice, nil
	}
	export, ok, err := u.PublicReceipt(ctx)
	switch {
	case errors.Is(err, ErrCorruptBaseline):
		return err.Error(), nil
	case err != nil:
		return "", err
	case !ok:
		return u.publicReceiptPath + " is missing", nil
	case !recordOK || export.StateDigest != record.StateDigest || export.Label != record.Label ||
		export.Outcome != contract.OutcomeVerified || !export.CapturedAt.Equal(record.CapturedAt):
		return "the public receipt does not belong to the baseline record", nil
	}
	return "", nil
}
