package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	approvalPhraseLength = 12
	rootPlansDir         = "root-plans"
	rootRevertsDir       = "root-reverts"
	revertsDir           = "reverts"
	handoversDir         = "handovers"
	rootApprovalsDir     = "root-approvals"
)

// RootUnit checks the live facts its plan depends on. The engine calls the
// check with verified staged inputs while holding the host and journal locks.
type RootUnit interface {
	contract.Unit
	CheckPreconditions(context.Context, contract.Plan) error
}

type rootPlanBundle struct {
	Plan    contract.Plan     `json:"plan"`
	Context rootPlanContext   `json:"context"`
	Files   map[string][]byte `json:"files"`
}

type rootPlanContext struct {
	Inputs      contract.Inputs `json:"inputs"`
	FleetCommit string          `json:"fleet_commit,omitempty"`
}

type rootApproval struct {
	PlanDigest  contract.Digest `json:"plan_digest"`
	AccountUID  uint32          `json:"account_uid"`
	FleetCommit string          `json:"fleet_commit,omitempty"`
	Time        time.Time       `json:"time"`
}

// ApprovalPhrase returns the short digest displayed to the operator.
func ApprovalPhrase(digest contract.Digest) string {
	if !validDigest(digest) {
		return ""
	}
	return string(digest[:approvalPhraseLength])
}

func validDigest(digest contract.Digest) bool {
	raw, err := hex.DecodeString(string(digest))
	return err == nil && len(raw) == sha256.Size && digest == contract.Digest(hex.EncodeToString(raw))
}

func (c rootPlanContext) digest() (contract.Digest, error) {
	// encoding/json sorts the string-keyed config map. The result hashes the
	// resolved values as well as the raw files, without exposing either in the plan.
	data, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("encode root plan context: %w", err)
	}
	return digest(data), nil
}

func (e *Engine) rootAdmissionError(scope contract.Scope) error {
	if scope == contract.ScopeUser && e.opts.Root == "" && e.opts.isRoot() {
		return errRootUserScope
	}
	if e.opts.Scope == contract.ScopeRoot ||
		(e.opts.Root == "" && (scope == contract.ScopeRoot || e.opts.isRoot())) {
		return ErrRootApprovalRequired
	}
	return nil
}

func (e *Engine) rootPlanPath(digest contract.Digest) string {
	return filepath.Join(e.opts.JournalDir, rootPlansDir, string(digest)+jsonExt)
}

// StageRootPlan previews a root unit and writes a private bundle for its
// digest. The planner supplies the exact bytes of every file it read while
// resolving Inputs. The unit plans from those snapshots, without reopening
// the source files.
func (e *Engine) StageRootPlan(ctx context.Context, u RootUnit, in contract.Inputs, fleetCommit string) (contract.Plan, error) {
	if e.opts.Scope != contract.ScopeRoot || !e.opts.isRoot() {
		return contract.Plan{}, ErrRootApprovalRequired
	}
	desc, err := u.Describe(ctx)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	if desc.Scope != contract.ScopeRoot {
		return contract.Plan{}, fmt.Errorf("%w: %s is not a root unit", ErrInvalidOptions, u.ID())
	}

	// Give the unit its own copy. It cannot alter the bundle by mutating
	// the maps or byte slices it received during planning.
	snapshot := cloneInputs(in)
	staged := rootPlanBundle{
		Context: rootPlanContext{Inputs: snapshot, FleetCommit: fleetCommit},
		Files:   snapshot.Files,
	}
	p, err := e.Plan(ctx, u, cloneInputs(snapshot))
	if err != nil {
		return contract.Plan{}, err
	}
	if p.ID == "" {
		return contract.Plan{}, fmt.Errorf("%w: root plan has no ID", ErrInvalidOptions)
	}
	p = cloneRootPlan(p)
	p.StagedInputs = nil
	p.InputHashes = make(map[string]contract.Digest, len(staged.Files))
	for name, data := range staged.Files {
		p.InputHashes[name] = digest(data)
	}
	p.InputsDigest, err = staged.Context.digest()
	if err != nil {
		return contract.Plan{}, err
	}
	p.Digest, err = planDigest(p)
	if err != nil {
		return contract.Plan{}, err
	}
	staged.Plan = p
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("stage root plan: %w", err)
	}
	if err := e.mkdirDurable(filepath.Join(e.opts.JournalDir, rootPlansDir)); err != nil {
		return contract.Plan{}, err
	}
	if err := e.writeJSON(e.rootPlanPath(p.Digest), staged); err != nil {
		return contract.Plan{}, err
	}
	return p, nil
}

// ReadRootPlan retrieves the preview without exposing the staged input bytes.
func (e *Engine) ReadRootPlan(digest contract.Digest) (contract.Plan, error) {
	staged, err := e.readRootBundle(digest)
	return staged.Plan, err
}

func (e *Engine) readRootBundle(digest contract.Digest) (rootPlanBundle, error) {
	var staged rootPlanBundle
	if !validDigest(digest) {
		return staged, ErrRootInputsChanged
	}
	found, err := readJSON(e.rootPlanPath(digest), &staged)
	if err != nil || !found {
		// Decoder errors can include private staged values.
		return staged, fmt.Errorf("%w: cannot read staged bundle for plan %s", ErrRootInputsChanged, digest)
	}
	if err := validateRootBundle(digest, staged); err != nil {
		return rootPlanBundle{}, err
	}
	return staged, nil
}

func validateRootBundle(expected contract.Digest, staged rootPlanBundle) error {
	p := staged.Plan
	computedPlan, err := planDigest(p)
	if err != nil || p.InputsDigest == "" || p.Digest != expected || computedPlan != expected {
		return fmt.Errorf("%w: staged plan digest mismatch for %s", ErrRootInputsChanged, expected)
	}
	inputsDigest, err := staged.Context.digest()
	if err != nil || inputsDigest != p.InputsDigest || len(staged.Files) != len(p.InputHashes) {
		return fmt.Errorf("%w: staged context digest mismatch for %s", ErrRootInputsChanged, expected)
	}
	for name, hash := range p.InputHashes {
		if data, ok := staged.Files[name]; !ok || digest(data) != hash {
			return fmt.Errorf("%w: staged file hash mismatch for %s", ErrRootInputsChanged, expected)
		}
	}
	return nil
}

// BlockRootStep records a declined or failed privilege hand-over in the
// caller's own journal. Each hand-over has its own durable record, so a
// refusal can neither overwrite an intent nor remove a receipt.
func (e *Engine) BlockRootStep(unit contract.UnitID, digest contract.Digest, sudoFailed bool) error {
	reason := "approval declined"
	if sudoFailed {
		reason = "sudo failed"
	}
	return e.recordBlockedRootStep(unit, digest, reason)
}

func (e *Engine) recordBlockedRootStep(unit contract.UnitID, digest contract.Digest, reason string) error {
	blocked := fmt.Errorf("%w: %s for %s", ErrRootApprovalRequired, reason, unit)
	id, err := newRunID()
	if err != nil {
		return fmt.Errorf("%w (cannot record hand-over: %w)", blocked, err)
	}
	dir := filepath.Join(e.opts.JournalDir, handoversDir)
	if err := e.mkdirDurable(dir); err != nil {
		return fmt.Errorf("%w (cannot record hand-over: %w)", blocked, err)
	}
	// Only record a validated digest, never the phrase entered by the person.
	if !validDigest(digest) {
		digest = ""
	}
	entry := struct {
		Status     contract.HandoverStatus `json:"status"`
		Unit       contract.UnitID         `json:"unit"`
		PlanDigest contract.Digest         `json:"plan_digest,omitempty"`
		Reason     string                  `json:"reason"`
		Time       time.Time               `json:"time"`
	}{contract.HandoverBlocked, unit, digest, reason, e.opts.Now().UTC()}
	if err := e.writeJSON(filepath.Join(dir, string(id)+jsonExt), entry); err != nil {
		return fmt.Errorf("%w (cannot record hand-over: %w)", blocked, err)
	}
	return blocked
}

// ApplyRoot checks the full digest and the person's phrase before any lock.
// The transaction checks the staged files and live preconditions under both
// locks before it prepares the journal or backs up a target.
func (e *Engine) ApplyRoot(ctx context.Context, u RootUnit, p contract.Plan, phrase string) error {
	desc, err := u.Describe(ctx)
	if err != nil {
		return fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	if p.Unit != u.ID() || desc.Unit != u.ID() {
		return ErrUnitMismatch
	}
	if e.opts.Scope != contract.ScopeRoot || desc.Scope != contract.ScopeRoot {
		return fmt.Errorf("%w: %s needs a root unit and root journal", ErrInvalidOptions, u.ID())
	}
	if !e.opts.isRoot() {
		return e.recordBlockedRootStep(u.ID(), p.Digest, "root privileges required")
	}
	p = cloneRootPlan(p)
	digest, err := planDigest(p)
	if err != nil {
		return err
	}
	short := ApprovalPhrase(digest)
	if p.InputsDigest == "" || p.Digest != digest || len(p.BlockedBy) != 0 ||
		subtle.ConstantTimeCompare([]byte(short), []byte(phrase)) != 1 {
		return e.BlockRootStep(u.ID(), p.Digest, false)
	}
	uidText, _ := e.opts.LookupEnv("SUDO_UID")
	uid, err := strconv.ParseUint(uidText, 10, 32)
	if err != nil {
		uid = uint64(os.Getuid()) //nolint:gosec // OS user IDs are non-negative uint32 values.
	}
	approval := &rootApproval{PlanDigest: p.Digest, AccountUID: uint32(uid), Time: e.opts.Now().UTC()}
	return e.apply(ctx, u, desc, p, approval)
}

func cloneInputs(in contract.Inputs) contract.Inputs {
	in.Config = maps.Clone(in.Config)
	in.Files = maps.Clone(in.Files)
	for name, data := range in.Files {
		in.Files[name] = bytes.Clone(data)
	}
	return in
}

func cloneRootPlan(p contract.Plan) contract.Plan {
	p.Changes = slices.Clone(p.Changes)
	p.NonDefaults = slices.Clone(p.NonDefaults)
	p.BlockedBy = slices.Clone(p.BlockedBy)
	p.CannotUndo = slices.Clone(p.CannotUndo)
	p.InputHashes = maps.Clone(p.InputHashes)
	if p.Outcome != nil {
		outcome := *p.Outcome
		p.Outcome = &outcome
	}
	return p
}

func (e *Engine) writeRootApproval(id contract.RunID, approval *rootApproval) error {
	dir := filepath.Join(e.opts.JournalDir, rootApprovalsDir)
	if err := e.mkdirDurable(dir); err != nil {
		return err
	}
	return e.writeJSON(filepath.Join(dir, string(id)+jsonExt), approval)
}

func (e *Engine) checkRootInputs(ctx context.Context, u contract.Unit, desc contract.Description, p contract.Plan, staged rootPlanBundle, approval *rootApproval) (contract.Plan, error) {
	inputsDigest, err := staged.Context.digest()
	if err != nil || inputsDigest != p.InputsDigest || len(staged.Files) != len(p.InputHashes) {
		return contract.Plan{}, ErrRootInputsChanged
	}
	for name, hash := range p.InputHashes {
		if err := ctx.Err(); err != nil {
			return contract.Plan{}, fmt.Errorf("check root input: %w", err)
		}
		if data, ok := staged.Files[name]; !ok || digest(data) != hash {
			return contract.Plan{}, ErrRootInputsChanged
		}
	}
	rootUnit, ok := u.(RootUnit)
	if !ok || desc.Scope != contract.ScopeRoot {
		return contract.Plan{}, ErrRootInputsChanged
	}
	staged.Context.Inputs.Files = staged.Files
	p.StagedInputs = &staged.Context.Inputs
	for _, target := range planTargets(desc, p) {
		for _, attr := range e.inspectTargetDroppedXattrs(target) {
			if !slices.Contains(p.CannotUndo, droppedXattrNote(target, attr)) {
				return contract.Plan{}, ErrRootInputsChanged
			}
		}
	}
	probe := cloneRootPlan(p)
	checkedInputs := cloneInputs(*p.StagedInputs)
	probe.StagedInputs = &checkedInputs
	if err := rootUnit.CheckPreconditions(ctx, probe); err != nil {
		return contract.Plan{}, fmt.Errorf("%w: %w", ErrRootInputsChanged, err)
	}
	approval.FleetCommit = staged.Context.FleetCommit
	return p, nil
}

type rootRevertBundle struct {
	Plan    contract.Plan    `json:"plan"`
	Receipt contract.Receipt `json:"receipt"`
}

type revertMarker struct {
	ApplyRunID  contract.RunID  `json:"apply_run_id"`
	RevertRunID contract.RunID  `json:"revert_run_id"`
	Unit        contract.UnitID `json:"unit"`
	Time        time.Time       `json:"time"`
}

func (e *Engine) rootRevertPath(digest contract.Digest) string {
	return filepath.Join(e.opts.JournalDir, rootRevertsDir, string(digest)+jsonExt)
}

func (e *Engine) revertMarkerPath(applyRunID contract.RunID) string {
	return filepath.Join(e.opts.JournalDir, revertsDir, string(applyRunID)+jsonExt)
}

func validApprovalPhrase(phrase string) bool {
	if len(phrase) != approvalPhraseLength {
		return false
	}
	raw, err := hex.DecodeString(phrase)
	return err == nil && hex.EncodeToString(raw) == phrase
}

func (e *Engine) findDigestByPhrase(subDir, phrase string) (contract.Digest, error) {
	if !validApprovalPhrase(phrase) {
		return "", fmt.Errorf("%w: invalid approval phrase", ErrRootInputsChanged)
	}
	entries, err := os.ReadDir(filepath.Join(e.opts.JournalDir, subDir))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("%w: no staged bundle matching phrase", ErrRootInputsChanged)
		}
		return "", fmt.Errorf("list staged bundles: %w", err)
	}
	var matched contract.Digest
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, jsonExt) {
			continue
		}
		cand := contract.Digest(strings.TrimSuffix(name, jsonExt))
		if !validDigest(cand) {
			continue
		}
		if strings.HasPrefix(string(cand), phrase) {
			if matched != "" {
				return "", fmt.Errorf("%w: approval phrase matches multiple staged bundles", ErrRootInputsChanged)
			}
			matched = cand
		}
	}
	if matched == "" {
		return "", fmt.Errorf("%w: no staged bundle matching approval phrase", ErrRootInputsChanged)
	}
	return matched, nil
}

// FindRootPlanByPhrase looks up a staged root apply plan by its 12-character
// approval phrase.
func (e *Engine) FindRootPlanByPhrase(phrase string) (contract.Plan, error) {
	d, err := e.findDigestByPhrase(rootPlansDir, phrase)
	if err != nil {
		return contract.Plan{}, err
	}
	return e.ReadRootPlan(d)
}

func (e *Engine) readRootRevertBundle(digest contract.Digest) (rootRevertBundle, error) {
	var staged rootRevertBundle
	if !validDigest(digest) {
		return staged, ErrRootInputsChanged
	}
	found, err := readJSON(e.rootRevertPath(digest), &staged)
	if err != nil || !found {
		return staged, fmt.Errorf("%w: cannot read staged revert bundle for plan %s", ErrRootInputsChanged, digest)
	}
	return staged, nil
}

// FindRootRevertByPhrase looks up a staged root revert plan and receipt by its
// 12-character approval phrase.
func (e *Engine) FindRootRevertByPhrase(phrase string) (contract.Plan, contract.Receipt, error) {
	d, err := e.findDigestByPhrase(rootRevertsDir, phrase)
	if err != nil {
		return contract.Plan{}, contract.Receipt{}, err
	}
	staged, err := e.readRootRevertBundle(d)
	if err != nil {
		return contract.Plan{}, contract.Receipt{}, err
	}
	return staged.Plan, staged.Receipt, nil
}

func (e *Engine) revertMarkers() (appliedReverted map[contract.RunID]bool, revertRuns map[contract.RunID]bool, err error) {
	appliedReverted = map[contract.RunID]bool{}
	revertRuns = map[contract.RunID]bool{}
	entries, rerr := os.ReadDir(filepath.Join(e.opts.JournalDir, revertsDir))
	if rerr != nil {
		if errors.Is(rerr, fs.ErrNotExist) {
			return appliedReverted, revertRuns, nil
		}
		return nil, nil, fmt.Errorf("list revert markers: %w", rerr)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), jsonExt) {
			continue
		}
		var m revertMarker
		found, err := readJSON(filepath.Join(e.opts.JournalDir, revertsDir, entry.Name()), &m)
		if err != nil {
			return nil, nil, err
		}
		if found {
			appliedReverted[m.ApplyRunID] = true
			revertRuns[m.RevertRunID] = true
		}
	}
	return appliedReverted, revertRuns, nil
}

// ReadRootPlanInputs returns a copy of the staged inputs recorded when plan
// digest was staged, so the CLI can bind execution and resume to the same
// target account that was previewed and approved.
func (e *Engine) ReadRootPlanInputs(d contract.Digest) (contract.Inputs, error) {
	staged, err := e.readRootBundle(d)
	if err != nil {
		return contract.Inputs{}, err
	}
	return cloneInputs(staged.Context.Inputs), nil
}

// PendingRecord returns a copy of the journal's intent record when a run is
// unfinished, or nil when idle or absent. It is read-only.
func (e *Engine) PendingRecord() (*Record, error) {
	r, err := e.readRecord()
	if err != nil || !r.unfinished() {
		return nil, err
	}
	cp := *r
	return &cp, nil
}

// LatestActiveChange scans non-reverted verified/deferred apply receipts for
// unit (newest first) to find the latest kit-recorded change to target. If a
// newer opt-out removed target, it returns found=false.
func (e *Engine) LatestActiveChange(unit contract.UnitID, target string) (contract.AppliedChange, bool, error) {
	appliedReverted, revertRuns, err := e.revertMarkers()
	if err != nil {
		return contract.AppliedChange{}, false, err
	}
	entries, err := os.ReadDir(filepath.Join(e.opts.JournalDir, receiptsDir))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return contract.AppliedChange{}, false, nil
		}
		return contract.AppliedChange{}, false, fmt.Errorf("list receipts: %w", err)
	}
	var receipts []contract.Receipt
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), jsonExt) {
			continue
		}
		var r contract.Receipt
		found, err := readJSON(filepath.Join(e.opts.JournalDir, receiptsDir, entry.Name()), &r)
		if err != nil {
			return contract.AppliedChange{}, false, err
		}
		if !found || r.Unit != unit {
			continue
		}
		if r.Outcome != contract.OutcomeVerified && r.Outcome != contract.OutcomeDeferred {
			continue
		}
		if appliedReverted[r.RunID] || revertRuns[r.RunID] || e.isRevertPlanDigest(r.PlanDigest) {
			continue
		}
		receipts = append(receipts, r)
	}
	slices.SortFunc(receipts, func(a, b contract.Receipt) int {
		if a.Time.After(b.Time) {
			return -1
		}
		if b.Time.After(a.Time) {
			return 1
		}
		return strings.Compare(string(b.RunID), string(a.RunID))
	})
	for _, r := range receipts {
		for i := len(r.Changes) - 1; i >= 0; i-- {
			ch := r.Changes[i]
			if ch.Target != target {
				continue
			}
			switch ch.Action {
			case contract.ActionRemove:
				return contract.AppliedChange{}, false, nil
			case contract.ActionCreate, contract.ActionReplace:
				return ch, true, nil
			case contract.ActionNone, contract.ActionSet:
			}
		}
	}
	return contract.AppliedChange{}, false, nil
}

// ReadBackupBytes reads the verified pre-apply backup bytes recorded for target
// in runID's manifest. It returns (nil, false, nil) when the file was absent
// before runID ran.
func (e *Engine) ReadBackupBytes(runID contract.RunID, target string) ([]byte, bool, error) {
	if err := platform.ValidateRunID(runID); err != nil {
		return nil, false, fmt.Errorf("read backup run: %w", err)
	}
	m, err := e.readManifest(runID)
	if err != nil {
		return nil, false, err
	}
	en, ok := m.entry(target)
	if !ok {
		return nil, false, nil
	}
	switch en.Kind {
	case KindAbsent:
		return nil, false, nil
	case KindFile:
		index, err := strconv.Atoi(en.Data)
		if err != nil || index < 0 || strconv.Itoa(index) != en.Data || index >= len(m.Entries) || m.Entries[index].Path != target {
			return nil, false, fmt.Errorf("%w: invalid file backup for %q", ErrCorruptRecord, target)
		}
		data, err := readFileAt(filepath.Join(e.backupDir(runID), en.Data))
		if err != nil {
			return nil, false, err
		}
		if digest(data) != en.Digest {
			return nil, false, fmt.Errorf("%w: %q", ErrBackupMismatch, target)
		}
		return data, true, nil
	default:
		return nil, false, nil
	}
}

func (e *Engine) isRevertPlanDigest(d contract.Digest) bool {
	if !validDigest(d) {
		return false
	}
	_, err := os.Stat(e.rootRevertPath(d))
	return err == nil
}

func (e *Engine) writeRevertMarker(applyRunID, revertRunID contract.RunID, unit contract.UnitID) error {
	if err := e.mkdirDurable(filepath.Join(e.opts.JournalDir, revertsDir)); err != nil {
		return err
	}
	return e.writeJSON(e.revertMarkerPath(applyRunID), revertMarker{
		ApplyRunID:  applyRunID,
		RevertRunID: revertRunID,
		Unit:        unit,
		Time:        e.opts.Now().UTC(),
	})
}

// LatestRevertibleReceipt returns the newest verified or deferred apply
// receipt for unit that has not yet been reverted. Returns nil, nil when none exists.
func (e *Engine) LatestRevertibleReceipt(unit contract.UnitID) (*contract.Receipt, error) {
	appliedReverted, revertRuns, err := e.revertMarkers()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(e.opts.JournalDir, receiptsDir))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("list receipts: %w", err)
	}
	var best *contract.Receipt
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), jsonExt) {
			continue
		}
		var r contract.Receipt
		found, err := readJSON(filepath.Join(e.opts.JournalDir, receiptsDir, entry.Name()), &r)
		if err != nil {
			return nil, err
		}
		if !found || r.Unit != unit {
			continue
		}
		if r.Outcome != contract.OutcomeVerified && r.Outcome != contract.OutcomeDeferred {
			continue
		}
		if appliedReverted[r.RunID] || revertRuns[r.RunID] || e.isRevertPlanDigest(r.PlanDigest) {
			continue
		}
		if best == nil || r.Time.After(best.Time) || (r.Time.Equal(best.Time) && r.RunID > best.RunID) {
			cp := r
			best = &cp
		}
	}
	return best, nil
}

// StageRootRevert previews and stages a receipt-backed root revert plan.
func (e *Engine) StageRootRevert(ctx context.Context, u RootUnit, receipt contract.Receipt) (contract.Plan, error) {
	if e.opts.Scope != contract.ScopeRoot || !e.opts.isRoot() {
		return contract.Plan{}, ErrRootApprovalRequired
	}
	desc, err := u.Describe(ctx)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	if desc.Scope != contract.ScopeRoot || desc.Unit != u.ID() || receipt.Unit != u.ID() {
		return contract.Plan{}, fmt.Errorf("%w: %s is not a matching root unit", ErrInvalidOptions, u.ID())
	}
	stored, err := e.readReceipt(receipt.RunID)
	if err != nil {
		return contract.Plan{}, err
	}
	if stored == nil || stored.Unit != u.ID() ||
		(stored.Outcome != contract.OutcomeVerified && stored.Outcome != contract.OutcomeDeferred) {
		return contract.Plan{}, fmt.Errorf("%w: receipt %q for %s", ErrNoReceiptToRevert, receipt.RunID, u.ID())
	}
	appliedReverted, _, err := e.revertMarkers()
	if err != nil {
		return contract.Plan{}, err
	}
	if appliedReverted[stored.RunID] {
		return contract.Plan{}, fmt.Errorf("%w: receipt %q already reverted", ErrNoReceiptToRevert, stored.RunID)
	}

	changes := make([]contract.Change, 0, len(stored.Changes))
	for i := len(stored.Changes) - 1; i >= 0; i-- {
		ch := stored.Changes[i]
		switch ch.Action {
		case contract.ActionCreate:
			changes = append(changes, contract.Change{
				Target: ch.Target, Action: contract.ActionRemove, Before: ch.After, Risk: ch.Risk,
			})
		case contract.ActionReplace:
			changes = append(changes, contract.Change{
				Target: ch.Target, Action: contract.ActionReplace, Before: ch.After, After: ch.Before, Risk: ch.Risk,
			})
		case contract.ActionRemove:
			changes = append(changes, contract.Change{
				Target: ch.Target, Action: contract.ActionCreate, After: ch.Before, Risk: ch.Risk,
			})
		case contract.ActionNone, contract.ActionSet:
		}
	}

	p := contract.Plan{
		ID:           contract.PlanID("revert-" + string(stored.RunID)),
		Unit:         u.ID(),
		Changes:      changes,
		NonDefaults:  []contract.ConfigKey{},
		BlockedBy:    []string{},
		CannotUndo:   []string{},
		InputsDigest: digest([]byte("revert:" + string(stored.RunID) + ":" + string(stored.PlanDigest))),
	}
	p.Digest, err = planDigest(p)
	if err != nil {
		return contract.Plan{}, err
	}
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("stage root revert: %w", err)
	}
	if err := e.mkdirDurable(filepath.Join(e.opts.JournalDir, rootRevertsDir)); err != nil {
		return contract.Plan{}, err
	}
	if err := e.writeJSON(e.rootRevertPath(p.Digest), rootRevertBundle{Plan: p, Receipt: *stored}); err != nil {
		return contract.Plan{}, err
	}
	return p, nil
}

// RevertRoot executes an approved, staged, receipt-backed root revert as a
// durable engine transaction with pre-revert backup and interrupted-revert recovery.
func (e *Engine) RevertRoot(ctx context.Context, u RootUnit, revertPlan contract.Plan, receipt contract.Receipt, phrase string) error {
	desc, err := u.Describe(ctx)
	if err != nil {
		return fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	if revertPlan.Unit != u.ID() || desc.Unit != u.ID() || receipt.Unit != u.ID() {
		return ErrUnitMismatch
	}
	if e.opts.Scope != contract.ScopeRoot || desc.Scope != contract.ScopeRoot {
		return fmt.Errorf("%w: %s needs a root unit and root journal", ErrInvalidOptions, u.ID())
	}
	if !e.opts.isRoot() {
		return e.recordBlockedRootStep(u.ID(), revertPlan.Digest, "root privileges required")
	}
	p := cloneRootPlan(revertPlan)
	d, err := planDigest(p)
	if err != nil {
		return err
	}
	short := ApprovalPhrase(d)
	if p.InputsDigest == "" || p.Digest != d || len(p.BlockedBy) != 0 ||
		subtle.ConstantTimeCompare([]byte(short), []byte(phrase)) != 1 {
		return e.BlockRootStep(u.ID(), p.Digest, false)
	}
	uidText, _ := e.opts.LookupEnv("SUDO_UID")
	uid, err := strconv.ParseUint(uidText, 10, 32)
	if err != nil {
		uid = uint64(os.Getuid()) //nolint:gosec // OS user IDs are non-negative uint32 values.
	}
	approval := &rootApproval{PlanDigest: p.Digest, AccountUID: uint32(uid), Time: e.opts.Now().UTC()}

	self, err := e.opts.Inspector.Self(ctx)
	if err != nil {
		return fmt.Errorf("own identity: %w", err)
	}
	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return err
	}
	defer l.releaseHost()

	var rec *Record
	var verifiedReceipt contract.Receipt
	if err := l.withJournal(ctx, func() error {
		if rec, err = e.readRecord(); err != nil || rec.unfinished() {
			return err
		}
		staged, err := e.readRootRevertBundle(p.Digest)
		if err != nil {
			return err
		}
		if staged.Plan.Digest != p.Digest || staged.Receipt.RunID != receipt.RunID || staged.Receipt.Unit != u.ID() {
			return ErrRootInputsChanged
		}
		appliedReverted, _, err := e.revertMarkers()
		if err != nil {
			return err
		}
		if appliedReverted[staged.Receipt.RunID] {
			return fmt.Errorf("%w: receipt %q already reverted", ErrRootInputsChanged, staged.Receipt.RunID)
		}
		verifiedReceipt = staged.Receipt
		if err := e.prepareJournal(); err != nil {
			return err
		}
		return e.removeOrphanBackups(rec)
	}); err != nil {
		return err
	}
	if rec.unfinished() {
		return e.blockedBy(ctx, rec)
	}
	return e.runRevert(ctx, l, self, u, desc, p, verifiedReceipt, approval)
}

func (e *Engine) runRevert(
	ctx context.Context,
	l *locks,
	self platform.ProcessIdentity,
	u contract.Unit,
	desc contract.Description,
	revertPlan contract.Plan,
	receipt contract.Receipt,
	approval *rootApproval,
) error {
	bk := context.WithoutCancel(ctx)
	runID, err := newRunID()
	if err != nil {
		return err
	}
	m, err := e.backup(bk, runID, desc)
	if err != nil {
		return err
	}
	rec := &Record{
		Op: OpRevert, Status: StatusApplying, RunID: runID, Unit: desc.Unit,
		PlanID: revertPlan.ID, PlanDigest: revertPlan.Digest, PlanDigestKind: PlanDigestCanonical,
		Scope: e.opts.Scope, Executor: self, RootApproval: approval,
		RevertReceiptID: receipt.RunID,
		RestrictRestore: true,
	}
	if err := l.withJournal(bk, func() error {
		if approval != nil {
			if err := e.writeRootApproval(runID, approval); err != nil {
				return err
			}
		}
		return e.writeRecord(rec)
	}); err != nil {
		return err
	}
	e.fault(PointIntent)

	t := newTx(e, l, rec, desc, m)
	step, stop := e.withGrace(ctx)
	defer stop()
	stepErr := u.Revert(step, t, receipt)
	e.fault(PointApplied)
	if stepErr = errors.Join(stepErr, t.sinkErr()); stepErr != nil {
		stepErr = fmt.Errorf("revert %s: %w", u.ID(), stepErr)
	}
	if errors.Is(stepErr, ErrEmptinessUnknown) {
		return stepErr
	}
	if stepErr != nil && errors.Is(context.Cause(step), ErrCancelled) {
		return fmt.Errorf("%w: run %s stopped after the grace period: %w", ErrCancelled, runID, stepErr)
	}
	if stepErr != nil {
		rec.RestrictRestore = t.RestrictRestore()
		rec.TouchedPaths = t.TouchedPaths()
		rec.ExpectedDigests = t.ExpectedDigests()
		rec.PreviousDigests = t.PreviousDigests()
		return e.failRun(bk, l, rec, m, stepErr)
	}
	if err := e.writeReceipt(contract.Receipt{
		RunID: runID, Unit: desc.Unit, PlanDigest: revertPlan.Digest, Changes: t.Changes(),
		Time: e.opts.Now().UTC(), Outcome: contract.OutcomeVerified,
	}); err != nil {
		return err
	}
	e.fault(PointReceipt)
	if err := l.withJournal(bk, func() error {
		return e.writeRevertMarker(receipt.RunID, runID, desc.Unit)
	}); err != nil {
		return err
	}
	rec.Status = StatusIdle
	if err := l.withJournal(bk, func() error { return e.writeRecord(rec) }); err != nil {
		return err
	}
	e.fault(PointIdle)
	return nil
}
