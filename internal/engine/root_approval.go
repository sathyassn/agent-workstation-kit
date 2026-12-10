package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	approvalPhraseLength = 12
	rootPlansDir         = "root-plans"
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

// FindRootPlan looks up a staged root plan by its full digest or its unique
// 12-character approval phrase without exposing staged input bytes.
func (e *Engine) FindRootPlan(phrase string) (contract.Plan, error) {
	if validDigest(contract.Digest(phrase)) {
		return e.ReadRootPlan(contract.Digest(phrase))
	}
	if len(phrase) != approvalPhraseLength || !isLowerHex(phrase) {
		return contract.Plan{}, fmt.Errorf("%w: invalid approval phrase", ErrRootInputsChanged)
	}
	entries, err := os.ReadDir(filepath.Join(e.opts.JournalDir, rootPlansDir))
	if err != nil {
		return contract.Plan{}, fmt.Errorf("%w: cannot read staged root plans", ErrRootInputsChanged)
	}
	var match contract.Digest
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if len(name) != sha256.Size*2+len(jsonExt) || filepath.Ext(name) != jsonExt {
			continue
		}
		stem := contract.Digest(name[:len(name)-len(jsonExt)])
		if !validDigest(stem) || string(stem[:approvalPhraseLength]) != phrase {
			continue
		}
		if match != "" {
			return contract.Plan{}, fmt.Errorf("%w: ambiguous approval phrase", ErrRootInputsChanged)
		}
		match = stem
	}
	if match == "" {
		return contract.Plan{}, fmt.Errorf("%w: no staged plan matches approval phrase", ErrRootInputsChanged)
	}
	return e.ReadRootPlan(match)
}

func isLowerHex(s string) bool {
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return len(s) > 0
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
	return staged, nil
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
	p.Warnings = slices.Clone(p.Warnings)
	p.Handovers = slices.Clone(p.Handovers)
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
