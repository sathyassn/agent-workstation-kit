package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	recordVersionV1 = 1
	recordVersionV2 = 2
	recordVersion   = 3
	recordFile      = "record.json"
	journalLock     = "journal.lock"
	receiptsDir     = "receipts"
	backupsDir      = "backups"
	pointsDir       = "points"
	undoDir         = "undo"
	revertsDir      = "reverts"
	debsDir         = "debs"
	tombstonesDir   = "tombstones"
	draftsDir       = "drafts"
	manifestFile    = "manifest.json"
	privateMode     = 0o700
	jsonExt         = ".json"

	revertRunIDPrefix = "rev-"
)

// Operation names what a record is for (SPC-001 "Intent, recovery and
// revert").
type Operation string

// Operations.
const (
	OpApply  Operation = "apply"
	OpRevert Operation = "revert"
)

func (o Operation) valid() bool {
	return o == OpApply || o == OpRevert
}

// IsRevertRunID reports whether id was issued for an Engine.Revert transaction.
func IsRevertRunID(id contract.RunID) bool {
	return strings.HasPrefix(string(id), revertRunIDPrefix)
}

// Status is where an operation stands.
type Status string

// Statuses of an apply or revert record.
const (
	// StatusApplying: the apply record was written before any change.
	StatusApplying Status = "applying"
	// StatusRestoring: a restore from the manifest has started.
	StatusRestoring Status = "restoring"
	// StatusRestored: an interrupted run is restored and a reapply is due.
	StatusRestored Status = "restored"
	// StatusReverting: a revert is in progress and resumes toward its target
	// without reapplying.
	StatusReverting Status = "reverting"
	// StatusIdle: nothing is in progress.
	StatusIdle Status = "idle"
)

func (s Status) valid() bool {
	switch s {
	case StatusApplying, StatusRestoring, StatusRestored, StatusReverting, StatusIdle:
		return true
	default:
		return false
	}
}

// CommandRecord names the containment of the command a run started last.
// It is written before the launch, so a restart can always empty it. The
// supervisor's identity is written before the launch gate opens, so a
// command with no supervisor recorded never ran. Finished is written only
// once the containment is proven empty.
type CommandRecord struct {
	Name               string                   `json:"name"`
	PackageTransaction bool                     `json:"package_transaction"`
	Supervisor         platform.ProcessIdentity `json:"supervisor"`
	Finished           bool                     `json:"finished"`
}

// Claim is a recovery claim: only its claimant may empty the containment
// and restore while it is live.
type Claim struct {
	RunID    contract.RunID           `json:"run_id"`
	Claimant platform.ProcessIdentity `json:"claimant"`
	Expires  time.Time                `json:"expires"`
}

// PlanDigestKind records how Record.PlanDigest was computed when an apply
// started so Resume compares on the exact same basis instead of guessing from
// the digest string's shape.
type PlanDigestKind string

// Plan digest kinds.
const (
	// PlanDigestVerbatim means PlanDigest came verbatim from the caller's
	// contract.Plan (for example a unit or test calling Apply without
	// Engine.Plan).
	PlanDigestVerbatim PlanDigestKind = "verbatim"
	// PlanDigestCanonical means PlanDigest is the RFC 8785 SHA-256 canonical
	// digest produced by Engine.Plan.
	PlanDigestCanonical PlanDigestKind = "canonical"
)

func (k PlanDigestKind) valid() bool {
	switch k {
	case "", PlanDigestVerbatim, PlanDigestCanonical:
		return true
	default:
		return false
	}
}

// Record is the journal's intent record.
type Record struct {
	Version          int                      `json:"version"`
	Op               Operation                `json:"op"`
	Status           Status                   `json:"status"`
	RunID            contract.RunID           `json:"run_id"`
	Unit             contract.UnitID          `json:"unit,omitempty"`
	Step             contract.StepID          `json:"step,omitempty"`
	PlanID           contract.PlanID          `json:"plan_id,omitempty"`
	PlanDigest       contract.Digest          `json:"plan_digest,omitempty"`
	PlanDigestKind   PlanDigestKind           `json:"plan_digest_kind,omitempty"`
	PlanDroppedNotes []string                 `json:"plan_dropped_notes,omitempty"`
	Scope            contract.Scope           `json:"scope"`
	Client           bool                     `json:"client,omitempty"`
	Executor         platform.ProcessIdentity `json:"executor"`
	CmdSeq           int                      `json:"cmd_seq,omitempty"`
	Command          *CommandRecord           `json:"command,omitempty"`
	Claim            *Claim                   `json:"claim,omitempty"`
	RestoreOnly      bool                     `json:"restore_only,omitempty"`
	// TakeBack: the safety timer takes the run back, which can have finished.
	// Copies names what it saved of targets that a person may have changed.
	TakeBack     bool          `json:"take_back,omitempty"`
	Copies       []SavedCopy   `json:"copies,omitempty"`
	RootApproval *rootApproval `json:"root_approval,omitempty"`
	// Revert is the state of a revert to a restore point or of one unit. It is
	// nil for an approved root unit revert, which its staged bundle describes,
	// and for a receipt revert, which names the run it undoes in RevertedRun.
	Revert         *RevertState   `json:"revert,omitempty"`
	RevertedRun    contract.RunID `json:"reverted_run,omitempty"`
	CompletedSteps []string       `json:"completed_steps,omitempty"`
}

// rootUnitRevert reports a revert staged by StageRootRevert.
func (r *Record) rootUnitRevert() bool {
	return r.Op == OpRevert && r.Revert == nil && r.RevertedRun == ""
}

// receiptRevert reports a revert started by Engine.Revert. If interrupted it
// is restored to the state before the revert, never resumed.
func (r *Record) receiptRevert() bool {
	return r.Op == OpRevert && r.Revert == nil && r.RevertedRun != ""
}

func (r *Record) unfinished() bool { return r != nil && r.Status != StatusIdle }

func (e *Engine) journalLockPath() string { return filepath.Join(e.opts.JournalDir, journalLock) }
func (e *Engine) recordPath() string      { return filepath.Join(e.opts.JournalDir, recordFile) }
func (e *Engine) receiptPath(id contract.RunID) string {
	return filepath.Join(e.opts.JournalDir, receiptsDir, string(id)+jsonExt)
}
func (e *Engine) backupDir(id contract.RunID) string {
	return filepath.Join(e.opts.JournalDir, backupsDir, string(id))
}

// readRecord reads the record; a missing record is nil. A record that does
// not decode strictly is ErrCorruptRecord. Call it under the journal lock.
func (e *Engine) readRecord() (*Record, error) {
	var r Record
	found, err := readJSON(e.recordPath(), &r)
	if err != nil || !found {
		return nil, err
	}
	if (r.Version != recordVersionV1 && r.Version != recordVersionV2 && r.Version != recordVersion) || !r.Op.valid() || !r.Status.valid() || (r.Step != "" && !r.Step.Valid()) || !r.PlanDigestKind.valid() || platform.ValidateRunID(r.RunID) != nil {
		return nil, fmt.Errorf("%w: %q", ErrCorruptRecord, e.recordPath())
	}
	if r.Client && (r.Scope != contract.ScopeUser || r.PlanID != "" || r.PlanDigest != "" || r.PlanDigestKind != "" || r.RootApproval != nil) {
		return nil, fmt.Errorf("%w: %q has invalid client binding", ErrCorruptRecord, e.recordPath())
	}
	switch r.Op {
	case OpApply:
		if r.Status == StatusReverting || r.Revert != nil || r.RevertedRun != "" || r.Unit == "" {
			return nil, fmt.Errorf("%w: %q: invalid apply record", ErrCorruptRecord, e.recordPath())
		}
	case OpRevert:
		if r.receiptRevert() {
			if r.Status == StatusReverting || r.Unit == "" || !r.RestoreOnly || platform.ValidateRunID(r.RevertedRun) != nil {
				return nil, fmt.Errorf("%w: %q: invalid receipt revert record", ErrCorruptRecord, e.recordPath())
			}
			break
		}
		if r.TakeBack && r.rootUnitRevert() {
			// The safety timer takes the undo back, also one that had finished.
			if r.Unit == "" || r.Status == StatusApplying || !r.RestoreOnly {
				return nil, fmt.Errorf("%w: %q: invalid record of an undo that is taken back", ErrCorruptRecord, e.recordPath())
			}
			break
		}
		if r.Status != StatusReverting && r.Status != StatusIdle {
			return nil, fmt.Errorf("%w: %q: revert record has invalid status %q", ErrCorruptRecord, e.recordPath(), r.Status)
		}
		if r.rootUnitRevert() {
			if r.Unit == "" || r.RootApproval == nil {
				return nil, fmt.Errorf("%w: %q: revert record missing revert state", ErrCorruptRecord, e.recordPath())
			}
		} else if err := r.Revert.validate(); err != nil {
			return nil, fmt.Errorf("%w: %q: %w", ErrCorruptRecord, e.recordPath(), err)
		}
	}
	if a := r.RootApproval; a != nil && (r.Scope != contract.ScopeRoot ||
		r.PlanDigestKind != PlanDigestCanonical || a.PlanDigest != r.PlanDigest ||
		!validDigest(a.PlanDigest) || a.Time.IsZero()) {
		return nil, fmt.Errorf("%w: invalid root approval", ErrCorruptRecord)
	}
	return &r, nil
}

// writeRecord makes r durable. Call it under the journal lock. Only the
// claimant writes a record that carries a claim, so the write also renews
// it: a recovery's own writes never put back an older expiry.
func (e *Engine) writeRecord(r *Record) error {
	if r.Claim != nil {
		r.Claim.Expires = e.opts.Now().Add(e.opts.ClaimTTL).UTC()
	}
	r.Version = recordVersion
	if r.Op == "" {
		r.Op = OpApply
	}
	return e.writeJSON(e.recordPath(), r)
}

func (e *Engine) readReceipt(id contract.RunID) (*contract.Receipt, error) {
	var r contract.Receipt
	found, err := readJSON(e.receiptPath(id), &r)
	if err != nil || !found {
		return nil, err
	}
	return &r, nil
}

func (e *Engine) writeReceipt(r contract.Receipt) error {
	return e.writeJSON(e.receiptPath(r.RunID), r)
}

// LatestVerifiedReceipt returns the most recent active (unreverted) verified
// or deferred-handover apply receipt recorded for unit in this journal,
// skipping failed runs, revert receipts, and already-reverted apply receipts.
// Causal write-chain edges take precedence over wall-clock timestamps when
// clocks step backward (H14).
func (e *Engine) LatestVerifiedReceipt(unit contract.UnitID) (contract.Receipt, bool, error) {
	infos, err := e.readUnitReceiptsChronological(unit)
	if err != nil {
		return contract.Receipt{}, false, err
	}
	reverted := markRevertedReceipts(infos)
	for i := len(infos) - 1; i >= 0; i-- {
		if infos[i].isRevert || reverted[i] {
			continue
		}
		return infos[i].receipt, true, nil
	}
	return contract.Receipt{}, false, nil
}

// PlanUsed reports whether a verified run of unit in this journal carried out the
// plan with this digest, an apply or an undo. It says nothing about a run that is
// still open.
func (e *Engine) PlanUsed(unit contract.UnitID, digest contract.Digest) (bool, error) {
	infos, err := e.readUnitReceiptsChronological(unit)
	if err != nil {
		return false, err
	}
	for _, info := range infos {
		if info.receipt.PlanDigest == digest && info.receipt.Outcome == contract.OutcomeVerified {
			return true, nil
		}
	}
	return false, nil
}

func (e *Engine) writeJSON(path string, v any) error { return e.writeJSONOf("", path, v) }

// writeJSONOf is writeJSON with the run in the name of the temporary file.
func (e *Engine) writeJSONOf(run contract.RunID, path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %q: %w", path, err)
	}
	return e.atomicWrite(path, fileSpec{run: run, data: append(data, '\n'), perm: 0o600})
}

// readJSON decodes path strictly. It reports false for a missing file.
func readJSON(path string, v any) (bool, error) {
	data, err := readFileAt(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %q: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return false, fmt.Errorf("%w: %q: %w", ErrCorruptRecord, path, err)
	}
	return true, nil
}

// prepareJournal creates the journal folders durably and removes temporary
// files a kill left while writing a journal file (SPC-001 "Torn states",
// first row). Call it under the journal lock.
func (e *Engine) prepareJournal() error {
	dirs := []string{
		e.opts.JournalDir,
		filepath.Join(e.opts.JournalDir, receiptsDir),
		filepath.Join(e.opts.JournalDir, backupsDir),
		filepath.Join(e.opts.JournalDir, pointsDir),
		filepath.Join(e.opts.JournalDir, undoDir),
		filepath.Join(e.opts.JournalDir, revertsDir),
		filepath.Join(e.opts.JournalDir, debsDir),
		filepath.Join(e.opts.JournalDir, tombstonesDir),
		filepath.Join(e.opts.JournalDir, draftsDir),
	}
	for _, d := range dirs {
		if err := e.mkdirDurable(d); err != nil {
			return err
		}
	}
	tempDirs := []string{
		e.opts.JournalDir,
		filepath.Join(e.opts.JournalDir, receiptsDir),
		filepath.Join(e.opts.JournalDir, pointsDir),
		filepath.Join(e.opts.JournalDir, undoDir),
		filepath.Join(e.opts.JournalDir, revertsDir),
		filepath.Join(e.opts.JournalDir, debsDir),
		filepath.Join(e.opts.JournalDir, tombstonesDir),
		filepath.Join(e.opts.JournalDir, draftsDir),
	}
	for _, d := range tempDirs {
		dir, err := openDir(d)
		if err != nil {
			return err
		}
		names, err := listDir(dir)
		if err == nil {
			err = removeTempFiles(dir, slices.DeleteFunc(names, func(n string) bool { return !isTempName(n) }))
		}
		_ = dir.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
