package agentsettings

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gowebpki/jcs"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// Compile-time check that Unit implements contract.Unit.
var _ contract.Unit = (*Unit)(nil)

// BackupEntry holds the pre-apply content and metadata needed by Revert to
// restore one replaced file byte-for-byte.
type BackupEntry struct {
	Data  []byte
	Perm  fs.FileMode
	Owner contract.Owner
}

// BackupStore loads pre-apply file backups referenced by a receipt.
type BackupStore interface {
	Load(ref contract.BackupRef) (BackupEntry, bool)
}

// MemoryBackupStore is a concurrency-safe in-memory BackupStore suitable for
// standalone runs and unit tests.
type MemoryBackupStore struct {
	mu      sync.RWMutex
	entries map[contract.BackupRef]BackupEntry
}

// NewMemoryBackupStore returns an empty MemoryBackupStore.
func NewMemoryBackupStore() *MemoryBackupStore {
	return &MemoryBackupStore{entries: make(map[contract.BackupRef]BackupEntry)}
}

// Save stores a copy of entry under ref.
func (s *MemoryBackupStore) Save(ref contract.BackupRef, entry BackupEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[ref] = BackupEntry{
		Data:  bytes.Clone(entry.Data),
		Perm:  entry.Perm,
		Owner: entry.Owner,
	}
}

// Load returns the stored BackupEntry for ref.
func (s *MemoryBackupStore) Load(ref contract.BackupRef) (BackupEntry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.entries[ref]
	if !ok {
		return BackupEntry{}, false
	}
	e.Data = bytes.Clone(e.Data)
	return e, true
}

// txBackupLookup matches transactions (such as contracttest.FakeTx) that
// retain pre-apply backups indexed by contract.BackupRef.
type txBackupLookup interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// Options configures an agent-settings Unit instance.
type Options struct {
	Discovery           DiscoveryOptions
	PersonOwnedClaudeMD []string
	// Config holds optional initial config values (the same keys accepted in
	// contract.Inputs.Config) so Describe and Plan agree on configured code
	// roots, workspace roots and person-owned files from the start.
	Config  map[contract.ConfigKey]string
	Machine string
	Account string
	Backups BackupStore
	// Sink receives optional StepPlan events (setting reasons, line-level
	// CLAUDE.md previews, and full hand-over lines) during Unit.Plan.
	Sink contract.Sink
}

// PlannedSetting records one resolved setting shown in PlanReport along with
// whether it came from the kit default and why it is set.
type PlannedSetting struct {
	Key       contract.ConfigKey `json:"key"`
	Value     string             `json:"value"`
	Default   string             `json:"default"`
	IsDefault bool               `json:"is_default"`
	Reason    string             `json:"reason"`
}

// PlanReport pairs the canonical contract.Plan with human-facing plan reasons,
// parent CLAUDE.md removal previews, person-owned hand-overs, and OS guided
// steps.
type PlanReport struct {
	Plan          contract.Plan         `json:"plan"`
	Settings      []PlannedSetting      `json:"settings"`
	ClaudeMDEdits []ClaudeMDEditPreview `json:"claude_md_edits"`
	Handovers     []GuidedStep          `json:"handovers"`
	GuidedSteps   []GuidedStep          `json:"guided_steps"`
}

type plannedMutation struct {
	path  string
	data  []byte
	perm  fs.FileMode
	owner contract.Owner
	after contract.Digest
}

type resolvedConfig struct {
	route              string
	removeParentImport bool
	discovery          DiscoveryOptions
	personOwned        map[string]bool
	nonDefaults        []contract.ConfigKey
	settings           []PlannedSetting
}

// Unit implements contract.Unit for the agent-settings unit (EPC-009).
type Unit struct {
	opts Options

	mu         sync.RWMutex
	lastConfig *resolvedConfig
	lastReport *PlanReport
	planSeq    uint64
}

// New constructs an agent-settings Unit configured by opts.
func New(opts Options) *Unit {
	return &Unit{opts: opts}
}

// ID returns contract.UnitAgentSettings.
func (u *Unit) ID() contract.UnitID {
	return contract.UnitAgentSettings
}

// GuidedSteps returns the guided manual procedures (Claude instructions route
// and Codex folder-trust prompt) tailored for osName ("linux" or "macos").
func (u *Unit) GuidedSteps(osName string) []GuidedStep {
	if strings.TrimSpace(osName) == "" {
		osName = u.opts.Discovery.OS
	}
	return []GuidedStep{
		ClaudeRouteGuidedStep(osName, u.opts.Machine, u.opts.Account),
		CodexFolderTrustGuidedStep(osName, u.opts.Machine, u.opts.Account),
	}
}

// LastPlanReport returns a copy of the most recent PlanReport computed by Plan
// or PlanDetails, including setting reasons, line-level CLAUDE.md previews,
// person-owned hand-overs and OS guided steps.
func (u *Unit) LastPlanReport() (PlanReport, bool) {
	u.mu.RLock()
	defer u.mu.RUnlock()
	if u.lastReport == nil {
		return PlanReport{}, false
	}
	rep := *u.lastReport
	rep.Settings = slices.Clone(rep.Settings)
	rep.ClaudeMDEdits = slices.Clone(rep.ClaudeMDEdits)
	rep.Handovers = slices.Clone(rep.Handovers)
	rep.GuidedSteps = slices.Clone(rep.GuidedSteps)
	return rep, true
}

// Describe declares the unit's scope, dependencies and the exact set of
// user-scope Claude settings.json files and managed parent CLAUDE.md files it
// is permitted to touch. Person-owned CLAUDE.md files and project-scope
// .claude settings files are never declared in OwnedPaths.
//
// Describe resolves roots from both constructor options (including
// Options.Config) and the most recent Plan inputs so the engine backup
// manifest always covers config-supplied code and workspace roots.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	u.mu.RLock()
	cfg := u.lastConfig
	u.mu.RUnlock()

	disc := u.effectiveDiscovery(cfg)
	personOwned := u.effectivePersonOwned(cfg)

	homes, err := DiscoverClaudeHomes(disc)
	if err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	var owned []string
	for _, h := range homes {
		if h.DirExists {
			owned = append(owned, h.SettingsPath)
		}
	}

	for _, claudeMD := range DiscoverParentClaudeMDs(disc.CodeRoots, disc.WorkspaceRoots) {
		if personOwned[filepath.Clean(claudeMD)] {
			continue
		}
		diskPath := resolveDiskPath(disc.Root, claudeMD)
		snap, err := readRegularFileNoFollow(diskPath)
		if err != nil {
			return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
		}
		if !snap.Exists || HasPersonOwnerMarker(snap.Data) {
			continue
		}
		owned = append(owned, claudeMD)
	}

	slices.Sort(owned)
	owned = slices.Compact(owned)
	if owned == nil {
		owned = []string{}
	}

	return contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeUser,
		DependsOn:      []contract.UnitID{contract.UnitTools},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     owned,
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Plan computes the deterministic contract.Plan for agent-settings, retains
// the full PlanReport (reasons, line-level CLAUDE.md previews, person-owned
// hand-overs and OS guided steps) accessible via LastPlanReport, and emits
// StepPlan events to Options.Sink when configured.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	rep, err := u.PlanDetails(ctx, in)
	if err != nil {
		return contract.Plan{}, err
	}
	return rep.Plan, nil
}

// PlanDetails computes the canonical contract.Plan together with the setting
// defaults and reasons, line-level parent CLAUDE.md removal previews,
// person-owned hand-overs and OS guided steps.
func (u *Unit) PlanDetails(ctx context.Context, in contract.Inputs) (PlanReport, error) {
	if err := ctx.Err(); err != nil {
		return PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	cfg, err := u.resolveInputs(in)
	if err != nil {
		return PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	changes := []contract.Change{}
	blockedBy := []string{}
	cannotUndo := []string{}
	edits := []ClaudeMDEditPreview{}
	handovers := []GuidedStep{}

	if cfg.route != RouteOff {
		homes, err := DiscoverClaudeHomes(cfg.discovery)
		if err != nil {
			return PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		for _, home := range homes {
			if err := ctx.Err(); err != nil {
				return PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
			}
			if !home.DirExists {
				blockedBy = append(blockedBy, fmt.Sprintf("claude config home %s does not exist yet; create it or launch Claude Code once", home.Dir))
				continue
			}
			diskPath := resolveDiskPath(cfg.discovery.Root, home.SettingsPath)
			snap, err := readRegularFileNoFollow(diskPath)
			if err != nil {
				return PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
			}
			var existing []byte
			if snap.Exists {
				existing = snap.Data
			}
			updated, changed, err := MergeInstructionFilesOption(existing, cfg.route)
			if err != nil {
				return PlanReport{}, fmt.Errorf("plan %s (%s): %w", u.ID(), home.SettingsPath, err)
			}
			if !changed {
				continue
			}
			action := contract.ActionCreate
			var before contract.Digest
			if snap.Exists {
				action = contract.ActionReplace
				before = digestBytes(snap.Data)
			}
			after := digestBytes(updated)
			changes = append(changes, contract.Change{
				Target: home.SettingsPath,
				Action: action,
				Before: before,
				After:  after,
				Risk:   contract.RiskLow,
			})
		}
	}

	if cfg.route != RouteOff && cfg.removeParentImport {
		for _, claudeMD := range DiscoverParentClaudeMDs(cfg.discovery.CodeRoots, cfg.discovery.WorkspaceRoots) {
			if err := ctx.Err(); err != nil {
				return PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
			}
			diskPath := resolveDiskPath(cfg.discovery.Root, claudeMD)
			snap, err := readRegularFileNoFollow(diskPath)
			if err != nil {
				return PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
			}
			if !snap.Exists {
				continue
			}
			matches := FindAgentsMDImports(snap.Data)
			if len(matches) == 0 {
				continue
			}
			if cfg.personOwned[filepath.Clean(claudeMD)] || HasPersonOwnerMarker(snap.Data) {
				handovers = append(handovers, PersonOwnedClaudeMDGuidedStep(
					cfg.discovery.OS, u.opts.Machine, u.opts.Account, claudeMD, matches,
				))
				continue
			}
			preview, _ := PreviewRemoveAgentsMDImports(claudeMD, snap.Data)
			edits = append(edits, preview)
			changes = append(changes, contract.Change{
				Target: claudeMD,
				Action: contract.ActionReplace,
				Before: preview.Before,
				After:  preview.After,
				Risk:   contract.RiskLow,
			})
		}
	}

	plan := contract.Plan{
		Unit:        u.ID(),
		Changes:     changes,
		NonDefaults: cfg.nonDefaults,
		BlockedBy:   blockedBy,
		CannotUndo:  cannotUndo,
		Outcome:     nil,
	}
	idSeed, err := canonicalPlanDigest(plan)
	if err != nil {
		return PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	plan.ID = contract.PlanID("plan-" + string(u.ID()) + "-" + string(idSeed)[:12])
	digest, err := canonicalPlanDigest(plan)
	if err != nil {
		return PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	plan.Digest = digest

	report := PlanReport{
		Plan:          plan,
		Settings:      cfg.settings,
		ClaudeMDEdits: edits,
		Handovers:     handovers,
		GuidedSteps:   u.GuidedSteps(cfg.discovery.OS),
	}

	u.mu.Lock()
	u.lastConfig = &cfg
	repCopy := report
	u.lastReport = &repCopy
	u.mu.Unlock()

	u.emitPlanEvents(report)

	return report, nil
}

func (u *Unit) emitPlanEvents(report PlanReport) {
	if u.opts.Sink == nil {
		return
	}
	runID := contract.RunID(report.Plan.ID)
	deliver := func(kind contract.EventKind, text string, data map[contract.DataKey]string) {
		u.mu.Lock()
		u.planSeq++
		seq := u.planSeq
		u.mu.Unlock()
		u.opts.Sink.Deliver(contract.Event{
			Seq:   seq,
			Time:  time.Now().UTC(),
			RunID: runID,
			Unit:  u.ID(),
			Step:  contract.StepPlan,
			Kind:  kind,
			Text:  text,
			Data:  data,
		})
	}
	for _, s := range report.Settings {
		origin := "override"
		if s.IsDefault {
			origin = "default"
		}
		deliver(contract.EventOutput, fmt.Sprintf("setting %s = %s (%s): %s", s.Key, s.Value, origin, s.Reason), nil)
	}
	for _, ed := range report.ClaudeMDEdits {
		for _, line := range splitNonEmptyLines(ed.DiffPreview) {
			deliver(contract.EventOutput, line, map[contract.DataKey]string{contract.DataPath: ed.Path})
		}
	}
	for _, ho := range report.Handovers {
		for _, line := range splitNonEmptyLines(FormatHandoverText(ho)) {
			deliver(contract.EventHandover, line, nil)
		}
	}
	for _, gs := range report.GuidedSteps {
		for _, line := range splitNonEmptyLines(FormatHandoverText(gs)) {
			deliver(contract.EventHandover, line, nil)
		}
	}
}

func splitNonEmptyLines(s string) []string {
	raw := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// Apply verifies that every planned file still matches its live pre-apply
// state (failing closed with ErrPlanDrift before any mutation if a target was
// modified, created or removed since Plan), writes every planned user-scope
// Claude settings.json and managed parent CLAUDE.md through tx, never edits
// project-scope files or person-owned CLAUDE.md files, and emits full
// line-by-line EventHandover blocks for person-owned CLAUDE.md files and OS
// guided steps.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if p.Unit != u.ID() {
		return fmt.Errorf("%w: plan unit %q does not match %q", ErrInvalidConfig, p.Unit, u.ID())
	}

	tx.Emit(contract.Event{
		Unit: u.ID(),
		Step: contract.StepApply,
		Kind: contract.EventStepStart,
		Text: "applying agent-settings Claude instructions route and managed parent CLAUDE.md updates",
	})

	u.mu.RLock()
	cfg := u.lastConfig
	var handovers, guidedSteps []GuidedStep
	if u.lastReport != nil {
		handovers = slices.Clone(u.lastReport.Handovers)
		guidedSteps = slices.Clone(u.lastReport.GuidedSteps)
	}
	u.mu.RUnlock()

	disc := u.effectiveDiscovery(cfg)
	personOwned := u.effectivePersonOwned(cfg)
	allRoots := combineRoots(disc.CodeRoots, disc.WorkspaceRoots)
	defaultUserHome := ""
	if disc.HomeDir != "" {
		defaultUserHome = filepath.Clean(filepath.Join(disc.HomeDir, ClaudeDirName))
	}

	// Phase 1: validate every target's scope, ownership, live Before
	// precondition, and computed After digest BEFORE writing any file.
	prepared := make([]plannedMutation, 0, len(p.Changes))
	for _, ch := range p.Changes {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
		target := filepath.Clean(ch.Target)
		if filepath.Base(target) == ClaudeLocalSettingsFilename ||
			(filepath.Base(target) == ClaudeSettingsFilename && isProjectScopeDir(filepath.Dir(target), defaultUserHome, allRoots)) {
			return fmt.Errorf("%w: %q", ErrProjectScopeRefused, target)
		}
		if filepath.Base(target) == ClaudeMDFilename && personOwned[target] {
			return fmt.Errorf("%w: refusing to edit person-owned %q", ErrInvalidConfig, target)
		}

		mut, err := u.prepareLiveMutation(disc, personOwned, cfg, ch, target)
		if err != nil {
			return fmt.Errorf("apply %s (%s): %w", u.ID(), target, err)
		}
		prepared = append(prepared, mut)
	}

	// Phase 2: write each verified target through tx, re-checking its live
	// precondition immediately before writing to narrow any concurrent drift.
	for i, ch := range p.Changes {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
		mut := prepared[i]
		if err := verifyLivePrecondition(resolveDiskPath(disc.Root, mut.path), ch); err != nil {
			return fmt.Errorf("apply %s (%s): %w", u.ID(), mut.path, err)
		}
		if err := tx.WriteFile(ctx, mut.path, mut.data, mut.perm, mut.owner); err != nil {
			return fmt.Errorf("apply %s write %q: %w", u.ID(), mut.path, err)
		}
	}

	// Emit full line-by-line hand-over blocks for person-owned parent CLAUDE.md
	// files and the OS guided manual steps (each event line obeys
	// event.schema.json single-line text).
	for _, ho := range handovers {
		for _, line := range splitNonEmptyLines(FormatHandoverText(ho)) {
			tx.Emit(contract.Event{
				Unit: u.ID(),
				Step: contract.StepApply,
				Kind: contract.EventHandover,
				Text: line,
			})
		}
	}
	if len(guidedSteps) == 0 {
		guidedSteps = u.GuidedSteps(disc.OS)
	}
	for _, gs := range guidedSteps {
		for _, line := range splitNonEmptyLines(FormatHandoverText(gs)) {
			tx.Emit(contract.Event{
				Unit: u.ID(),
				Step: contract.StepApply,
				Kind: contract.EventHandover,
				Text: line,
			})
		}
	}

	tx.Emit(contract.Event{
		Unit: u.ID(),
		Step: contract.StepApply,
		Kind: contract.EventStepEnd,
		Text: "finished applying agent-settings",
	})
	return nil
}

func verifyLivePrecondition(diskPath string, ch contract.Change) error {
	snap, err := readRegularFileNoFollow(diskPath)
	if err != nil {
		return err
	}
	switch ch.Action {
	case contract.ActionCreate:
		if snap.Exists {
			return fmt.Errorf("%w: %q was created after plan preview", ErrPlanDrift, ch.Target)
		}
		return nil
	case contract.ActionReplace:
		if !snap.Exists {
			return fmt.Errorf("%w: %q was removed after plan preview", ErrPlanDrift, ch.Target)
		}
		if ch.Before != "" {
			if live := digestBytes(snap.Data); live != ch.Before {
				return fmt.Errorf("%w: %q changed since plan preview (live %s != planned %s)", ErrPlanDrift, ch.Target, live, ch.Before)
			}
		}
		return nil
	default:
		if ch.Before != "" {
			if !snap.Exists {
				return fmt.Errorf("%w: %q was removed after plan preview", ErrPlanDrift, ch.Target)
			}
			if live := digestBytes(snap.Data); live != ch.Before {
				return fmt.Errorf("%w: %q changed since plan preview (live %s != planned %s)", ErrPlanDrift, ch.Target, live, ch.Before)
			}
		}
		return nil
	}
}

func (u *Unit) prepareLiveMutation(disc DiscoveryOptions, personOwned map[string]bool, cfg *resolvedConfig, ch contract.Change, target string) (plannedMutation, error) {
	diskPath := resolveDiskPath(disc.Root, target)
	if err := verifyLivePrecondition(diskPath, ch); err != nil {
		return plannedMutation{}, err
	}
	snap, err := readRegularFileNoFollow(diskPath)
	if err != nil {
		return plannedMutation{}, err
	}

	var updated []byte
	if filepath.Base(target) == ClaudeMDFilename {
		if personOwned[filepath.Clean(target)] || (snap.Exists && HasPersonOwnerMarker(snap.Data)) {
			return plannedMutation{}, fmt.Errorf("%w: refusing to edit person-owned %q", ErrInvalidConfig, target)
		}
		updated, _ = RemoveAgentsMDImports(snap.Data)
	} else {
		wantRoute := RouteClaudeMDAndAgentsMD
		if cfg != nil && cfg.route != "" {
			wantRoute = cfg.route
		}
		var existing []byte
		if snap.Exists {
			existing = snap.Data
		}
		var mergeErr error
		updated, _, mergeErr = MergeInstructionFilesOption(existing, wantRoute)
		if mergeErr != nil {
			return plannedMutation{}, mergeErr
		}
	}

	after := digestBytes(updated)
	if ch.After != "" && after != ch.After {
		return plannedMutation{}, fmt.Errorf("%w: computed digest %s differs from planned %s", ErrPlanDrift, after, ch.After)
	}
	return plannedMutation{
		path:  target,
		data:  updated,
		perm:  snap.Perm,
		owner: snap.Owner,
		after: after,
	}, nil
}

// Verify checks live files on disk against the desired state for all unit-managed
// Claude config homes and managed parent CLAUDE.md files.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	u.mu.RLock()
	cfg := u.lastConfig
	u.mu.RUnlock()

	disc := u.effectiveDiscovery(cfg)
	personOwned := u.effectivePersonOwned(cfg)
	wantRoute := RouteClaudeMDAndAgentsMD
	removeParent := true
	if cfg != nil {
		wantRoute = cfg.route
		removeParent = cfg.removeParentImport
	}

	checks := []contract.CheckResult{}
	allOK := true

	if wantRoute != RouteOff {
		homes, err := DiscoverClaudeHomes(disc)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		for _, h := range homes {
			if !h.DirExists {
				continue
			}
			snap, err := readRegularFileNoFollow(resolveDiskPath(disc.Root, h.SettingsPath))
			if err != nil {
				allOK = false
				checks = append(checks, contract.CheckResult{
					Name:   CheckClaudeInstructionsRoute,
					OK:     false,
					Detail: fmt.Sprintf("%s: %v", h.SettingsPath, err),
				})
				continue
			}
			if !snap.Exists {
				allOK = false
				checks = append(checks, contract.CheckResult{
					Name:   CheckClaudeInstructionsRoute,
					OK:     false,
					Detail: fmt.Sprintf("%s does not exist", h.SettingsPath),
				})
				continue
			}
			val, present, parseErr := ReadInstructionFilesOption(snap.Data)
			if parseErr != nil {
				allOK = false
				checks = append(checks, contract.CheckResult{
					Name:   CheckClaudeInstructionsRoute,
					OK:     false,
					Detail: fmt.Sprintf("%s could not be parsed for %s: %v", h.SettingsPath, ClaudeInstructionFilesPath, parseErr),
				})
				continue
			}
			if !present {
				allOK = false
				checks = append(checks, contract.CheckResult{
					Name:   CheckClaudeInstructionsRoute,
					OK:     false,
					Detail: fmt.Sprintf("%s is missing %s (want %q)", h.SettingsPath, ClaudeInstructionFilesPath, wantRoute),
				})
				continue
			}
			if val != wantRoute {
				allOK = false
				checks = append(checks, contract.CheckResult{
					Name:   CheckClaudeInstructionsRoute,
					OK:     false,
					Detail: fmt.Sprintf("%s has a non-matching value for %s (want %q)", h.SettingsPath, ClaudeInstructionFilesPath, wantRoute),
				})
				continue
			}
			checks = append(checks, contract.CheckResult{
				Name:   CheckClaudeInstructionsRoute,
				OK:     true,
				Detail: fmt.Sprintf("%s sets %s=%q", h.SettingsPath, ClaudeInstructionFilesPath, wantRoute),
			})
		}
	}

	if wantRoute != RouteOff && removeParent {
		for _, claudeMD := range DiscoverParentClaudeMDs(disc.CodeRoots, disc.WorkspaceRoots) {
			if personOwned[filepath.Clean(claudeMD)] {
				continue
			}
			snap, err := readRegularFileNoFollow(resolveDiskPath(disc.Root, claudeMD))
			if err != nil {
				allOK = false
				checks = append(checks, contract.CheckResult{
					Name:   CheckParentClaudeMDImport,
					OK:     false,
					Detail: fmt.Sprintf("%s: %v", claudeMD, err),
				})
				continue
			}
			if !snap.Exists || HasPersonOwnerMarker(snap.Data) {
				continue
			}
			matches := FindAgentsMDImports(snap.Data)
			if len(matches) > 0 {
				allOK = false
				checks = append(checks, contract.CheckResult{
					Name:   CheckParentClaudeMDImport,
					OK:     false,
					Detail: fmt.Sprintf("%s still imports @AGENTS.md (%d match(es))", claudeMD, len(matches)),
				})
				continue
			}
			checks = append(checks, contract.CheckResult{
				Name:   CheckParentClaudeMDImport,
				OK:     true,
				Detail: fmt.Sprintf("%s has no @AGENTS.md import", claudeMD),
			})
		}
	}

	// Verify exact digests for any explicitly planned changes when present.
	for _, ch := range p.Changes {
		if ch.After == "" {
			continue
		}
		snap, err := readRegularFileNoFollow(resolveDiskPath(disc.Root, ch.Target))
		if err != nil || !snap.Exists || digestBytes(snap.Data) != ch.After {
			allOK = false
		}
	}

	outcome := contract.OutcomeVerified
	if !allOK {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{
		Unit:    u.ID(),
		Outcome: outcome,
		Checks:  checks,
	}, nil
}

// Revert undoes every change recorded in receipt in reverse order, removing
// files created by Apply and restoring replaced files byte-for-byte from their
// verified backups.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	if r.Unit != u.ID() {
		return fmt.Errorf("%w: receipt unit %q does not match %q", ErrInvalidConfig, r.Unit, u.ID())
	}

	tx.Emit(contract.Event{
		Unit: u.ID(),
		Step: contract.StepRevert,
		Kind: contract.EventStepStart,
		Text: "reverting agent-settings changes",
	})

	txBackups, hasTxBackups := tx.(txBackupLookup)

	for _, ch := range slices.Backward(r.Changes) {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("revert %s: %w", u.ID(), err)
		}
		target := filepath.Clean(ch.Target)
		if ch.Action == contract.ActionCreate && ch.Before == "" {
			if err := tx.Remove(ctx, target); err != nil {
				return fmt.Errorf("revert %s remove %q: %w", u.ID(), target, err)
			}
			continue
		}
		entry, ok := u.loadBackup(ch.Backup, txBackups, hasTxBackups)
		if !ok {
			return fmt.Errorf("%w: target %q ref %q", ErrBackupMissing, target, ch.Backup)
		}
		if ch.Before != "" && digestBytes(entry.Data) != ch.Before {
			return fmt.Errorf("%w: target %q backup digest %s != receipt %s", ErrBackupMismatch, target, digestBytes(entry.Data), ch.Before)
		}
		perm := entry.Perm
		if perm == 0 {
			perm = defaultSettingsPerm
		}
		owner := entry.Owner
		if owner == (contract.Owner{}) {
			owner = currentOwner()
		}
		if err := tx.WriteFile(ctx, target, entry.Data, perm, owner); err != nil {
			return fmt.Errorf("revert %s restore %q: %w", u.ID(), target, err)
		}
	}

	tx.Emit(contract.Event{
		Unit: u.ID(),
		Step: contract.StepRevert,
		Kind: contract.EventStepEnd,
		Text: "finished reverting agent-settings changes",
	})
	return nil
}

func (u *Unit) loadBackup(ref contract.BackupRef, txBackups txBackupLookup, hasTxBackups bool) (BackupEntry, bool) {
	if u.opts.Backups != nil {
		if entry, ok := u.opts.Backups.Load(ref); ok {
			return entry, true
		}
	}
	if hasTxBackups {
		if data, ok := txBackups.Backup(ref); ok {
			return BackupEntry{
				Data:  data,
				Perm:  defaultSettingsPerm,
				Owner: currentOwner(),
			}, true
		}
	}
	return BackupEntry{}, false
}

// Status inspects the current live state of managed Claude config homes and
// managed parent CLAUDE.md files and reports whether the unit is applied and
// any drift found without echoing raw local setting values.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	u.mu.RLock()
	cfg := u.lastConfig
	u.mu.RUnlock()

	disc := u.effectiveDiscovery(cfg)
	personOwned := u.effectivePersonOwned(cfg)
	wantRoute := RouteClaudeMDAndAgentsMD
	removeParent := true
	if cfg != nil {
		wantRoute = cfg.route
		removeParent = cfg.removeParentImport
	}

	drift := []string{}
	checkedAny := false

	if wantRoute != RouteOff {
		homes, err := DiscoverClaudeHomes(disc)
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		for _, h := range homes {
			if !h.DirExists {
				continue
			}
			checkedAny = true
			snap, err := readRegularFileNoFollow(resolveDiskPath(disc.Root, h.SettingsPath))
			if err != nil {
				drift = append(drift, fmt.Sprintf("%s: %v", h.SettingsPath, err))
				continue
			}
			if !snap.Exists {
				drift = append(drift, fmt.Sprintf("%s missing", h.SettingsPath))
				continue
			}
			val, present, parseErr := ReadInstructionFilesOption(snap.Data)
			switch {
			case parseErr != nil:
				drift = append(drift, fmt.Sprintf("%s: invalid settings JSON for %s", h.SettingsPath, ClaudeInstructionFilesPath))
			case !present:
				drift = append(drift, fmt.Sprintf("%s: missing %s (want %q)", h.SettingsPath, ClaudeInstructionFilesPath, wantRoute))
			case val != wantRoute:
				drift = append(drift, fmt.Sprintf("%s: non-matching value for %s (want %q)", h.SettingsPath, ClaudeInstructionFilesPath, wantRoute))
			}
		}
	}

	if wantRoute != RouteOff && removeParent {
		for _, claudeMD := range DiscoverParentClaudeMDs(disc.CodeRoots, disc.WorkspaceRoots) {
			if personOwned[filepath.Clean(claudeMD)] {
				continue
			}
			snap, err := readRegularFileNoFollow(resolveDiskPath(disc.Root, claudeMD))
			if err != nil {
				drift = append(drift, fmt.Sprintf("%s: %v", claudeMD, err))
				continue
			}
			if !snap.Exists || HasPersonOwnerMarker(snap.Data) {
				continue
			}
			checkedAny = true
			if matches := FindAgentsMDImports(snap.Data); len(matches) > 0 {
				drift = append(drift, fmt.Sprintf("%s imports @AGENTS.md", claudeMD))
			}
		}
	}

	return contract.Status{
		Unit:    u.ID(),
		Applied: checkedAny && len(drift) == 0,
		Drift:   drift,
	}, nil
}

func (u *Unit) effectiveDiscovery(cfg *resolvedConfig) DiscoveryOptions {
	if cfg != nil {
		return cfg.discovery
	}
	disc := u.opts.Discovery
	if raw, ok := u.opts.Config[ConfigCodeRoots]; ok {
		disc.CodeRoots = combineRoots(disc.CodeRoots, parsePathList(raw))
	}
	if raw, ok := u.opts.Config[ConfigWorkspaceRoots]; ok {
		disc.WorkspaceRoots = combineRoots(disc.WorkspaceRoots, parsePathList(raw))
	}
	return disc
}

func (u *Unit) effectivePersonOwned(cfg *resolvedConfig) map[string]bool {
	if cfg != nil {
		return cfg.personOwned
	}
	list := slices.Clone(u.opts.PersonOwnedClaudeMD)
	if raw, ok := u.opts.Config[ConfigPersonOwnedClaudeMD]; ok {
		list = append(list, parsePathList(raw)...)
	}
	return makePersonOwnedSet(list)
}

func (u *Unit) resolveInputs(in contract.Inputs) (resolvedConfig, error) {
	defs, err := LoadDefaults()
	if err != nil {
		return resolvedConfig{}, err
	}
	mergedCfg := make(map[contract.ConfigKey]string, len(u.opts.Config)+len(in.Config))
	for k, v := range u.opts.Config {
		mergedCfg[k] = v
	}
	for k, v := range in.Config {
		mergedCfg[k] = v
	}

	nonDefaults := []contract.ConfigKey{}

	route := defs.ClaudeInstructionsRoute
	routeIsDefault := true
	if raw, ok := mergedCfg[ConfigClaudeInstructionsRoute]; ok && strings.TrimSpace(raw) != "" {
		v := strings.TrimSpace(raw)
		if !validClaudeRoute(v) {
			return resolvedConfig{}, fmt.Errorf("%w: %s = %q", ErrInvalidConfig, ConfigClaudeInstructionsRoute, v)
		}
		route = v
		if route != defs.ClaudeInstructionsRoute {
			routeIsDefault = false
			nonDefaults = append(nonDefaults, ConfigClaudeInstructionsRoute)
		}
	}

	removeParent := defs.ClaudeRemoveParentAgentsImport
	removeIsDefault := true
	if raw, ok := mergedCfg[ConfigClaudeRemoveParentImport]; ok && strings.TrimSpace(raw) != "" {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case boolTrue:
			removeParent = true
		case boolFalse:
			removeParent = false
		default:
			return resolvedConfig{}, fmt.Errorf("%w: %s = %q (want true or false)", ErrInvalidConfig, ConfigClaudeRemoveParentImport, raw)
		}
		if removeParent != defs.ClaudeRemoveParentAgentsImport {
			removeIsDefault = false
			nonDefaults = append(nonDefaults, ConfigClaudeRemoveParentImport)
		}
	}

	disc := u.opts.Discovery
	if disc.OS == "" && in.Platform.OS != "" {
		disc.OS = NormaliseOS(in.Platform.OS)
	}
	if raw, ok := mergedCfg[ConfigCodeRoots]; ok {
		disc.CodeRoots = combineRoots(disc.CodeRoots, parsePathList(raw))
	}
	if raw, ok := mergedCfg[ConfigWorkspaceRoots]; ok {
		disc.WorkspaceRoots = combineRoots(disc.WorkspaceRoots, parsePathList(raw))
	}

	personOwnedList := slices.Clone(u.opts.PersonOwnedClaudeMD)
	if raw, ok := mergedCfg[ConfigPersonOwnedClaudeMD]; ok {
		personOwnedList = append(personOwnedList, parsePathList(raw)...)
	}

	removeStr := boolFalse
	if removeParent {
		removeStr = boolTrue
	}
	defRemoveStr := boolFalse
	if defs.ClaudeRemoveParentAgentsImport {
		defRemoveStr = boolTrue
	}

	settings := []PlannedSetting{
		{
			Key:       ConfigClaudeInstructionsRoute,
			Value:     route,
			Default:   defs.ClaudeInstructionsRoute,
			IsDefault: routeIsDefault,
			Reason:    ReasonClaudeInstructionsRoute,
		},
		{
			Key:       ConfigClaudeRemoveParentImport,
			Value:     removeStr,
			Default:   defRemoveStr,
			IsDefault: removeIsDefault,
			Reason:    ReasonRemoveParentImport,
		},
	}

	return resolvedConfig{
		route:              route,
		removeParentImport: removeParent,
		discovery:          disc,
		personOwned:        makePersonOwnedSet(personOwnedList),
		nonDefaults:        nonDefaults,
		settings:           settings,
	}, nil
}

// canonicalPlanDigest computes the RFC 8785 canonical JSON SHA-256 digest of p
// without the digest field, matching internal/engine.planDigest.
func canonicalPlanDigest(p contract.Plan) (contract.Digest, error) {
	changes := p.Changes
	if changes == nil {
		changes = []contract.Change{}
	}
	nonDefaults := p.NonDefaults
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}
	blockedBy := p.BlockedBy
	if blockedBy == nil {
		blockedBy = []string{}
	}
	cannotUndo := p.CannotUndo
	if cannotUndo == nil {
		cannotUndo = []string{}
	}
	raw, err := json.Marshal(struct {
		ID          contract.PlanID      `json:"id"`
		Unit        contract.UnitID      `json:"unit"`
		Changes     []contract.Change    `json:"changes"`
		NonDefaults []contract.ConfigKey `json:"non_defaults"`
		BlockedBy   []string             `json:"blocked_by"`
		CannotUndo  []string             `json:"cannot_undo"`
		Outcome     *contract.Outcome    `json:"outcome"`
	}{
		ID:          p.ID,
		Unit:        p.Unit,
		Changes:     changes,
		NonDefaults: nonDefaults,
		BlockedBy:   blockedBy,
		CannotUndo:  cannotUndo,
		Outcome:     p.Outcome,
	})
	if err != nil {
		return "", fmt.Errorf("marshal plan for digest: %w", err)
	}
	canon, err := jcs.Transform(raw)
	if err != nil {
		return "", fmt.Errorf("canonicalise plan JSON: %w", err)
	}
	sum := sha256.Sum256(canon)
	return contract.Digest(hex.EncodeToString(sum[:])), nil
}
