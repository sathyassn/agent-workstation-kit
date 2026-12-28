package engine

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gowebpki/jcs"
	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	undoReceiptSchema   = "wskit.undo-receipt/1"
	revertReceiptSchema = "wskit.revert-receipt/1"
	xattrTargetMarker   = "#xattr:"
	staleReasonRestore  = "dependency restored after failure"
	staleReasonRevert   = "dependency reverted"
)

type protectedAccessCtxKey struct{}

// withProtectedAccess attaches a read-only copy of closure to ctx so a unit's
// Revert implementation can preserve the proven remote-access path.
func withProtectedAccess(ctx context.Context, closure *ProtectedAccessClosure) context.Context {
	if closure == nil || closure.IsEmpty() {
		return ctx
	}
	return context.WithValue(ctx, protectedAccessCtxKey{}, closure.normalise())
}

// ProtectedAccessFromContext returns the active protected-access closure for
// an in-progress revert, or nil when none applies.
func ProtectedAccessFromContext(ctx context.Context) *ProtectedAccessClosure {
	c, _ := ctx.Value(protectedAccessCtxKey{}).(*ProtectedAccessClosure)
	if c == nil {
		return nil
	}
	return c.normalise()
}

// DriftPolicy controls how revert handles targets whose digest changed after
// the restore point (ADR 0005 section 5).
type DriftPolicy string

// Drift policies.
const (
	// DriftStop refuses the revert with ErrDriftFound (exit 6) until the
	// operator chooses keep or overwrite.
	DriftStop DriftPolicy = "stop"
	// DriftKeep preserves drifted files on disk while reverting other targets.
	DriftKeep DriftPolicy = "keep"
	// DriftOverwrite replaces drifted files with the restore point's backups.
	DriftOverwrite DriftPolicy = "overwrite"
)

// Valid reports whether p is a known DriftPolicy.
func (p DriftPolicy) Valid() bool {
	return p == "" || p == DriftStop || p == DriftKeep || p == DriftOverwrite
}

// SafeguardStatus declares whether the T3/T4 safeguards are active for a
// revert (ADR 0005 section 5 "Not before T3 and T4").
type SafeguardStatus struct {
	// DeadManReady reports that the dead-man timer safeguard protects SSH and
	// firewall changes.
	DeadManReady bool
	// HomeArchiveReady reports that the home archive safeguard protects
	// account removal.
	HomeArchiveReady bool
}

// DriftConflict names one file whose current state differs from the receipt
// being undone.
type DriftConflict struct {
	Unit     contract.UnitID `json:"unit"`
	Receipt  contract.RunID  `json:"receipt"`
	Path     string          `json:"path"`
	Expected contract.Digest `json:"expected,omitempty"`
	Actual   contract.Digest `json:"actual,omitempty"`
	Reason   string          `json:"reason"`
}

// RevertStep undoes one apply receipt of one unit. Run is the undo step's
// own run ID, fixed when the revert record is written so a resume finds the
// exact same backup folder and undo receipt.
type RevertStep struct {
	Unit     contract.UnitID `json:"unit"`
	Stage    contract.Stage  `json:"stage,omitempty"`
	Receipt  contract.RunID  `json:"receipt"`
	Run      contract.RunID  `json:"run,omitempty"`
	KeptDebs []KeptDeb       `json:"kept_debs,omitempty"`
}

// RevertState is the persisted direction of a revert (SPC-001 "Intent,
// recovery and revert", revert machine): the target point, every planned step,
// the completed step indices, the protected-access closure, and any kept
// drift paths.
type RevertState struct {
	Target          PointID                 `json:"target"`
	Steps           []RevertStep            `json:"steps"`
	Completed       []int                   `json:"completed"`
	ProtectedAccess *ProtectedAccessClosure `json:"protected_access,omitempty"`
	KeepPaths       []string                `json:"keep_paths,omitempty"`
	StaleMarked     []contract.UnitID       `json:"stale_marked,omitempty"`
}

func (s *RevertState) validate() error {
	if err := s.Target.Validate(); err != nil {
		return err
	}
	if len(s.Steps) == 0 || s.Completed == nil {
		return errors.New("revert state requires steps and completed list")
	}
	runs := make(map[contract.RunID]bool, len(s.Steps))
	for _, st := range s.Steps {
		if st.Unit == "" || platform.ValidateRunID(st.Receipt) != nil || platform.ValidateRunID(st.Run) != nil || runs[st.Run] {
			return fmt.Errorf("invalid revert step %+v", st)
		}
		runs[st.Run] = true
		for _, d := range st.KeptDebs {
			if err := d.validate(); err != nil {
				return err
			}
		}
	}
	done := make(map[int]bool, len(s.Completed))
	for _, idx := range s.Completed {
		if idx < 0 || idx >= len(s.Steps) || done[idx] {
			return fmt.Errorf("invalid completed step index %d", idx)
		}
		done[idx] = true
	}
	if s.ProtectedAccess != nil {
		if err := s.ProtectedAccess.Validate(); err != nil {
			return err
		}
	}
	for _, id := range s.StaleMarked {
		if id == "" {
			return errors.New("revert state contains empty stale unit ID")
		}
	}
	return nil
}

// next returns the first step index not in Completed, or len(Steps) when done.
func (s *RevertState) next() int {
	for i := range s.Steps {
		if !slices.Contains(s.Completed, i) {
			return i
		}
	}
	return len(s.Steps)
}

// revertRun reports whether id is one of the record's undo step runs.
func (r *Record) revertRun(id contract.RunID) bool {
	if r == nil || r.Revert == nil {
		return false
	}
	for _, st := range r.Revert.Steps {
		if st.Run == id {
			return true
		}
	}
	return false
}

// UndoReceipt records one completed undo step. It is written before the step
// index is appended to Record.Revert.Completed, so at start it is the
// authority that the step finished.
type UndoReceipt struct {
	Schema        string                       `json:"schema"`
	RunID         contract.RunID               `json:"run_id"`
	Revert        contract.RunID               `json:"revert"`
	Unit          contract.UnitID              `json:"unit"`
	Undoes        contract.RunID               `json:"undoes"`
	Time          time.Time                    `json:"time"`
	Changes       []contract.AppliedChange     `json:"changes"`
	KeptProviders []contract.StateProviderName `json:"kept_providers,omitempty"`
	KeptPaths     []string                     `json:"kept_paths,omitempty"`
	DowngradedDeb []string                     `json:"downgraded_debs,omitempty"`
}

// RevertReceipt closes a revert record.
type RevertReceipt struct {
	Schema          string                  `json:"schema"`
	RunID           contract.RunID          `json:"run_id"`
	Target          PointID                 `json:"target"`
	Steps           []RevertStep            `json:"steps"`
	Completed       []int                   `json:"completed"`
	ProtectedAccess *ProtectedAccessClosure `json:"protected_access,omitempty"`
	StaleMarked     []contract.UnitID       `json:"stale_marked,omitempty"`
	Time            time.Time               `json:"time"`
	Outcome         contract.Outcome        `json:"outcome"`
}

// RevertOptions configure PlanRevert, RevertTo and RevertUnit.
type RevertOptions struct {
	// ProtectedAccess is the proven remote-access path and its dependency
	// closure to preserve across revert (ADR 0005 section 5).
	ProtectedAccess *ProtectedAccessClosure
	// DriftPolicy decides whether drift stops (default), keeps or overwrites.
	DriftPolicy DriftPolicy
	// Safeguards declares whether the dead-man timer and home archive
	// safeguards are ready.
	Safeguards SafeguardStatus
	// PlatformOS selects linux or macos stage and dependency ordering (empty
	// uses runtime.GOOS).
	PlatformOS string
	// BaselinePath overrides the baseline record file used when verifying the
	// baseline match digest (default JournalDir/baseline.json).
	BaselinePath string
	// CollectState, when non-nil and reverting to baseline, collects the live
	// post-revert StateView and checks CompareMatchDigest against baseline.
	CollectState func(ctx context.Context) (contract.StateView, error)
	// MatchOptions supplies provenance and accepted exceptions for the
	// post-revert baseline match digest check. ProtectedAccess is populated
	// automatically from RevertOptions.ProtectedAccess.
	MatchOptions MatchOptions
	// DowngradeDeb is invoked with each verified kept .deb path during a
	// package downgrade undo step.
	DowngradeDeb func(ctx context.Context, deb KeptDeb, debPath string) error
	// ApprovePlan is the 12-character approval phrase (ApprovalPhrase(plan.Digest))
	// required to execute a root-scope revert.
	ApprovePlan string
}

// RevertPlan is the dry-run preview produced by PlanRevert.
type RevertPlan struct {
	RequestedTarget PointID                 `json:"requested_target"`
	Target          PointID                 `json:"target"`
	TargetPoint     RestorePoint            `json:"target_point"`
	AsFoundWarning  string                  `json:"as_found_warning,omitempty"`
	DriftPolicy     DriftPolicy             `json:"drift_policy,omitempty"`
	Steps           []RevertStep            `json:"steps"`
	StaleAfter      []contract.UnitID       `json:"stale_after,omitempty"`
	ProtectedAccess *ProtectedAccessClosure `json:"protected_access,omitempty"`
	CannotUndo      []string                `json:"cannot_undo,omitempty"`
	KeptDebs        []KeptDeb               `json:"kept_debs,omitempty"`
	DriftConflicts  []DriftConflict         `json:"drift_conflicts,omitempty"`
	SafeguardBlocks []string                `json:"safeguard_blocks,omitempty"`
	Digest          contract.Digest         `json:"digest,omitempty"`
}

func appendFormat(b *strings.Builder, format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	b.WriteString(s)
}

// Format renders a human-readable revert preview including the steps,
// protected-access closure, cannot-undo list, drift conflicts and warnings.
func (p RevertPlan) Format() string {
	var b strings.Builder
	appendFormat(&b, "Revert preview -> %s", p.Target)
	if p.RequestedTarget != "" && p.RequestedTarget != p.Target {
		appendFormat(&b, " (resolved from %s)", p.RequestedTarget)
	}
	b.WriteByte('\n')
	if p.AsFoundWarning != "" {
		appendFormat(&b, "Warning: %s\n", p.AsFoundWarning)
	}
	if len(p.Steps) == 0 {
		b.WriteString("Steps: none (machine is already at this point)\n")
	} else {
		appendFormat(&b, "Steps (%d, reverse stage and dependency order):\n", len(p.Steps))
		for i, st := range p.Steps {
			stageStr := string(st.Stage)
			if stageStr == "" {
				stageStr = "custom"
			}
			appendFormat(&b, "  %d. %s (stage %s, undo receipt %s)\n", i+1, st.Unit, stageStr, st.Receipt)
		}
	}
	if len(p.StaleAfter) > 0 {
		names := make([]string, len(p.StaleAfter))
		for i, id := range p.StaleAfter {
			names[i] = string(id)
		}
		appendFormat(&b, "Dependants marked stale: %s\n", strings.Join(names, ", "))
	}
	if len(p.KeptDebs) > 0 {
		b.WriteString("Kept .deb files for downgrade:\n")
		for _, d := range p.KeptDebs {
			appendFormat(&b, "  - %s %s (%s): %s\n", d.Package, d.Version, d.Arch, d.Filename)
		}
	}
	if len(p.CannotUndo) > 0 {
		b.WriteString("Cannot undo:\n")
		for _, item := range p.CannotUndo {
			appendFormat(&b, "  - %s\n", item)
		}
	}
	if len(p.DriftConflicts) > 0 {
		b.WriteString("Drift conflicts:\n")
		for _, c := range p.DriftConflicts {
			appendFormat(&b, "  - %s (%s): %s\n", c.Path, c.Unit, c.Reason)
		}
	}
	if len(p.SafeguardBlocks) > 0 {
		b.WriteString("Safeguard refusals:\n")
		for _, blk := range p.SafeguardBlocks {
			appendFormat(&b, "  - %s\n", blk)
		}
	}
	if p.ProtectedAccess != nil && !p.ProtectedAccess.IsEmpty() {
		b.WriteString(p.ProtectedAccess.Format())
	}
	if p.Digest != "" {
		appendFormat(&b, "Plan digest: %s (approval phrase: %s)\n", p.Digest, ApprovalPhrase(p.Digest))
	}
	return b.String()
}

// RevertResult reports the completed outcome of RevertTo or RevertUnit.
type RevertResult struct {
	RunID           contract.RunID          `json:"run_id,omitempty"`
	Target          PointID                 `json:"target"`
	StepsUndone     []RevertStep            `json:"steps_undone"`
	StaleMarked     []contract.UnitID       `json:"stale_marked,omitempty"`
	ProtectedAccess *ProtectedAccessClosure `json:"protected_access,omitempty"`
	KeptPaths       []string                `json:"kept_paths,omitempty"`
	MatchReport     *MatchReport            `json:"match_report,omitempty"`
}

// Format renders a human-readable revert summary, including the protected
// access closure and baseline match digest report when present.
func (r RevertResult) Format() string {
	var b strings.Builder
	appendFormat(&b, "Reverted to %s (%d step(s) undone)\n", r.Target, len(r.StepsUndone))
	if r.RunID != "" {
		appendFormat(&b, "Run ID: %s\n", r.RunID)
	}
	if len(r.StaleMarked) > 0 {
		names := make([]string, len(r.StaleMarked))
		for i, id := range r.StaleMarked {
			names[i] = string(id)
		}
		appendFormat(&b, "Stale dependants: %s\n", strings.Join(names, ", "))
	}
	if len(r.KeptPaths) > 0 {
		appendFormat(&b, "Kept paths: %s\n", strings.Join(r.KeptPaths, ", "))
	}
	if r.MatchReport != nil {
		b.WriteString(r.MatchReport.Format())
	} else if r.ProtectedAccess != nil && !r.ProtectedAccess.IsEmpty() {
		b.WriteString(r.ProtectedAccess.Format())
	}
	return b.String()
}

func (e *Engine) undoReceiptPath(id contract.RunID) string {
	return filepath.Join(e.opts.JournalDir, undoDir, string(id)+jsonExt)
}

func (e *Engine) revertReceiptPath(id contract.RunID) string {
	return filepath.Join(e.opts.JournalDir, revertsDir, string(id)+jsonExt)
}

func (e *Engine) readUndoReceipt(id contract.RunID) (*UndoReceipt, error) {
	var r UndoReceipt
	found, err := readJSON(e.undoReceiptPath(id), &r)
	if err != nil || !found {
		return nil, err
	}
	if r.Schema != undoReceiptSchema || r.RunID != id {
		return nil, fmt.Errorf("%w: invalid undo receipt %q", ErrCorruptRecord, id)
	}
	return &r, nil
}

// ReadRevertReceipt reads the persisted RevertReceipt for runID, returning
// (nil, nil) if none exists.
func (e *Engine) ReadRevertReceipt(id contract.RunID) (*RevertReceipt, error) {
	var r RevertReceipt
	found, err := readJSON(e.revertReceiptPath(id), &r)
	if err != nil || !found {
		return nil, err
	}
	if r.Schema != revertReceiptSchema || r.RunID != id {
		return nil, fmt.Errorf("%w: invalid revert receipt %q", ErrCorruptRecord, id)
	}
	return &r, nil
}

// PlanRevert builds a preview of reverting this journal to target (baseline,
// stable or a concrete point ID) without modifying disk.
func (e *Engine) PlanRevert(ctx context.Context, target PointID, o RevertOptions) (RevertPlan, error) {
	if !o.DriftPolicy.Valid() {
		return RevertPlan{}, fmt.Errorf("%w: invalid drift policy %q", ErrInvalidOptions, o.DriftPolicy)
	}
	if o.ProtectedAccess != nil {
		if err := o.ProtectedAccess.Validate(); err != nil {
			return RevertPlan{}, err
		}
	}
	l := &locks{e: e}
	var plan RevertPlan
	if err := l.withJournal(ctx, func() error {
		var perr error
		plan, perr = e.planRevertLocked(target, o)
		return perr
	}); err != nil {
		return RevertPlan{}, err
	}
	if _, err := e.verifyZeroStepStateMatch(ctx, plan, o); err != nil {
		return RevertPlan{}, err
	}
	return plan, nil
}

// PlanRevertFromJournal computes a read-only RevertPlan directly from
// journalDir (and optional test rootDir) without constructing a live Engine.
func PlanRevertFromJournal(journalDir, rootDir string, target PointID, o RevertOptions) (RevertPlan, error) {
	if journalDir == "" || !filepath.IsAbs(journalDir) {
		return RevertPlan{}, fmt.Errorf("%w: journal directory %q must be absolute", ErrInvalidOptions, journalDir)
	}
	if rootDir != "" && !filepath.IsAbs(rootDir) {
		return RevertPlan{}, fmt.Errorf("%w: root directory %q must be absolute", ErrInvalidOptions, rootDir)
	}
	if !o.DriftPolicy.Valid() {
		return RevertPlan{}, fmt.Errorf("%w: invalid drift policy %q", ErrInvalidOptions, o.DriftPolicy)
	}
	if o.ProtectedAccess != nil {
		if err := o.ProtectedAccess.Validate(); err != nil {
			return RevertPlan{}, err
		}
	}
	resolvedJournal, err := canonicalPathOrAncestor(journalDir)
	if err != nil {
		return RevertPlan{}, err
	}
	resolvedRoot := ""
	if rootDir != "" {
		resolvedRoot, err = canonicalPathOrAncestor(rootDir)
		if err != nil {
			return RevertPlan{}, err
		}
	}
	ro := &Engine{opts: Options{JournalDir: resolvedJournal, Root: resolvedRoot}}
	plan, err := ro.planRevertLocked(target, o)
	if err != nil {
		return RevertPlan{}, err
	}
	if _, err := ro.verifyZeroStepStateMatch(context.Background(), plan, o); err != nil {
		return RevertPlan{}, err
	}
	return plan, nil
}

func (e *Engine) planRevertLocked(target PointID, o RevertOptions) (RevertPlan, error) {
	points, err := e.readPointsLocked()
	if err != nil {
		return RevertPlan{}, err
	}
	pt, err := resolvePointFromList(points, target)
	if err != nil {
		return RevertPlan{}, err
	}
	idx, err := e.readUnitIndex()
	if err != nil {
		return RevertPlan{}, err
	}
	catalog := e.catalogGraph(o.PlatformOS)

	// Every receipt recorded in the target point must still be present in
	// matching order; revert can only step backward, never forward to a newer
	// or diverged point. A tombstoned (unmanaged) unit retains its receipt
	// history and is skipped by revert without blocking point reachability.
	for _, pu := range pt.Units {
		en := idx.find(pu.Unit)
		if en == nil || (!en.applied() && !en.Unmanaged) || len(en.Receipts) == 0 {
			return RevertPlan{}, fmt.Errorf("%w: target %s requires unit %s (receipt %s) which is not currently applied",
				ErrPointUnreachable, pt.ID, pu.Unit, pu.Receipts[0])
		}
		if len(en.Receipts) < len(pu.Receipts) || !slices.Equal(en.Receipts[:len(pu.Receipts)], pu.Receipts) {
			for _, r := range pu.Receipts {
				if !slices.Contains(en.Receipts, r) {
					return RevertPlan{}, fmt.Errorf("%w: target %s requires receipt %s for unit %s which is no longer applied",
						ErrPointUnreachable, pt.ID, r, pu.Unit)
				}
			}
			return RevertPlan{}, fmt.Errorf("%w: target %s receipt history for unit %s diverges from current applied state",
				ErrPointUnreachable, pt.ID, pu.Unit)
		}
	}

	// Determine which receipts each unit must undo to reach pt.
	undoByUnit := make(map[contract.UnitID][]contract.RunID)
	latestTime := make(map[contract.UnitID]time.Time)
	receiptTimes := make(map[contract.RunID]time.Time)
	receiptMap := make(map[contract.RunID]*contract.Receipt)

	for _, en := range idx.Units {
		if !en.applied() {
			continue
		}
		targetReceipts := pt.receiptsOf(en.Unit)
		keepSet := make(map[contract.RunID]bool, len(targetReceipts))
		for _, r := range targetReceipts {
			keepSet[r] = true
		}
		var toUndo []contract.RunID
		for _, r := range en.Receipts {
			if keepSet[r] {
				continue
			}
			rcpt, err := e.readReceipt(r)
			if err != nil {
				return RevertPlan{}, err
			}
			if rcpt == nil {
				return RevertPlan{}, fmt.Errorf("%w: missing receipt %s for unit %s", ErrCorruptRecord, r, en.Unit)
			}
			toUndo = append(toUndo, r)
			receiptMap[r] = rcpt
			receiptTimes[r] = rcpt.Time
			if rcpt.Time.After(latestTime[en.Unit]) {
				latestTime[en.Unit] = rcpt.Time
			}
		}
		if len(toUndo) > 0 {
			// Undo newest receipt first within the unit.
			slices.Reverse(toUndo)
			undoByUnit[en.Unit] = toUndo
		}
	}

	unitOrder, err := orderRevertUnits(idx, undoByUnit, latestTime, catalog)
	if err != nil {
		return RevertPlan{}, err
	}

	debsByRun := make(map[contract.RunID][]KeptDeb)
	for _, d := range pt.KeptDebs {
		if d.RunID != "" {
			debsByRun[d.RunID] = append(debsByRun[d.RunID], d)
		}
	}
	if dIdx, err := e.readDebIndexLocked(); err == nil {
		for _, d := range dIdx.Debs {
			if d.RunID != "" && !slices.ContainsFunc(debsByRun[d.RunID], func(x KeptDeb) bool { return x.Filename == d.Filename }) {
				debsByRun[d.RunID] = append(debsByRun[d.RunID], d)
			}
		}
	}

	steps := make([]RevertStep, 0)
	var allDebs []KeptDeb
	seenDeb := make(map[string]bool)
	var cannotUndo []string
	for _, uid := range unitOrder {
		stage := idx.effectiveStage(uid, catalog)
		for _, runID := range undoByUnit[uid] {
			stepDebs := slices.Clone(debsByRun[runID])
			for _, d := range stepDebs {
				if !seenDeb[d.Filename] {
					seenDeb[d.Filename] = true
					allDebs = append(allDebs, d)
				}
			}
			steps = append(steps, RevertStep{
				Unit:     uid,
				Stage:    stage,
				Receipt:  runID,
				KeptDebs: stepDebs,
			})
			if m, merr := e.readManifest(runID); merr == nil && m != nil {
				for _, en := range m.Entries {
					for _, attr := range en.DroppedXattrs {
						cannotUndo = append(cannotUndo, droppedXattrNote(en.Path, attr))
					}
				}
			}
		}
	}
	// Also attach any target-point kept debs without a specific run ID to the
	// packages step (if present) and to the plan's KeptDebs summary.
	for _, d := range pt.KeptDebs {
		if !seenDeb[d.Filename] {
			seenDeb[d.Filename] = true
			allDebs = append(allDebs, d)
			for i := range steps {
				if steps[i].Unit == contract.UnitPackages {
					steps[i].KeptDebs = append(steps[i].KeptDebs, d)
					break
				}
			}
		}
	}

	// Compute stale dependants remaining after the revert (units still applied
	// that depend directly or transitively on any reverted unit).
	revertedSet := make(map[contract.UnitID]bool, len(unitOrder))
	remainingApplied := make(map[contract.UnitID]bool)
	for _, en := range idx.Units {
		if !en.applied() {
			continue
		}
		undoCount := len(undoByUnit[en.Unit])
		if undoCount > 0 {
			revertedSet[en.Unit] = true
		}
		if len(en.Receipts) > undoCount {
			remainingApplied[en.Unit] = true
		}
	}
	staleSet := make(map[contract.UnitID]bool)
	for uid := range revertedSet {
		for _, dep := range idx.dependants(uid, catalog) {
			if remainingApplied[dep] {
				staleSet[dep] = true
			}
		}
	}
	staleAfter := make([]contract.UnitID, 0, len(staleSet))
	for id := range staleSet {
		staleAfter = append(staleAfter, id)
	}
	slices.Sort(staleAfter)

	var closure *ProtectedAccessClosure
	if o.ProtectedAccess != nil && !o.ProtectedAccess.IsEmpty() {
		closure = o.ProtectedAccess.normalise()
	}

	conflicts, err := e.detectDrift(steps, receiptMap, closure)
	if err != nil {
		return RevertPlan{}, err
	}

	blocks := checkSafeguards(steps, o.Safeguards)

	asFoundWarn := ""
	if pt.ID == PointBaseline && pt.BaselineLabel == contract.BaselineLabelAsFound {
		asFoundWarn = "baseline is labelled as-found; reverting to it does not return to a pre-kit state"
	}

	if len(steps) == 0 && len(pt.Units) == 0 && pt.ID != PointBaseline {
		if basePt, berr := resolvePointFromList(points, PointBaseline); berr == nil && basePt != nil && basePt.StateDigest != pt.StateDigest {
			return RevertPlan{}, fmt.Errorf("%w: target %s has state digest %s which does not match baseline digest %s",
				ErrPointUnreachable, pt.ID, pt.StateDigest, basePt.StateDigest)
		}
	}

	slices.Sort(cannotUndo)
	cannotUndo = slices.Compact(cannotUndo)

	policy := o.DriftPolicy
	if policy == "" {
		policy = DriftStop
	}

	plan := RevertPlan{
		RequestedTarget: target,
		Target:          pt.ID,
		TargetPoint:     *pt,
		AsFoundWarning:  asFoundWarn,
		DriftPolicy:     policy,
		Steps:           steps,
		StaleAfter:      staleAfter,
		ProtectedAccess: closure,
		CannotUndo:      cannotUndo,
		KeptDebs:        allDebs,
		DriftConflicts:  conflicts,
		SafeguardBlocks: blocks,
	}
	dig, err := revertPlanDigest(plan)
	if err != nil {
		return RevertPlan{}, err
	}
	plan.Digest = dig
	return plan, nil
}

func revertPlanDigest(p RevertPlan) (contract.Digest, error) {
	steps := make([]RevertStep, len(p.Steps))
	for i, st := range p.Steps {
		st.Run = ""
		if st.KeptDebs == nil {
			st.KeptDebs = []KeptDeb{}
		}
		steps[i] = st
	}
	staleAfter := p.StaleAfter
	if staleAfter == nil {
		staleAfter = []contract.UnitID{}
	}
	cannotUndo := p.CannotUndo
	if cannotUndo == nil {
		cannotUndo = []string{}
	}
	keptDebs := p.KeptDebs
	if keptDebs == nil {
		keptDebs = []KeptDeb{}
	}
	driftConflicts := p.DriftConflicts
	if driftConflicts == nil {
		driftConflicts = []DriftConflict{}
	}
	safeguardBlocks := p.SafeguardBlocks
	if safeguardBlocks == nil {
		safeguardBlocks = []string{}
	}
	policy := p.DriftPolicy
	if policy == "" {
		policy = DriftStop
	}
	raw, err := json.Marshal(struct {
		Target          PointID                 `json:"target"`
		TargetDigest    contract.Digest         `json:"target_digest"`
		AsFoundWarning  string                  `json:"as_found_warning,omitempty"`
		DriftPolicy     DriftPolicy             `json:"drift_policy"`
		Steps           []RevertStep            `json:"steps"`
		StaleAfter      []contract.UnitID       `json:"stale_after"`
		ProtectedAccess *ProtectedAccessClosure `json:"protected_access,omitempty"`
		CannotUndo      []string                `json:"cannot_undo"`
		KeptDebs        []KeptDeb               `json:"kept_debs"`
		DriftConflicts  []DriftConflict         `json:"drift_conflicts"`
		SafeguardBlocks []string                `json:"safeguard_blocks"`
	}{
		Target:          p.Target,
		TargetDigest:    p.TargetPoint.StateDigest,
		AsFoundWarning:  p.AsFoundWarning,
		DriftPolicy:     policy,
		Steps:           steps,
		StaleAfter:      staleAfter,
		ProtectedAccess: p.ProtectedAccess,
		CannotUndo:      cannotUndo,
		KeptDebs:        keptDebs,
		DriftConflicts:  driftConflicts,
		SafeguardBlocks: safeguardBlocks,
	})
	if err != nil {
		return "", fmt.Errorf("marshal revert plan for digest: %w", err)
	}
	canon, err := jcs.Transform(raw)
	if err != nil {
		return "", fmt.Errorf("canonicalise revert plan JSON: %w", err)
	}
	sum := sha256.Sum256(canon)
	return contract.Digest(hex.EncodeToString(sum[:])), nil
}

func (e *Engine) verifyZeroStepStateMatch(ctx context.Context, plan RevertPlan, o RevertOptions) (*MatchReport, error) {
	if len(plan.Steps) != 0 || o.CollectState == nil {
		return nil, nil
	}
	if plan.Target == PointBaseline {
		mr, err := e.verifyBaselineMatch(ctx, o)
		return &mr, err
	}
	current, err := o.CollectState(ctx)
	if err != nil {
		return nil, fmt.Errorf("collect state to verify target %s: %w", plan.Target, err)
	}
	curDigest, err := StateDigest(current)
	if err != nil {
		return nil, err
	}
	if curDigest != plan.TargetPoint.StateDigest {
		return nil, fmt.Errorf("%w: target %s has no receipts to undo, but live state digest %s does not match target digest %s",
			ErrPointUnreachable, plan.Target, curDigest, plan.TargetPoint.StateDigest)
	}
	return nil, nil
}

// orderRevertUnits returns units in reverse stage order and, within and across
// stages, reverse dependency order (dependants ALWAYS before the units they
// depend on).
func orderRevertUnits(
	idx *unitIndex,
	undo map[contract.UnitID][]contract.RunID,
	latest map[contract.UnitID]time.Time,
	catalog map[contract.UnitID]catalogUnitMeta,
) ([]contract.UnitID, error) {
	if len(undo) == 0 {
		return nil, nil
	}
	// Reverse dependency edge: if B depends on A (both in undo), B must run
	// BEFORE A, so B -> A (A has in-degree +1).
	inDeg := make(map[contract.UnitID]int, len(undo))
	edges := make(map[contract.UnitID][]contract.UnitID, len(undo))
	for id := range undo {
		inDeg[id] = 0
	}
	for id := range undo {
		for _, dep := range idx.effectiveDeps(id, catalog) {
			if _, ok := undo[dep]; !ok || dep == id {
				continue
			}
			edges[id] = append(edges[id], dep)
			inDeg[dep]++
		}
	}

	var ready []contract.UnitID
	for id, deg := range inDeg {
		if deg == 0 {
			ready = append(ready, id)
		}
	}
	sortReady := func(s []contract.UnitID) {
		slices.SortFunc(s, func(a, b contract.UnitID) int {
			// Reverse stage order: higher stage rank reverts first.
			if c := cmp.Compare(stageOrder(idx.effectiveStage(b, catalog)), stageOrder(idx.effectiveStage(a, catalog))); c != 0 {
				return c
			}
			// Newer receipt reverts first.
			if c := latest[b].Compare(latest[a]); c != 0 {
				return c
			}
			return cmp.Compare(b, a)
		})
	}
	sortReady(ready)

	out := make([]contract.UnitID, 0, len(undo))
	for len(ready) > 0 {
		cur := ready[0]
		ready = ready[1:]
		out = append(out, cur)
		for _, next := range edges[cur] {
			inDeg[next]--
			if inDeg[next] == 0 {
				ready = append(ready, next)
			}
		}
		sortReady(ready)
	}
	if len(out) != len(undo) {
		return nil, fmt.Errorf("%w: dependency cycle while ordering revert steps", ErrCorruptRecord)
	}
	return out, nil
}

func checkSafeguards(steps []RevertStep, s SafeguardStatus) []string {
	var blocks []string
	seen := make(map[string]bool)
	add := func(msg string) {
		if !seen[msg] {
			seen[msg] = true
			blocks = append(blocks, msg)
		}
	}
	for _, st := range steps {
		switch st.Unit {
		case contract.UnitSSH, contract.UnitFirewall:
			if !s.DeadManReady {
				add(fmt.Sprintf("%s revert requires the dead-man timer safeguard (EPC-015 / T3)", st.Unit))
			}
		case contract.UnitAccounts:
			if !s.HomeArchiveReady {
				add(fmt.Sprintf("%s revert requires the home archive safeguard (EPC-014 / T4)", st.Unit))
			}
		}
	}
	return blocks
}

func (e *Engine) detectDrift(
	steps []RevertStep,
	receipts map[contract.RunID]*contract.Receipt,
	closure *ProtectedAccessClosure,
) ([]DriftConflict, error) {
	// Only inspect the most recent receipt that touched each file path (steps
	// are ordered newest-first within each unit and reverse-dependency across
	// units).
	checked := make(map[string]bool)
	var conflicts []DriftConflict
	for _, st := range steps {
		rcpt := receipts[st.Receipt]
		if rcpt == nil {
			continue
		}
		for _, ch := range slices.Backward(rcpt.Changes) {
			target := ch.Target
			if !strings.HasPrefix(target, "/") || strings.Contains(target, xattrTargetMarker) {
				continue
			}
			if closure != nil && closure.hasKeyPath(target) {
				continue
			}
			if checked[target] {
				continue
			}
			checked[target] = true

			curDigest, exists, err := e.readLiveFileDigest(target)
			if err != nil {
				return nil, fmt.Errorf("check drift on %q: %w", target, err)
			}
			if ch.Action == contract.ActionRemove {
				if exists {
					conflicts = append(conflicts, DriftConflict{
						Unit:    st.Unit,
						Receipt: st.Receipt,
						Path:    target,
						Actual:  curDigest,
						Reason:  "file was recreated after the kit removed it",
					})
				}
				continue
			}
			if ch.After == "" {
				continue
			}
			if !exists {
				conflicts = append(conflicts, DriftConflict{
					Unit:     st.Unit,
					Receipt:  st.Receipt,
					Path:     target,
					Expected: ch.After,
					Reason:   "file was removed after the restore point",
				})
				continue
			}
			if curDigest != ch.After {
				conflicts = append(conflicts, DriftConflict{
					Unit:     st.Unit,
					Receipt:  st.Receipt,
					Path:     target,
					Expected: ch.After,
					Actual:   curDigest,
					Reason:   "file content changed after the restore point",
				})
			}
		}
	}
	return conflicts, nil
}

func (e *Engine) readLiveFileDigest(path string) (contract.Digest, bool, error) {
	p, err := e.openParent(e.real(path))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer p.close()
	st, err := p.lstat()
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return "", true, nil
	}
	f, _, err := p.openChecked(st)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = f.Close() }()
	data, err := readAllChecked(f)
	if err != nil {
		return "", false, err
	}
	return digest(data), true, nil
}

func readAllChecked(f interface{ Read([]byte) (int, error) }) ([]byte, error) {
	var out []byte
	buf := make([]byte, 32*1024)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if err != nil {
			if errors.Is(err, fs.ErrClosed) || err.Error() == "EOF" {
				return out, nil
			}
			return nil, fmt.Errorf("read file: %w", err)
		}
	}
}

// RevertTo reverts the journal to target (baseline, stable or a concrete point
// ID) in reverse stage and dependency order, persisting the revert intent
// state machine before any undo step runs (SPC-001, ADR 0005 section 5).
func (e *Engine) RevertTo(ctx context.Context, target PointID, resolve Resolver, o RevertOptions) (_ RevertResult, err error) {
	defer redactReturnedError(&err)
	if resolve == nil {
		return RevertResult{}, fmt.Errorf("%w: resolver is required for revert", ErrInvalidOptions)
	}
	if !o.DriftPolicy.Valid() {
		return RevertResult{}, fmt.Errorf("%w: invalid drift policy %q", ErrInvalidOptions, o.DriftPolicy)
	}
	if o.ProtectedAccess != nil {
		if err := o.ProtectedAccess.Validate(); err != nil {
			return RevertResult{}, err
		}
	}
	self, err := e.opts.Inspector.Self(ctx)
	if err != nil {
		return RevertResult{}, fmt.Errorf("own identity: %w", err)
	}

	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return RevertResult{}, err
	}
	defer l.releaseHost()

	var rec *Record
	var plan RevertPlan
	if err := l.withJournal(ctx, func() error {
		if err := e.prepareJournal(); err != nil {
			return err
		}
		var rerr error
		if rec, rerr = e.readRecord(); rerr != nil || rec.unfinished() {
			return rerr
		}
		plan, rerr = e.planRevertLocked(target, o)
		return rerr
	}); err != nil {
		return RevertResult{}, err
	}
	if rec.unfinished() {
		return RevertResult{}, e.blockedBy(ctx, rec)
	}
	if len(plan.SafeguardBlocks) > 0 {
		return RevertResult{}, fmt.Errorf("%w: %s", ErrSafeguardRequired, strings.Join(plan.SafeguardBlocks, "; "))
	}
	var keepPaths []string
	if len(plan.DriftConflicts) > 0 {
		switch o.DriftPolicy {
		case "", DriftStop:
			paths := make([]string, len(plan.DriftConflicts))
			for i, c := range plan.DriftConflicts {
				paths[i] = c.Path
			}
			return RevertResult{}, fmt.Errorf("%w: %s", ErrDriftFound, strings.Join(paths, ", "))
		case DriftKeep:
			for _, c := range plan.DriftConflicts {
				keepPaths = append(keepPaths, c.Path)
			}
			keepPaths = sortUniqueStrings(keepPaths)
		case DriftOverwrite:
		}
	}
	for _, d := range plan.KeptDebs {
		if _, err := e.verifyKeptDebFile(d); err != nil {
			return RevertResult{}, err
		}
	}

	// Nothing to undo: verify live state digest / baseline match if requested.
	if len(plan.Steps) == 0 {
		res := RevertResult{
			Target:          plan.Target,
			StepsUndone:     []RevertStep{},
			ProtectedAccess: plan.ProtectedAccess,
			KeptPaths:       keepPaths,
		}
		mr, merr := e.verifyZeroStepStateMatch(ctx, plan, o)
		res.MatchReport = mr
		if merr != nil {
			return res, merr
		}
		return res, nil
	}

	approval, err := e.admitRevertSteps(ctx, plan.Steps, plan.Digest, resolve, o.ApprovePlan)
	if err != nil {
		return RevertResult{}, err
	}

	revertRunID, err := newRunID()
	if err != nil {
		return RevertResult{}, err
	}
	steps := make([]RevertStep, len(plan.Steps))
	for i, st := range plan.Steps {
		stepRun, rerr := newRunID()
		if rerr != nil {
			return RevertResult{}, rerr
		}
		st.Run = stepRun
		steps[i] = st
	}
	state := &RevertState{
		Target:          plan.Target,
		Steps:           steps,
		Completed:       []int{},
		ProtectedAccess: plan.ProtectedAccess,
		KeepPaths:       keepPaths,
	}
	revertRec := &Record{
		Op:       OpRevert,
		Status:   StatusReverting,
		RunID:    revertRunID,
		Scope:    e.opts.Scope,
		Client:   e.isClient(),
		Executor: self,
		Revert:   state,
	}
	if approval != nil {
		revertRec.PlanDigest = plan.Digest
		revertRec.PlanDigestKind = PlanDigestCanonical
		revertRec.RootApproval = approval
	}
	bk := context.WithoutCancel(ctx)
	if err := l.withJournal(bk, func() error {
		if approval != nil {
			if err := e.writeRootApproval(revertRunID, approval); err != nil {
				return err
			}
		}
		return e.writeRecord(revertRec)
	}); err != nil {
		return RevertResult{}, err
	}
	e.fault(PointRevertIntent)

	staleMarked, keptPaths, walkErr := e.walkRevert(ctx, l, revertRec, resolve, o, nil)
	if walkErr != nil {
		return RevertResult{
			RunID:           revertRunID,
			Target:          plan.Target,
			StaleMarked:     staleMarked,
			ProtectedAccess: plan.ProtectedAccess,
			KeptPaths:       keptPaths,
		}, walkErr
	}

	res := RevertResult{
		RunID:           revertRunID,
		Target:          plan.Target,
		StepsUndone:     steps,
		StaleMarked:     staleMarked,
		ProtectedAccess: plan.ProtectedAccess,
		KeptPaths:       keptPaths,
	}
	if plan.Target == PointBaseline && o.CollectState != nil {
		mr, merr := e.verifyBaselineMatch(ctx, o)
		res.MatchReport = &mr
		if merr != nil {
			return res, merr
		}
	}
	if err := e.closeRevert(bk, l, revertRec, contract.OutcomeVerified, staleMarked, nil); err != nil {
		return RevertResult{}, err
	}
	return res, nil
}

// RevertUnit undoes the latest verified receipt of one standalone unit. It
// refuses with ErrHasDependants when any other applied unit depends on unitID
// (ADR 0005 section 5: reverting a dependant set uses revert --to POINT).
func (e *Engine) RevertUnit(ctx context.Context, unitID contract.UnitID, resolve Resolver, o RevertOptions) (_ RevertResult, err error) {
	defer redactReturnedError(&err)
	if resolve == nil {
		return RevertResult{}, fmt.Errorf("%w: resolver is required for revert", ErrInvalidOptions)
	}
	if !o.DriftPolicy.Valid() {
		return RevertResult{}, fmt.Errorf("%w: invalid drift policy %q", ErrInvalidOptions, o.DriftPolicy)
	}
	if o.ProtectedAccess != nil {
		if err := o.ProtectedAccess.Validate(); err != nil {
			return RevertResult{}, err
		}
	}
	if unitID == contract.UnitBaseline {
		return RevertResult{}, ErrBaselineImmutable
	}
	self, err := e.opts.Inspector.Self(ctx)
	if err != nil {
		return RevertResult{}, fmt.Errorf("own identity: %w", err)
	}

	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return RevertResult{}, err
	}
	defer l.releaseHost()

	var rec *Record
	var step RevertStep
	var latestReceipt *contract.Receipt
	if err := l.withJournal(ctx, func() error {
		if err := e.prepareJournal(); err != nil {
			return err
		}
		var rerr error
		if rec, rerr = e.readRecord(); rerr != nil || rec.unfinished() {
			return rerr
		}
		idx, err := e.readUnitIndex()
		if err != nil {
			return err
		}
		catalog := e.catalogGraph(o.PlatformOS)
		en := idx.find(unitID)
		if en == nil || !en.applied() {
			return fmt.Errorf("%w: unit %s has no applied receipt to revert", ErrPointNotFound, unitID)
		}
		if deps := idx.dependants(unitID, catalog); len(deps) > 0 {
			names := make([]string, len(deps))
			for i, d := range deps {
				names[i] = string(d)
			}
			return fmt.Errorf("%w: %s is required by applied unit(s): %s", ErrHasDependants, unitID, strings.Join(names, ", "))
		}
		lastRun := en.Receipts[len(en.Receipts)-1]
		latestReceipt, err = e.readReceipt(lastRun)
		if err != nil || latestReceipt == nil {
			return fmt.Errorf("%w: missing receipt %s for unit %s", ErrCorruptRecord, lastRun, unitID)
		}
		step = RevertStep{
			Unit:    unitID,
			Stage:   idx.effectiveStage(unitID, catalog),
			Receipt: lastRun,
		}
		return nil
	}); err != nil {
		return RevertResult{}, err
	}
	if rec.unfinished() {
		return RevertResult{}, e.blockedBy(ctx, rec)
	}
	if blocks := checkSafeguards([]RevertStep{step}, o.Safeguards); len(blocks) > 0 {
		return RevertResult{}, fmt.Errorf("%w: %s", ErrSafeguardRequired, strings.Join(blocks, "; "))
	}
	var closure *ProtectedAccessClosure
	if o.ProtectedAccess != nil && !o.ProtectedAccess.IsEmpty() {
		closure = o.ProtectedAccess.normalise()
	}
	conflicts, err := e.detectDrift([]RevertStep{step}, map[contract.RunID]*contract.Receipt{step.Receipt: latestReceipt}, closure)
	if err != nil {
		return RevertResult{}, err
	}
	var keepPaths []string
	if len(conflicts) > 0 {
		switch o.DriftPolicy {
		case "", DriftStop:
			paths := make([]string, len(conflicts))
			for i, c := range conflicts {
				paths[i] = c.Path
			}
			return RevertResult{}, fmt.Errorf("%w: %s", ErrDriftFound, strings.Join(paths, ", "))
		case DriftKeep:
			for _, c := range conflicts {
				keepPaths = append(keepPaths, c.Path)
			}
			keepPaths = sortUniqueStrings(keepPaths)
		case DriftOverwrite:
		}
	}

	targetID := PointID("unit-" + string(unitID))
	unitPlanDigest, err := revertPlanDigest(RevertPlan{
		Target:          targetID,
		DriftPolicy:     o.DriftPolicy,
		Steps:           []RevertStep{step},
		ProtectedAccess: closure,
		DriftConflicts:  conflicts,
	})
	if err != nil {
		return RevertResult{}, err
	}
	approval, err := e.admitRevertSteps(ctx, []RevertStep{step}, unitPlanDigest, resolve, o.ApprovePlan)
	if err != nil {
		return RevertResult{}, err
	}

	revertRunID, err := newRunID()
	if err != nil {
		return RevertResult{}, err
	}
	stepRunID, err := newRunID()
	if err != nil {
		return RevertResult{}, err
	}
	step.Run = stepRunID

	revertRec := &Record{
		Op:       OpRevert,
		Status:   StatusReverting,
		RunID:    revertRunID,
		Scope:    e.opts.Scope,
		Client:   e.isClient(),
		Executor: self,
		Revert: &RevertState{
			Target:          targetID,
			Steps:           []RevertStep{step},
			Completed:       []int{},
			ProtectedAccess: closure,
			KeepPaths:       keepPaths,
		},
	}
	if approval != nil {
		revertRec.PlanDigest = unitPlanDigest
		revertRec.PlanDigestKind = PlanDigestCanonical
		revertRec.RootApproval = approval
	}
	bk := context.WithoutCancel(ctx)
	if err := l.withJournal(bk, func() error {
		if approval != nil {
			if err := e.writeRootApproval(revertRunID, approval); err != nil {
				return err
			}
		}
		return e.writeRecord(revertRec)
	}); err != nil {
		return RevertResult{}, err
	}
	e.fault(PointRevertIntent)

	staleMarked, keptPaths, walkErr := e.walkRevert(ctx, l, revertRec, resolve, o, nil)
	if walkErr != nil {
		return RevertResult{}, walkErr
	}
	if err := e.closeRevert(bk, l, revertRec, contract.OutcomeVerified, staleMarked, nil); err != nil {
		return RevertResult{}, err
	}
	return RevertResult{
		RunID:           revertRunID,
		Target:          targetID,
		StepsUndone:     []RevertStep{step},
		StaleMarked:     staleMarked,
		ProtectedAccess: closure,
		KeptPaths:       keptPaths,
	}, nil
}

// admitRevertSteps enforces rootAdmissionError on every revert step and
// verifies the operator's approval phrase against planDigest when any step
// requires root admission.
func (e *Engine) admitRevertSteps(
	ctx context.Context,
	steps []RevertStep,
	planDigest contract.Digest,
	resolve Resolver,
	phrase string,
) (*rootApproval, error) {
	var needsRootApproval bool
	var firstRootUnit contract.UnitID
	for _, st := range steps {
		u, _, err := resolve(ctx, st.Unit)
		if err != nil {
			return nil, fmt.Errorf("resolve %s for revert: %w", st.Unit, err)
		}
		desc, err := u.Describe(ctx)
		if err != nil {
			return nil, fmt.Errorf("describe %s for revert: %w", st.Unit, err)
		}
		if u.ID() != st.Unit || desc.Unit != st.Unit {
			return nil, fmt.Errorf("%w: resolver returned %q for %q", ErrUnitMismatch, u.ID(), st.Unit)
		}
		admErr := e.rootAdmissionError(desc.Scope)
		if admErr == nil {
			continue
		}
		if errors.Is(admErr, errRootUserScope) {
			return nil, admErr
		}
		if e.opts.Scope != contract.ScopeRoot {
			return nil, admErr
		}
		if desc.Scope != contract.ScopeRoot {
			return nil, fmt.Errorf("%w: %s needs a root unit and root journal", ErrInvalidOptions, st.Unit)
		}
		if !needsRootApproval {
			needsRootApproval = true
			firstRootUnit = st.Unit
		}
	}
	if !needsRootApproval {
		return nil, nil
	}
	if !e.opts.isRoot() {
		return nil, e.recordBlockedRootStep(firstRootUnit, planDigest, reasonRootPrivilegesRequired)
	}
	short := ApprovalPhrase(planDigest)
	if !validDigest(planDigest) || short == "" ||
		subtle.ConstantTimeCompare([]byte(short), []byte(phrase)) != 1 {
		return nil, e.BlockRootStep(firstRootUnit, planDigest, false)
	}
	uidText, _ := e.opts.LookupEnv("SUDO_UID")
	uid, err := strconv.ParseUint(uidText, 10, 32)
	if err != nil {
		uid = uint64(os.Getuid()) //nolint:gosec // OS user IDs are non-negative uint32 values.
	}
	return &rootApproval{
		PlanDigest: planDigest,
		AccountUID: uint32(uid),
		Time:       e.opts.Now().UTC(),
	}, nil
}

func (e *Engine) checkUndoStepRootAdmission(scope contract.Scope, rec *Record) error {
	admErr := e.rootAdmissionError(scope)
	if admErr == nil {
		return nil
	}
	if errors.Is(admErr, errRootUserScope) {
		return admErr
	}
	if e.opts.Scope != contract.ScopeRoot || scope != contract.ScopeRoot || !e.opts.isRoot() {
		return admErr
	}
	if rec == nil || rec.RootApproval == nil ||
		rec.PlanDigestKind != PlanDigestCanonical ||
		!validDigest(rec.RootApproval.PlanDigest) ||
		rec.RootApproval.PlanDigest != rec.PlanDigest {
		return ErrRootApprovalRequired
	}
	return nil
}

// walkRevert executes every uncompleted undo step in rec.Revert in order.
// The caller holds the host lock.
func (e *Engine) walkRevert(
	ctx context.Context,
	l *locks,
	rec *Record,
	resolve Resolver,
	o RevertOptions,
	k *claimKeeper,
) ([]contract.UnitID, []string, error) {
	bk := context.WithoutCancel(ctx)
	staleSet := make(map[contract.UnitID]bool, len(rec.Revert.StaleMarked))
	for _, id := range rec.Revert.StaleMarked {
		staleSet[id] = true
	}
	keptSet := make(map[string]bool)
	for _, idx := range rec.Revert.Completed {
		if idx >= 0 && idx < len(rec.Revert.Steps) {
			if ur, uerr := e.readUndoReceipt(rec.Revert.Steps[idx].Run); uerr == nil && ur != nil {
				for _, kp := range ur.KeptPaths {
					keptSet[kp] = true
				}
			}
		}
	}
	var priorIdx *unitIndex
	if err := l.withJournal(bk, func() error {
		var ierr error
		priorIdx, ierr = e.readUnitIndex()
		return ierr
	}); err != nil {
		return sortedUnitSet(staleSet), sortedStringSet(keptSet), err
	}
	for _, en := range priorIdx.Units {
		if en.applied() && en.Stale != nil && rec.revertRun(en.Stale.CauseRunID) {
			staleSet[en.Unit] = true
		}
	}

	for i := rec.Revert.next(); i < len(rec.Revert.Steps); i = rec.Revert.next() {
		if k != nil {
			if err := k.err(); err != nil {
				return sortedUnitSet(staleSet), sortedStringSet(keptSet), err
			}
		}
		if err := ctx.Err(); err != nil {
			return sortedUnitSet(staleSet), sortedStringSet(keptSet), fmt.Errorf("%w: %w", ErrCancelled, err)
		}
		step := rec.Revert.Steps[i]

		// Receipts are the authority: if UndoReceipt already exists on disk,
		// do NOT re-run the undo step; only finish bookkeeping.
		existingUndo, err := e.readUndoReceipt(step.Run)
		if err != nil {
			return sortedUnitSet(staleSet), sortedStringSet(keptSet), err
		}
		if existingUndo == nil {
			ur, err := e.executeUndoStep(ctx, l, rec, step, resolve, o)
			if err != nil {
				return sortedUnitSet(staleSet), sortedStringSet(keptSet), err
			}
			existingUndo = ur
		}
		for _, kp := range existingUndo.KeptPaths {
			keptSet[kp] = true
		}
		marked, err := e.finishRevertStep(bk, l, rec, i, step)
		if err != nil {
			return sortedUnitSet(staleSet), sortedStringSet(keptSet), e.notRecorded(rec, err)
		}
		for _, m := range marked {
			staleSet[m] = true
		}
		e.fault(PointRevertStepDone)
	}
	return sortedUnitSet(staleSet), sortedStringSet(keptSet), nil
}

func (e *Engine) executeUndoStep(
	ctx context.Context,
	l *locks,
	rec *Record,
	step RevertStep,
	resolve Resolver,
	o RevertOptions,
) (*UndoReceipt, error) {
	bk := context.WithoutCancel(ctx)
	origReceipt, err := e.readReceipt(step.Receipt)
	if err != nil {
		return nil, err
	}
	if origReceipt == nil {
		return nil, fmt.Errorf("%w: missing receipt %s for undo step %s", ErrCorruptRecord, step.Receipt, step.Unit)
	}
	origManifest, err := e.readManifest(step.Receipt)
	if err != nil {
		return nil, err
	}
	u, _, err := resolve(ctx, step.Unit)
	if err != nil {
		return nil, fmt.Errorf("resolve %s for revert: %w", step.Unit, err)
	}
	desc, err := u.Describe(ctx)
	if err != nil {
		return nil, fmt.Errorf("describe %s for revert: %w", step.Unit, err)
	}
	if u.ID() != step.Unit || desc.Unit != step.Unit {
		return nil, fmt.Errorf("%w: resolver returned %q for %q", ErrUnitMismatch, u.ID(), step.Unit)
	}
	if err := e.checkUndoStepRootAdmission(desc.Scope, rec); err != nil {
		return nil, err
	}

	// Verify kept .deb packages before mutating anything.
	debPaths := make([]string, len(step.KeptDebs))
	for i, d := range step.KeptDebs {
		p, derr := e.verifyKeptDebFile(d)
		if derr != nil {
			return nil, derr
		}
		debPaths[i] = p
	}

	// If a prior crash interrupted this undo step after its pre-undo backup
	// was written, restore that pre-undo backup first so the step retries
	// from a clean, known state.
	var stepManifest *Manifest
	if existing, merr := e.readManifest(step.Run); merr == nil && existing != nil {
		left, rerr := e.restore(bk, l, rec, existing, nil, nil)
		left.forScope(e.opts.Scope)
		if rerr != nil {
			return nil, rerr
		}
		if leftErr := left.orNil(); leftErr != nil {
			// The step cannot start from a known state; resumeRevert closes
			// the revert.
			return nil, leftErr
		}
		stepManifest = existing
	} else {
		stepManifest, err = e.backup(bk, step.Run, desc)
		if err != nil {
			return nil, err
		}
	}
	e.fault(PointRevertStepStart)
	// Each undo step starts from its backup, so progress that an earlier step
	// or an interrupted attempt recorded does not apply to it.
	rec.CompletedSteps = nil

	closure := rec.Revert.ProtectedAccess
	keepPaths := make(map[string]bool, len(rec.Revert.KeepPaths))
	for _, p := range rec.Revert.KeepPaths {
		keepPaths[p] = true
	}
	protectedPaths := make(map[string]bool, len(keepPaths))
	keptDriftPaths := make(map[string]bool, len(keepPaths))
	for p := range keepPaths {
		protectedPaths[p] = true
		keptDriftPaths[p] = true
	}
	if closure != nil {
		for _, p := range closure.KeyPaths {
			protectedPaths[p] = true
			delete(keptDriftPaths, p)
		}
	}

	undoTx := newTx(e, l, rec, desc, stepManifest)
	undoTx.staged = true
	undoTx.protectedPaths = protectedPaths
	undoTx.keptDriftPaths = keptDriftPaths
	undoCtx := withProtectedAccess(ctx, closure)
	stepCtx, stop := e.withGrace(undoCtx)
	defer stop()

	if err := e.withRetriedStepLog(step.Run, contract.StepRevert, func(log io.Writer) error {
		undoTx.log = log
		return u.Revert(stepCtx, undoTx, *origReceipt)
	}); err != nil {
		if errors.Is(err, ErrEmptinessUnknown) || errors.Is(context.Cause(stepCtx), ErrCancelled) {
			return nil, fmt.Errorf("unit %s revert: %w", step.Unit, err)
		}
		return nil, fmt.Errorf("%w: unit %s revert: %w", ErrRevertFailed, step.Unit, err)
	}
	if serr := undoTx.sinkErr(); serr != nil {
		return nil, serr
	}

	keptProviders, keptPaths, err := e.replayManifestForRevert(bk, l, rec, undoTx, origManifest, closure, keepPaths)
	if err != nil {
		return nil, err
	}

	var downgradedDebs []string
	if o.DowngradeDeb != nil {
		for i, d := range step.KeptDebs {
			if derr := o.DowngradeDeb(stepCtx, d, debPaths[i]); derr != nil {
				return nil, fmt.Errorf("%w: downgrade %s %s: %w", ErrRevertFailed, d.Package, d.Version, derr)
			}
			downgradedDebs = append(downgradedDebs, d.Filename)
		}
	}

	for _, v := range e.opts.Validators {
		if err := bk.Err(); err != nil {
			return nil, fmt.Errorf("validate revert: %w", err)
		}
		if err := v.Validate(bk); err != nil {
			return nil, fmt.Errorf("%w: validator %q: %w", ErrRestoreValidation, v.Name(), err)
		}
	}
	e.fault(PointRevertStepUndo)

	ur := &UndoReceipt{
		Schema:        undoReceiptSchema,
		RunID:         step.Run,
		Revert:        rec.RunID,
		Unit:          step.Unit,
		Undoes:        step.Receipt,
		Time:          e.opts.Now().UTC(),
		Changes:       undoTx.Changes(),
		KeptProviders: keptProviders,
		KeptPaths:     keptPaths,
		DowngradedDeb: downgradedDebs,
	}
	if err := e.writeJSON(e.undoReceiptPath(step.Run), ur); err != nil {
		return nil, e.notRecorded(rec, err)
	}
	e.fault(PointRevertStepReceipt)
	return ur, nil
}

// replayManifestForRevert replays origManifest in reverse order, skipping any
// file path or state provider protected by closure or drift-keep policy. What it
// writes is recorded for undo, the running undo step.
func (e *Engine) replayManifestForRevert(
	ctx context.Context,
	l *locks,
	rec *Record,
	undo *tx,
	orig *Manifest,
	closure *ProtectedAccessClosure,
	keepPaths map[string]bool,
) ([]contract.StateProviderName, []string, error) {
	dir := e.backupDir(orig.RunID)
	var keptProviders []contract.StateProviderName
	var keptPaths []string

	// Build a filtered manifest for pre-validation so skipped entries never
	// fail validation or get mutated.
	filtered := &Manifest{
		Version: orig.Version,
		RunID:   orig.RunID,
		Unit:    orig.Unit,
	}
	for _, st := range orig.States {
		if providerProtectedByClosure(st.Provider, closure) {
			keptProviders = append(keptProviders, st.Provider)
			continue
		}
		filtered.States = append(filtered.States, st)
	}
	for _, en := range orig.Entries {
		if (closure != nil && closure.hasKeyPath(en.Path)) || keepPaths[en.Path] {
			keptPaths = append(keptPaths, en.Path)
			continue
		}
		filtered.Entries = append(filtered.Entries, en)
	}

	if err := e.validateManifestForRestore(dir, filtered); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrRestoreFailed, err)
	}
	for _, st := range slices.Backward(filtered.States) {
		if err := ctx.Err(); err != nil {
			return nil, nil, fmt.Errorf("revert state %s: %w", st.Provider, err)
		}
		kept, err := e.restoreState(ctx, l, rec, dir, st, nil, undo.watchTargets)
		if err == nil && len(kept) > 0 {
			err = fmt.Errorf("%w: %s", ErrRestoreMismatch, strings.Join(kept, " "))
		}
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w", ErrRestoreFailed, err)
		}
		e.fault(PointRestoreEntry)
	}
	for _, en := range slices.Backward(filtered.Entries) {
		if err := ctx.Err(); err != nil {
			return nil, nil, fmt.Errorf("revert entry %s: %w", en.Path, err)
		}
		// The drift check and the operator's choice came before this undo, so
		// the target is replaced in whatever state it is.
		if err := e.putBack(dir, en, nil, undo.after); err != nil {
			return nil, nil, fmt.Errorf("%w: %w", ErrRestoreFailed, err)
		}
		if err := e.verifyRestoredEntry(en); err != nil {
			return nil, nil, fmt.Errorf("%w: %w", ErrRestoreFailed, err)
		}
		e.fault(PointRestoreEntry)
	}
	slices.Sort(keptProviders)
	keptPaths = sortUniqueStrings(keptPaths)
	return keptProviders, keptPaths, nil
}

func providerProtectedByClosure(name contract.StateProviderName, c *ProtectedAccessClosure) bool {
	if c == nil || c.IsEmpty() {
		return false
	}
	switch name {
	case contract.ProviderPackages:
		return len(c.Packages) > 0
	case contract.ProviderAccounts:
		return c.Account != "" || len(c.Groups) > 0
	case contract.ProviderUFW, contract.ProviderAppFirewall:
		return len(c.FirewallRules) > 0 || c.FirewallEnabled
	case contract.ProviderUnitMasks, contract.ProviderLaunchd:
		return len(c.Services) > 0 || c.SSHEnabled
	default:
		return false
	}
}

func (e *Engine) finishRevertStep(ctx context.Context, l *locks, rec *Record, stepIdx int, step RevertStep) ([]contract.UnitID, error) {
	var marked []contract.UnitID
	err := l.withJournal(ctx, func() error {
		idx, err := e.readUnitIndex()
		if err != nil {
			return err
		}
		idx.dropReceipt(step.Unit, step.Receipt)
		marked = idx.markStale(step.Unit, step.Run, staleReasonRevert, e.opts.Now(), e.catalogGraph(""))
		if err := e.writeUnitIndex(idx); err != nil {
			return err
		}
		if !slices.Contains(rec.Revert.Completed, stepIdx) {
			rec.Revert.Completed = append(rec.Revert.Completed, stepIdx)
		}
		if len(marked) > 0 {
			combined := make([]contract.UnitID, 0, len(rec.Revert.StaleMarked)+len(marked))
			combined = append(combined, rec.Revert.StaleMarked...)
			combined = append(combined, marked...)
			rec.Revert.StaleMarked = uniqueUnitIDs(combined)
		}
		return e.writeRecord(rec)
	})
	return marked, err
}

func (e *Engine) closeRevert(
	ctx context.Context,
	l *locks,
	rec *Record,
	outcome contract.Outcome,
	staleMarked []contract.UnitID,
	k *claimKeeper,
) error {
	// Never rewrite an already-persisted RevertReceipt (preserving its
	// original outcome and timestamp across a kill between receipt and idle).
	existing, err := e.ReadRevertReceipt(rec.RunID)
	if err != nil {
		return err
	}
	if existing == nil {
		rr := RevertReceipt{
			Schema:          revertReceiptSchema,
			RunID:           rec.RunID,
			Target:          rec.Revert.Target,
			Steps:           slices.Clone(rec.Revert.Steps),
			Completed:       slices.Clone(rec.Revert.Completed),
			ProtectedAccess: rec.Revert.ProtectedAccess,
			StaleMarked:     slices.Clone(staleMarked),
			Time:            e.opts.Now().UTC(),
			Outcome:         outcome,
		}
		if err := e.writeJSON(e.revertReceiptPath(rec.RunID), rr); err != nil {
			return e.notRecorded(rec, err)
		}
		e.fault(PointRevertReceipt)
	}
	return e.closeRevertRecord(ctx, l, rec, k)
}

func (e *Engine) closeRevertRecord(ctx context.Context, l *locks, rec *Record, k *claimKeeper) error {
	if k != nil {
		if err := k.stopRenewing(); err != nil {
			return err
		}
	}
	rec.Status = StatusIdle
	rec.Claim = nil
	if err := l.withJournal(ctx, func() error { return e.writeRecord(rec) }); err != nil {
		return e.notRecorded(rec, err)
	}
	e.fault(PointIdle)
	return nil
}

// resumeRevert finishes an interrupted revert record toward its persisted
// target point and NEVER reapplies (SPC-001 "Intent, recovery and revert",
// TSK-020 AC-2). The caller holds the host lock and the recovery claim.
func (e *Engine) resumeRevert(
	ctx context.Context,
	l *locks,
	rec *Record,
	resolve Resolver,
	o ResumeOptions,
	k *claimKeeper,
) (ResumeResult, error) {
	bk := context.WithoutCancel(ctx)
	res := ResumeResult{RunID: rec.RunID, Target: rec.Revert.Target}

	// Receipts are the authority: if RevertReceipt already exists, close the
	// record once without rewriting the receipt.
	existing, err := e.ReadRevertReceipt(rec.RunID)
	if err != nil {
		return res, err
	}
	if existing != nil {
		if err := e.closeRevertRecord(bk, l, rec, k); err != nil {
			return res, err
		}
		res.Action = ResumeCompleted
		return res, nil
	}

	if o.RestoreOnly || rec.RestoreOnly {
		// Restore any in-flight partial undo step back to its pre-step backup
		// and close the revert with OutcomeFailed (never reapplying).
		var left *FilesLeftError
		nextIdx := rec.Revert.next()
		if nextIdx < len(rec.Revert.Steps) {
			step := rec.Revert.Steps[nextIdx]
			if ur, uerr := e.readUndoReceipt(step.Run); uerr == nil && ur == nil {
				if m, merr := e.readManifest(step.Run); merr == nil && m != nil {
					left, err = e.restore(bk, l, rec, m, nil, nil)
					left.forScope(e.opts.Scope)
					if err != nil {
						return res, err
					}
				}
			}
		}
		if err := e.closeRevert(bk, l, rec, contract.OutcomeFailed, nil, k); err != nil {
			return res, err
		}
		res.Action = ResumeRestored
		return res, left.orNil()
	}

	if resolve == nil {
		return res, fmt.Errorf("%w: resolver is required to resume revert %s", ErrInvalidOptions, rec.RunID)
	}
	revertOpts := RevertOptions{
		ProtectedAccess: rec.Revert.ProtectedAccess,
		DowngradeDeb:    o.DowngradeDeb,
		BaselinePath:    o.BaselinePath,
		CollectState:    o.CollectState,
		MatchOptions:    o.MatchOptions,
	}
	staleMarked, _, walkErr := e.walkRevert(ctx, l, rec, resolve, revertOpts, k)
	if walkErr != nil {
		if errors.Is(walkErr, ErrFilesLeft) && !errors.Is(walkErr, ErrRestoreFailed) {
			// Every later start would leave the same files, so close the
			// revert. Its finished steps keep their undo receipts.
			res.Action = ResumeRestored
			return res, errors.Join(walkErr, e.closeRevert(bk, l, rec, contract.OutcomeFailed, staleMarked, k))
		}
		return res, walkErr
	}
	if rec.Revert.Target == PointBaseline && revertOpts.CollectState != nil {
		mr, merr := e.verifyBaselineMatch(ctx, revertOpts)
		res.MatchReport = &mr
		if merr != nil {
			_ = k.stopRenewing()
			if rec.Claim != nil {
				return res, errors.Join(merr, e.dropClaim(bk, l, rec.RunID, rec.Claim.Claimant))
			}
			return res, merr
		}
	}
	if err := e.closeRevert(bk, l, rec, contract.OutcomeVerified, staleMarked, k); err != nil {
		return res, err
	}
	res.Action = ResumeReverted
	return res, nil
}

func (e *Engine) verifyBaselineMatch(ctx context.Context, o RevertOptions) (MatchReport, error) {
	basePath := o.BaselinePath
	if basePath == "" {
		basePath = filepath.Join(e.opts.JournalDir, BaselineRecordFile)
	}
	baseRec, err := ReadBaselineRecord(basePath)
	if err != nil {
		return MatchReport{}, fmt.Errorf("read baseline for match verification: %w", err)
	}
	current, err := o.CollectState(ctx)
	if err != nil {
		return MatchReport{}, fmt.Errorf("collect state after revert: %w", err)
	}
	mOpts := o.MatchOptions
	if o.ProtectedAccess != nil && !o.ProtectedAccess.IsEmpty() {
		mOpts.ProtectedAccess = o.ProtectedAccess
	}
	tombstones, err := e.readTombstonesLocked()
	if err != nil {
		return MatchReport{}, fmt.Errorf("read tombstones for baseline match: %w", err)
	}
	if len(tombstones) > 0 {
		merged := slices.Clone(mOpts.AcceptedExceptions)
		for _, tb := range tombstones {
			for _, exc := range tb.AcceptedExceptions {
				if !hasAcceptedException(merged, exc) {
					merged = append(merged, exc)
				}
			}
		}
		mOpts.AcceptedExceptions = merged
	}
	if mOpts.Ledger == nil {
		if ledger, lerr := e.ReadLedger(); lerr == nil && ledger != nil {
			mOpts.Ledger = ledger
		}
	}
	report, err := CompareMatchDigest(baseRec.State, current, mOpts)
	if err != nil {
		return MatchReport{}, err
	}
	if !report.Matched {
		return report, fmt.Errorf("%w: %d unexplained difference(s) from baseline", ErrMatchFailed, len(report.Unexplained))
	}
	return report, nil
}

func sortedUnitSet(m map[contract.UnitID]bool) []contract.UnitID {
	if len(m) == 0 {
		return nil
	}
	out := make([]contract.UnitID, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func sortedStringSet(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for s := range m {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}
