package remotedesktop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gowebpki/jcs"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	snapshotSchemaVersion = 2
	planIDPrefix          = "plan-remote-desktop-"
	valueSourceExplicit   = "explicit"
	valueSourceDefault    = "default"
	activationTimeout     = 30 * time.Second
)

// Options configure a remote-desktop Unit. Zero values pick sensible defaults
// for the current OS.
type Options struct {
	// Platform overrides the target OS (PlatformLinux or PlatformMacOS). Empty
	// defaults to the current runtime.GOOS.
	Platform Platform
	// Root prefixes filesystem reads performed by the default FSInspector.
	// Ignored when Inspector is set.
	Root string
	// ProcRoot overrides the Linux procfs root for the default FSInspector
	// (used in tests). Ignored when Inspector is set.
	ProcRoot string
	// SessionUID specifies the non-root desktop user UID inspected by the
	// default FSInspector for keyring and audio daemon counts. When nil and
	// invoked as root, FSInspector falls back to SUDO_UID/PKEXEC_UID and
	// reports counts unavailable if no desktop UID is known.
	SessionUID *int
	// Getenv overrides environment lookup (such as SUDO_UID) for the default
	// FSInspector; nil uses os.Getenv.
	Getenv func(string) string
	// Inspector provides read-only host inspection. Nil creates an FSInspector
	// configured from Root, ProcRoot, SessionUID and Getenv.
	Inspector HostInspector
	// Paths optionally overrides canonical configuration file paths (used in
	// tests or custom layouts).
	Paths *ConfigPaths
	// Owner sets the fallback UID/GID passed to tx.WriteFile for newly created
	// files. Existing files preserve their original owner. Nil defaults to the
	// current process's effective UID/GID (root 0:0 when run as root).
	Owner *contract.Owner
	// Now overrides the clock for emitted events; nil uses time.Now.
	Now func() time.Time
}

// Unit implements contract.Unit for contract.UnitRemoteDesktop.
type Unit struct {
	backend   osBackend
	inspector HostInspector
	owner     contract.Owner
	now       func() time.Time
	defaults  Defaults
	sources   []SourceEntry

	mu          sync.Mutex
	planned     map[contract.Digest]*plannedState
	plannedByID map[contract.PlanID]*plannedState
	activated   map[contract.Digest]bool
	memSnapshot *RevertSnapshot
	lastApplied *Settings
	lastDigest  contract.Digest
	seq         uint64
}

type plannedState struct {
	detail PlanDetail
	files  []RenderedFile
	paths  ConfigPaths
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a remote-desktop Unit validated against the embedded presets
// and sources registries.
func New(opts Options) (*Unit, error) {
	plat := opts.Platform
	if plat == "" {
		var err error
		plat, err = parsePlatform(runtime.GOOS)
		if err != nil {
			return nil, err
		}
	}
	backend, err := backendFor(plat, opts.Paths)
	if err != nil {
		return nil, err
	}
	defs, err := LoadDefaults()
	if err != nil {
		return nil, err
	}
	srcs, err := LoadSources()
	if err != nil {
		return nil, err
	}
	insp := opts.Inspector
	if insp == nil {
		var nxPrefixes []string
		if opts.Paths != nil && opts.Paths.NXServerBin != "" {
			nxPrefixes = []string{linuxNXUsrPrefix, linuxNXEtcPrefix, filepath.Dir(filepath.Clean(opts.Paths.NXServerBin))}
		}
		insp = &FSInspector{
			Root:              opts.Root,
			ProcRoot:          opts.ProcRoot,
			NXInstallPrefixes: nxPrefixes,
			SessionUID:        opts.SessionUID,
			Getenv:            opts.Getenv,
		}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	owner := contract.Owner{UID: os.Getuid(), GID: os.Getgid()}
	if opts.Owner != nil {
		owner = *opts.Owner
	}
	return &Unit{
		backend:     backend,
		inspector:   insp,
		owner:       owner,
		now:         nowFn,
		defaults:    defs,
		sources:     srcs,
		planned:     make(map[contract.Digest]*plannedState),
		plannedByID: make(map[contract.PlanID]*plannedState),
		activated:   make(map[contract.Digest]bool),
	}, nil
}

// ID returns contract.UnitRemoteDesktop.
func (u *Unit) ID() contract.UnitID {
	return contract.UnitRemoteDesktop
}

// Describe declares the unit's scope, dependencies, capabilities and owned
// configuration paths.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	paths := u.backend.Paths()
	owned := []string{paths.ServerCfg, paths.NodeCfg, paths.SnapshotFile}

	return contract.Description{
		Unit:      u.ID(),
		Scope:     contract.ScopeRoot,
		DependsOn: u.backend.DependsOn(),
		Capabilities: []contract.Capability{
			CapRemoteDesktop,
			CapRemoteDesktopBlank,
			CapRemoteDesktopLock,
			CapSingleKeyringDaemon,
		},
		OwnedPaths:     owned,
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}, nil
}

// Plan resolves settings and builds a deterministic contract.Plan without
// mutating any host files.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	detail, err := u.PlanDetail(ctx, in)
	if err != nil {
		return contract.Plan{}, err
	}
	return detail.Plan, nil
}

// CheckPreconditions implements engine.RootUnit. It re-evaluates the live host
// against the engine's verified staged inputs while locks are held, refuses
// drift from the approved plan, and binds the staged plan digest for Apply and
// VerifyDetail in a fresh process.
func (u *Unit) CheckPreconditions(ctx context.Context, p contract.Plan) error {
	if p.StagedInputs == nil {
		return fmt.Errorf("%w: missing staged inputs for root apply", ErrPlanUnknown)
	}
	detail, err := u.PlanDetail(ctx, *p.StagedInputs)
	if err != nil {
		return err
	}
	if detail.Plan.ID != p.ID || !slices.Equal(detail.Plan.Changes, p.Changes) {
		return fmt.Errorf("%w: live host state changed since preview", ErrPlanUnknown)
	}
	u.mu.Lock()
	if ps, ok := u.planned[detail.Plan.Digest]; ok && p.Digest != "" {
		u.planned[p.Digest] = ps
	}
	u.mu.Unlock()
	return nil
}

// PlanDetail resolves settings, computes exact target file changes, collects
// warnings, activation hand-offs and platform gaps, and renders human-readable
// plan text.
func (u *Unit) PlanDetail(ctx context.Context, in contract.Inputs) (PlanDetail, error) {
	if err := ctx.Err(); err != nil {
		return PlanDetail{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	be := u.backend
	if strings.TrimSpace(in.Platform.OS) != "" {
		inPlat, err := parsePlatform(in.Platform.OS)
		if err != nil {
			return PlanDetail{}, err
		}
		if inPlat != u.backend.Platform() {
			be, err = backendFor(inPlat, nil)
			if err != nil {
				return PlanDetail{}, err
			}
		}
	}

	settings, ss, err := be.Resolve(ctx, in, u.defaults, u.inspector)
	if err != nil {
		return PlanDetail{}, fmt.Errorf("resolve %s: %w", u.ID(), err)
	}

	cur, err := u.readExisting(ctx, be.Paths())
	if err != nil {
		return PlanDetail{}, err
	}

	rendered := be.Render(settings, cur, u.owner)
	changes := make([]contract.Change, 0, len(rendered)+1)
	for _, rf := range rendered {
		oldInfo, err := u.inspector.ReadFile(ctx, rf.Path)
		if err != nil {
			return PlanDetail{}, fmt.Errorf("read %s: %w", rf.Path, err)
		}
		after := digestBytes(rf.Data)
		var ch contract.Change
		switch {
		case !oldInfo.Exists:
			ch = contract.Change{
				Target: rf.Path,
				Action: contract.ActionCreate,
				After:  after,
				Risk:   rf.Risk,
			}
		case bytes.Equal(oldInfo.Data, rf.Data):
			ch = contract.Change{
				Target: rf.Path,
				Action: contract.ActionNone,
				Before: digestBytes(oldInfo.Data),
				After:  after,
				Risk:   contract.RiskLow,
			}
		default:
			ch = contract.Change{
				Target: rf.Path,
				Action: contract.ActionReplace,
				Before: digestBytes(oldInfo.Data),
				After:  after,
				Risk:   rf.Risk,
			}
		}
		changes = append(changes, ch)
	}
	if settings.NoMachineManaged && settings.Activate == ActivationRestart {
		changes = append(changes, contract.Change{
			Target: serviceTargetNXServer,
			Action: contract.ActionSet,
			Risk:   contract.RiskHigh,
		})
	}

	notes := be.Notes(settings, ss)
	var handovers []string
	if notes.unlockPath != "" {
		handovers = append(handovers, notes.unlockPath)
	}
	if notes.activationHandover != "" {
		handovers = append(handovers, "restart NoMachine server to activate: "+notes.activationHandover)
	}

	nonDefaults := settings.NonDefaults
	if nonDefaults == nil {
		nonDefaults = []contract.ConfigKey{}
	}
	plan := contract.Plan{
		Unit:        u.ID(),
		Changes:     changes,
		NonDefaults: nonDefaults,
		BlockedBy:   []string{},
		CannotUndo:  []string{},
		Warnings:    slices.Clone(notes.warnings),
		Handovers:   handovers,
		Outcome:     nil,
	}
	idSeed, err := canonicalPlanDigest(plan)
	if err != nil {
		return PlanDetail{}, err
	}
	plan.ID = contract.PlanID(planIDPrefix + string(idSeed)[:12])
	digest, err := canonicalPlanDigest(plan)
	if err != nil {
		return PlanDetail{}, err
	}
	plan.Digest = digest

	detail := PlanDetail{
		Plan:               plan,
		Settings:           settings,
		ScreenSharing:      ss,
		Warnings:           notes.warnings,
		Gaps:               notes.gaps,
		UnlockPath:         notes.unlockPath,
		ActivationHandover: notes.activationHandover,
		Sources:            slices.Clone(u.sources),
	}
	detail.Text = FormatPlan(detail)

	ps := &plannedState{
		detail: detail,
		files:  cloneRenderedFiles(rendered),
		paths:  be.Paths(),
	}
	u.mu.Lock()
	u.planned[plan.Digest] = ps
	u.plannedByID[plan.ID] = ps
	u.mu.Unlock()

	return detail, nil
}

// Apply writes the planned remote-desktop configuration files through tx,
// records a digest-bound pre-apply snapshot with original ownership and mode
// first, and activates NoMachine via an approved restart or explicit hand-off.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}

	state, err := u.lookupPlan(p)
	if err != nil {
		return err
	}

	tx.Emit(u.nextEvent(contract.StepApply, contract.EventStepStart, "starting remote-desktop apply"))

	for _, w := range state.detail.Warnings {
		tx.Emit(u.nextEvent(contract.StepApply, contract.EventWarning, w))
	}

	if len(state.files) > 0 {
		if err := u.writeRevertSnapshot(ctx, tx, state.paths.SnapshotFile, p.Digest, state.detail.Settings.Activate, state.files); err != nil {
			return err
		}
		for _, rf := range state.files {
			if err := tx.WriteFile(ctx, rf.Path, rf.Data, rf.Mode, rf.Owner); err != nil {
				return fmt.Errorf("apply %s write %q: %w", u.ID(), rf.Path, err)
			}
		}
	}

	activated := false
	if state.detail.Settings.NoMachineManaged {
		switch state.detail.Settings.Activate {
		case ActivationRestart:
			if err := u.restartNoMachine(ctx, tx, state.paths.NXServerBin); err != nil {
				return err
			}
			activated = true
		case ActivationHandover:
			tx.Emit(u.nextEvent(contract.StepApply, contract.EventHandover,
				"restart NoMachine server to activate mode and privacy settings: "+restartCommandString(state.paths.NXServerBin)))
		}
	}

	sCopy := state.detail.Settings
	u.mu.Lock()
	u.lastApplied = &sCopy
	u.lastDigest = p.Digest
	u.activated[p.Digest] = activated
	if state.detail.Plan.Digest != p.Digest {
		u.activated[state.detail.Plan.Digest] = activated
	}
	u.mu.Unlock()

	tx.Emit(u.nextEvent(contract.StepApply, contract.EventStepEnd, "finished remote-desktop apply"))
	return nil
}

// Verify checks live configuration files, activation state, macOS Screen
// Sharing state and observed session health against p.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	report, err := u.VerifyDetail(ctx, p)
	if err != nil {
		return contract.Result{}, err
	}
	return report.Result, nil
}

// VerifyDetail runs verification and returns checks separated by category
// (file, activation, observed, unavailable) so callers never confuse static
// config writes with active or live-observed privacy behaviour.
func (u *Unit) VerifyDetail(ctx context.Context, p contract.Plan) (VerifyReport, error) {
	if err := ctx.Err(); err != nil {
		return VerifyReport{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	state, err := u.lookupPlan(p)
	if err != nil {
		return VerifyReport{}, err
	}

	be := u.backend
	if state.detail.Settings.Platform != u.backend.Platform() {
		be, err = backendFor(state.detail.Settings.Platform, nil)
		if err != nil {
			return VerifyReport{}, err
		}
	}

	u.mu.Lock()
	activated := u.activated[p.Digest] || u.activated[state.detail.Plan.Digest]
	u.mu.Unlock()

	detailed, err := be.Verify(ctx, state.detail.Settings, activated, u.inspector)
	if err != nil {
		return VerifyReport{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	outcome := contract.OutcomeVerified
	filesOK := true
	actOK := true
	activationPending := false
	liveObserved := false
	flat := make([]contract.CheckResult, 0, len(detailed))
	for _, dc := range detailed {
		flat = append(flat, dc.Result)
		if !dc.Result.OK {
			outcome = contract.OutcomeFailed
		}
		switch dc.Category {
		case CheckCategoryFile:
			if !dc.Result.OK {
				filesOK = false
			}
		case CheckCategoryActivation:
			if !dc.Result.OK {
				actOK = false
			}
		case CheckCategoryHandover:
			actOK = false
			activationPending = true
		case CheckCategoryObserved:
			liveObserved = true
		case CheckCategoryUnavailable:
		}
	}
	return VerifyReport{
		Result: contract.Result{
			Unit:    u.ID(),
			Outcome: outcome,
			Checks:  flat,
		},
		Checks:            detailed,
		FilesOK:           filesOK,
		Activated:         actOK,
		ActivationPending: activationPending,
		LiveObserved:      liveObserved,
	}, nil
}

// Revert restores every earlier configuration file byte-for-byte with its
// original mode and owner from the receipt-bound pre-apply snapshot. It fails
// closed on a digest mismatch or any intervening operator edit since apply,
// restarts NoMachine when restart activation was used, and removes the
// snapshot file only after every restored file and activation succeed.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}

	tx.Emit(u.nextEvent(contract.StepRevert, contract.EventStepStart, "starting remote-desktop revert"))

	snap, hasDiskSnap, err := u.loadRevertSnapshot(ctx)
	if err != nil {
		return err
	}
	if snap == nil {
		if len(r.Changes) == 0 {
			tx.Emit(u.nextEvent(contract.StepRevert, contract.EventStepEnd, "nothing to revert for remote-desktop"))
			return nil
		}
		return fmt.Errorf("%w: cannot restore %d recorded changes", ErrRevertSnapshotMissing, len(r.Changes))
	}

	if r.PlanDigest != "" && snap.PlanDigest != r.PlanDigest {
		return fmt.Errorf("%w: snapshot holds %s, receipt names %s", ErrRevertDigestMismatch, snap.PlanDigest, r.PlanDigest)
	}

	// Refuse to overwrite intervening operator edits before touching any file.
	if err := u.checkNoInterveningEdits(ctx, snap); err != nil {
		return err
	}

	for _, fsSnap := range snap.Files {
		if fsSnap.Exists {
			perm := fsSnap.Mode
			if perm == 0 {
				perm = defaultConfigPerm
			}
			if err := tx.WriteFile(ctx, fsSnap.Path, fsSnap.Data, perm, fsSnap.Owner); err != nil {
				return fmt.Errorf("revert %s restore %q: %w", u.ID(), fsSnap.Path, err)
			}
		} else {
			if err := tx.Remove(ctx, fsSnap.Path); err != nil {
				return fmt.Errorf("revert %s remove %q: %w", u.ID(), fsSnap.Path, err)
			}
		}
	}

	switch snap.Activation {
	case ActivationRestart:
		if err := u.restartNoMachine(ctx, tx, u.backend.Paths().NXServerBin); err != nil {
			return err
		}
	case ActivationHandover:
		tx.Emit(u.nextEvent(contract.StepRevert, contract.EventHandover,
			"restart NoMachine server to activate reverted configuration: "+restartCommandString(u.backend.Paths().NXServerBin)))
	}

	// Remove the snapshot file last, only after durable file restoration and
	// activation succeed, so an interrupted revert remains resumable.
	if hasDiskSnap || u.hasMemSnapshot() {
		if err := tx.Remove(ctx, u.backend.Paths().SnapshotFile); err != nil {
			return fmt.Errorf("revert %s remove snapshot %q: %w", u.ID(), u.backend.Paths().SnapshotFile, err)
		}
	}

	u.mu.Lock()
	u.memSnapshot = nil
	u.lastApplied = nil
	delete(u.activated, snap.PlanDigest)
	u.lastDigest = ""
	u.mu.Unlock()

	tx.Emit(u.nextEvent(contract.StepRevert, contract.EventStepEnd, "finished remote-desktop revert"))
	return nil
}

// Status reports whether the unit is currently applied and lists any detected
// drift from the last applied settings without echoing raw host values.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}

	u.mu.Lock()
	appliedSettings := u.lastApplied
	lastDig := u.lastDigest
	activated := u.activated[lastDig]
	u.mu.Unlock()

	snapInfo, err := u.inspector.ReadFile(ctx, u.backend.Paths().SnapshotFile)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}

	applied := snapInfo.Exists || appliedSettings != nil
	drift := []string{}
	if appliedSettings != nil {
		checks, err := u.backend.Verify(ctx, *appliedSettings, activated, u.inspector)
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		for _, dc := range checks {
			if !dc.Result.OK || dc.Category == CheckCategoryHandover {
				drift = append(drift, fmt.Sprintf("%s: %s", dc.Result.Name, dc.Result.Detail))
			}
		}
	}

	return contract.Status{
		Unit:    u.ID(),
		Applied: applied,
		Drift:   drift,
	}, nil
}

// FormatPlan renders a concise, plain-text summary of d suitable for plan
// output, showing effective settings, defaults and reasons, activation step,
// warnings, platform gaps, unlock guidance and sources.
func FormatPlan(d PlanDetail) string {
	lines := make([]string, 0, 14)
	lines = append(lines, fmt.Sprintf("Unit: %s (%s)", d.Plan.Unit, d.Settings.Platform))
	modeSource := valueSourceExplicit
	if d.Settings.ModeFromDefault {
		modeSource = valueSourceDefault
	}
	lines = append(lines, fmt.Sprintf("  remote_desktop.mode = %s (%s: %s)", d.Settings.Mode, modeSource, d.Settings.ModeReason))

	privacySource := valueSourceExplicit
	if d.Settings.PrivacyFromDefault {
		privacySource = valueSourceDefault
	}
	lines = append(lines, fmt.Sprintf("  remote_desktop.privacy = %t (%s: %s)", d.Settings.Privacy, privacySource, d.Settings.PrivacyReason))

	if d.Settings.NoMachineManaged {
		lines = append(lines, fmt.Sprintf("  NoMachine: CreateDisplay %s, EnableScreenBlanking %s, EnableScreenBlankingEffect %s, EnableLockScreen %s",
			nmBool(d.Settings.Mode == ModeVirtual),
			nmBool(d.Settings.ScreenBlanking),
			nmBool(d.Settings.ScreenBlankingEffect),
			nmBool(d.Settings.LockOnDisconnect),
		))
		lines = append(lines, fmt.Sprintf("  Activation: %s (restarting NoMachine disconnects active remote sessions so changes take effect)", d.Settings.Activate))
	}
	if d.Settings.Platform == PlatformLinux && d.Settings.Mode == ModePhysical {
		lines = append(lines, "  Keyring: shares existing console session (CreateDisplay 0); verifies PAM and live daemon count")
	}
	if d.Settings.Platform == PlatformMacOS {
		lines = append(lines, fmt.Sprintf("  macOS Screen Sharing: observed=%t; enabled=%t; remote_management=%t; curtain_available=%t; lock_on_disconnect=%t",
			d.ScreenSharing.Observed,
			d.ScreenSharing.ScreenSharingEnabled,
			d.ScreenSharing.RemoteManagementEnabled,
			d.ScreenSharing.CurtainModeAvailable,
			d.ScreenSharing.LockOnDisconnectConfigured,
		))
	}
	for _, w := range d.Warnings {
		lines = append(lines, "  WARNING: "+w)
	}
	if d.UnlockPath != "" {
		lines = append(lines, "  UNLOCK PATH: "+d.UnlockPath)
	}
	if d.ActivationHandover != "" {
		lines = append(lines, "  RESTART HAND-OFF: "+d.ActivationHandover)
	}
	for _, g := range d.Gaps {
		lines = append(lines, "  GAP: "+g)
	}
	return strings.Join(lines, "\n") + "\n"
}

func (u *Unit) restartNoMachine(ctx context.Context, tx contract.Tx, nxBin string) error {
	res, err := tx.Run(ctx, contract.Command{
		Argv:    []string{nxBin, nxserverRestartArg},
		Timeout: activationTimeout,
	})
	if err != nil {
		return fmt.Errorf("%w: restart %s: %w", ErrActivationFailed, nxBin, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: %s %s exited %d", ErrActivationFailed, nxBin, nxserverRestartArg, res.ExitCode)
	}
	return nil
}

func (u *Unit) checkNoInterveningEdits(ctx context.Context, snap *RevertSnapshot) error {
	for _, fsSnap := range snap.Files {
		cur, err := u.inspector.ReadFile(ctx, fsSnap.Path)
		if err != nil {
			return fmt.Errorf("inspect %s before revert: %w", fsSnap.Path, err)
		}
		if cur.Exists {
			curDigest := digestBytes(cur.Data)
			hasAppliedMeta := fsSnap.HasAppliedMeta || fsSnap.AppliedMode != 0

			matchesApplied := curDigest == fsSnap.AfterDigest
			if matchesApplied {
				switch {
				case hasAppliedMeta:
					matchesApplied = cur.Mode == fsSnap.AppliedMode && cur.Owner == fsSnap.AppliedOwner
				case fsSnap.Exists:
					// Legacy snapshot without AppliedMode/AppliedOwner: derive
					// expected applied metadata from the pre-apply file that
					// Render preserved (mode fallback defaultConfigPerm if 0).
					expectedMode := fsSnap.Mode
					if expectedMode == 0 {
						expectedMode = defaultConfigPerm
					}
					matchesApplied = cur.Mode == expectedMode && cur.Owner == fsSnap.Owner
				}
			}

			preMode := fsSnap.Mode
			if preMode == 0 {
				preMode = defaultConfigPerm
			}
			matchesPreApply := fsSnap.Exists &&
				curDigest == fsSnap.BeforeDigest &&
				cur.Mode == preMode &&
				cur.Owner == fsSnap.Owner

			if !matchesApplied && !matchesPreApply {
				return fmt.Errorf("%w: %s", ErrInterveningEdit, fsSnap.Path)
			}
		} else if fsSnap.Exists {
			// File existed before apply and was written by apply, yet is now
			// missing: an operator or another tool removed it since apply.
			return fmt.Errorf("%w: %s was removed after apply", ErrInterveningEdit, fsSnap.Path)
		}
	}
	return nil
}

func (u *Unit) readExisting(ctx context.Context, paths ConfigPaths) (existingFiles, error) {
	sInfo, err := u.inspector.ReadFile(ctx, paths.ServerCfg)
	if err != nil {
		return existingFiles{}, fmt.Errorf("read %s: %w", paths.ServerCfg, err)
	}
	nInfo, err := u.inspector.ReadFile(ctx, paths.NodeCfg)
	if err != nil {
		return existingFiles{}, fmt.Errorf("read %s: %w", paths.NodeCfg, err)
	}
	return existingFiles{
		server: sInfo,
		node:   nInfo,
	}, nil
}

func (u *Unit) lookupPlan(p contract.Plan) (*plannedState, error) {
	u.mu.Lock()
	st, ok := u.planned[p.Digest]
	if !ok && p.ID != "" {
		st, ok = u.plannedByID[p.ID]
	}
	u.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrPlanUnknown, p.Digest)
	}
	return st, nil
}

func (u *Unit) writeRevertSnapshot(ctx context.Context, tx contract.Tx, snapPath string, digest contract.Digest, activate ActivationMode, files []RenderedFile) error {
	// Keep an existing snapshot only when re-applying the exact same plan
	// digest idempotently; any new plan digest records a fresh pre-apply
	// snapshot bound to the new operation.
	if existing, err := u.inspector.ReadFile(ctx, snapPath); err != nil {
		return fmt.Errorf("read snapshot %s: %w", snapPath, err)
	} else if existing.Exists {
		var prev RevertSnapshot
		if json.Unmarshal(existing.Data, &prev) == nil && prev.Version == snapshotSchemaVersion && prev.PlanDigest == digest {
			return nil
		}
	}

	snap := RevertSnapshot{
		Version:    snapshotSchemaVersion,
		PlanDigest: digest,
		Activation: activate,
		Files:      make([]FileSnapshot, 0, len(files)),
	}
	for _, rf := range files {
		fi, err := u.inspector.ReadFile(ctx, rf.Path)
		if err != nil {
			return fmt.Errorf("snapshot %s: %w", rf.Path, err)
		}
		var beforeDigest contract.Digest
		if fi.Exists {
			beforeDigest = digestBytes(fi.Data)
		}
		snap.Files = append(snap.Files, FileSnapshot{
			Path:           rf.Path,
			Exists:         fi.Exists,
			Mode:           fi.Mode,
			Owner:          fi.Owner,
			HasAppliedMeta: true,
			AppliedMode:    rf.Mode & posixModeMask,
			AppliedOwner:   rf.Owner,
			Data:           bytes.Clone(fi.Data),
			BeforeDigest:   beforeDigest,
			AfterDigest:    digestBytes(rf.Data),
		})
	}

	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal revert snapshot: %w", err)
	}
	raw = append(raw, '\n')
	if err := tx.WriteFile(ctx, snapPath, raw, snapshotFilePerm, u.owner); err != nil {
		return fmt.Errorf("write revert snapshot %q: %w", snapPath, err)
	}

	cp := cloneSnapshot(&snap)
	u.mu.Lock()
	u.memSnapshot = cp
	u.mu.Unlock()
	return nil
}

func (u *Unit) loadRevertSnapshot(ctx context.Context) (*RevertSnapshot, bool, error) {
	snapPath := u.backend.Paths().SnapshotFile
	fi, err := u.inspector.ReadFile(ctx, snapPath)
	if err != nil {
		return nil, false, fmt.Errorf("read snapshot %s: %w", snapPath, err)
	}
	if fi.Exists {
		var snap RevertSnapshot
		if err := json.Unmarshal(fi.Data, &snap); err != nil {
			return nil, true, fmt.Errorf("decode revert snapshot %q: %w", snapPath, err)
		}
		if snap.Version != snapshotSchemaVersion {
			return nil, true, fmt.Errorf("%w: unsupported revert snapshot version %d", ErrInvalidConfig, snap.Version)
		}
		return &snap, true, nil
	}
	u.mu.Lock()
	mem := cloneSnapshot(u.memSnapshot)
	u.mu.Unlock()
	return mem, false, nil
}

func (u *Unit) hasMemSnapshot() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.memSnapshot != nil
}

func (u *Unit) nextEvent(step contract.StepID, kind contract.EventKind, text string) contract.Event {
	u.mu.Lock()
	u.seq++
	seq := u.seq
	u.mu.Unlock()
	return contract.Event{
		Seq:  seq,
		Time: u.now().UTC(),
		Unit: u.ID(),
		Step: step,
		Kind: kind,
		Text: text,
	}
}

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
		Warnings    []string             `json:"warnings,omitempty"`
		Handovers   []string             `json:"handovers,omitempty"`
		Outcome     *contract.Outcome    `json:"outcome"`
	}{
		ID:          p.ID,
		Unit:        p.Unit,
		Changes:     changes,
		NonDefaults: nonDefaults,
		BlockedBy:   blockedBy,
		CannotUndo:  cannotUndo,
		Warnings:    p.Warnings,
		Handovers:   p.Handovers,
		Outcome:     p.Outcome,
	})
	if err != nil {
		return "", fmt.Errorf("marshal plan for digest: %w", err)
	}
	canon, err := jcs.Transform(raw)
	if err != nil {
		return "", fmt.Errorf("canonicalise plan JSON: %w", err)
	}
	return digestBytes(canon), nil
}

func digestBytes(data []byte) contract.Digest {
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func cloneRenderedFiles(in []RenderedFile) []RenderedFile {
	out := make([]RenderedFile, len(in))
	for i, rf := range in {
		out[i] = RenderedFile{
			Path:  rf.Path,
			Data:  bytes.Clone(rf.Data),
			Mode:  rf.Mode,
			Owner: rf.Owner,
			Risk:  rf.Risk,
		}
	}
	return out
}

func cloneSnapshot(in *RevertSnapshot) *RevertSnapshot {
	if in == nil {
		return nil
	}
	out := &RevertSnapshot{
		Version:    in.Version,
		PlanDigest: in.PlanDigest,
		Activation: in.Activation,
		Files:      make([]FileSnapshot, len(in.Files)),
	}
	for i, f := range in.Files {
		out.Files[i] = FileSnapshot{
			Path:           f.Path,
			Exists:         f.Exists,
			Mode:           f.Mode,
			Owner:          f.Owner,
			HasAppliedMeta: f.HasAppliedMeta,
			AppliedMode:    f.AppliedMode,
			AppliedOwner:   f.AppliedOwner,
			Data:           bytes.Clone(f.Data),
			BeforeDigest:   f.BeforeDigest,
			AfterDigest:    f.AfterDigest,
		}
	}
	return out
}
