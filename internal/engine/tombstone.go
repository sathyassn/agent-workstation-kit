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
	tombstoneSchema = "wskit.tombstone/1"
)

// UnitTombstone persists the history, restore-point references and bound
// match-digest exceptions of a unit removed from active management by
// `wskit unmanage UNIT` (EPC-005 AC-9, SPC-001 "No lock-in").
type UnitTombstone struct {
	Schema             string              `json:"schema"`
	Unit               contract.UnitID     `json:"unit"`
	Scope              contract.Scope      `json:"scope"`
	Stage              contract.Stage      `json:"stage,omitempty"`
	DependsOn          []contract.UnitID   `json:"depends_on,omitempty"`
	Receipts           []contract.RunID    `json:"receipts"`
	PointRefs          []PointID           `json:"point_refs"`
	OwnedPaths         []string            `json:"owned_paths,omitempty"`
	OwnedStateKeys     []contract.StateKey `json:"owned_state_keys,omitempty"`
	AcceptedExceptions []AcceptedException `json:"accepted_exceptions"`
	Reason             string              `json:"reason"`
	Operator           string              `json:"operator,omitempty"`
	UnmanagedAt        time.Time           `json:"unmanaged_at"`
}

func (t UnitTombstone) validate() error {
	if t.Schema != tombstoneSchema {
		return fmt.Errorf("%w: unsupported tombstone schema %q", ErrCorruptRecord, t.Schema)
	}
	if !t.Unit.Valid() {
		return fmt.Errorf("%w: tombstone has invalid unit %q", ErrCorruptRecord, t.Unit)
	}
	if !t.Scope.Valid() {
		return fmt.Errorf("%w: tombstone %s has invalid scope %q", ErrCorruptRecord, t.Unit, t.Scope)
	}
	if t.Stage != "" && !t.Stage.Valid() {
		return fmt.Errorf("%w: tombstone %s has invalid stage %q", ErrCorruptRecord, t.Unit, t.Stage)
	}
	if len(t.Receipts) == 0 {
		return fmt.Errorf("%w: tombstone %s has no preserved receipt history", ErrCorruptRecord, t.Unit)
	}
	for _, r := range t.Receipts {
		if err := platform.ValidateRunID(r); err != nil {
			return fmt.Errorf("%w: tombstone %s receipt: %w", ErrCorruptRecord, t.Unit, err)
		}
	}
	for _, pid := range t.PointRefs {
		if err := pid.Validate(); err != nil {
			return fmt.Errorf("%w: tombstone %s point ref: %w", ErrCorruptRecord, t.Unit, err)
		}
	}
	if strings.TrimSpace(t.Reason) == "" || t.UnmanagedAt.IsZero() {
		return fmt.Errorf("%w: tombstone %s missing reason or timestamp", ErrCorruptRecord, t.Unit)
	}
	for _, exc := range t.AcceptedExceptions {
		if err := exc.validate(); err != nil {
			return fmt.Errorf("%w: tombstone %s exception: %w", ErrCorruptRecord, t.Unit, err)
		}
		if exc.Origin != OriginUnmanageTombstone {
			return fmt.Errorf("%w: tombstone %s exception origin %q must be %q", ErrCorruptRecord, t.Unit, exc.Origin, OriginUnmanageTombstone)
		}
		if exc.Unit != t.Unit {
			return fmt.Errorf("%w: tombstone %s exception belongs to %q", ErrCorruptRecord, t.Unit, exc.Unit)
		}
	}
	return nil
}

// UnmanageOptions configures PlanUnmanage and Unmanage.
type UnmanageOptions struct {
	// Reason describes why the unit is being unmanaged. Empty defaults to a
	// clear standard reason naming the unit.
	Reason string
	// Operator optionally names the person recording the unmanage.
	Operator string
	// PlatformOS selects linux or macos metadata lookup (empty uses runtime.GOOS).
	PlatformOS string
	// BaselinePath overrides the baseline record file (default JournalDir/baseline.json).
	BaselinePath string
	// CollectState optionally collects the current live StateView (read-only)
	// so every file and non-file difference owned by the unit receives an exact
	// bound OriginUnmanageTombstone AcceptedException. When nil, file
	// differences are derived read-only from baseline.json and disk.
	CollectState func(ctx context.Context) (contract.StateView, error)
	// Exceptions optionally supplies additional bound unmanage exceptions
	// (each must use OriginUnmanageTombstone and match unitID).
	Exceptions []AcceptedException
	// ApprovePlan is the 12-character approval phrase required to unmanage a
	// root-scope unit.
	ApprovePlan string
}

// UnmanagePlan is the read-only preview returned by PlanUnmanage.
type UnmanagePlan struct {
	Unit               contract.UnitID     `json:"unit"`
	Scope              contract.Scope      `json:"scope"`
	Stage              contract.Stage      `json:"stage,omitempty"`
	Receipts           []contract.RunID    `json:"receipts"`
	PointRefs          []PointID           `json:"point_refs"`
	OwnedPaths         []string            `json:"owned_paths,omitempty"`
	AcceptedExceptions []AcceptedException `json:"accepted_exceptions"`
	Reason             string              `json:"reason"`
	RequiresApproval   bool                `json:"requires_approval"`
	Digest             contract.Digest     `json:"digest"`
}

// Format renders a human-readable unmanage preview.
func (p UnmanagePlan) Format() string {
	var b strings.Builder
	appendFormat(&b, "Unmanage preview: %s (records only; machine files stay untouched)\n", p.Unit)
	appendFormat(&b, "Scope: %s\n", p.Scope)
	appendFormat(&b, "Preserved receipts: %d\n", len(p.Receipts))
	if len(p.PointRefs) > 0 {
		names := make([]string, len(p.PointRefs))
		for i, pid := range p.PointRefs {
			names[i] = string(pid)
		}
		appendFormat(&b, "Preserved point references: %s\n", strings.Join(names, ", "))
	} else {
		b.WriteString("Preserved point references: none\n")
	}
	appendFormat(&b, "Tombstone match exceptions: %d\n", len(p.AcceptedExceptions))
	for _, exc := range p.AcceptedExceptions {
		appendFormat(&b, "  - [%s] %s (%s -> %s)\n", exc.Kind, exc.Target, exc.Before, exc.After)
	}
	appendFormat(&b, "Reason: %s\n", p.Reason)
	if p.RequiresApproval && p.Digest != "" {
		appendFormat(&b, "Root approval required (plan digest %s, approval phrase: %s)\n", p.Digest, ApprovalPhrase(p.Digest))
	} else if p.Digest != "" {
		appendFormat(&b, "Plan digest: %s\n", p.Digest)
	}
	return b.String()
}

// UnmanageResult reports the persisted tombstone produced by Unmanage.
type UnmanageResult struct {
	Tombstone UnitTombstone `json:"tombstone"`
}

// Format renders a human-readable summary of a completed unmanage.
func (r UnmanageResult) Format() string {
	tb := r.Tombstone
	var b strings.Builder
	appendFormat(&b, "Unmanaged %s (tombstone recorded; machine untouched)\n", tb.Unit)
	appendFormat(&b, "Preserved receipts: %d, point references: %d, match exceptions: %d\n",
		len(tb.Receipts), len(tb.PointRefs), len(tb.AcceptedExceptions))
	appendFormat(&b, "Reason: %s\n", tb.Reason)
	return b.String()
}

func (e *Engine) tombstonePath(unit contract.UnitID) string {
	return filepath.Join(e.opts.JournalDir, tombstonesDir, string(unit)+jsonExt)
}

func readTombstoneAt(path string) (*UnitTombstone, error) {
	var tb UnitTombstone
	found, err := readJSON(path, &tb)
	if err != nil || !found {
		return nil, err
	}
	if err := tb.validate(); err != nil {
		return nil, err
	}
	return &tb, nil
}

func (e *Engine) readTombstoneLocked(unit contract.UnitID) (*UnitTombstone, error) {
	return readTombstoneAt(e.tombstonePath(unit))
}

func (e *Engine) readTombstonesLocked() ([]UnitTombstone, error) {
	return readTombstonesFromDir(filepath.Join(e.opts.JournalDir, tombstonesDir))
}

func readTombstonesFromDir(dirPath string) ([]UnitTombstone, error) {
	dir, err := openDir(dirPath)
	if errors.Is(err, fs.ErrNotExist) {
		return []UnitTombstone{}, nil
	}
	if err != nil {
		return nil, err
	}
	names, err := listDir(dir)
	_ = dir.Close()
	if err != nil {
		return nil, err
	}
	out := make([]UnitTombstone, 0, len(names))
	for _, n := range names {
		if !strings.HasSuffix(n, jsonExt) || strings.Contains(n, tempMarker) {
			continue
		}
		tb, err := readTombstoneAt(filepath.Join(dirPath, n))
		if err != nil {
			return nil, err
		}
		if tb != nil {
			out = append(out, *tb)
		}
	}
	slices.SortFunc(out, func(a, b UnitTombstone) int {
		return cmp.Compare(a.Unit, b.Unit)
	})
	return out, nil
}

// ReadTombstonesDir reads all active tombstones from journalDir without
// mutating disk.
func ReadTombstonesDir(journalDir string) ([]UnitTombstone, error) {
	if journalDir == "" || !filepath.IsAbs(journalDir) {
		return nil, fmt.Errorf("%w: journal directory %q must be absolute", ErrInvalidOptions, journalDir)
	}
	resolved, err := canonicalPathOrAncestor(journalDir)
	if err != nil {
		return nil, err
	}
	return readTombstonesFromDir(filepath.Join(resolved, tombstonesDir))
}

// Tombstone returns the active tombstone for unitID, or (nil, nil) if none exists.
func (e *Engine) Tombstone(ctx context.Context, unitID contract.UnitID) (*UnitTombstone, error) {
	if !unitID.Valid() {
		return nil, fmt.Errorf("%w: invalid unit ID %q", ErrInvalidOptions, unitID)
	}
	l := &locks{e: e}
	var out *UnitTombstone
	err := l.withJournal(ctx, func() error {
		var rerr error
		out, rerr = e.readTombstoneLocked(unitID)
		return rerr
	})
	return out, err
}

// Tombstones returns all active tombstones persisted in this journal in sorted
// unit order.
func (e *Engine) Tombstones(ctx context.Context) ([]UnitTombstone, error) {
	l := &locks{e: e}
	var out []UnitTombstone
	err := l.withJournal(ctx, func() error {
		var rerr error
		out, rerr = e.readTombstonesLocked()
		return rerr
	})
	return out, err
}

// PlanUnmanageFromJournal previews unmanaging unitID directly from journalDir
// (and optional rootDir) without constructing a live Engine.
func PlanUnmanageFromJournal(journalDir, rootDir string, unitID contract.UnitID, o UnmanageOptions) (UnmanagePlan, error) {
	if journalDir == "" || !filepath.IsAbs(journalDir) {
		return UnmanagePlan{}, fmt.Errorf("%w: journal directory %q must be absolute", ErrInvalidOptions, journalDir)
	}
	if rootDir != "" && !filepath.IsAbs(rootDir) {
		return UnmanagePlan{}, fmt.Errorf("%w: root directory %q must be absolute", ErrInvalidOptions, rootDir)
	}
	resolvedJournal, err := canonicalPathOrAncestor(journalDir)
	if err != nil {
		return UnmanagePlan{}, err
	}
	resolvedRoot := ""
	if rootDir != "" {
		resolvedRoot, err = canonicalPathOrAncestor(rootDir)
		if err != nil {
			return UnmanagePlan{}, err
		}
	}
	ro := &Engine{opts: Options{JournalDir: resolvedJournal, Root: resolvedRoot, Now: time.Now}}
	plan, _, _, err := ro.planUnmanage(context.Background(), unitID, nil, o, false)
	return plan, err
}

// PlanUnmanage builds a read-only preview of unmanaging unitID without
// changing the journal or the machine.
func (e *Engine) PlanUnmanage(ctx context.Context, unitID contract.UnitID, resolve Resolver, o UnmanageOptions) (UnmanagePlan, error) {
	if err := validateUnmanageUnitID(unitID); err != nil {
		return UnmanagePlan{}, err
	}
	if err := validateExplicitUnmanageExceptions(unitID, o.Exceptions); err != nil {
		return UnmanagePlan{}, err
	}
	l := &locks{e: e}
	var plan UnmanagePlan
	err := l.withJournal(ctx, func() error {
		var perr error
		plan, _, _, perr = e.planUnmanage(ctx, unitID, resolve, o, false)
		return perr
	})
	return plan, err
}

// Unmanage removes unitID's active membership from this journal and records a
// durable tombstone keeping its receipt history, restore-point references and
// bound match-digest exceptions. It never modifies the machine (TSK-025 AC-1,
// EPC-005 AC-7, AC-8, AC-9).
func (e *Engine) Unmanage(ctx context.Context, unitID contract.UnitID, resolve Resolver, o UnmanageOptions) (UnmanageResult, error) {
	if err := validateUnmanageUnitID(unitID); err != nil {
		return UnmanageResult{}, err
	}
	if err := validateExplicitUnmanageExceptions(unitID, o.Exceptions); err != nil {
		return UnmanageResult{}, err
	}

	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return UnmanageResult{}, err
	}
	defer l.releaseHost()

	var rec *Record
	var plan UnmanagePlan
	var tb UnitTombstone
	var tombstoneExists bool
	if err := l.withJournal(ctx, func() error {
		if err := e.prepareJournal(); err != nil {
			return err
		}
		var rerr error
		if rec, rerr = e.readRecord(); rerr != nil || rec.unfinished() {
			return rerr
		}
		plan, tb, tombstoneExists, rerr = e.planUnmanage(ctx, unitID, resolve, o, true)
		return rerr
	}); err != nil {
		return UnmanageResult{}, err
	}
	if rec.unfinished() {
		return UnmanageResult{}, e.blockedBy(ctx, rec)
	}

	approval, err := e.admitRootOperation(plan.Unit, plan.Scope, plan.Digest, o.ApprovePlan)
	if err != nil {
		return UnmanageResult{}, err
	}

	bk := context.WithoutCancel(ctx)
	if err := l.withJournal(bk, func() error {
		if approval != nil {
			approvalID, rerr := newRunID()
			if rerr != nil {
				return rerr
			}
			if rerr := e.writeRootApproval(approvalID, approval); rerr != nil {
				return rerr
			}
		}
		if !tombstoneExists {
			if err := e.writeJSON(e.tombstonePath(unitID), tb); err != nil {
				return err
			}
		}
		idx, err := e.readUnitIndex()
		if err != nil {
			return err
		}
		idx.markUnmanaged(unitID)
		return e.writeUnitIndex(idx)
	}); err != nil {
		return UnmanageResult{}, err
	}

	return UnmanageResult{Tombstone: tb}, nil
}

func validateUnmanageUnitID(unitID contract.UnitID) error {
	if !unitID.Valid() {
		return fmt.Errorf("%w: invalid unit ID %q", ErrInvalidOptions, unitID)
	}
	if unitID == contract.UnitBaseline {
		return fmt.Errorf("%w: baseline cannot be unmanaged", ErrBaselineImmutable)
	}
	return nil
}

func validateExplicitUnmanageExceptions(unitID contract.UnitID, excs []AcceptedException) error {
	for _, exc := range excs {
		if err := exc.validate(); err != nil {
			return err
		}
		if exc.Origin != OriginUnmanageTombstone {
			return fmt.Errorf("%w: unmanage exception origin %q must be %q", ErrInvalidOptions, exc.Origin, OriginUnmanageTombstone)
		}
		if exc.Unit != "" && exc.Unit != unitID {
			return fmt.Errorf("%w: unmanage exception for %q does not match unit %q", ErrInvalidOptions, exc.Unit, unitID)
		}
	}
	return nil
}

func (e *Engine) checkUnmanagedApplyLocked(unit contract.UnitID) error {
	idx, err := e.readUnitIndex()
	if err != nil {
		return err
	}
	tb, err := e.readTombstoneLocked(unit)
	if err != nil {
		return err
	}
	if en := idx.find(unit); (en != nil && en.Unmanaged) || tb != nil {
		return fmt.Errorf("%w: %s (run `wskit adopt %s` first)", ErrUnitUnmanaged, unit, unit)
	}
	return nil
}

func unmanagePlanFromTombstone(tb UnitTombstone, engineScope contract.Scope) (UnmanagePlan, error) {
	plan := UnmanagePlan{
		Unit:               tb.Unit,
		Scope:              tb.Scope,
		Stage:              tb.Stage,
		Receipts:           slices.Clone(tb.Receipts),
		PointRefs:          slices.Clone(tb.PointRefs),
		OwnedPaths:         slices.Clone(tb.OwnedPaths),
		AcceptedExceptions: slices.Clone(tb.AcceptedExceptions),
		Reason:             tb.Reason,
		RequiresApproval:   tb.Scope == contract.ScopeRoot || engineScope == contract.ScopeRoot,
	}
	dig, err := unmanagePlanDigest(plan)
	if err != nil {
		return UnmanagePlan{}, err
	}
	plan.Digest = dig
	return plan, nil
}

func (e *Engine) planUnmanage(
	ctx context.Context,
	unitID contract.UnitID,
	resolve Resolver,
	o UnmanageOptions,
	stampTime bool,
) (UnmanagePlan, UnitTombstone, bool, error) {
	if err := validateUnmanageUnitID(unitID); err != nil {
		return UnmanagePlan{}, UnitTombstone{}, false, err
	}
	if err := validateExplicitUnmanageExceptions(unitID, o.Exceptions); err != nil {
		return UnmanagePlan{}, UnitTombstone{}, false, err
	}

	idx, err := e.readUnitIndex()
	if err != nil {
		return UnmanagePlan{}, UnitTombstone{}, false, err
	}
	en := idx.find(unitID)
	existing, terr := e.readTombstoneLocked(unitID)
	if terr != nil {
		return UnmanagePlan{}, UnitTombstone{}, false, terr
	}
	if existing != nil {
		// Idempotent crash recovery: if a prior Unmanage wrote the tombstone
		// file and crashed before marking unit-index.json Unmanaged, resume
		// and complete marking the index without rewriting the tombstone.
		if en != nil && !en.Unmanaged && slices.Equal(en.Receipts, existing.Receipts) {
			plan, perr := unmanagePlanFromTombstone(*existing, e.opts.Scope)
			if perr != nil {
				return UnmanagePlan{}, UnitTombstone{}, false, perr
			}
			return plan, *existing, true, nil
		}
		return UnmanagePlan{}, UnitTombstone{}, false, fmt.Errorf("%w: %s", ErrUnitAlreadyUnmanaged, unitID)
	}
	if en != nil && en.Unmanaged {
		return UnmanagePlan{}, UnitTombstone{}, false, fmt.Errorf("%w: %s", ErrUnitAlreadyUnmanaged, unitID)
	}
	if en == nil || !en.applied() {
		return UnmanagePlan{}, UnitTombstone{}, false, fmt.Errorf("%w: %s", ErrUnitNotManaged, unitID)
	}

	catalog := e.catalogGraph(o.PlatformOS)
	var desc *contract.Description
	if resolve != nil {
		u, _, rerr := resolve(ctx, unitID)
		if rerr != nil {
			return UnmanagePlan{}, UnitTombstone{}, false, fmt.Errorf("resolve %s for unmanage: %w", unitID, rerr)
		}
		d, derr := u.Describe(ctx)
		if derr != nil {
			return UnmanagePlan{}, UnitTombstone{}, false, fmt.Errorf("describe %s for unmanage: %w", unitID, derr)
		}
		if u.ID() != unitID || d.Unit != unitID {
			return UnmanagePlan{}, UnitTombstone{}, false, fmt.Errorf("%w: resolver returned %q for %q", ErrUnitMismatch, u.ID(), unitID)
		}
		desc = &d
	}

	scope := effectiveCatalogScope(unitID, catalog, e.opts.Scope)
	if desc != nil && desc.Scope.Valid() {
		scope = desc.Scope
	}
	stage := idx.effectiveStage(unitID, catalog)

	// Collect all restore points referencing unitID (preserved untouched).
	points, err := e.readPointsLocked()
	if err != nil {
		return UnmanagePlan{}, UnitTombstone{}, false, err
	}
	pointRefs := make([]PointID, 0)
	for _, pt := range points {
		if len(pt.receiptsOf(unitID)) > 0 {
			pointRefs = append(pointRefs, pt.ID)
		}
	}
	slices.Sort(pointRefs)

	// Gather all file paths and state targets owned by this unit from its
	// description, receipts, manifests and ledger entries.
	ownedPaths, ownedKeys, receiptTargets, err := e.collectUnitOwnedTargets(unitID, en.Receipts, desc)
	if err != nil {
		return UnmanagePlan{}, UnitTombstone{}, false, err
	}

	reason := strings.TrimSpace(o.Reason)
	if reason == "" {
		reason = fmt.Sprintf("unit %s unmanaged by operator", unitID)
	}
	now := e.nowUTC()

	exceptions, err := e.buildUnmanageExceptions(ctx, unitID, ownedPaths, ownedKeys, receiptTargets, reason, now, stampTime, o)
	if err != nil {
		return UnmanagePlan{}, UnitTombstone{}, false, err
	}

	deps := slices.Clone(en.DependsOn)
	if len(deps) == 0 && desc != nil {
		deps = uniqueUnitIDs(desc.DependsOn)
	}

	requiresApproval := scope == contract.ScopeRoot || e.opts.Scope == contract.ScopeRoot

	plan := UnmanagePlan{
		Unit:               unitID,
		Scope:              scope,
		Stage:              stage,
		Receipts:           slices.Clone(en.Receipts),
		PointRefs:          pointRefs,
		OwnedPaths:         ownedPaths,
		AcceptedExceptions: exceptions,
		Reason:             reason,
		RequiresApproval:   requiresApproval,
	}
	dig, err := unmanagePlanDigest(plan)
	if err != nil {
		return UnmanagePlan{}, UnitTombstone{}, false, err
	}
	plan.Digest = dig

	tbExceptions := make([]AcceptedException, len(exceptions))
	for i, exc := range exceptions {
		if exc.AcceptedAt.IsZero() {
			exc.AcceptedAt = now
		}
		tbExceptions[i] = exc
	}
	tb := UnitTombstone{
		Schema:             tombstoneSchema,
		Unit:               unitID,
		Scope:              scope,
		Stage:              stage,
		DependsOn:          deps,
		Receipts:           slices.Clone(en.Receipts),
		PointRefs:          pointRefs,
		OwnedPaths:         ownedPaths,
		OwnedStateKeys:     ownedKeys,
		AcceptedExceptions: tbExceptions,
		Reason:             reason,
		Operator:           o.Operator,
		UnmanagedAt:        now,
	}
	if err := tb.validate(); err != nil {
		return UnmanagePlan{}, UnitTombstone{}, false, err
	}
	return plan, tb, false, nil
}

func (e *Engine) nowUTC() time.Time {
	if e.opts.Now != nil {
		return e.opts.Now().UTC()
	}
	return time.Now().UTC()
}

func (e *Engine) collectUnitOwnedTargets(
	unitID contract.UnitID,
	receiptIDs []contract.RunID,
	desc *contract.Description,
) ([]string, []contract.StateKey, map[string]bool, error) {
	pathSet := make(map[string]bool)
	keySet := make(map[contract.StateKey]bool)
	targetSet := make(map[string]bool)

	if desc != nil {
		for _, p := range desc.OwnedPaths {
			if p != "" {
				pathSet[filepath.Clean(p)] = true
			}
		}
		for _, k := range desc.OwnedStateKeys {
			if k != "" {
				keySet[k] = true
				targetSet[string(k)] = true
			}
		}
	}

	for _, runID := range receiptIDs {
		rcpt, err := e.readReceipt(runID)
		if err != nil {
			return nil, nil, nil, err
		}
		if rcpt == nil {
			return nil, nil, nil, fmt.Errorf("%w: missing receipt %s for unit %s", ErrCorruptRecord, runID, unitID)
		}
		for _, ch := range rcpt.Changes {
			if ch.Target == "" || strings.Contains(ch.Target, xattrTargetMarker) {
				continue
			}
			if strings.HasPrefix(ch.Target, "/") {
				pathSet[filepath.Clean(ch.Target)] = true
			} else {
				targetSet[ch.Target] = true
			}
		}
		if m, merr := e.readManifest(runID); merr == nil && m != nil {
			for _, me := range m.Entries {
				if me.Path != "" {
					pathSet[filepath.Clean(me.Path)] = true
				}
			}
		}
	}

	if ledger, lerr := e.ReadLedger(); lerr == nil && ledger != nil {
		for _, le := range ledger.Entries {
			if le.Unit != unitID {
				continue
			}
			if le.Kind == ItemFile {
				pathSet[filepath.Clean(le.Target)] = true
			} else {
				targetSet[le.Target] = true
			}
		}
	}

	paths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	keys := make([]contract.StateKey, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	return paths, keys, targetSet, nil
}

func (e *Engine) buildUnmanageExceptions(
	ctx context.Context,
	unitID contract.UnitID,
	ownedPaths []string,
	ownedKeys []contract.StateKey,
	receiptTargets map[string]bool,
	reason string,
	now time.Time,
	stampTime bool,
	o UnmanageOptions,
) ([]AcceptedException, error) {
	basePath := o.BaselinePath
	if basePath == "" {
		basePath = filepath.Join(e.opts.JournalDir, BaselineRecordFile)
	} else {
		canon, err := canonicalPathOrAncestor(basePath)
		if err != nil {
			return nil, err
		}
		basePath = canon
	}

	var exceptions []AcceptedException
	addExc := func(exc AcceptedException) {
		if !stampTime {
			exc.AcceptedAt = time.Time{}
		}
		if !hasAcceptedException(exceptions, exc) {
			exceptions = append(exceptions, exc)
		}
	}

	baseRec, err := ReadBaselineRecord(basePath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read baseline for unmanage %s: %w", unitID, err)
	}

	if baseRec != nil {
		pathSet := make(map[string]bool, len(ownedPaths))
		for _, p := range ownedPaths {
			pathSet[p] = true
		}
		ledger, lerr := e.ReadLedger()
		if lerr != nil {
			return nil, lerr
		}
		ledgerTargets := make(map[string]bool)
		if ledger != nil {
			for _, le := range ledger.Entries {
				if le.Unit == unitID {
					ledgerTargets[ledgerKey(le.Kind, le.Target)] = true
				}
			}
		}

		if o.CollectState != nil {
			current, cerr := o.CollectState(ctx)
			if cerr != nil {
				return nil, fmt.Errorf("collect state for unmanage %s: %w", unitID, cerr)
			}
			rep, merr := CompareMatchDigest(baseRec.State, current, MatchOptions{
				OS:            o.PlatformOS,
				BaselineLabel: baseRec.Label,
				Ledger:        ledger,
			})
			if merr != nil {
				return nil, fmt.Errorf("diff state against baseline for unmanage %s: %w", unitID, merr)
			}
			for _, d := range rep.Unexplained {
				if !differenceOwnedByUnit(d, pathSet, ownedKeys, receiptTargets, ledgerTargets) {
					continue
				}
				addExc(AcceptedException{
					Kind:       d.Kind,
					Target:     d.Target,
					Before:     d.Before,
					After:      d.After,
					Origin:     OriginUnmanageTombstone,
					Reason:     reason,
					AcceptedBy: o.Operator,
					AcceptedAt: now,
					Unit:       unitID,
				})
			}
		} else {
			// Without CollectState, derive bound file exceptions read-only
			// directly from baseline.json and disk.
			baseFiles := make(map[string]contract.FileEntry, len(baseRec.State.Files))
			for _, f := range baseRec.State.Files {
				if f.Kind != contract.StateFileAbsent {
					baseFiles[f.Path] = f
				}
			}
			for _, p := range ownedPaths {
				b, inB := baseFiles[p]
				c, inC, serr := e.statFileEntryForMatch(p)
				if serr != nil {
					return nil, fmt.Errorf("inspect %q for unmanage %s: %w", p, unitID, serr)
				}
				if inB && inC && sameFileContentAndMeta(b, c) {
					continue
				}
				if !inB && !inC {
					continue
				}
				bSum, cSum := stateAbsentLabel, stateAbsentLabel
				if inB {
					bSum = formatFileSummary(b)
				}
				if inC {
					cSum = formatFileSummary(c)
				}
				addExc(AcceptedException{
					Kind:       ItemFile,
					Target:     p,
					Before:     bSum,
					After:      cSum,
					Origin:     OriginUnmanageTombstone,
					Reason:     reason,
					AcceptedBy: o.Operator,
					AcceptedAt: now,
					Unit:       unitID,
				})
			}
		}
	}

	for _, exc := range o.Exceptions {
		if exc.Unit == "" {
			exc.Unit = unitID
		}
		if stampTime && exc.AcceptedAt.IsZero() {
			exc.AcceptedAt = now
		}
		addExc(exc)
	}

	if exceptions == nil {
		exceptions = []AcceptedException{}
	}
	slices.SortFunc(exceptions, func(a, b AcceptedException) int {
		if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Target, b.Target); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Before, b.Before); c != 0 {
			return c
		}
		return cmp.Compare(a.After, b.After)
	})
	return exceptions, nil
}

func differenceOwnedByUnit(
	d Difference,
	ownedPaths map[string]bool,
	ownedKeys []contract.StateKey,
	receiptTargets map[string]bool,
	ledgerTargets map[string]bool,
) bool {
	if ledgerTargets[ledgerKey(d.Kind, d.Target)] {
		return true
	}
	if d.Kind == ItemFile {
		return ownedPaths[filepath.Clean(d.Target)]
	}
	if receiptTargets[d.Target] {
		return true
	}
	for _, k := range ownedKeys {
		ks := string(k)
		if ks == d.Target {
			return true
		}
		switch d.Kind {
		case ItemFirewall:
			if strings.HasPrefix(ks, "ufw.") || strings.HasPrefix(ks, "firewall.") || strings.HasPrefix(ks, "app-firewall.") {
				return true
			}
		case ItemSSH:
			if strings.HasPrefix(ks, "ssh.") {
				return true
			}
		case ItemService:
			if strings.HasPrefix(ks, "systemd.") || strings.HasPrefix(ks, "launchd.") || strings.HasPrefix(ks, "service.") {
				return true
			}
		case ItemPackage:
			if strings.HasPrefix(ks, "packages.") {
				return true
			}
		case ItemAccount, ItemGroup:
			if strings.HasPrefix(ks, "accounts.") {
				return true
			}
		}
	}
	return false
}

func (e *Engine) statFileEntryForMatch(path string) (contract.FileEntry, bool, error) {
	p, err := e.openParent(e.real(path))
	if errors.Is(err, fs.ErrNotExist) {
		return contract.FileEntry{}, false, nil
	}
	if err != nil {
		return contract.FileEntry{}, false, err
	}
	defer p.close()
	st, err := p.lstat()
	if errors.Is(err, fs.ErrNotExist) {
		return contract.FileEntry{}, false, nil
	}
	if err != nil {
		return contract.FileEntry{}, false, err
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		f, fst, err := p.openChecked(st)
		if err != nil {
			return contract.FileEntry{}, false, err
		}
		data, rerr := readAllChecked(f)
		_ = f.Close()
		if rerr != nil {
			return contract.FileEntry{}, false, rerr
		}
		return contract.FileEntry{
			Path:   path,
			Kind:   contract.StateFileRegular,
			Mode:   unixMode(fst),
			UID:    int(fst.Uid),
			GID:    int(fst.Gid),
			Digest: digest(data),
		}, true, nil
	case unix.S_IFLNK:
		target, err := os.Readlink(p.path())
		if err != nil {
			return contract.FileEntry{}, false, fmt.Errorf("readlink %q: %w", path, err)
		}
		return contract.FileEntry{
			Path: path,
			Kind: contract.StateFileSymlink,
			Link: target,
		}, true, nil
	default:
		return contract.FileEntry{}, false, nil
	}
}

func hasAcceptedException(list []AcceptedException, want AcceptedException) bool {
	for _, exc := range list {
		if exc.Kind == want.Kind && exc.Target == want.Target && exc.Before == want.Before && exc.After == want.After && exc.Origin == want.Origin {
			return true
		}
	}
	return false
}

func unmanagePlanDigest(p UnmanagePlan) (contract.Digest, error) {
	excs := make([]AcceptedException, len(p.AcceptedExceptions))
	for i, exc := range p.AcceptedExceptions {
		exc.AcceptedAt = time.Time{}
		excs[i] = exc
	}
	receipts := p.Receipts
	if receipts == nil {
		receipts = []contract.RunID{}
	}
	pointRefs := p.PointRefs
	if pointRefs == nil {
		pointRefs = []PointID{}
	}
	ownedPaths := p.OwnedPaths
	if ownedPaths == nil {
		ownedPaths = []string{}
	}
	raw, err := json.Marshal(struct {
		Unit               contract.UnitID     `json:"unit"`
		Scope              contract.Scope      `json:"scope"`
		Stage              contract.Stage      `json:"stage,omitempty"`
		Receipts           []contract.RunID    `json:"receipts"`
		PointRefs          []PointID           `json:"point_refs"`
		OwnedPaths         []string            `json:"owned_paths"`
		AcceptedExceptions []AcceptedException `json:"accepted_exceptions"`
		Reason             string              `json:"reason"`
		RequiresApproval   bool                `json:"requires_approval"`
	}{
		Unit:               p.Unit,
		Scope:              p.Scope,
		Stage:              p.Stage,
		Receipts:           receipts,
		PointRefs:          pointRefs,
		OwnedPaths:         ownedPaths,
		AcceptedExceptions: excs,
		Reason:             p.Reason,
		RequiresApproval:   p.RequiresApproval,
	})
	if err != nil {
		return "", fmt.Errorf("marshal unmanage plan for digest: %w", err)
	}
	canon, err := jcs.Transform(raw)
	if err != nil {
		return "", fmt.Errorf("canonicalise unmanage plan JSON: %w", err)
	}
	sum := sha256.Sum256(canon)
	return contract.Digest(hex.EncodeToString(sum[:])), nil
}

// admitRootOperation enforces rootAdmissionError and ApprovePlan for single-
// unit root journal operations (such as root unmanage).
func (e *Engine) admitRootOperation(
	unit contract.UnitID,
	scope contract.Scope,
	planDigest contract.Digest,
	phrase string,
) (*rootApproval, error) {
	admErr := e.rootAdmissionError(scope)
	if admErr == nil && scope != contract.ScopeRoot {
		return nil, nil
	}
	if errors.Is(admErr, errRootUserScope) {
		return nil, admErr
	}
	if e.opts.Scope != contract.ScopeRoot {
		if admErr != nil {
			return nil, admErr
		}
		return nil, ErrRootApprovalRequired
	}
	if scope != contract.ScopeRoot {
		return nil, fmt.Errorf("%w: %s needs a root unit and root journal", ErrInvalidOptions, unit)
	}
	if !e.opts.isRoot() {
		return nil, e.recordBlockedRootStep(unit, planDigest, reasonRootPrivilegesRequired)
	}
	short := ApprovalPhrase(planDigest)
	if !validDigest(planDigest) || short == "" ||
		subtle.ConstantTimeCompare([]byte(short), []byte(phrase)) != 1 {
		return nil, e.BlockRootStep(unit, planDigest, false)
	}
	uidText, _ := e.opts.LookupEnv("SUDO_UID")
	uid, err := strconv.ParseUint(uidText, 10, 32)
	if err != nil {
		uid = uint64(os.Getuid()) //nolint:gosec // OS user IDs are non-negative uint32 values.
	}
	return &rootApproval{
		PlanDigest: planDigest,
		AccountUID: uint32(uid),
		Time:       e.nowUTC(),
	}, nil
}
