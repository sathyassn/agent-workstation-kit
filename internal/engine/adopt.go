package engine

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/gowebpki/jcs"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	adoptDraftSchema      = "wskit.adopt-draft/1"
	kitLockFilename       = "kit.lock"
	draftReasonFleet      = "fleet configuration requires draft-and-stop review via fleet PR"
	draftReasonRoot       = "root-scope unit requires draft-and-stop approval"
	draftReasonRootFleet  = "root-scope unit in fleet configuration requires draft-and-stop review via fleet PR"
	fleetNextStepTemplate = "review and commit the drafted configuration change in the fleet repository before applying"
	rootNextStepTemplate  = "review the drafted change and re-run with sudo staged wskit adopt %s --apply --approve-plan %s"
)

// AdoptDraft records a proposed adopt configuration and ownership change that
// stopped before mutating the live config, unit index or machine (ADR 0005
// section 2e, TSK-025 AC-3).
type AdoptDraft struct {
	Schema           string           `json:"schema"`
	ID               contract.RunID   `json:"id"`
	Unit             contract.UnitID  `json:"unit"`
	Scope            contract.Scope   `json:"scope"`
	Stage            contract.Stage   `json:"stage,omitempty"`
	FleetConfig      bool             `json:"fleet_config"`
	ConfigPath       string           `json:"config_path,omitempty"`
	DraftReason      string           `json:"draft_reason"`
	PlanDigest       contract.Digest  `json:"plan_digest"`
	ApprovalPhrase   string           `json:"approval_phrase"`
	WasTombstoned    bool             `json:"was_tombstoned"`
	PreservedHistory []contract.RunID `json:"preserved_history,omitempty"`
	OwnedPaths       []string         `json:"owned_paths,omitempty"`
	ConfigValues     map[string]any   `json:"config_values,omitempty"`
	DraftTOML        string           `json:"draft_toml,omitempty"`
	NextStep         string           `json:"next_step"`
	CreatedAt        time.Time        `json:"created_at"`
}

func (d AdoptDraft) validate() error {
	if d.Schema != adoptDraftSchema {
		return fmt.Errorf("%w: unsupported adopt draft schema %q", ErrCorruptRecord, d.Schema)
	}
	if err := platform.ValidateRunID(d.ID); err != nil {
		return fmt.Errorf("%w: adopt draft id: %w", ErrCorruptRecord, err)
	}
	if !d.Unit.Valid() {
		return fmt.Errorf("%w: adopt draft invalid unit %q", ErrCorruptRecord, d.Unit)
	}
	if !d.Scope.Valid() {
		return fmt.Errorf("%w: adopt draft %s invalid scope %q", ErrCorruptRecord, d.Unit, d.Scope)
	}
	if !validDigest(d.PlanDigest) {
		return fmt.Errorf("%w: adopt draft %s invalid digest %q", ErrCorruptRecord, d.Unit, d.PlanDigest)
	}
	if strings.TrimSpace(d.DraftReason) == "" || d.CreatedAt.IsZero() {
		return fmt.Errorf("%w: adopt draft %s missing reason or timestamp", ErrCorruptRecord, d.Unit)
	}
	return nil
}

// AdoptOptions configures PlanAdopt and Adopt.
type AdoptOptions struct {
	// ConfigPath is the configuration file associated with this adopt (local
	// config or fleet profile). Fleet configs are detected automatically when
	// ConfigPath lives inside a fleet checkout (kit.lock in parent/grandparent
	// or under /opt/agent-workstation-fleet) as well as when FleetConfig is true.
	ConfigPath string
	// FleetConfig marks the configuration as fleet-managed, forcing the
	// draft-and-stop path even for user-scope units (TSK-025 AC-3).
	FleetConfig bool
	// ConfigValues holds the unit's current state to write into the config.
	ConfigValues map[string]any
	// DraftTOML optionally provides pre-rendered TOML content for the config
	// update (used for both local apply and draft-and-stop records).
	DraftTOML string
	// ApplyConfig optionally performs the validated local config write when
	// Adopt applies (never called during preview or draft-and-stop).
	ApplyConfig func(ctx context.Context) error
	// PlatformOS selects linux or macos metadata lookup (empty uses runtime.GOOS).
	PlatformOS string
	// ApprovePlan is the 12-character approval phrase for completing a staged
	// kit-only (non-fleet) root adopt draft. Fleet configs always draft and stop.
	ApprovePlan string
}

// AdoptPlan is the read-only preview produced by PlanAdopt.
type AdoptPlan struct {
	Unit             contract.UnitID  `json:"unit"`
	Scope            contract.Scope   `json:"scope"`
	Stage            contract.Stage   `json:"stage,omitempty"`
	FleetConfig      bool             `json:"fleet_config"`
	DraftOnly        bool             `json:"draft_only"`
	DraftReason      string           `json:"draft_reason,omitempty"`
	ConfigPath       string           `json:"config_path,omitempty"`
	WasTombstoned    bool             `json:"was_tombstoned"`
	PreservedHistory []contract.RunID `json:"preserved_history,omitempty"`
	OwnedPaths       []string         `json:"owned_paths,omitempty"`
	ConfigValues     map[string]any   `json:"config_values,omitempty"`
	DraftTOML        string           `json:"draft_toml,omitempty"`
	Digest           contract.Digest  `json:"digest"`
	ApprovalPhrase   string           `json:"approval_phrase,omitempty"`
}

// Format renders a human-readable adopt preview.
func (p AdoptPlan) Format() string {
	var b strings.Builder
	appendFormat(&b, "Adopt preview: %s (records and config only; machine files stay untouched)\n", p.Unit)
	appendFormat(&b, "Scope: %s\n", p.Scope)
	if p.WasTombstoned {
		appendFormat(&b, "Transfers ownership back from tombstone (preserved receipts: %d)\n", len(p.PreservedHistory))
	} else if len(p.PreservedHistory) > 0 {
		appendFormat(&b, "Updates active membership with new adopt receipt (prior receipts: %d)\n", len(p.PreservedHistory))
	} else {
		b.WriteString("Transfers existing machine state into active management\n")
	}
	if p.ConfigPath != "" {
		appendFormat(&b, "Config path: %s\n", p.ConfigPath)
	}
	if p.DraftOnly {
		appendFormat(&b, "Mode: draft-and-stop (%s)\n", p.DraftReason)
	} else {
		b.WriteString("Mode: local apply\n")
	}
	if p.Digest != "" {
		appendFormat(&b, "Plan digest: %s", p.Digest)
		if p.ApprovalPhrase != "" {
			appendFormat(&b, " (approval phrase: %s)", p.ApprovalPhrase)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// AdoptResult reports the outcome of Adopt (either applied locally or drafted
// and stopped for operator/fleet approval).
type AdoptResult struct {
	Unit             contract.UnitID  `json:"unit"`
	Scope            contract.Scope   `json:"scope"`
	Applied          bool             `json:"applied"`
	Drafted          bool             `json:"drafted"`
	RunID            contract.RunID   `json:"run_id,omitempty"`
	WasTombstoned    bool             `json:"was_tombstoned"`
	PreservedHistory []contract.RunID `json:"preserved_history,omitempty"`
	ConfigUpdated    bool             `json:"config_updated"`
	ConfigPath       string           `json:"config_path,omitempty"`
	Draft            *AdoptDraft      `json:"draft,omitempty"`
	DraftPath        string           `json:"draft_path,omitempty"`
}

// Format renders a human-readable summary of AdoptResult.
func (r AdoptResult) Format() string {
	var b strings.Builder
	if r.Drafted && r.Draft != nil {
		appendFormat(&b, "Drafted adopt for %s and stopped (%s)\n", r.Unit, r.Draft.DraftReason)
		appendFormat(&b, "Draft ID: %s\n", r.Draft.ID)
		if r.DraftPath != "" {
			appendFormat(&b, "Draft file: %s\n", r.DraftPath)
		}
		appendFormat(&b, "Next step: %s\n", r.Draft.NextStep)
		return b.String()
	}
	appendFormat(&b, "Adopted %s (records updated; machine untouched)\n", r.Unit)
	if r.RunID != "" {
		appendFormat(&b, "Receipt run ID: %s\n", r.RunID)
	}
	if r.WasTombstoned {
		appendFormat(&b, "Tombstone cleared (preserved history: %d receipt(s))\n", len(r.PreservedHistory))
	}
	if r.ConfigUpdated && r.ConfigPath != "" {
		appendFormat(&b, "Updated config: %s\n", r.ConfigPath)
	}
	return b.String()
}

// IsFleetConfigPath reports whether path points into a fleet configuration
// checkout (under /opt/agent-workstation-fleet or with a kit.lock in its
// directory or parent directory). Symlinked paths such as macOS temp folders
// are canonicalised before inspection.
func IsFleetConfigPath(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	canon, err := canonicalPathOrAncestor(abs)
	if err != nil {
		canon = filepath.Clean(abs)
	}
	if canon == stagedFleetPrefix || strings.HasPrefix(canon, stagedFleetPrefix+"/") {
		return true
	}
	dir := filepath.Dir(canon)
	for range 2 {
		if dir == "" || dir == "/" || dir == "." {
			break
		}
		if _, err := os.Lstat(filepath.Join(dir, kitLockFilename)); err == nil {
			return true
		}
		parentDir := filepath.Dir(dir)
		if parentDir == dir {
			break
		}
		dir = parentDir
	}
	return false
}

func (e *Engine) draftPath(id contract.RunID) string {
	return filepath.Join(e.opts.JournalDir, draftsDir, string(id)+jsonExt)
}

func readAdoptDraftAt(path string) (*AdoptDraft, error) {
	var d AdoptDraft
	found, err := readJSON(path, &d)
	if err != nil || !found {
		return nil, err
	}
	if err := d.validate(); err != nil {
		return nil, err
	}
	return &d, nil
}

func readAdoptDraftsFromDir(dirPath string) ([]AdoptDraft, error) {
	dir, err := openDir(dirPath)
	if errors.Is(err, fs.ErrNotExist) {
		return []AdoptDraft{}, nil
	}
	if err != nil {
		return nil, err
	}
	names, err := listDir(dir)
	_ = dir.Close()
	if err != nil {
		return nil, err
	}
	out := make([]AdoptDraft, 0, len(names))
	for _, n := range names {
		if !strings.HasSuffix(n, jsonExt) || strings.Contains(n, tempMarker) {
			continue
		}
		d, err := readAdoptDraftAt(filepath.Join(dirPath, n))
		if err != nil {
			return nil, err
		}
		if d != nil {
			out = append(out, *d)
		}
	}
	slices.SortFunc(out, func(a, b AdoptDraft) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out, nil
}

// ReadAdoptDraftsDir reads all persisted adopt drafts from journalDir without
// mutating disk.
func ReadAdoptDraftsDir(journalDir string) ([]AdoptDraft, error) {
	if journalDir == "" || !filepath.IsAbs(journalDir) {
		return nil, fmt.Errorf("%w: journal directory %q must be absolute", ErrInvalidOptions, journalDir)
	}
	resolved, err := canonicalPathOrAncestor(journalDir)
	if err != nil {
		return nil, err
	}
	return readAdoptDraftsFromDir(filepath.Join(resolved, draftsDir))
}

// AdoptDrafts returns all adopt drafts currently stored in this journal.
func (e *Engine) AdoptDrafts(ctx context.Context) ([]AdoptDraft, error) {
	l := &locks{e: e}
	var out []AdoptDraft
	err := l.withJournal(ctx, func() error {
		var rerr error
		out, rerr = readAdoptDraftsFromDir(filepath.Join(e.opts.JournalDir, draftsDir))
		return rerr
	})
	return out, err
}

// PlanAdopt builds a read-only preview of adopting unitID without modifying
// config files, journal records or the machine.
func (e *Engine) PlanAdopt(ctx context.Context, unitID contract.UnitID, resolve Resolver, o AdoptOptions) (AdoptPlan, error) {
	if err := validateAdoptUnitID(unitID); err != nil {
		return AdoptPlan{}, err
	}
	l := &locks{e: e}
	var plan AdoptPlan
	err := l.withJournal(ctx, func() error {
		var perr error
		plan, _, _, perr = e.planAdoptLocked(ctx, unitID, resolve, o)
		return perr
	})
	return plan, err
}

// Adopt transfers ownership of unitID into active management without changing
// the machine (TSK-025 AC-1, AC-2, AC-3).
//
// For a root-scope unit or a fleet configuration, Adopt writes a durable draft
// record and stops with ErrAdoptDrafted (exit 3) without altering the live
// config, unit index, tombstones or machine. A kit-only (non-fleet) root adopt
// draft may later be completed by re-running as root on the root journal with
// the matching ApprovePlan phrase.
func (e *Engine) Adopt(ctx context.Context, unitID contract.UnitID, resolve Resolver, o AdoptOptions) (AdoptResult, error) {
	if err := validateAdoptUnitID(unitID); err != nil {
		return AdoptResult{}, err
	}
	if resolve == nil {
		return AdoptResult{}, fmt.Errorf("%w: resolver is required for adopt", ErrInvalidOptions)
	}

	l := &locks{e: e}
	if err := l.takeHost(ctx); err != nil {
		return AdoptResult{}, err
	}
	defer l.releaseHost()

	var rec *Record
	var plan AdoptPlan
	var desc contract.Description
	var completedRunID contract.RunID
	if err := l.withJournal(ctx, func() error {
		if err := e.prepareJournal(); err != nil {
			return err
		}
		var rerr error
		if rec, rerr = e.readRecord(); rerr != nil || rec.unfinished() {
			return rerr
		}
		plan, desc, completedRunID, rerr = e.planAdoptLocked(ctx, unitID, resolve, o)
		return rerr
	}); err != nil {
		return AdoptResult{}, err
	}
	if rec.unfinished() {
		return AdoptResult{}, e.blockedBy(ctx, rec)
	}

	// Enforce root admission for non-root units (refuses root running
	// user-scope units both with empty Root via errRootUserScope and on a
	// root-scope engine with Root set via ErrInvalidOptions).
	if plan.Scope != contract.ScopeRoot {
		if _, err := e.admitRootOperation(plan.Unit, plan.Scope, plan.Digest, o.ApprovePlan); err != nil {
			return AdoptResult{}, err
		}
	}

	// Fleet configs ALWAYS draft and stop (ADR 0005 section 2e, TSK-025 AC-3).
	if plan.FleetConfig {
		return e.writeAdoptDraftAndStop(ctx, l, plan)
	}

	// Root units use draft-and-stop unless completing an already-staged
	// kit-only draft with a valid root approval phrase.
	var approval *rootApproval
	var consumedDraftID contract.RunID
	if plan.Scope == contract.ScopeRoot {
		if strings.TrimSpace(o.ApprovePlan) == "" {
			return e.writeAdoptDraftAndStop(ctx, l, plan)
		}
		var err error
		consumedDraftID, approval, err = e.admitApprovedRootAdopt(ctx, l, plan, o.ApprovePlan)
		if err != nil {
			return AdoptResult{}, err
		}
	}

	if err := e.CheckBaselineGate(unitID, desc.Scope); err != nil {
		return AdoptResult{}, err
	}

	// Idempotent crash recovery: if a prior Adopt already wrote its verified
	// receipt and cleared Unmanaged in unit-index.json before crashing prior
	// to deleting the leftover tombstone (and root draft), finish the cleanup
	// without duplicating receipts or re-running config writes.
	bk := context.WithoutCancel(ctx)
	if completedRunID != "" {
		if err := l.withJournal(bk, func() error {
			if err := e.removeJournalFile(filepath.Join(e.opts.JournalDir, tombstonesDir), string(unitID)+jsonExt); err != nil {
				return err
			}
			if consumedDraftID != "" {
				if err := e.removeJournalFile(filepath.Join(e.opts.JournalDir, draftsDir), string(consumedDraftID)+jsonExt); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return AdoptResult{}, err
		}
		return AdoptResult{
			Unit:             unitID,
			Scope:            plan.Scope,
			Applied:          true,
			Drafted:          false,
			RunID:            completedRunID,
			WasTombstoned:    true,
			PreservedHistory: plan.PreservedHistory,
			ConfigUpdated:    false,
			ConfigPath:       plan.ConfigPath,
		}, nil
	}

	// Snapshot the current live state into the journal backup folder (read-only
	// on the machine) and write a verified adopt receipt whose target digests
	// match disk, so a later revert to baseline undoes cleanly with no drift.
	runID, err := newRunID()
	if err != nil {
		return AdoptResult{}, err
	}
	m, err := e.backup(bk, runID, desc)
	if err != nil {
		return AdoptResult{}, err
	}
	changes, err := e.buildAdoptReceiptChanges(desc, m)
	if err != nil {
		return AdoptResult{}, err
	}
	rcpt := contract.Receipt{
		RunID:      runID,
		Unit:       desc.Unit,
		PlanDigest: plan.Digest,
		Changes:    changes,
		Time:       e.nowUTC(),
		Outcome:    contract.OutcomeVerified,
	}

	configUpdated, err := e.applyAdoptedLocalConfig(ctx, plan, o)
	if err != nil {
		return AdoptResult{}, err
	}

	if err := e.writeReceipt(rcpt); err != nil {
		return AdoptResult{}, err
	}

	if err := l.withJournal(bk, func() error {
		if approval != nil {
			if err := e.writeRootApproval(runID, approval); err != nil {
				return err
			}
		}
		idx, err := e.readUnitIndex()
		if err != nil {
			return err
		}
		catalog := e.catalogGraph(o.PlatformOS)
		stage := idx.effectiveStage(desc.Unit, catalog)
		if e.opts.UnitStage != nil {
			if s := e.opts.UnitStage(desc.Unit); s != "" {
				stage = s
			}
		}
		idx.addAdoptedReceipt(desc.Unit, stage, desc.DependsOn, runID)
		if err := e.writeUnitIndex(idx); err != nil {
			return err
		}
		if plan.WasTombstoned {
			if err := e.removeJournalFile(filepath.Join(e.opts.JournalDir, tombstonesDir), string(unitID)+jsonExt); err != nil {
				return err
			}
		}
		if consumedDraftID != "" {
			if err := e.removeJournalFile(filepath.Join(e.opts.JournalDir, draftsDir), string(consumedDraftID)+jsonExt); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return AdoptResult{}, err
	}

	return AdoptResult{
		Unit:             unitID,
		Scope:            plan.Scope,
		Applied:          true,
		Drafted:          false,
		RunID:            runID,
		WasTombstoned:    plan.WasTombstoned,
		PreservedHistory: plan.PreservedHistory,
		ConfigUpdated:    configUpdated,
		ConfigPath:       plan.ConfigPath,
	}, nil
}

func validateAdoptUnitID(unitID contract.UnitID) error {
	if !unitID.Valid() {
		return fmt.Errorf("%w: invalid unit ID %q", ErrInvalidOptions, unitID)
	}
	if unitID == contract.UnitBaseline {
		return fmt.Errorf("%w: baseline cannot be adopted", ErrBaselineImmutable)
	}
	return nil
}

func (e *Engine) planAdoptLocked(
	ctx context.Context,
	unitID contract.UnitID,
	resolve Resolver,
	o AdoptOptions,
) (AdoptPlan, contract.Description, contract.RunID, error) {
	catalog := e.catalogGraph(o.PlatformOS)
	var desc contract.Description
	if resolve != nil {
		u, _, rerr := resolve(ctx, unitID)
		if rerr != nil {
			return AdoptPlan{}, contract.Description{}, "", fmt.Errorf("resolve %s for adopt: %w", unitID, rerr)
		}
		d, derr := u.Describe(ctx)
		if derr != nil {
			return AdoptPlan{}, contract.Description{}, "", fmt.Errorf("describe %s for adopt: %w", unitID, derr)
		}
		if u.ID() != unitID || d.Unit != unitID {
			return AdoptPlan{}, contract.Description{}, "", fmt.Errorf("%w: resolver returned %q for %q", ErrUnitMismatch, u.ID(), unitID)
		}
		desc = d
	} else {
		desc = contract.Description{
			Unit:  unitID,
			Scope: effectiveCatalogScope(unitID, catalog, e.opts.Scope),
		}
	}

	scope := desc.Scope
	if !scope.Valid() {
		scope = effectiveCatalogScope(unitID, catalog, e.opts.Scope)
		desc.Scope = scope
	}

	idx, err := e.readUnitIndex()
	if err != nil {
		return AdoptPlan{}, contract.Description{}, "", err
	}
	stage := idx.effectiveStage(unitID, catalog)
	if e.opts.UnitStage != nil {
		if s := e.opts.UnitStage(unitID); s != "" {
			stage = s
		}
	}

	tb, err := e.readTombstoneLocked(unitID)
	if err != nil {
		return AdoptPlan{}, contract.Description{}, "", err
	}
	var history []contract.RunID
	wasTombstoned := false
	en := idx.find(unitID)
	if en != nil {
		history = slices.Clone(en.Receipts)
		wasTombstoned = en.Unmanaged
	}
	if tb != nil {
		wasTombstoned = true
		if len(history) == 0 {
			history = slices.Clone(tb.Receipts)
		}
	}

	cfgPath := strings.TrimSpace(o.ConfigPath)
	if cfgPath != "" {
		abs, aerr := filepath.Abs(cfgPath)
		if aerr != nil {
			return AdoptPlan{}, contract.Description{}, "", fmt.Errorf("resolve config path %q: %w", cfgPath, aerr)
		}
		if canon, cerr := canonicalPathOrAncestor(abs); cerr == nil {
			cfgPath = canon
		} else {
			cfgPath = filepath.Clean(abs)
		}
	}
	fleetCfg := o.FleetConfig || IsFleetConfigPath(cfgPath)

	draftOnly := false
	draftReason := ""
	switch {
	case scope == contract.ScopeRoot && fleetCfg:
		draftOnly = true
		draftReason = draftReasonRootFleet
	case fleetCfg:
		draftOnly = true
		draftReason = draftReasonFleet
	case scope == contract.ScopeRoot:
		draftOnly = true
		draftReason = draftReasonRoot
	}

	draftTOML := o.DraftTOML
	if draftTOML == "" && len(o.ConfigValues) > 0 {
		rendered, rerr := renderAdoptTOML(unitID, cfgPath, o.ConfigValues)
		if rerr != nil {
			return AdoptPlan{}, contract.Description{}, "", rerr
		}
		draftTOML = rendered
	}

	ownedPaths := slices.Clone(desc.OwnedPaths)
	slices.Sort(ownedPaths)
	ownedPaths = slices.Compact(ownedPaths)

	plan := AdoptPlan{
		Unit:             unitID,
		Scope:            scope,
		Stage:            stage,
		FleetConfig:      fleetCfg,
		DraftOnly:        draftOnly,
		DraftReason:      draftReason,
		ConfigPath:       cfgPath,
		WasTombstoned:    wasTombstoned,
		PreservedHistory: history,
		OwnedPaths:       ownedPaths,
		ConfigValues:     maps.Clone(o.ConfigValues),
		DraftTOML:        draftTOML,
	}

	// Detect an interrupted Adopt that already cleared Unmanaged and appended
	// its verified receipt to unit-index.json before crashing prior to
	// removing the leftover tombstone file.
	if tb != nil && en != nil && !en.Unmanaged && len(en.Receipts) > 0 {
		lastRun := en.Receipts[len(en.Receipts)-1]
		if !slices.Contains(tb.Receipts, lastRun) {
			rcpt, rerr := e.readReceipt(lastRun)
			if rerr != nil {
				return AdoptPlan{}, contract.Description{}, "", rerr
			}
			if rcpt != nil && rcpt.Unit == unitID && rcpt.Outcome == contract.OutcomeVerified {
				resumed := plan
				resumed.WasTombstoned = true
				resumed.PreservedHistory = slices.Clone(en.Receipts[:len(en.Receipts)-1])
				if rdig, derr := adoptPlanDigest(resumed); derr == nil && rdig == rcpt.PlanDigest {
					resumed.Digest = rdig
					resumed.ApprovalPhrase = ApprovalPhrase(rdig)
					return resumed, desc, lastRun, nil
				}
			}
		}
	}

	dig, err := adoptPlanDigest(plan)
	if err != nil {
		return AdoptPlan{}, contract.Description{}, "", err
	}
	plan.Digest = dig
	plan.ApprovalPhrase = ApprovalPhrase(dig)
	return plan, desc, "", nil
}

func (e *Engine) writeAdoptDraftAndStop(ctx context.Context, l *locks, plan AdoptPlan) (AdoptResult, error) {
	draftID, err := newRunID()
	if err != nil {
		return AdoptResult{}, err
	}
	nextStep := fleetNextStepTemplate
	if !plan.FleetConfig && plan.Scope == contract.ScopeRoot {
		nextStep = fmt.Sprintf(rootNextStepTemplate, plan.Unit, plan.ApprovalPhrase)
	}
	draft := AdoptDraft{
		Schema:           adoptDraftSchema,
		ID:               draftID,
		Unit:             plan.Unit,
		Scope:            plan.Scope,
		Stage:            plan.Stage,
		FleetConfig:      plan.FleetConfig,
		ConfigPath:       plan.ConfigPath,
		DraftReason:      plan.DraftReason,
		PlanDigest:       plan.Digest,
		ApprovalPhrase:   plan.ApprovalPhrase,
		WasTombstoned:    plan.WasTombstoned,
		PreservedHistory: slices.Clone(plan.PreservedHistory),
		OwnedPaths:       slices.Clone(plan.OwnedPaths),
		ConfigValues:     maps.Clone(plan.ConfigValues),
		DraftTOML:        plan.DraftTOML,
		NextStep:         nextStep,
		CreatedAt:        e.nowUTC(),
	}
	if err := draft.validate(); err != nil {
		return AdoptResult{}, err
	}
	draftPath := e.draftPath(draftID)
	bk := context.WithoutCancel(ctx)
	if err := l.withJournal(bk, func() error {
		return e.writeJSON(draftPath, draft)
	}); err != nil {
		return AdoptResult{}, err
	}
	res := AdoptResult{
		Unit:             plan.Unit,
		Scope:            plan.Scope,
		Applied:          false,
		Drafted:          true,
		WasTombstoned:    plan.WasTombstoned,
		PreservedHistory: plan.PreservedHistory,
		ConfigUpdated:    false,
		ConfigPath:       plan.ConfigPath,
		Draft:            &draft,
		DraftPath:        draftPath,
	}
	return res, fmt.Errorf("%w: %s (draft %s)", ErrAdoptDrafted, plan.DraftReason, draftID)
}

func (e *Engine) admitApprovedRootAdopt(
	ctx context.Context,
	l *locks,
	plan AdoptPlan,
	phrase string,
) (contract.RunID, *rootApproval, error) {
	approval, err := e.admitRootOperation(plan.Unit, plan.Scope, plan.Digest, phrase)
	if err != nil {
		return "", nil, err
	}
	var matchedID contract.RunID
	if err := l.withJournal(ctx, func() error {
		drafts, err := readAdoptDraftsFromDir(filepath.Join(e.opts.JournalDir, draftsDir))
		if err != nil {
			return err
		}
		for _, d := range slices.Backward(drafts) {
			if d.Unit == plan.Unit && !d.FleetConfig && d.PlanDigest == plan.Digest {
				matchedID = d.ID
				return nil
			}
		}
		return fmt.Errorf("%w: no staged draft for %s matching digest %s", ErrDraftNotFound, plan.Unit, plan.Digest)
	}); err != nil {
		return "", nil, err
	}
	return matchedID, approval, nil
}

func (e *Engine) buildAdoptReceiptChanges(desc contract.Description, m *Manifest) ([]contract.AppliedChange, error) {
	changes := make([]contract.AppliedChange, 0, len(desc.OwnedPaths))
	byPath := make(map[string]ManifestEntry, len(m.Entries))
	for _, en := range m.Entries {
		byPath[en.Path] = en
	}
	for _, rawPath := range desc.OwnedPaths {
		p := filepath.Clean(rawPath)
		if en, ok := byPath[p]; ok {
			if en.Kind == KindAbsent {
				changes = append(changes, contract.AppliedChange{
					Change: contract.Change{
						Target: p,
						Action: contract.ActionRemove,
						Risk:   contract.RiskLow,
					},
				})
				continue
			}
			changes = append(changes, contract.AppliedChange{
				Change: contract.Change{
					Target: p,
					Action: contract.ActionNone,
					Before: en.Digest,
					After:  en.Digest,
					Risk:   contract.RiskLow,
				},
				Backup: contract.BackupRef(en.Data),
			})
			continue
		}
		dig, exists, err := e.readLiveFileDigest(p)
		if err != nil {
			return nil, fmt.Errorf("inspect %q for adopt receipt: %w", p, err)
		}
		if !exists {
			changes = append(changes, contract.AppliedChange{
				Change: contract.Change{
					Target: p,
					Action: contract.ActionRemove,
					Risk:   contract.RiskLow,
				},
			})
			continue
		}
		changes = append(changes, contract.AppliedChange{
			Change: contract.Change{
				Target: p,
				Action: contract.ActionNone,
				Before: dig,
				After:  dig,
				Risk:   contract.RiskLow,
			},
		})
	}
	return changes, nil
}

func (e *Engine) applyAdoptedLocalConfig(ctx context.Context, plan AdoptPlan, o AdoptOptions) (bool, error) {
	if o.ApplyConfig != nil {
		if err := o.ApplyConfig(ctx); err != nil {
			return false, fmt.Errorf("apply adopted config for %s: %w", plan.Unit, err)
		}
		return true, nil
	}
	if plan.ConfigPath == "" || plan.DraftTOML == "" {
		return false, nil
	}
	if err := e.mkdirAllDurable(filepath.Dir(plan.ConfigPath)); err != nil {
		return false, fmt.Errorf("prepare config directory for %q: %w", plan.ConfigPath, err)
	}
	if err := ReplaceFilePreservingMetadata(plan.ConfigPath, []byte(plan.DraftTOML), privateFilePerm); err != nil {
		return false, fmt.Errorf("write adopted config %q: %w", plan.ConfigPath, err)
	}
	return true, nil
}

func renderAdoptTOML(unit contract.UnitID, cfgPath string, values map[string]any) (string, error) {
	doc := make(map[string]any)
	if cfgPath != "" {
		raw, err := os.ReadFile(cfgPath) //nolint:gosec // canonicalised config path supplied by caller
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("read existing config %q: %w", cfgPath, err)
		}
		if len(raw) > 0 {
			if err := toml.Unmarshal(raw, &doc); err != nil {
				return "", fmt.Errorf("decode existing config %q: %w", cfgPath, err)
			}
		}
	}
	unitsTable, ok := doc["units"].(map[string]any)
	if !ok || unitsTable == nil {
		unitsTable = make(map[string]any)
	}
	unitsTable[string(unit)] = maps.Clone(values)
	doc["units"] = unitsTable

	var buf bytes.Buffer
	enc := toml.NewEncoder(&buf)
	if err := enc.Encode(doc); err != nil {
		return "", fmt.Errorf("render adopt TOML for %s: %w", unit, err)
	}
	return buf.String(), nil
}

func adoptPlanDigest(p AdoptPlan) (contract.Digest, error) {
	history := p.PreservedHistory
	if history == nil {
		history = []contract.RunID{}
	}
	ownedPaths := p.OwnedPaths
	if ownedPaths == nil {
		ownedPaths = []string{}
	}
	raw, err := json.Marshal(struct {
		Unit             contract.UnitID  `json:"unit"`
		Scope            contract.Scope   `json:"scope"`
		Stage            contract.Stage   `json:"stage,omitempty"`
		FleetConfig      bool             `json:"fleet_config"`
		DraftOnly        bool             `json:"draft_only"`
		DraftReason      string           `json:"draft_reason,omitempty"`
		ConfigPath       string           `json:"config_path,omitempty"`
		WasTombstoned    bool             `json:"was_tombstoned"`
		PreservedHistory []contract.RunID `json:"preserved_history"`
		OwnedPaths       []string         `json:"owned_paths"`
		ConfigValues     map[string]any   `json:"config_values,omitempty"`
		DraftTOML        string           `json:"draft_toml,omitempty"`
	}{
		Unit:             p.Unit,
		Scope:            p.Scope,
		Stage:            p.Stage,
		FleetConfig:      p.FleetConfig,
		DraftOnly:        p.DraftOnly,
		DraftReason:      p.DraftReason,
		ConfigPath:       p.ConfigPath,
		WasTombstoned:    p.WasTombstoned,
		PreservedHistory: history,
		OwnedPaths:       ownedPaths,
		ConfigValues:     p.ConfigValues,
		DraftTOML:        p.DraftTOML,
	})
	if err != nil {
		return "", fmt.Errorf("marshal adopt plan for digest: %w", err)
	}
	canon, err := jcs.Transform(raw)
	if err != nil {
		return "", fmt.Errorf("canonicalise adopt plan JSON: %w", err)
	}
	sum := sha256.Sum256(canon)
	return contract.Digest(hex.EncodeToString(sum[:])), nil
}
