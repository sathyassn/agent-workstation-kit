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
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	approvalPhraseLength         = 12
	rootPlansDir                 = "root-plans"
	handoversDir                 = "handovers"
	rootApprovalsDir             = "root-approvals"
	reasonRootPrivilegesRequired = "root privileges required"
	reasonHandoverPending        = "human hand-over pending verification"
	maxJournaledFileBytes        = 1 << 20 // 1 MiB safety bound for live journaled ledger verification
)

// RootUnit checks the live facts its plan depends on. The engine calls the
// check with verified staged inputs while holding the host and journal locks.
type RootUnit interface {
	contract.Unit
	CheckPreconditions(context.Context, contract.Plan) error
}

// RootRevertUnit stages and validates an approved root revert before mutation.
type RootRevertUnit interface {
	RootUnit
	PlanRevert(ctx context.Context, r contract.Receipt) (contract.Plan, map[string][]byte, error)
	CheckRevertPreconditions(ctx context.Context, p contract.Plan, r contract.Receipt, resuming bool, completedSteps []string) error
}

type rootPlanBundle struct {
	Op             Operation         `json:"op,omitempty"`
	Plan           contract.Plan     `json:"plan"`
	Receipt        *contract.Receipt `json:"receipt,omitempty"`
	RevertedRunIDs []contract.RunID  `json:"reverted_run_ids,omitempty"`
	Context        rootPlanContext   `json:"context"`
	Files          map[string][]byte `json:"files"`
	// StagedAt is when the preview was saved. It is not part of the digest.
	StagedAt *time.Time `json:"staged_at,omitempty"`
}

type rootPlanContext struct {
	Op             Operation         `json:"op,omitempty"`
	Receipt        *contract.Receipt `json:"receipt,omitempty"`
	RevertedRunIDs []contract.RunID  `json:"reverted_run_ids,omitempty"`
	Inputs         contract.Inputs   `json:"inputs"`
	FleetCommit    string            `json:"fleet_commit,omitempty"`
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
	if _, ok := u.(RootRevertUnit); ok {
		if err := e.verifyLiveJournaledFiles(u.ID()); err != nil {
			return contract.Plan{}, err
		}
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
	stagedAt := e.opts.Now().UTC()
	staged.StagedAt = &stagedAt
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

// StagedRootInputs returns the inputs that a saved preview was made from. Nothing
// is approved by them: the approved run reads and checks them again.
func (e *Engine) StagedRootInputs(p contract.Plan) (contract.Inputs, error) {
	staged, err := e.readRootBundle(p.Digest)
	if err != nil {
		return contract.Inputs{}, err
	}
	in := staged.Context.Inputs
	in.Files = staged.Files
	return cloneInputs(in), nil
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
	if err := e.recordHandover(contract.HandoverBlocked, unit, digest, reason); err != nil {
		return fmt.Errorf("%w (cannot record hand-over: %w)", blocked, err)
	}
	return blocked
}

func (e *Engine) recordHandover(status contract.HandoverStatus, unit contract.UnitID, digest contract.Digest, reason string) error {
	id, err := newRunID()
	if err != nil {
		return err
	}
	return e.recordRunHandover(id, status, unit, digest, reason)
}

func (e *Engine) recordRunHandover(id contract.RunID, status contract.HandoverStatus, unit contract.UnitID, digest contract.Digest, reason string) error {
	dir := filepath.Join(e.opts.JournalDir, handoversDir)
	if err := e.mkdirDurable(dir); err != nil {
		return err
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
	}{status, unit, digest, reason, e.opts.Now().UTC()}
	return e.writeJSON(filepath.Join(dir, string(id)+jsonExt), entry)
}

// ApplyRoot checks the full digest and the person's phrase before any lock.
// The transaction checks the staged files and live preconditions under both
// locks before it prepares the journal or backs up a target.
func (e *Engine) ApplyRoot(ctx context.Context, u RootUnit, p contract.Plan, phrase string) error {
	return e.ApplyRootWithDrift(ctx, u, p, phrase, "")
}

// ApplyRootWithDrift applies an approved root plan after checking live drift.
// When drift is reported, re-apply authorises reconciliation, ignore records
// the finding and skips the unit, and adopt returns ErrAdoptPending so the
// caller can update the configuration. A drift choice never bypasses root
// privilege or approval phrase checks.
func (e *Engine) ApplyRootWithDrift(ctx context.Context, u RootUnit, p contract.Plan, phrase string, choice DriftChoice) (err error) {
	defer redactReturnedError(&err)
	if err := validateDriftChoice(choice); err != nil {
		return err
	}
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
		return e.recordBlockedRootStep(u.ID(), p.Digest, reasonRootPrivilegesRequired)
	}
	if err := e.CheckBaselineGate(u.ID(), desc.Scope); err != nil {
		return err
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
	if closes, err := e.closeInterruptedApply(ctx, u, p); closes {
		return err
	}
	uidText, _ := e.opts.LookupEnv("SUDO_UID")
	uid, err := strconv.ParseUint(uidText, 10, 32)
	if err != nil {
		uid = uint64(os.Getuid()) //nolint:gosec // OS user IDs are non-negative uint32 values.
	}
	approval := &rootApproval{PlanDigest: p.Digest, AccountUID: uint32(uid), Time: e.opts.Now().UTC()}
	return e.around(ctx, func(ctx context.Context) error { return e.apply(ctx, u, desc, p, approval, choice) })
}

// around carries an approved change through Options.Around.
func (e *Engine) around(ctx context.Context, change func(context.Context) error) error {
	if e.opts.Around == nil {
		return change(ctx)
	}
	return e.opts.Around(ctx, change)
}

func canonicalReceiptEqual(a, b contract.Receipt) bool {
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ab, bb)
}

func (e *Engine) verifyJournalReceipt(unit contract.UnitID, receipt contract.Receipt) error {
	if receipt.Unit != unit || (receipt.Outcome != contract.OutcomeVerified && receipt.Outcome != contract.OutcomeDeferred) {
		return fmt.Errorf("%w: revert requires a verified or deferred %s receipt", ErrInvalidOptions, unit)
	}
	if err := platform.ValidateRunID(receipt.RunID); err != nil {
		return fmt.Errorf("%w: invalid receipt run ID %q: %w", ErrInvalidOptions, receipt.RunID, err)
	}
	recorded, err := e.readReceipt(receipt.RunID)
	if err != nil {
		return fmt.Errorf("read journal receipt %s: %w", receipt.RunID, err)
	}
	if recorded == nil {
		return fmt.Errorf("%w: receipt %s not found in journal", ErrRootInputsChanged, receipt.RunID)
	}
	if !canonicalReceiptEqual(*recorded, receipt) {
		return fmt.Errorf("%w: supplied receipt %s does not match journal receipt", ErrRootInputsChanged, receipt.RunID)
	}
	if recorded.PlanDigest != "" {
		if staged, serr := e.readRootBundle(recorded.PlanDigest); serr == nil && staged.Op == OpRevert {
			return fmt.Errorf("%w: receipt %s is a revert receipt and cannot be reverted", ErrInvalidOptions, receipt.RunID)
		}
	}
	infos, err := e.readUnitReceipts(unit)
	if err != nil {
		return err
	}
	reverted := markRevertedReceipts(infos)
	for i, info := range infos {
		if info.receipt.RunID == receipt.RunID && reverted[i] {
			return fmt.Errorf("%w: receipt %s has already been reverted", ErrRootInputsChanged, receipt.RunID)
		}
	}
	return nil
}

type fileTransition struct {
	from          contract.Digest
	to            contract.Digest
	runID         contract.RunID
	isRevert      bool
	revertedRunID contract.RunID
}

type journalReceiptInfo struct {
	receipt          contract.Receipt
	isRevert         bool
	revertedRunID    contract.RunID
	revertedRunIDs   []contract.RunID
	removedPlanPaths []string
	stagedDigests    map[string]contract.Digest
	transitions      map[string]fileTransition
}

func (info journalReceiptInfo) claimedRevertedRunIDs() []contract.RunID {
	var ids []contract.RunID
	if info.revertedRunID != "" {
		ids = append(ids, info.revertedRunID)
	}
	for _, id := range info.revertedRunIDs {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (e *Engine) activeApplyRunIDs(unit contract.UnitID) ([]contract.RunID, error) {
	infos, err := e.readUnitReceipts(unit)
	if err != nil {
		return nil, err
	}
	reverted := markRevertedReceipts(infos)
	var active []contract.RunID
	for i, info := range infos {
		if info.isRevert || reverted[i] {
			continue
		}
		active = append(active, info.receipt.RunID)
	}
	slices.Sort(active)
	return active, nil
}

// rootRevertRuns returns every run that r, the receipt of a completed root
// unit revert, accounts for: its own and the apply runs it undid. It returns
// nil for any other receipt.
func (e *Engine) rootRevertRuns(r contract.Receipt) []contract.RunID {
	if r.PlanDigest == "" {
		return nil
	}
	staged, err := e.readRootBundle(r.PlanDigest)
	if err != nil || staged.Op != OpRevert {
		return nil
	}
	runs := append([]contract.RunID{r.RunID}, staged.RevertedRunIDs...)
	if staged.Receipt != nil && !slices.Contains(runs, staged.Receipt.RunID) {
		runs = append(runs, staged.Receipt.RunID)
	}
	return runs
}

// recordRootUnitRevertedLocked drops the runs a root unit revert undid from
// the unit index and marks their dependants stale. Call it under the journal
// lock before the record closes.
func (e *Engine) recordRootUnitRevertedLocked(rec *Record) error {
	idx, err := e.readUnitIndex()
	if err != nil {
		return err
	}
	for _, run := range e.rootRevertRuns(contract.Receipt{RunID: rec.RunID, PlanDigest: rec.PlanDigest}) {
		idx.dropReceipt(rec.Unit, run)
	}
	idx.markStale(rec.Unit, rec.RunID, staleReasonRevert, e.opts.Now(), e.catalogGraph(""))
	return e.writeUnitIndex(idx)
}

// recordReceiptRevertedLocked drops the run Engine.Revert undid, and the runs
// of the unit after it, from the unit index and marks dependants stale. The
// later runs changed nothing: Revert undoes the latest run that did.
func (e *Engine) recordReceiptRevertedLocked(rec *Record) error {
	idx, err := e.readUnitIndex()
	if err != nil {
		return err
	}
	if en := idx.find(rec.Unit); en != nil {
		if i := slices.Index(en.Receipts, rec.RevertedRun); i >= 0 {
			for _, run := range slices.Clone(en.Receipts[i:]) {
				idx.dropReceipt(rec.Unit, run)
			}
		}
	}
	idx.markStale(rec.Unit, rec.RunID, staleReasonRevert, e.opts.Now(), e.catalogGraph(""))
	return e.writeUnitIndex(idx)
}

// readUnitReceipts lists unit's completed runs. A run that a revert to a
// restore point undid is left out: its files are back as they were before it.
func (e *Engine) readUnitReceipts(unit contract.UnitID) ([]journalReceiptInfo, error) {
	undone, err := e.undoneRuns()
	if err != nil {
		return nil, err
	}
	dirPath := filepath.Join(e.opts.JournalDir, receiptsDir)
	dir, err := openDir(dirPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open receipts dir: %w", err)
	}
	names, listErr := listDir(dir)
	_ = dir.Close()
	if listErr != nil {
		return nil, fmt.Errorf("list receipts: %w", listErr)
	}
	slices.Sort(names)
	var infos []journalReceiptInfo
	for _, n := range names {
		if !strings.HasSuffix(n, jsonExt) || strings.Contains(n, tempMarker) {
			continue
		}
		var r contract.Receipt
		ok, err := readJSON(filepath.Join(dirPath, n), &r)
		if err != nil {
			return nil, err
		}
		if !ok || r.Unit != unit || undone[r.RunID] != "" {
			continue
		}
		if r.Outcome != contract.OutcomeVerified && r.Outcome != contract.OutcomeDeferred {
			continue
		}
		info := journalReceiptInfo{receipt: r}
		if r.PlanDigest != "" {
			if staged, serr := e.readRootBundle(r.PlanDigest); serr == nil && staged.Op == OpRevert {
				info.isRevert = true
				if staged.Receipt != nil {
					info.revertedRunID = staged.Receipt.RunID
				}
				if len(staged.RevertedRunIDs) > 0 {
					info.revertedRunIDs = slices.Clone(staged.RevertedRunIDs)
				}
				if len(staged.Files) > 0 {
					info.stagedDigests = make(map[string]contract.Digest, len(staged.Files))
					for k, data := range staged.Files {
						info.stagedDigests[filepath.Clean(k)] = digest(data)
					}
				}
				for _, ch := range staged.Plan.Changes {
					if ch.Action == contract.ActionRemove && filepath.IsAbs(ch.Target) && !strings.Contains(ch.Target, "#") {
						info.removedPlanPaths = append(info.removedPlanPaths, filepath.Clean(ch.Target))
					}
				}
			}
		}
		transitions, err := extractReceiptFileTransitions(info)
		if err != nil {
			return nil, err
		}
		info.transitions = transitions
		infos = append(infos, info)
	}
	return infos, nil
}

func extractReceiptFileTransitions(info journalReceiptInfo) (map[string]fileTransition, error) {
	out := make(map[string]fileTransition)
	seen := make(map[string]bool)
	for _, ch := range info.receipt.Changes {
		if !filepath.IsAbs(ch.Target) || strings.Contains(ch.Target, "#") {
			continue
		}
		target := filepath.Clean(ch.Target)
		switch ch.Action {
		case contract.ActionCreate:
			if ch.Before != "" || ch.After == "" {
				return nil, fmt.Errorf("%w: malformed create transition for %s in receipt %s", ErrRootInputsChanged, target, info.receipt.RunID)
			}
			if !seen[target] {
				out[target] = fileTransition{
					from:          "",
					to:            ch.After,
					runID:         info.receipt.RunID,
					isRevert:      info.isRevert,
					revertedRunID: info.revertedRunID,
				}
				seen[target] = true
			} else {
				tr := out[target]
				tr.to = ch.After
				out[target] = tr
			}
		case contract.ActionReplace:
			if ch.After == "" {
				return nil, fmt.Errorf("%w: malformed replace transition for %s in receipt %s", ErrRootInputsChanged, target, info.receipt.RunID)
			}
			if !seen[target] {
				out[target] = fileTransition{
					from:          ch.Before,
					to:            ch.After,
					runID:         info.receipt.RunID,
					isRevert:      info.isRevert,
					revertedRunID: info.revertedRunID,
				}
				seen[target] = true
			} else {
				tr := out[target]
				tr.to = ch.After
				out[target] = tr
			}
		case contract.ActionRemove:
			from := ch.Before
			if from == "" && info.isRevert {
				from = info.stagedDigests[target]
			}
			if !seen[target] {
				if from == "" {
					return nil, fmt.Errorf("%w: unanchored remove transition for %s in receipt %s", ErrRootInputsChanged, target, info.receipt.RunID)
				}
				out[target] = fileTransition{
					from:          from,
					to:            "",
					runID:         info.receipt.RunID,
					isRevert:      info.isRevert,
					revertedRunID: info.revertedRunID,
				}
				seen[target] = true
			} else {
				tr := out[target]
				tr.to = ""
				out[target] = tr
			}
		}
	}
	if info.isRevert {
		for _, target := range info.removedPlanPaths {
			if seen[target] {
				continue
			}
			// A resumed revert may have removed target in an earlier attempt before
			// crashing; anchor the remove to its staged pre-revert digest.
			if d, ok := info.stagedDigests[target]; ok && d != "" {
				out[target] = fileTransition{
					from:          d,
					to:            "",
					runID:         info.receipt.RunID,
					isRevert:      true,
					revertedRunID: info.revertedRunID,
				}
				seen[target] = true
			}
		}
	}
	return out, nil
}

func compareReceiptTimeRunID(a, b journalReceiptInfo) int {
	if a.receipt.Time.Before(b.receipt.Time) {
		return -1
	}
	if a.receipt.Time.After(b.receipt.Time) {
		return 1
	}
	return strings.Compare(string(a.receipt.RunID), string(b.receipt.RunID))
}

func (e *Engine) readUnitReceiptsChronological(unit contract.UnitID) ([]journalReceiptInfo, error) {
	infos, err := e.readUnitReceipts(unit)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(infos, compareReceiptTimeRunID)
	if len(infos) > 1 {
		orderCausalReceipts(infos)
	}
	return infos, nil
}

// orderCausalReceipts topologically orders receipts across ALL timestamps using
// causal Before->After digest transitions and revert->apply edges, using
// wall-clock timestamp and RunID only as tie-breakers among causally ready
// receipts (H14).
func orderCausalReceipts(infos []journalReceiptInfo) {
	n := len(infos)
	reverted := markRevertedReceipts(infos)
	adj := make([][]int, n)
	indeg := make([]int, n)
	hasEdge := make(map[[2]int]bool)
	addEdge := func(u, v int) {
		if u == v || hasEdge[[2]int{u, v}] {
			return
		}
		hasEdge[[2]int{u, v}] = true
		adj[u] = append(adj[u], v)
		indeg[v]++
	}
	for i := range infos {
		for j := range infos {
			if i == j {
				continue
			}
			if infos[j].isRevert {
				if slices.Contains(infos[j].claimedRevertedRunIDs(), infos[i].receipt.RunID) {
					addEdge(i, j)
				}
				// Bound reverts already declare every active apply receipt from
				// their epoch; do not infer heuristic file-digest edges from
				// later epochs that repeat the same ledger bytes.
				if len(infos[j].revertedRunIDs) > 0 {
					continue
				}
			}
			if !reverted[i] && reverted[j] {
				continue
			}
			for target, trI := range infos[i].transitions {
				if trI.to == "" {
					continue
				}
				trJ, ok := infos[j].transitions[target]
				if !ok || trJ.from != trI.to {
					continue
				}
				// Avoid mutual edges between two idempotent self-loops on the same digest.
				if trI.from == trI.to && trJ.from == trJ.to {
					continue
				}
				addEdge(i, j)
			}
		}
	}
	var ready []int
	for i := range n {
		if indeg[i] == 0 {
			ready = append(ready, i)
		}
	}
	ordered := make([]journalReceiptInfo, 0, n)
	used := make([]bool, n)
	for len(ready) > 0 {
		slices.SortFunc(ready, func(a, b int) int {
			return compareReceiptTimeRunID(infos[a], infos[b])
		})
		cur := ready[0]
		ready = ready[1:]
		used[cur] = true
		ordered = append(ordered, infos[cur])
		for _, nxt := range adj[cur] {
			indeg[nxt]--
			if indeg[nxt] == 0 {
				ready = append(ready, nxt)
			}
		}
	}
	if len(ordered) == n {
		copy(infos, ordered)
		return
	}
	// Cycle fallback: append any remaining items in (Time, RunID) order.
	for i := range n {
		if !used[i] {
			ordered = append(ordered, infos[i])
		}
	}
	copy(infos, ordered)
}

// markRevertedReceipts identifies apply receipts that have a causal path to a
// completed revert receipt so LatestVerifiedReceipt and verifyJournalReceipt
// reject already-reverted (spent) applies even when wall-clock timestamps step
// backward across a revert boundary (H14).
func markRevertedReceipts(infos []journalReceiptInfo) []bool {
	n := len(infos)
	runIndex := make(map[contract.RunID]int, n)
	for i, info := range infos {
		runIndex[info.receipt.RunID] = i
	}
	reverted := make([]bool, n)
	hasLegacyRevert := false
	for j, info := range infos {
		if !info.isRevert {
			continue
		}
		if len(info.revertedRunIDs) > 0 {
			reverted[j] = true
			for _, targetID := range info.claimedRevertedRunIDs() {
				if idx, ok := runIndex[targetID]; ok && !infos[idx].isRevert {
					reverted[idx] = true
				}
			}
			continue
		}
		hasLegacyRevert = true
	}
	if !hasLegacyRevert {
		return reverted
	}

	revAdj := make([][]int, n)
	for i := range infos {
		if infos[i].isRevert {
			continue
		}
		for j := range infos {
			if i == j {
				continue
			}
			if infos[j].isRevert {
				if len(infos[j].revertedRunIDs) == 0 && infos[j].revertedRunID != "" && infos[j].revertedRunID == infos[i].receipt.RunID {
					revAdj[j] = append(revAdj[j], i)
				}
				continue
			}
			for target, trI := range infos[i].transitions {
				if trI.to == "" {
					continue
				}
				if trJ, ok := infos[j].transitions[target]; ok && trJ.from == trI.to && (trI.from != trI.to || trJ.from != trJ.to) {
					revAdj[j] = append(revAdj[j], i)
					break
				}
			}
		}
	}
	var queue []int
	mark := func(idx int) {
		if !reverted[idx] {
			reverted[idx] = true
			queue = append(queue, idx)
		}
	}
	drain := func() {
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, prev := range revAdj[cur] {
				mark(prev)
			}
		}
	}
	for i := range infos {
		if infos[i].isRevert && len(infos[i].revertedRunIDs) == 0 {
			mark(i)
		}
	}
	drain()

	// Legacy fallback for revert bundles written without explicit
	// reverted_run_ids: if an unbound revert removed a file digest D not
	// produced by its revertedRunID or that run's non-revert ancestors, link
	// non-revert producers of D.
	for j := range infos {
		if !infos[j].isRevert || len(infos[j].revertedRunIDs) > 0 {
			continue
		}
		anc := make([]bool, n)
		anc[j] = true
		aq := []int{j}
		for len(aq) > 0 {
			cur := aq[0]
			aq = aq[1:]
			for _, prev := range revAdj[cur] {
				if !anc[prev] {
					anc[prev] = true
					aq = append(aq, prev)
				}
			}
		}
		for target, trJ := range infos[j].transitions {
			if trJ.from == "" {
				continue
			}
			supplied := false
			for i := range infos {
				if anc[i] && !infos[i].isRevert {
					if trI, ok := infos[i].transitions[target]; ok && trI.to == trJ.from {
						supplied = true
						break
					}
				}
			}
			if supplied {
				continue
			}
			for i := range infos {
				if infos[i].isRevert {
					continue
				}
				if trI, ok := infos[i].transitions[target]; ok && trI.to == trJ.from {
					mark(i)
				}
			}
		}
	}
	drain()
	return reverted
}

func resolveFileWriteChain(path string, edges []fileTransition, validApplyRunIDs map[contract.RunID]bool) (contract.Digest, error) {
	states := make(map[contract.Digest]bool)
	inDeg := make(map[contract.Digest]int)
	outDeg := make(map[contract.Digest]int)
	undir := make(map[contract.Digest][]contract.Digest)
	nonRevertOut := make(map[contract.Digest]int)
	allRemovesAreRevert := true

	for _, e := range edges {
		if e.from == "" && e.to == "" {
			return "", fmt.Errorf("%w: empty journal write transition for %s in receipt %s", ErrRootInputsChanged, path, e.runID)
		}
		if e.isRevert && e.revertedRunID != "" && !validApplyRunIDs[e.revertedRunID] {
			return "", fmt.Errorf("%w: revert receipt %s references unknown apply receipt %s", ErrRootInputsChanged, e.runID, e.revertedRunID)
		}
		states[e.from] = true
		states[e.to] = true
		outDeg[e.from]++
		inDeg[e.to]++
		undir[e.from] = append(undir[e.from], e.to)
		undir[e.to] = append(undir[e.to], e.from)
		if !e.isRevert {
			nonRevertOut[e.from]++
		}
		if e.to == "" && !e.isRevert {
			allRemovesAreRevert = false
		}
	}

	// Verify the transition multigraph is connected (no orphaned islands).
	var seed contract.Digest
	for s := range states {
		seed = s
		break
	}
	visited := map[contract.Digest]bool{seed: true}
	queue := []contract.Digest{seed}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, nxt := range undir[cur] {
			if !visited[nxt] {
				visited[nxt] = true
				queue = append(queue, nxt)
			}
		}
	}
	if len(visited) != len(states) {
		return "", fmt.Errorf("%w: disconnected journal write chain for %s", ErrRootInputsChanged, path)
	}

	var starts, ends []contract.Digest
	for s := range states {
		bal := outDeg[s] - inDeg[s]
		switch bal {
		case 0:
		case 1:
			starts = append(starts, s)
		case -1:
			ends = append(ends, s)
		default:
			return "", fmt.Errorf("%w: broken or forked journal write chain for %s", ErrRootInputsChanged, path)
		}
	}
	if len(starts) != len(ends) || len(starts) > 1 {
		return "", fmt.Errorf("%w: ambiguous or forked journal write chain for %s", ErrRootInputsChanged, path)
	}
	if len(starts) == 1 {
		startState, endState := starts[0], ends[0]
		if startState != "" && nonRevertOut[startState] == 0 {
			return "", fmt.Errorf("%w: invalid journal write chain start for %s", ErrRootInputsChanged, path)
		}
		return endState, nil
	}

	// Closed circuit (outDeg == inDeg for every state).
	if len(states) == 1 {
		return seed, nil
	}
	if states[""] && allRemovesAreRevert {
		return "", nil
	}
	return "", fmt.Errorf("%w: ambiguous cyclic journal write chain for %s", ErrRootInputsChanged, path)
}

func (e *Engine) expectedJournaledFileDigests(unit contract.UnitID) (map[string]contract.Digest, error) {
	infos, err := e.readUnitReceipts(unit)
	if err != nil {
		return nil, err
	}
	validApplyRunIDs := make(map[contract.RunID]bool, len(infos))
	revertedRunIDs := make(map[contract.RunID]contract.RunID)
	for _, info := range infos {
		if !info.isRevert {
			validApplyRunIDs[info.receipt.RunID] = true
		}
	}
	perPath := make(map[string][]fileTransition)
	for _, info := range infos {
		if info.isRevert {
			for _, targetRunID := range info.claimedRevertedRunIDs() {
				if !validApplyRunIDs[targetRunID] {
					return nil, fmt.Errorf("%w: revert receipt %s references unknown apply receipt %s", ErrRootInputsChanged, info.receipt.RunID, targetRunID)
				}
				if prev, dup := revertedRunIDs[targetRunID]; dup {
					return nil, fmt.Errorf("%w: duplicate revert receipts %s and %s for apply receipt %s", ErrRootInputsChanged, prev, info.receipt.RunID, targetRunID)
				}
				revertedRunIDs[targetRunID] = info.receipt.RunID
			}
		}
		for path, tr := range info.transitions {
			perPath[path] = append(perPath[path], tr)
		}
	}
	paths := make([]string, 0, len(perPath))
	for p := range perPath {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	expected := make(map[string]contract.Digest, len(paths))
	for _, p := range paths {
		endDigest, err := resolveFileWriteChain(p, perPath[p], validApplyRunIDs)
		if err != nil {
			return nil, err
		}
		expected[p] = endDigest
	}
	return expected, nil
}

func (e *Engine) verifyJournaledFileAbsent(p string) error {
	par, err := e.openParent(e.real(p))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: open parent of journaled file %s: %w", ErrRootInputsChanged, p, err)
	}
	_, statErr := par.lstat()
	par.close()
	if errors.Is(statErr, fs.ErrNotExist) {
		return nil
	}
	if statErr != nil {
		return fmt.Errorf("%w: stat journaled file %s: %w", ErrRootInputsChanged, p, statErr)
	}
	return fmt.Errorf("%w: journaled file %s unexpectedly exists (expected absent after revert)", ErrRootInputsChanged, p)
}

// VerifyLiveJournaledFiles checks that every file tracked in the journal write
// chain for unit matches its expected live state on disk (either absent after
// a completed revert or present with its exact bounded-read digest) (H14).
func (e *Engine) VerifyLiveJournaledFiles(unit contract.UnitID) error {
	return e.verifyLiveJournaledFiles(unit)
}

// verifyLiveJournaledFiles checks that every file whose validated journal write
// chain for unit ends in a live digest still exists on disk with that exact
// digest, and every file whose chain ends in absence is still absent on disk,
// before preview, apply, or revert can trust live ledgers (H14).
func (e *Engine) verifyLiveJournaledFiles(unit contract.UnitID) error {
	expected, err := e.expectedJournaledFileDigests(unit)
	if err != nil {
		return err
	}
	if len(expected) == 0 {
		return nil
	}
	paths := make([]string, 0, len(expected))
	for p := range expected {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		want := expected[p]
		if want == "" {
			if err := e.verifyJournaledFileAbsent(p); err != nil {
				return err
			}
			continue
		}
		par, err := e.openParent(e.real(p))
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: expected prior journaled file %s (digest %s) is missing", ErrRootInputsChanged, p, want)
		}
		if err != nil {
			return fmt.Errorf("%w: open parent of prior journaled file %s: %w", ErrRootInputsChanged, p, err)
		}
		st, statErr := par.lstat()
		if errors.Is(statErr, fs.ErrNotExist) {
			par.close()
			return fmt.Errorf("%w: expected prior journaled file %s (digest %s) is missing", ErrRootInputsChanged, p, want)
		}
		if statErr != nil {
			par.close()
			return fmt.Errorf("%w: stat prior journaled file %s: %w", ErrRootInputsChanged, p, statErr)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink > 1 {
			par.close()
			return fmt.Errorf("%w: prior journaled file %s is not a single-link regular file", ErrRootInputsChanged, p)
		}
		f, fst, openErr := par.openChecked(st)
		par.close()
		if openErr != nil {
			return fmt.Errorf("%w: open prior journaled file %s: %w", ErrRootInputsChanged, p, openErr)
		}
		if fst.Nlink > 1 {
			_ = f.Close()
			return fmt.Errorf("%w: prior journaled file %s is not a single-link regular file", ErrRootInputsChanged, p)
		}
		if fst.Size > maxJournaledFileBytes {
			_ = f.Close()
			return fmt.Errorf("%w: prior journaled file %s exceeds %d-byte limit", ErrRootInputsChanged, p, maxJournaledFileBytes)
		}
		h := sha256.New()
		n, readErr := io.Copy(h, io.LimitReader(f, maxJournaledFileBytes+1))
		_ = f.Close()
		if readErr != nil {
			return fmt.Errorf("%w: read prior journaled file %s: %w", ErrRootInputsChanged, p, readErr)
		}
		if n > maxJournaledFileBytes {
			return fmt.Errorf("%w: prior journaled file %s exceeded %d-byte read limit", ErrRootInputsChanged, p, maxJournaledFileBytes)
		}
		if got := contract.Digest(hex.EncodeToString(h.Sum(nil))); got != want {
			return fmt.Errorf("%w: prior journaled file %s digest %s does not match expected %s", ErrRootInputsChanged, p, got, want)
		}
	}
	return nil
}

// verifyJournaledRevertFiles verifies that every file whose validated journal
// chain for unit ends in a live digest is present in stagedFiles with that
// exact digest, and every file whose chain ends in absence is absent from both
// stagedFiles and disk (H14). This refuses unexplained deletion, rollback, or
// post-undo resurrection of durable unit ledgers before staging or revert.
func (e *Engine) verifyJournaledRevertFiles(unit contract.UnitID, stagedFiles map[string][]byte) error {
	expected, err := e.expectedJournaledFileDigests(unit)
	if err != nil {
		return err
	}
	paths := make([]string, 0, len(expected))
	for p := range expected {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		want := expected[p]
		data, ok := stagedFiles[p]
		if want == "" {
			if ok {
				return fmt.Errorf("%w: journaled file %s is expected absent after revert", ErrRootInputsChanged, p)
			}
			if err := e.verifyJournaledFileAbsent(p); err != nil {
				return err
			}
			continue
		}
		if !ok {
			return fmt.Errorf("%w: expected journaled file %s (digest %s) is missing from revert inputs", ErrRootInputsChanged, p, want)
		}
		if got := digest(data); got != want {
			return fmt.Errorf("%w: file %s digest %s does not match last journaled write digest %s", ErrRootInputsChanged, p, got, want)
		}
	}
	return nil
}

// FindStagedRootPlanByPhrase looks up a staged root plan for unit and op whose
// 12-character approval phrase matches phrase. It fails closed if more than
// one staged bundle matches.
func (e *Engine) FindStagedRootPlanByPhrase(unit contract.UnitID, op Operation, phrase string) (contract.Plan, bool, error) {
	if len(phrase) != approvalPhraseLength {
		return contract.Plan{}, false, nil
	}
	bundles, err := e.stagedRootBundles(unit, op)
	if err != nil {
		return contract.Plan{}, false, err
	}
	var matched contract.Plan
	found := false
	for _, staged := range bundles {
		short := ApprovalPhrase(staged.Plan.Digest)
		if subtle.ConstantTimeCompare([]byte(short), []byte(phrase)) != 1 {
			continue
		}
		computed, derr := planDigest(staged.Plan)
		if derr != nil || computed != staged.Plan.Digest {
			continue
		}
		if found && matched.Digest != staged.Plan.Digest {
			return contract.Plan{}, false, fmt.Errorf("%w: multiple staged %s plans match approval phrase", ErrRootInputsChanged, unit)
		}
		matched = cloneRootPlan(staged.Plan)
		found = true
	}
	return matched, found, nil
}

// stagedRootBundles reads the saved previews of unit for op, sorted by digest.
// It skips a file that it cannot read, so such a file approves nothing.
func (e *Engine) stagedRootBundles(unit contract.UnitID, op Operation) ([]rootPlanBundle, error) {
	dirPath := filepath.Join(e.opts.JournalDir, rootPlansDir)
	dir, err := openDir(dirPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open root plans dir: %w", err)
	}
	names, listErr := listDir(dir)
	_ = dir.Close()
	if listErr != nil {
		return nil, fmt.Errorf("list root plans: %w", listErr)
	}
	slices.Sort(names)
	var bundles []rootPlanBundle
	for _, n := range names {
		if !strings.HasSuffix(n, jsonExt) || strings.Contains(n, tempMarker) {
			continue
		}
		var staged rootPlanBundle
		ok, err := readJSON(filepath.Join(dirPath, n), &staged)
		if err != nil || !ok {
			continue
		}
		if (op == OpRevert) != (staged.Op == OpRevert) {
			continue
		}
		if staged.Plan.Unit != unit || !validDigest(staged.Plan.Digest) {
			continue
		}
		bundles = append(bundles, staged)
	}
	return bundles, nil
}

// ApprovedRootPlan returns the saved preview of unit that phrase approves. Only
// the newest preview counts, and only until a run of the unit finished after
// it: an approval is for what the person saw last and works once. ApplyRoot
// then compares the plan with the machine.
func (e *Engine) ApprovedRootPlan(unit contract.UnitID, phrase string) (contract.Plan, error) {
	plan, found, err := e.FindStagedRootPlanByPhrase(unit, OpApply, phrase)
	if err != nil {
		return contract.Plan{}, err
	}
	if !found {
		return contract.Plan{}, fmt.Errorf("%w: no saved preview of %s has this value", ErrApprovalChanged, unit)
	}
	approved, err := e.readRootBundle(plan.Digest)
	if err != nil {
		return contract.Plan{}, err
	}
	if approved.StagedAt == nil {
		return contract.Plan{}, fmt.Errorf("%w: the preview of %s does not say when it was saved", ErrApprovalChanged, unit)
	}
	bundles, err := e.stagedRootBundles(unit, OpApply)
	if err != nil {
		return contract.Plan{}, err
	}
	for _, other := range bundles {
		if other.Plan.Digest != plan.Digest && other.StagedAt != nil && !other.StagedAt.Before(*approved.StagedAt) {
			return contract.Plan{}, fmt.Errorf("%w: there is a newer preview of %s", ErrApprovalChanged, unit)
		}
	}
	runs, err := e.readUnitReceipts(unit)
	if err != nil {
		return contract.Plan{}, err
	}
	for _, run := range runs {
		if !run.receipt.Time.Before(*approved.StagedAt) {
			return contract.Plan{}, fmt.Errorf("%w: %s was applied or undone after this preview", ErrApprovalChanged, unit)
		}
	}
	return plan, nil
}

// checkUndoOwnsFiles refuses an undo that would remove a file which the journal
// does not show as created by unit. The indexing unit is older than this rule
// and proves its files itself.
func (e *Engine) checkUndoOwnsFiles(unit contract.UnitID, p contract.Plan, files map[string][]byte) error {
	if unit == contract.UnitIndexing {
		return nil
	}
	runs, err := e.readUnitReceiptsChronological(unit)
	if err != nil {
		return err
	}
	created := map[string]bool{}
	seen := map[string]bool{}
	for _, run := range runs {
		for path, change := range run.transitions {
			if !seen[path] {
				seen[path] = true
				created[path] = change.from == ""
			}
		}
	}
	paths := slices.Collect(maps.Keys(files))
	for _, ch := range p.Changes {
		if ch.Action == contract.ActionRemove && filepath.IsAbs(ch.Target) {
			paths = append(paths, filepath.Clean(ch.Target))
		}
	}
	slices.Sort(paths)
	for _, path := range slices.Compact(paths) {
		if !created[path] {
			return fmt.Errorf("%w: the journal does not show that %s created %s, so the undo does not touch it", ErrRootInputsChanged, unit, path)
		}
	}
	return nil
}

// checkBaselineUnused refuses the undo of the baseline while another
// administrator part is applied, because every one of them needs it.
func (e *Engine) checkBaselineUnused(unit contract.UnitID) error {
	if unit != contract.UnitBaseline {
		return nil
	}
	idx, err := e.readUnitIndex()
	if err != nil {
		return err
	}
	var parts []string
	for i := range idx.Units {
		en := &idx.Units[i]
		// The changes of an unmanaged part are still on the machine.
		if (en.applied() || en.Unmanaged) && RequiresRootBaseline(en.Unit, contract.ScopeRoot) {
			parts = append(parts, string(en.Unit))
		}
	}
	if len(parts) > 0 {
		slices.Sort(parts)
		return fmt.Errorf("%w: %s", ErrBaselineInUse, strings.Join(parts, ", "))
	}
	return nil
}

// StageRootRevert previews a root unit revert and writes a private staged
// bundle binding the verified journal receipt, operation, and every trusted
// state file the revert depends on (SPC-001 lines 177-198, 326-340, 520).
func (e *Engine) StageRootRevert(ctx context.Context, u RootRevertUnit, receipt contract.Receipt, fleetCommit string) (contract.Plan, error) {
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
	if err := e.verifyJournalReceipt(u.ID(), receipt); err != nil {
		return contract.Plan{}, err
	}
	if err := e.checkBaselineUnused(u.ID()); err != nil {
		return contract.Plan{}, err
	}
	p, files, err := u.PlanRevert(ctx, receipt)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan revert %s: %w", u.ID(), err)
	}
	if p.Unit != u.ID() {
		return contract.Plan{}, ErrUnitMismatch
	}
	if p.ID == "" {
		return contract.Plan{}, fmt.Errorf("%w: root revert plan has no ID", ErrInvalidOptions)
	}
	clonedFiles := maps.Clone(files)
	for name, data := range clonedFiles {
		clonedFiles[name] = bytes.Clone(data)
	}
	if err := e.verifyJournaledRevertFiles(u.ID(), clonedFiles); err != nil {
		return contract.Plan{}, err
	}
	if err := e.checkUndoOwnsFiles(u.ID(), p, clonedFiles); err != nil {
		return contract.Plan{}, err
	}
	activeRunIDs, err := e.activeApplyRunIDs(u.ID())
	if err != nil {
		return contract.Plan{}, err
	}
	if !slices.Contains(activeRunIDs, receipt.RunID) {
		return contract.Plan{}, fmt.Errorf("%w: receipt %s is not active", ErrRootInputsChanged, receipt.RunID)
	}
	recCopy := receipt
	recCtxCopy := receipt
	staged := rootPlanBundle{
		Op:             OpRevert,
		Receipt:        &recCopy,
		RevertedRunIDs: slices.Clone(activeRunIDs),
		Context: rootPlanContext{
			Op:             OpRevert,
			Receipt:        &recCtxCopy,
			RevertedRunIDs: slices.Clone(activeRunIDs),
			Inputs:         contract.Inputs{Files: clonedFiles},
			FleetCommit:    fleetCommit,
		},
		Files: clonedFiles,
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
		return contract.Plan{}, fmt.Errorf("stage root revert: %w", err)
	}
	if err := e.mkdirDurable(filepath.Join(e.opts.JournalDir, rootPlansDir)); err != nil {
		return contract.Plan{}, err
	}
	if err := e.writeJSON(e.rootPlanPath(p.Digest), staged); err != nil {
		return contract.Plan{}, err
	}
	return p, nil
}

// RevertRoot executes an approved root revert inside a resumable journaled
// transaction under the host and journal locks (SPC-001). Non-root callers,
// missing/wrong phrases, blocked plans, and stale staged state refuse before
// any mutation. When the same undo was cut off before, RevertRoot finishes it.
func (e *Engine) RevertRoot(ctx context.Context, u RootRevertUnit, p contract.Plan, phrase string) (err error) {
	defer redactReturnedError(&err)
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
		return e.recordBlockedRootStep(u.ID(), p.Digest, reasonRootPrivilegesRequired)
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
	if closes, err := e.closeInterruptedApply(ctx, u, p); closes {
		return err
	}
	unit, open, err := e.UnfinishedRootRevert()
	if err != nil {
		return err
	}
	if unit == u.ID() && open == p.Digest {
		// The approval of the undo that was cut off is still in the journal, and
		// Resume checks the machine again before it goes on.
		res, err := e.Resume(ctx, nil, ResumeOptions{
			ResolveRootUnit: func(context.Context, contract.UnitID) (RootUnit, error) { return u, nil },
			approved:        func(r *Record) bool { return r.rootUnitRevert() && r.PlanDigest == p.Digest },
		})
		if err != nil || res.Action != ResumeNothing {
			return err
		}
	}
	approval := &rootApproval{PlanDigest: p.Digest, AccountUID: uint32(uid), Time: e.opts.Now().UTC()}
	return e.around(ctx, func(ctx context.Context) error { return e.revertRoot(ctx, u, desc, p, approval) })
}

// UnfinishedRootRevert returns the unit and the plan digest of an approved undo
// that did not finish. It keeps every other change out until RevertRoot runs
// with the same plan again. Both are empty when there is none.
func (e *Engine) UnfinishedRootRevert() (contract.UnitID, contract.Digest, error) {
	rec, err := e.readRecord()
	if err != nil || !rec.unfinished() || !rec.rootUnitRevert() || rec.TakeBack {
		return "", "", err
	}
	return rec.Unit, rec.PlanDigest, nil
}

// closePlanID starts the ID of a plan that closes an interrupted apply.
const closePlanID = "close-interrupted-"

// InterruptedRootApply returns the plan that closes an approved apply which was
// cut off, and keeps every other change out until then. It puts back what the
// run changed. For a run that had finished its work, the journal is its only
// change. The plan names the run, so no other approval fits. ApplyRoot and
// RevertRoot both carry it out. open is false while the run is still at work.
func (e *Engine) InterruptedRootApply(ctx context.Context) (p contract.Plan, open bool, err error) {
	rec, err := e.readRecord()
	if err != nil || !rec.unfinished() || rec.Op != OpApply || rec.RootApproval == nil || rec.TakeBack || errors.Is(e.blockedBy(ctx, rec), ErrActiveExecutor) {
		return p, false, err
	}
	receipt, receiptErr := e.readReceipt(rec.RunID)
	run, planErr := e.ReadRootPlan(rec.PlanDigest)
	if err := errors.Join(receiptErr, planErr); err != nil {
		return p, false, err
	}
	p = contract.Plan{ID: contract.PlanID(closePlanID + string(rec.RunID)), Unit: rec.Unit, InputsDigest: rec.PlanDigest}
	if receipt == nil || receipt.Outcome == contract.OutcomeFailed {
		for _, c := range slices.Backward(run.Changes) {
			if c.Action == contract.ActionCreate {
				c.Action = contract.ActionRemove
			}
			if c.Before, c.After = c.After, c.Before; c.Action != contract.ActionNone {
				p.Changes = append(p.Changes, c)
			}
		}
	}
	p.Changes = append(p.Changes, contract.Change{Target: e.recordPath(), Action: contract.ActionReplace, Risk: contract.RiskLow})
	p.Digest, err = planDigest(p)
	return p, err == nil, err
}

// closeInterruptedApply carries p out when it is the plan of InterruptedRootApply.
// After an error or another interruption the same approval works again. Files
// that somebody else changed stay and are named, and then the run is closed.
func (e *Engine) closeInterruptedApply(ctx context.Context, u RootUnit, p contract.Plan) (closes bool, err error) {
	if !strings.HasPrefix(string(p.ID), closePlanID) {
		return false, nil
	}
	if now, open, err := e.InterruptedRootApply(ctx); err != nil || !open || now.Digest != p.Digest {
		return true, errors.Join(ErrApprovalChanged, err)
	}
	resolve := func(context.Context, contract.UnitID) (contract.Unit, contract.Plan, error) {
		return u, contract.Plan{}, nil
	}
	_, err = e.Resume(ctx, resolve, ResumeOptions{
		RestoreOnly: true,
		approved:    func(r *Record) bool { return p.ID == contract.PlanID(closePlanID+string(r.RunID)) },
	})
	return true, err
}

func (e *Engine) checkRootRevertInputs(
	ctx context.Context,
	u RootRevertUnit,
	desc contract.Description,
	p contract.Plan,
	staged rootPlanBundle,
	approval *rootApproval,
	resuming bool,
	completedSteps []string,
) (contract.Plan, contract.Receipt, error) {
	if staged.Op != OpRevert || staged.Context.Op != OpRevert ||
		staged.Receipt == nil || staged.Context.Receipt == nil ||
		!canonicalReceiptEqual(*staged.Receipt, *staged.Context.Receipt) ||
		len(staged.RevertedRunIDs) == 0 ||
		!slices.Equal(staged.RevertedRunIDs, staged.Context.RevertedRunIDs) ||
		!slices.Contains(staged.RevertedRunIDs, staged.Receipt.RunID) {
		return contract.Plan{}, contract.Receipt{}, ErrRootInputsChanged
	}
	if staged.Plan.Digest != p.Digest {
		return contract.Plan{}, contract.Receipt{}, ErrRootInputsChanged
	}
	if err := e.verifyJournalReceipt(u.ID(), *staged.Receipt); err != nil {
		return contract.Plan{}, contract.Receipt{}, fmt.Errorf("%w: %w", ErrRootInputsChanged, err)
	}
	activeRunIDs, err := e.activeApplyRunIDs(u.ID())
	if err != nil {
		return contract.Plan{}, contract.Receipt{}, fmt.Errorf("%w: %w", ErrRootInputsChanged, err)
	}
	if !slices.Equal(staged.RevertedRunIDs, activeRunIDs) {
		return contract.Plan{}, contract.Receipt{}, fmt.Errorf("%w: active apply receipts changed since revert plan was staged", ErrRootInputsChanged)
	}
	inputsDigest, err := staged.Context.digest()
	if err != nil || inputsDigest != p.InputsDigest || len(staged.Files) != len(p.InputHashes) {
		return contract.Plan{}, contract.Receipt{}, ErrRootInputsChanged
	}
	for name, hash := range p.InputHashes {
		if err := ctx.Err(); err != nil {
			return contract.Plan{}, contract.Receipt{}, fmt.Errorf("check root revert input: %w", err)
		}
		if data, ok := staged.Files[name]; !ok || digest(data) != hash {
			return contract.Plan{}, contract.Receipt{}, ErrRootInputsChanged
		}
	}
	if err := e.verifyJournaledRevertFiles(u.ID(), staged.Files); err != nil {
		return contract.Plan{}, contract.Receipt{}, err
	}
	if err := e.checkBaselineUnused(u.ID()); err != nil {
		return contract.Plan{}, contract.Receipt{}, err
	}
	if desc.Scope != contract.ScopeRoot {
		return contract.Plan{}, contract.Receipt{}, ErrRootInputsChanged
	}
	staged.Context.Inputs.Files = staged.Files
	p.StagedInputs = &staged.Context.Inputs
	probe := cloneRootPlan(p)
	checkedInputs := cloneInputs(*p.StagedInputs)
	probe.StagedInputs = &checkedInputs
	if err := u.CheckRevertPreconditions(ctx, probe, *staged.Receipt, resuming, slices.Clone(completedSteps)); err != nil {
		return contract.Plan{}, contract.Receipt{}, fmt.Errorf("%w: %w", ErrRootInputsChanged, err)
	}
	approval.FleetCommit = staged.Context.FleetCommit
	return p, *staged.Receipt, nil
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
	if staged.Op == OpRevert || staged.Context.Op == OpRevert || staged.Receipt != nil || staged.Context.Receipt != nil ||
		len(staged.RevertedRunIDs) != 0 || len(staged.Context.RevertedRunIDs) != 0 {
		return contract.Plan{}, ErrRootInputsChanged
	}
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
	if _, isRevertUnit := u.(RootRevertUnit); isRevertUnit {
		if err := e.verifyLiveJournaledFiles(u.ID()); err != nil {
			return contract.Plan{}, err
		}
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
