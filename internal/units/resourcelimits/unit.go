package resourcelimits

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/registry"
)

// Managed paths owned by the macOS resource-limits unit.
const (
	MacOSLaunchdLimitsPlistPath  = "/Library/LaunchDaemons/dev.agent-workstation-kit.resource-limits.plist"
	MacOSAgentServicePolicyPath  = "/Library/Application Support/agent-workstation-kit/agent-service-policy.plist"
	MacOSAgentWorkShellPath      = MacOSWrapperPath
	plistFilePerm                = fs.FileMode(0o644)
	wrapperFilePerm              = fs.FileMode(0o755)
	maxCachedPlans               = 32
	sourceLabelDefault           = "default"
	sourceLabelOverride          = "override"
	checkNameLaunchdLimitsPlist  = contract.CheckName("resource-limits.launchd_limits_plist")
	checkNameAgentServicePolicy  = contract.CheckName("resource-limits.agent_service_policy")
	checkNameAgentWorkShell      = contract.CheckName("resource-limits.agent_work_shell")
	checkNameLaunchdMaxFiles     = contract.CheckName("resource-limits.launchd_maxfiles")
	checkNameLaunchdMaxProc      = contract.CheckName("resource-limits.launchd_maxproc")
	configKeyPolicy              = contract.ConfigKey("resources.policy")
	configKeyReserveFixedGiB     = contract.ConfigKey("resources.reserve_fixed_gib")
	configKeyReservePercent      = contract.ConfigKey("resources.os_memory_reserve_percent")
	configKeyReserveCores        = contract.ConfigKey("resources.reserve_cores")
	configKeyMacOSQoS            = contract.ConfigKey("resources.macos_qos")
	configKeyMacOSNice           = contract.ConfigKey("resources.macos_nice")
	configKeyMacOSProcessType    = contract.ConfigKey("resources.macos_launchd_process_type")
	configKeyMacOSMaxFilesSoft   = contract.ConfigKey("resources.macos_launchd_maxfiles_soft")
	configKeyMacOSMaxFilesHard   = contract.ConfigKey("resources.macos_launchd_maxfiles_hard")
	configKeyMacOSMaxProcSoft    = contract.ConfigKey("resources.macos_launchd_maxproc_soft")
	configKeyMacOSMaxProcHard    = contract.ConfigKey("resources.macos_launchd_maxproc_hard")
	configKeyMacOSWarnAction     = contract.ConfigKey("resources.macos_pressure_warn_action")
	configKeyMacOSCriticalAction = contract.ConfigKey("resources.macos_pressure_critical_action")
	configKeyMachineName         = contract.ConfigKey("identity.hostname")
	configKeyAgentAccount        = contract.ConfigKey("accounts.agent")
)

// Sentinel errors returned by the resource-limits unit.
var (
	// ErrInvalidInput reports invalid configuration or sizing inputs.
	ErrInvalidInput = errors.New("invalid resource-limits input")
	// ErrPlanUnknown reports Apply or Verify called with an unknown PlanID.
	ErrPlanUnknown = errors.New("unknown resource-limits plan")
	// ErrPlanDrifted reports host drift detected before apply or revert.
	ErrPlanDrifted = errors.New("host state drifted from recorded resource-limits plan")
	// ErrBackupMissing reports a missing or unreadable pre-apply backup during revert.
	ErrBackupMissing = errors.New("resource-limits revert backup missing")
	// ErrUnsupportedOS reports an operation requested for an unsupported OS.
	ErrUnsupportedOS = errors.New("unsupported operating system for resource-limits")
)

// BackupReader is an optional backup lookup interface for test transactions
// that do not implement contract.FileTx.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// StateBackupReader is an optional interface supplying prior state-key values
// captured before apply so Revert can restore launchd limits cleanly.
type StateBackupReader interface {
	StateBackup(ref contract.BackupRef, key contract.StateKey) (contract.State, bool)
}

// AppliedLimit describes one resource control shown in `plan`.
type AppliedLimit struct {
	Name       string `json:"name"`
	Value      string `json:"value"`
	Source     string `json:"source"`
	Reason     string `json:"reason"`
	IsOverride bool   `json:"is_override"`
}

// CapabilityGap records one OS limitation surfaced in `plan` (ADR 0005 section 8a).
type CapabilityGap struct {
	Capability string `json:"capability"`
	Gap        string `json:"gap"`
	Mitigation string `json:"mitigation"`
}

// PlanDetail carries the human-readable resource derivations, applied limits,
// recorded capability gaps, and agent-manager shell hand-over alongside a
// contract.Plan.
type PlanDetail struct {
	OS             string             `json:"os"`
	AppliedLimits  []AppliedLimit     `json:"applied_limits"`
	Derivations    []string           `json:"derivations"`
	CapabilityGaps []CapabilityGap    `json:"capability_gaps"`
	Handover       *contract.Handover `json:"handover,omitempty"`
}

// Options configures a resource-limits Unit.
type Options struct {
	// Root prefixes managed file reads when testing against a temporary tree.
	Root string
	// HostOS overrides runtime.GOOS when deciding whether live host probes may
	// execute for a target platform; empty uses runtime.GOOS.
	HostOS         string
	Runner         platform.CommandRunner
	Launchd        *darwin.LaunchdLimitsProvider
	HardwareReader *darwin.HostHardwareReader
	PressureReader *darwin.MemoryPressureReader
	// HostOwner sets the UID/GID passed to tx.WriteFile; defaults to root (0:0).
	HostOwner *contract.Owner
	// AsRoot controls whether macOS baseline probing uses footprint (true) or ps RSS (false).
	AsRoot bool
	// Desktop overrides whether reserve sizing uses the desktop (8 GiB) or headless (2 GiB) role default.
	Desktop *bool
	// BaselineBytes injects a measured non-reclaimable p95 baseline when non-zero.
	BaselineBytes  int64
	BaselineSource string
	Catalog        *registry.ResourceCatalog
}

type resolvedMacOSConfig struct {
	qos            darwin.QoSClass
	nice           int
	processType    darwin.LaunchdProcessType
	maxFiles       darwin.ResourceLimit
	maxProc        darwin.ResourceLimit
	warnAction     darwin.PressureWarnAction
	criticalAction darwin.PressureCriticalAction
	machine        string
	account        string
	nonDefaults    []contract.ConfigKey
	overrideSet    map[contract.ConfigKey]bool
	reserveFixed   *float64
	reservePct     *int
	reserveCores   *int
}

type cachedPlan struct {
	osName         string
	offlinePreview bool
	cfg            resolvedMacOSConfig
	limitsPlist    []byte
	policyPlist    []byte
	wrapperData    []byte
	beforeFiles    map[string]fileSnapshot
	beforeState    map[contract.StateKey]string
	detail         PlanDetail
}

type fileSnapshot struct {
	exists  bool
	regular bool
	symlink bool
	mode    fs.FileMode
	data    []byte
}

// Unit implements contract.Unit for contract.UnitResourceLimits (EPC-010, TSK-032).
type Unit struct {
	opts     Options
	launchd  *darwin.LaunchdLimitsProvider
	hardware *darwin.HostHardwareReader
	pressure *darwin.MemoryPressureReader

	mu    sync.Mutex
	plans map[contract.PlanID]cachedPlan
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a resource-limits Unit with opts.
func New(opts Options) *Unit {
	launchdProv := opts.Launchd
	if launchdProv == nil {
		launchdProv = &darwin.LaunchdLimitsProvider{Runner: opts.Runner}
	}
	hwReader := opts.HardwareReader
	if hwReader == nil {
		hwReader = &darwin.HostHardwareReader{Runner: opts.Runner}
	}
	pressReader := opts.PressureReader
	if pressReader == nil {
		pressReader = &darwin.MemoryPressureReader{Runner: opts.Runner}
	}
	return &Unit{
		opts:     opts,
		launchd:  launchdProv,
		hardware: hwReader,
		pressure: pressReader,
		plans:    make(map[contract.PlanID]cachedPlan),
	}
}

// ID returns contract.UnitResourceLimits.
func (u *Unit) ID() contract.UnitID { return contract.UnitResourceLimits }

// LaunchdProvider returns the unit's LaunchdLimitsProvider for engine wiring.
func (u *Unit) LaunchdProvider() *darwin.LaunchdLimitsProvider { return u.launchd }

// Describe returns static metadata, owned paths, and owned state keys for the
// resource-limits unit.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	return contract.Description{
		Unit:         u.ID(),
		Scope:        contract.ScopeRoot,
		DependsOn:    []contract.UnitID{contract.UnitBaseline},
		Capabilities: []contract.Capability{"launchd", capTaskpolicy},
		OwnedPaths: []string{
			MacOSLaunchdLimitsPlistPath,
			MacOSAgentServicePolicyPath,
			MacOSAgentWorkShellPath,
		},
		OwnedStateKeys: []contract.StateKey{
			darwin.LaunchdLimitKeyMaxFiles,
			darwin.LaunchdLimitKeyMaxProc,
		},
		Irreversible: []string{},
		DeclaredEnv:  []string{},
	}, nil
}

// Plan computes the unit's contract.Plan for in.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	plan, _, err := u.PlanDetailed(ctx, in)
	return plan, err
}

// PlanDetailed computes both the contract.Plan and the structured PlanDetail
// showing applied limits, sizing derivations, recorded capability gaps, and
// the agent-manager terminal-shell hand-over.
func (u *Unit) PlanDetailed(ctx context.Context, in contract.Inputs) (contract.Plan, PlanDetail, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, PlanDetail{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	cat, err := u.catalog()
	if err != nil {
		return contract.Plan{}, PlanDetail{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	normOS, err := normaliseOS(in.Platform.OS)
	if err != nil {
		return contract.Plan{}, PlanDetail{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	cfg, err := resolveConfig(cat.Defaults, in.Config)
	if err != nil {
		return contract.Plan{}, PlanDetail{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	if normOS == osNameLinux {
		return u.planLinux(cat, cfg)
	}
	return u.planDarwin(ctx, cat, cfg)
}

func (u *Unit) planLinux(cat *registry.ResourceCatalog, cfg resolvedMacOSConfig) (contract.Plan, PlanDetail, error) {
	ho, err := AgentManagerShellHandover(HandoverOptions{
		OS:      osNameLinux,
		Machine: cfg.machine,
		Account: cfg.account,
	})
	if err != nil {
		return contract.Plan{}, PlanDetail{}, fmt.Errorf("build linux handover: %w", err)
	}
	detail := PlanDetail{
		OS: osNameLinux,
		AppliedLimits: []AppliedLimit{
			{
				Name:   "resources.policy",
				Value:  cat.Defaults.Policy,
				Source: sourceLabelDefault,
				Reason: "Reserve-based memory and CPU ceiling for agent-work.slice on Linux.",
			},
			{
				Name:   "resources.cpu_weight",
				Value:  strconv.Itoa(cat.Defaults.CPUWeight),
				Source: sourceLabelDefault,
				Reason: "Lower CPU weight for agent.slice relative to desktop slices (100).",
			},
			{
				Name:   "resources.oomd_pressure_percent",
				Value:  strconv.Itoa(cat.Defaults.OOMDPressurePercent) + "%",
				Source: sourceLabelDefault,
				Reason: "systemd-oomd memory pressure limit for agent-work.slice.",
			},
		},
		Derivations: []string{
			fmt.Sprintf("Fixed reserve defaults: %d GiB desktop / %d GiB headless + %d%% of RAM (ADR 0005 section 7a).",
				cat.Defaults.ReserveFixedDesktopGiB, cat.Defaults.ReserveFixedHeadlessGiB, cat.Defaults.ReserveRAMPercent),
		},
		CapabilityGaps: []CapabilityGap{
			{
				Capability: capAgentTerminalShell,
				Gap:        "Orca has no settings CLI on Linux, so terminalDefaultShell cannot be scripted.",
				Mitigation: "Follow the printed hand-over to set " + LinuxWrapperPath + " and run its verify command.",
			},
		},
		Handover: &ho,
	}
	digest := digestStrings("linux", cfg.machine, cfg.account, cat.Defaults.Policy)
	return contract.Plan{
		ID:          contract.PlanID("resource-limits-linux-" + string(digest[:12])),
		Unit:        u.ID(),
		Digest:      digest,
		Changes:     []contract.Change{},
		NonDefaults: cfg.nonDefaults,
		BlockedBy:   []string{},
		CannotUndo:  []string{},
	}, detail, nil
}

func (u *Unit) planDarwin(ctx context.Context, cat *registry.ResourceCatalog, cfg resolvedMacOSConfig) (contract.Plan, PlanDetail, error) {
	limitsPlist, err := darwin.RenderLaunchdLimitsPlist(darwin.DefaultResourceLimitsLabel, cfg.maxFiles, cfg.maxProc)
	if err != nil {
		return contract.Plan{}, PlanDetail{}, fmt.Errorf("render launchd limits plist: %w", err)
	}
	policyPlist, err := darwin.RenderAgentServicePolicyPlist(darwin.DefaultAgentServicePolicyLabel, cfg.processType, cfg.nice, cfg.maxFiles, cfg.maxProc)
	if err != nil {
		return contract.Plan{}, PlanDetail{}, fmt.Errorf("render agent-service policy plist: %w", err)
	}
	wrapperData, err := darwin.RenderAgentWorkWrapper(cfg.qos, cfg.nice)
	if err != nil {
		return contract.Plan{}, PlanDetail{}, fmt.Errorf("render macOS agent-work wrapper: %w", err)
	}

	liveProbe := u.canProbeDarwinLive()
	offlinePreview := !liveProbe

	beforeFiles := make(map[string]fileSnapshot, 3)
	fileSpecs := []struct {
		path string
		data []byte
	}{
		{MacOSLaunchdLimitsPlistPath, limitsPlist},
		{MacOSAgentServicePolicyPath, policyPlist},
		{MacOSAgentWorkShellPath, wrapperData},
	}
	changes := make([]contract.Change, 0, 5)
	for _, fsSpec := range fileSpecs {
		var snap fileSnapshot
		if liveProbe || u.opts.Root != "" {
			var readErr error
			snap, readErr = u.readManagedFile(fsSpec.path)
			if readErr != nil {
				return contract.Plan{}, PlanDetail{}, fmt.Errorf("inspect %s: %w", fsSpec.path, readErr)
			}
			if snap.exists && (snap.symlink || !snap.regular) {
				return contract.Plan{}, PlanDetail{}, fmt.Errorf("%w: %s is a symlink or non-regular file", ErrInvalidInput, fsSpec.path)
			}
		}
		beforeFiles[fsSpec.path] = snap
		changes = append(changes, buildFileChange(fsSpec.path, snap, fsSpec.data))
	}

	beforeState := make(map[contract.StateKey]string, 2)
	stateSpecs := []struct {
		key  contract.StateKey
		want string
	}{
		{darwin.LaunchdLimitKeyMaxFiles, cfg.maxFiles.FormatState()},
		{darwin.LaunchdLimitKeyMaxProc, cfg.maxProc.FormatState()},
	}
	for _, stSpec := range stateSpecs {
		if offlinePreview {
			changes = append(changes, contract.Change{
				Target: string(stSpec.key),
				Action: contract.ActionSet,
				After:  digestBytes([]byte(stSpec.want)),
				Risk:   contract.RiskMedium,
			})
			continue
		}
		cur, readErr := u.launchd.Read(ctx, stSpec.key)
		if readErr != nil {
			return contract.Plan{}, PlanDetail{}, fmt.Errorf("read %s: %w", stSpec.key, readErr)
		}
		beforeState[stSpec.key] = cur.Value
		changes = append(changes, buildStateChange(string(stSpec.key), cur.Value, stSpec.want))
	}

	derivations := u.buildDarwinDerivations(ctx, cfg, liveProbe)
	appliedLimits := buildDarwinAppliedLimits(cat, cfg)
	gaps := darwinCapabilityGaps()
	ho, err := AgentManagerShellHandover(HandoverOptions{
		OS:      osNameDarwin,
		Machine: cfg.machine,
		Account: cfg.account,
		QoS:     cfg.qos,
		Nice:    IntPtr(cfg.nice),
	})
	if err != nil {
		return contract.Plan{}, PlanDetail{}, fmt.Errorf("build macOS handover: %w", err)
	}

	detail := PlanDetail{
		OS:             osNameDarwin,
		AppliedLimits:  appliedLimits,
		Derivations:    derivations,
		CapabilityGaps: gaps,
		Handover:       &ho,
	}

	cp := cachedPlan{
		osName:         osNameDarwin,
		offlinePreview: offlinePreview,
		cfg:            cfg,
		limitsPlist:    limitsPlist,
		policyPlist:    policyPlist,
		wrapperData:    wrapperData,
		beforeFiles:    beforeFiles,
		beforeState:    beforeState,
		detail:         detail,
	}
	planID, planDigest := computeDarwinPlanID(cp, changes)
	u.cachePlan(planID, cp)

	return contract.Plan{
		ID:          planID,
		Unit:        u.ID(),
		Digest:      planDigest,
		Changes:     changes,
		NonDefaults: cfg.nonDefaults,
		BlockedBy:   []string{},
		CannotUndo:  []string{},
	}, detail, nil
}

// Apply writes the macOS launchd limits plist, agent-service policy plist, and
// agent-work wrapper through tx.WriteFile, and applies launchctl limit
// maxfiles and maxproc through tx.SetState.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	cp, err := u.lookupPlan(p.ID)
	if err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if cp.osName != osNameDarwin {
		return fmt.Errorf("apply %s: %w: %s", u.ID(), ErrUnsupportedOS, cp.osName)
	}
	if cp.offlinePreview {
		return fmt.Errorf("apply %s: %w: cannot apply off-Mac preview plan on host OS %s", u.ID(), ErrUnsupportedOS, u.hostOS())
	}

	// Pre-apply drift check before mutating anything.
	for path, planned := range cp.beforeFiles {
		cur, readErr := u.readManagedFile(path)
		if readErr != nil {
			return fmt.Errorf("apply %s: read %s: %w", u.ID(), path, readErr)
		}
		if cur.exists != planned.exists || cur.regular != planned.regular || cur.symlink != planned.symlink || !bytes.Equal(cur.data, planned.data) {
			return fmt.Errorf("apply %s: %w: %s changed since plan", u.ID(), ErrPlanDrifted, path)
		}
	}
	for key, plannedVal := range cp.beforeState {
		cur, readErr := u.launchd.Read(ctx, key)
		if readErr != nil {
			return fmt.Errorf("apply %s: read %s: %w", u.ID(), key, readErr)
		}
		if cur.Value != plannedVal {
			return fmt.Errorf("apply %s: %w: %s changed from %q to %q since plan", u.ID(), ErrPlanDrifted, key, plannedVal, cur.Value)
		}
	}

	owner := contract.Owner{UID: 0, GID: 0}
	if u.opts.HostOwner != nil {
		owner = *u.opts.HostOwner
	}

	for _, item := range []struct {
		path string
		data []byte
		perm fs.FileMode
	}{
		{MacOSLaunchdLimitsPlistPath, cp.limitsPlist, plistFilePerm},
		{MacOSAgentServicePolicyPath, cp.policyPlist, plistFilePerm},
		{MacOSAgentWorkShellPath, cp.wrapperData, wrapperFilePerm},
	} {
		before := cp.beforeFiles[item.path]
		if before.exists && bytes.Equal(before.data, item.data) {
			continue
		}
		if err := tx.WriteFile(ctx, item.path, item.data, item.perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), item.path, err)
		}
	}

	for _, st := range []struct {
		key  contract.StateKey
		want string
	}{
		{darwin.LaunchdLimitKeyMaxFiles, cp.cfg.maxFiles.FormatState()},
		{darwin.LaunchdLimitKeyMaxProc, cp.cfg.maxProc.FormatState()},
	} {
		if cp.beforeState[st.key] == st.want {
			continue
		}
		if err := tx.SetState(ctx, u.launchd, st.key, contract.State{Value: st.want}); err != nil {
			return fmt.Errorf("apply %s: set %s: %w", u.ID(), st.key, err)
		}
	}

	tx.Emit(contract.Event{
		Unit: u.ID(),
		Kind: contract.EventHandover,
		Text: "macOS launchd limits, ProcessType policy plist and agent-work wrapper applied; complete the Orca terminal-shell hand-over",
	})
	return nil
}

// Verify checks every managed macOS file and live launchctl limit against p.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	cp, err := u.lookupPlan(p.ID)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if cp.offlinePreview {
		return contract.Result{}, fmt.Errorf("verify %s: %w: cannot verify off-Mac preview plan on host OS %s", u.ID(), ErrUnsupportedOS, u.hostOS())
	}

	checks := make([]contract.CheckResult, 0, 5)
	allOK := true

	checkFile := func(name contract.CheckName, path string, want []byte, wantExec bool) error {
		cur, readErr := u.readManagedFile(path)
		if readErr != nil {
			return fmt.Errorf("verify %s: read %s: %w", u.ID(), path, readErr)
		}
		ok := cur.exists && cur.regular && !cur.symlink && bytes.Equal(cur.data, want)
		if ok && wantExec && cur.mode&0o111 == 0 {
			ok = false
		}
		detail := "ok"
		if !ok {
			allOK = false
			detail = path + " missing, mode invalid, or differs from planned content"
		}
		checks = append(checks, contract.CheckResult{Name: name, OK: ok, Detail: detail})
		return nil
	}

	if err := checkFile(checkNameLaunchdLimitsPlist, MacOSLaunchdLimitsPlistPath, cp.limitsPlist, false); err != nil {
		return contract.Result{}, err
	}
	if err := checkFile(checkNameAgentServicePolicy, MacOSAgentServicePolicyPath, cp.policyPlist, false); err != nil {
		return contract.Result{}, err
	}
	if err := checkFile(checkNameAgentWorkShell, MacOSAgentWorkShellPath, cp.wrapperData, true); err != nil {
		return contract.Result{}, err
	}

	checkLimit := func(name contract.CheckName, key contract.StateKey, want string) error {
		cur, readErr := u.launchd.Read(ctx, key)
		if readErr != nil {
			return fmt.Errorf("verify %s: read %s: %w", u.ID(), key, readErr)
		}
		ok := cur.Value == want
		detail := "ok"
		if !ok {
			allOK = false
			detail = fmt.Sprintf("%s=%q, want %q", key, cur.Value, want)
		}
		checks = append(checks, contract.CheckResult{Name: name, OK: ok, Detail: detail})
		return nil
	}

	if err := checkLimit(checkNameLaunchdMaxFiles, darwin.LaunchdLimitKeyMaxFiles, cp.cfg.maxFiles.FormatState()); err != nil {
		return contract.Result{}, err
	}
	if err := checkLimit(checkNameLaunchdMaxProc, darwin.LaunchdLimitKeyMaxProc, cp.cfg.maxProc.FormatState()); err != nil {
		return contract.Result{}, err
	}

	outcome := contract.OutcomeVerified
	if !allOK {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert pre-validates post-apply drift and required backups before mutating
// anything, then restores backed-up files, removes created files, and restores
// previous launchd limits in reverse order. It is idempotent if resumed after
// an interruption.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	if r.Unit != u.ID() {
		return fmt.Errorf("revert %s: %w: receipt is for %q", u.ID(), ErrInvalidInput, r.Unit)
	}
	owner := contract.Owner{UID: 0, GID: 0}
	if u.opts.HostOwner != nil {
		owner = *u.opts.HostOwner
	}

	fileTx, _ := tx.(contract.FileTx)
	backupReader, _ := tx.(BackupReader)
	stateBackupReader, _ := tx.(StateBackupReader)

	preloadedFiles := make(map[string][]byte, len(r.Changes))
	preloadedState := make(map[contract.StateKey]contract.State, 2)
	alreadyDone := make([]bool, len(r.Changes))

	// Phase 1: pre-validate every target and backup before any mutation.
	for i, ch := range r.Changes {
		switch {
		case isManagedLaunchdStateKey(ch.Target):
			if ch.Action == contract.ActionNone {
				alreadyDone[i] = true
				continue
			}
			key := contract.StateKey(ch.Target)
			if stateBackupReader == nil {
				return fmt.Errorf("revert %s: %w: no state backup reader for %s", u.ID(), ErrBackupMissing, key)
			}
			origState, ok := stateBackupReader.StateBackup(ch.Backup, key)
			if !ok {
				return fmt.Errorf("revert %s: %w: state backup %s for %s", u.ID(), ErrBackupMissing, ch.Backup, key)
			}
			if ch.Before != "" && digestBytes([]byte(origState.Value)) != ch.Before {
				return fmt.Errorf("revert %s: %w: state backup for %s does not match receipt before digest", u.ID(), ErrPlanDrifted, key)
			}
			cur, err := u.launchd.Read(ctx, key)
			if err != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), key, err)
			}
			if cur.Value == origState.Value {
				alreadyDone[i] = true
				continue
			}
			if ch.After != "" && digestBytes([]byte(cur.Value)) != ch.After {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, key)
			}
			preloadedState[key] = origState

		case ch.Action == contract.ActionCreate:
			cur, err := u.readManagedFile(ch.Target)
			if err != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, err)
			}
			if !cur.exists {
				alreadyDone[i] = true
				continue
			}
			if cur.symlink || !cur.regular || (ch.After != "" && digestBytes(cur.data) != ch.After) {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}

		case ch.Action == contract.ActionReplace:
			orig, err := readFileBackup(ctx, r.RunID, ch, fileTx, backupReader)
			if err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
			if ch.Before != "" && digestBytes(orig) != ch.Before {
				return fmt.Errorf("revert %s: %w: backup for %s does not match receipt before digest", u.ID(), ErrPlanDrifted, ch.Target)
			}
			cur, err := u.readManagedFile(ch.Target)
			if err != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, err)
			}
			if !cur.exists || cur.symlink || !cur.regular {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if bytes.Equal(cur.data, orig) {
				alreadyDone[i] = true
				continue
			}
			if ch.After != "" && digestBytes(cur.data) != ch.After {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			preloadedFiles[ch.Target] = orig
		}
	}

	// Phase 2: apply restorations in reverse order.
	for i := len(r.Changes) - 1; i >= 0; i-- {
		if alreadyDone[i] {
			continue
		}
		ch := r.Changes[i]
		switch {
		case isManagedLaunchdStateKey(ch.Target):
			key := contract.StateKey(ch.Target)
			if err := tx.SetState(ctx, u.launchd, key, preloadedState[key]); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), key, err)
			}
		case ch.Action == contract.ActionCreate:
			if err := tx.Remove(ctx, ch.Target); err != nil {
				return fmt.Errorf("revert %s: remove %s: %w", u.ID(), ch.Target, err)
			}
		case ch.Action == contract.ActionReplace:
			perm := plistFilePerm
			if ch.Target == MacOSAgentWorkShellPath {
				perm = wrapperFilePerm
			}
			if cur, err := u.readManagedFile(ch.Target); err == nil && cur.exists && cur.regular && cur.mode != 0 {
				perm = cur.mode
			}
			if err := tx.WriteFile(ctx, ch.Target, preloadedFiles[ch.Target], perm, owner); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), ch.Target, err)
			}
		}
	}
	return nil
}

// Status reports whether all managed macOS resource-limits files are present
// and notes any partial installation as drift.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	paths := []string{MacOSLaunchdLimitsPlistPath, MacOSAgentServicePolicyPath, MacOSAgentWorkShellPath}
	present := 0
	var missing []string
	for _, p := range paths {
		snap, err := u.readManagedFile(p)
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		if snap.exists && snap.regular && !snap.symlink {
			present++
		} else {
			missing = append(missing, p+" missing")
		}
	}
	drift := []string{}
	if present > 0 && present < len(paths) {
		drift = missing
	}
	return contract.Status{
		Unit:    u.ID(),
		Applied: present == len(paths),
		Drift:   drift,
	}, nil
}

// CheckPressure reads the live macOS memory-pressure level and evaluates the
// configured warn and critical policies (EPC-010 AC-12).
func (u *Unit) CheckPressure(ctx context.Context, cfgMap map[contract.ConfigKey]string) (darwin.PressureDecision, error) {
	if err := ctx.Err(); err != nil {
		return darwin.PressureDecision{}, fmt.Errorf("check pressure: %w", err)
	}
	cat, err := u.catalog()
	if err != nil {
		return darwin.PressureDecision{}, err
	}
	cfg, err := resolveConfig(cat.Defaults, cfgMap)
	if err != nil {
		return darwin.PressureDecision{}, err
	}
	level := u.pressure.ReadLevel(ctx)
	return darwin.EvaluatePressure(level, cfg.warnAction, cfg.criticalAction), nil
}

// FormatPlanPlain renders a contract.Plan and its PlanDetail for plain output.
func FormatPlanPlain(plan contract.Plan, detail PlanDetail) string {
	var b bytes.Buffer
	b.Write(fmt.Appendf(nil, "Unit: %s (%s)\n", plan.Unit, detail.OS))
	b.Write(fmt.Appendf(nil, "Plan ID: %s\n", plan.ID))
	b.Write(fmt.Appendf(nil, "Digest: %s\n", plan.Digest))

	if len(detail.AppliedLimits) > 0 {
		b.WriteString("\nApplied limits:\n")
		for _, lim := range detail.AppliedLimits {
			tag := lim.Source
			if lim.IsOverride {
				tag = "override"
			}
			b.Write(fmt.Appendf(nil, "  - %s = %s [%s]\n    reason: %s\n", lim.Name, lim.Value, tag, lim.Reason))
		}
	}

	if len(detail.Derivations) > 0 {
		b.WriteString("\nReserve and CPU sizing:\n")
		for _, d := range detail.Derivations {
			b.Write(fmt.Appendf(nil, "  - %s\n", d))
		}
	}

	if len(plan.Changes) > 0 {
		b.WriteString("\nPlanned changes:\n")
		for _, ch := range plan.Changes {
			b.Write(fmt.Appendf(nil, "  - %s: %s (risk: %s)\n", ch.Target, ch.Action, ch.Risk))
		}
	}

	if len(detail.CapabilityGaps) > 0 {
		b.WriteString("\nRecorded capability gaps:\n")
		for _, gap := range detail.CapabilityGaps {
			b.Write(fmt.Appendf(nil, "  - %s: %s\n    mitigation: %s\n", gap.Capability, gap.Gap, gap.Mitigation))
		}
	}

	if detail.Handover != nil {
		b.WriteString("\n")
		b.WriteString(FormatHandoverPlain(*detail.Handover))
	}
	return b.String()
}

func (u *Unit) catalog() (*registry.ResourceCatalog, error) {
	if u.opts.Catalog != nil {
		return u.opts.Catalog, nil
	}
	cat, err := registry.LoadEmbeddedResourceCatalog()
	if err != nil {
		return nil, fmt.Errorf("load resource catalog: %w", err)
	}
	return cat, nil
}

func (u *Unit) resolvePath(path string) string {
	if u.opts.Root == "" {
		return path
	}
	return filepath.Join(u.opts.Root, filepath.FromSlash(strings.TrimPrefix(path, "/")))
}

func (u *Unit) readManagedFile(path string) (fileSnapshot, error) {
	realPath := u.resolvePath(path)
	info, err := os.Lstat(realPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileSnapshot{exists: false}, nil
		}
		return fileSnapshot{}, fmt.Errorf("lstat %s: %w", path, err)
	}
	snap := fileSnapshot{
		exists:  true,
		regular: info.Mode().IsRegular(),
		symlink: info.Mode()&os.ModeSymlink != 0,
		mode:    info.Mode().Perm(),
	}
	if !snap.regular || snap.symlink {
		return snap, nil
	}
	data, err := os.ReadFile(realPath) //nolint:gosec // declared unit-owned path under optional test root
	if err != nil {
		return fileSnapshot{}, fmt.Errorf("read %s: %w", path, err)
	}
	snap.data = data
	return snap, nil
}

func (u *Unit) hostOS() string {
	if strings.TrimSpace(u.opts.HostOS) != "" {
		return strings.ToLower(strings.TrimSpace(u.opts.HostOS))
	}
	return runtime.GOOS
}

func (u *Unit) canProbeDarwinLive() bool {
	if u.hostOS() == osNameDarwin {
		return true
	}
	return u.opts.Runner != nil || u.opts.Launchd != nil
}

func (u *Unit) buildDarwinDerivations(ctx context.Context, cfg resolvedMacOSConfig, liveProbe bool) []string {
	if !liveProbe && u.opts.HardwareReader == nil {
		return []string{
			fmt.Sprintf("Off-Mac preview (host OS is %s): skipped live macOS sysctl and launchctl probes; planned file and launchd changes cannot be applied from this host.", u.hostOS()),
		}
	}
	hw, err := u.hardware.ReadHardware(ctx)
	if err != nil {
		return []string{"Reserve sizing unavailable (hardware sysctl unreadable); using macOS priority and launchd limits."}
	}
	desktop := true
	if u.opts.Desktop != nil {
		desktop = *u.opts.Desktop
	}
	var snapshotBytes int64
	var snapshotSource string
	if u.opts.BaselineBytes == 0 {
		excludeUser := cfg.account
		if excludeUser == "" {
			excludeUser = defaultAccountLabel
		}
		if est, baseErr := u.hardware.ReadBaselineEstimateExcluding(ctx, u.opts.AsRoot, excludeUser); baseErr == nil {
			snapshotBytes = est.Bytes
			snapshotSource = est.Source
		}
	}
	sizing, err := ComputeSizing(SizingInputs{
		TotalRAMBytes:          hw.TotalRAMBytes,
		LogicalCPUs:            hw.LogicalCPUs,
		Desktop:                desktop,
		Approximate:            true,
		BaselineSource:         u.opts.BaselineSource,
		MeasuredP95Bytes:       u.opts.BaselineBytes,
		SnapshotBytes:          snapshotBytes,
		SnapshotSource:         snapshotSource,
		OverrideReserveFixed:   cfg.reserveFixed,
		OverrideReservePercent: cfg.reservePct,
		OverrideReserveCores:   cfg.reserveCores,
	})
	if err != nil {
		return []string{"Reserve sizing skipped: " + err.Error()}
	}
	return sizing.Derivations
}

func buildDarwinAppliedLimits(cat *registry.ResourceCatalog, cfg resolvedMacOSConfig) []AppliedLimit {
	srcFor := func(keys ...contract.ConfigKey) (string, bool) {
		for _, k := range keys {
			if cfg.overrideSet[k] {
				return sourceLabelOverride, true
			}
		}
		return sourceLabelDefault, false
	}
	reasonFor := func(key, fallback string) string {
		if e, ok := cat.LookupSetting(key); ok {
			return e.Info.Reason
		}
		return fallback
	}

	mfSrc, mfOv := srcFor(configKeyMacOSMaxFilesSoft, configKeyMacOSMaxFilesHard)
	mpSrc, mpOv := srcFor(configKeyMacOSMaxProcSoft, configKeyMacOSMaxProcHard)
	ptSrc, ptOv := srcFor(configKeyMacOSProcessType)
	qosSrc, qosOv := srcFor(configKeyMacOSQoS, configKeyMacOSNice)
	warnSrc, warnOv := srcFor(configKeyMacOSWarnAction)
	critSrc, critOv := srcFor(configKeyMacOSCriticalAction)

	shellDesc := fmt.Sprintf("taskpolicy -c %s with nice %d (%s)", cfg.qos, cfg.nice, MacOSAgentWorkShellPath)
	switch {
	case !cfg.qos.IsTaskpolicyClamp() && cfg.nice == 0:
		shellDesc = fmt.Sprintf("QoS clamping disabled (default) with nice 0 (renicing disabled) (%s)", MacOSAgentWorkShellPath)
	case !cfg.qos.IsTaskpolicyClamp():
		shellDesc = fmt.Sprintf("QoS clamping disabled (default) with nice %d (%s)", cfg.nice, MacOSAgentWorkShellPath)
	case cfg.nice == 0:
		shellDesc = fmt.Sprintf("taskpolicy -c %s with nice 0 (renicing disabled) (%s)", cfg.qos, MacOSAgentWorkShellPath)
	}

	return []AppliedLimit{
		{
			Name:       "launchd.limit.maxfiles",
			Value:      fmt.Sprintf("%d soft / %d hard", cfg.maxFiles.Soft, cfg.maxFiles.Hard),
			Source:     mfSrc,
			Reason:     reasonFor("macos_launchd_maxfiles_soft", "Raises open-file ceiling for concurrent agent builds."),
			IsOverride: mfOv,
		},
		{
			Name:       "launchd.limit.maxproc",
			Value:      fmt.Sprintf("%d soft / %d hard", cfg.maxProc.Soft, cfg.maxProc.Hard),
			Source:     mpSrc,
			Reason:     reasonFor("macos_launchd_maxproc_soft", "Contains runaway agent process explosions where macOS lacks cgroup TasksMax."),
			IsOverride: mpOv,
		},
		{
			Name:       "resources.macos_launchd_process_type",
			Value:      cfg.processType.String(),
			Source:     ptSrc,
			Reason:     reasonFor("macos_launchd_process_type", "Lowers CPU and I/O priority for agent launchd services."),
			IsOverride: ptOv,
		},
		{
			Name:       "resources.macos_qos / resources.macos_nice",
			Value:      shellDesc,
			Source:     qosSrc,
			Reason:     reasonFor("macos_qos", "Runs agent terminals at utility QoS and nice 5 so the desktop stays responsive."),
			IsOverride: qosOv,
		},
		{
			Name:       "resources.macos_pressure_warn_action",
			Value:      cfg.warnAction.String(),
			Source:     warnSrc,
			Reason:     reasonFor("macos_pressure_warn_action", "Defers new heavy jobs under macOS warn memory pressure."),
			IsOverride: warnOv,
		},
		{
			Name:       "resources.macos_pressure_critical_action",
			Value:      cfg.criticalAction.String(),
			Source:     critSrc,
			Reason:     reasonFor("macos_pressure_critical_action", "Stops newest heavy job under macOS critical memory pressure."),
			IsOverride: critOv,
		},
	}
}

func darwinCapabilityGaps() []CapabilityGap {
	return []CapabilityGap{
		{
			Capability: "Memory ceiling",
			Gap:        "macOS has no per-group memory ceiling or swap cap (ulimit -v and launchd limits do not bound RSS).",
			Mitigation: "Applies launchd maxfiles/maxproc, ProcessType, taskpolicy QoS + nice, and runner memory-pressure admission/stop (warn -> defer-heavy, critical -> stop-newest-heavy).",
		},
		{
			Capability: "CPU quota",
			Gap:        "macOS has no per-group CPU quota equivalent to systemd CPUQuota.",
			Mitigation: "Uses taskpolicy QoS, nice, launchd ProcessType, and runner concurrency slots.",
		},
		{
			Capability: "Reserve baseline",
			Gap:        "macOS has no cgroup baseline; process memory readings are approximate.",
			Mitigation: "Uses footprint in root audits and ps RSS (excluding the agent account) for user snapshots, both labelled approximate and informational until a p95 baseline is recorded.",
		},
		{
			Capability: "/tmp",
			Gap:        "none (/tmp is already disk-backed on macOS).",
			Mitigation: "Report only; no mount change required.",
		},
		{
			Capability: capAgentTerminalShell,
			Gap:        "Orca has no settings CLI on macOS, so terminalDefaultShell cannot be scripted.",
			Mitigation: "Follow the printed hand-over to set " + MacOSAgentWorkShellPath + " and run its verify command.",
		},
	}
}

func resolveConfig(def registry.ResourceDefaults, cfgMap map[contract.ConfigKey]string) (resolvedMacOSConfig, error) {
	out := resolvedMacOSConfig{
		qos:            darwin.QoSClass(def.MacOSQoS),
		nice:           def.MacOSNice,
		processType:    darwin.LaunchdProcessType(def.MacOSLaunchdProcessType),
		maxFiles:       darwin.ResourceLimit{Soft: def.MacOSLaunchdMaxFilesSoft, Hard: def.MacOSLaunchdMaxFilesHard},
		maxProc:        darwin.ResourceLimit{Soft: def.MacOSLaunchdMaxProcSoft, Hard: def.MacOSLaunchdMaxProcHard},
		warnAction:     darwin.PressureWarnAction(def.MacOSPressureWarnAction),
		criticalAction: darwin.PressureCriticalAction(def.MacOSPressureCriticalAction),
		overrideSet:    map[contract.ConfigKey]bool{},
		nonDefaults:    []contract.ConfigKey{},
	}

	markOverride := func(k contract.ConfigKey) {
		if !out.overrideSet[k] {
			out.overrideSet[k] = true
			out.nonDefaults = append(out.nonDefaults, k)
		}
	}

	if v, ok := cfgMap[configKeyPolicy]; ok && strings.TrimSpace(v) != "" {
		if strings.TrimSpace(v) != def.Policy {
			return resolvedMacOSConfig{}, fmt.Errorf("%w: unsupported resources.policy %q", ErrInvalidInput, v)
		}
	}
	if v, ok := cfgMap[configKeyMachineName]; ok {
		out.machine = strings.TrimSpace(v)
	}
	if v, ok := cfgMap[configKeyAgentAccount]; ok {
		out.account = strings.TrimSpace(v)
	}
	if v, ok := cfgMap[configKeyMacOSQoS]; ok && strings.TrimSpace(v) != "" {
		q := darwin.QoSClass(strings.TrimSpace(v))
		if !q.Valid() {
			return resolvedMacOSConfig{}, fmt.Errorf("%w: invalid resources.macos_qos %q", ErrInvalidInput, v)
		}
		if q != out.qos {
			markOverride(configKeyMacOSQoS)
		}
		out.qos = q
	}
	if v, ok := cfgMap[configKeyMacOSNice]; ok && strings.TrimSpace(v) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 0 || n > 20 {
			return resolvedMacOSConfig{}, fmt.Errorf("%w: invalid resources.macos_nice %q (want 0..20)", ErrInvalidInput, v)
		}
		if n != out.nice {
			markOverride(configKeyMacOSNice)
		}
		out.nice = n
	}
	if v, ok := cfgMap[configKeyMacOSProcessType]; ok && strings.TrimSpace(v) != "" {
		pt := darwin.LaunchdProcessType(strings.TrimSpace(v))
		if !pt.Valid() {
			return resolvedMacOSConfig{}, fmt.Errorf("%w: invalid resources.macos_launchd_process_type %q", ErrInvalidInput, v)
		}
		if pt != out.processType {
			markOverride(configKeyMacOSProcessType)
		}
		out.processType = pt
	}
	if v, ok := cfgMap[configKeyMacOSMaxFilesSoft]; ok && strings.TrimSpace(v) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 1 {
			return resolvedMacOSConfig{}, fmt.Errorf("%w: invalid resources.macos_launchd_maxfiles_soft %q", ErrInvalidInput, v)
		}
		if n != out.maxFiles.Soft {
			markOverride(configKeyMacOSMaxFilesSoft)
		}
		out.maxFiles.Soft = n
	}
	if v, ok := cfgMap[configKeyMacOSMaxFilesHard]; ok && strings.TrimSpace(v) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 1 {
			return resolvedMacOSConfig{}, fmt.Errorf("%w: invalid resources.macos_launchd_maxfiles_hard %q", ErrInvalidInput, v)
		}
		if n != out.maxFiles.Hard {
			markOverride(configKeyMacOSMaxFilesHard)
		}
		out.maxFiles.Hard = n
	}
	if v, ok := cfgMap[configKeyMacOSMaxProcSoft]; ok && strings.TrimSpace(v) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 1 {
			return resolvedMacOSConfig{}, fmt.Errorf("%w: invalid resources.macos_launchd_maxproc_soft %q", ErrInvalidInput, v)
		}
		if n != out.maxProc.Soft {
			markOverride(configKeyMacOSMaxProcSoft)
		}
		out.maxProc.Soft = n
	}
	if v, ok := cfgMap[configKeyMacOSMaxProcHard]; ok && strings.TrimSpace(v) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 1 {
			return resolvedMacOSConfig{}, fmt.Errorf("%w: invalid resources.macos_launchd_maxproc_hard %q", ErrInvalidInput, v)
		}
		if n != out.maxProc.Hard {
			markOverride(configKeyMacOSMaxProcHard)
		}
		out.maxProc.Hard = n
	}
	if v, ok := cfgMap[configKeyMacOSWarnAction]; ok && strings.TrimSpace(v) != "" {
		a := darwin.PressureWarnAction(strings.TrimSpace(v))
		if !a.Valid() {
			return resolvedMacOSConfig{}, fmt.Errorf("%w: invalid resources.macos_pressure_warn_action %q", ErrInvalidInput, v)
		}
		if a != out.warnAction {
			markOverride(configKeyMacOSWarnAction)
		}
		out.warnAction = a
	}
	if v, ok := cfgMap[configKeyMacOSCriticalAction]; ok && strings.TrimSpace(v) != "" {
		a := darwin.PressureCriticalAction(strings.TrimSpace(v))
		if !a.Valid() {
			return resolvedMacOSConfig{}, fmt.Errorf("%w: invalid resources.macos_pressure_critical_action %q", ErrInvalidInput, v)
		}
		if a != out.criticalAction {
			markOverride(configKeyMacOSCriticalAction)
		}
		out.criticalAction = a
	}
	if v, ok := cfgMap[configKeyReserveFixedGiB]; ok && strings.TrimSpace(v) != "" {
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil || f <= 0 {
			return resolvedMacOSConfig{}, fmt.Errorf("%w: invalid resources.reserve_fixed_gib %q", ErrInvalidInput, v)
		}
		out.reserveFixed = &f
		markOverride(configKeyReserveFixedGiB)
	}
	if v, ok := cfgMap[configKeyReservePercent]; ok && strings.TrimSpace(v) != "" {
		p, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || p < 5 || p > 50 {
			return resolvedMacOSConfig{}, fmt.Errorf("%w: invalid resources.os_memory_reserve_percent %q", ErrInvalidInput, v)
		}
		out.reservePct = &p
		markOverride(configKeyReservePercent)
	}
	if v, ok := cfgMap[configKeyReserveCores]; ok && strings.TrimSpace(v) != "" {
		c, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || c < 0 || c > 1024 {
			return resolvedMacOSConfig{}, fmt.Errorf("%w: invalid resources.reserve_cores %q", ErrInvalidInput, v)
		}
		out.reserveCores = &c
		markOverride(configKeyReserveCores)
	}

	if err := out.maxFiles.Validate(); err != nil {
		return resolvedMacOSConfig{}, fmt.Errorf("%w: maxfiles: %w", ErrInvalidInput, err)
	}
	if err := out.maxProc.Validate(); err != nil {
		return resolvedMacOSConfig{}, fmt.Errorf("%w: maxproc: %w", ErrInvalidInput, err)
	}
	slices.Sort(out.nonDefaults)
	return out, nil
}

func (u *Unit) cachePlan(id contract.PlanID, cp cachedPlan) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, exists := u.plans[id]; !exists {
		if len(u.order) >= maxCachedPlans {
			delete(u.plans, u.order[0])
			u.order = u.order[1:]
		}
		u.order = append(u.order, id)
	}
	u.plans[id] = cp
}

func (u *Unit) lookupPlan(id contract.PlanID) (cachedPlan, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	cp, ok := u.plans[id]
	if !ok {
		return cachedPlan{}, fmt.Errorf("%w: %s", ErrPlanUnknown, id)
	}
	return cp, nil
}

func isManagedLaunchdStateKey(target string) bool {
	return target == string(darwin.LaunchdLimitKeyMaxFiles) || target == string(darwin.LaunchdLimitKeyMaxProc)
}

func readFileBackup(ctx context.Context, runID contract.RunID, ch contract.AppliedChange, fileTx contract.FileTx, backupReader BackupReader) ([]byte, error) {
	if fileTx != nil && runID != "" {
		data, err := fileTx.ReadBackup(ctx, runID, ch.Target)
		if err == nil && data != nil {
			return data, nil
		}
	}
	if backupReader != nil {
		if data, ok := backupReader.Backup(ch.Backup); ok {
			return data, nil
		}
	}
	return nil, fmt.Errorf("%w: backup %s for %s", ErrBackupMissing, ch.Backup, ch.Target)
}

func buildFileChange(target string, before fileSnapshot, want []byte) contract.Change {
	after := digestBytes(want)
	if !before.exists {
		return contract.Change{Target: target, Action: contract.ActionCreate, After: after, Risk: contract.RiskMedium}
	}
	beforeDig := digestBytes(before.data)
	if beforeDig == after {
		return contract.Change{Target: target, Action: contract.ActionNone, Before: beforeDig, After: after, Risk: contract.RiskLow}
	}
	return contract.Change{Target: target, Action: contract.ActionReplace, Before: beforeDig, After: after, Risk: contract.RiskMedium}
}

func buildStateChange(target, before, want string) contract.Change {
	beforeDig := digestBytes([]byte(before))
	afterDig := digestBytes([]byte(want))
	if before == want {
		return contract.Change{Target: target, Action: contract.ActionNone, Before: beforeDig, After: afterDig, Risk: contract.RiskLow}
	}
	return contract.Change{Target: target, Action: contract.ActionSet, Before: beforeDig, After: afterDig, Risk: contract.RiskMedium}
}

func computeDarwinPlanID(cp cachedPlan, changes []contract.Change) (contract.PlanID, contract.Digest) {
	h := sha256.New()
	_, _ = h.Write([]byte(cp.osName + "\x00"))
	_, _ = h.Write(cp.limitsPlist)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(cp.policyPlist)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(cp.wrapperData)
	_, _ = h.Write([]byte{0})
	if encoded, err := json.Marshal(changes); err == nil {
		_, _ = h.Write(encoded)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return contract.PlanID("resource-limits-" + sum[:16]), contract.Digest(sum)
}

func digestBytes(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func digestStrings(parts ...string) contract.Digest {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return contract.Digest(hex.EncodeToString(h.Sum(nil)))
}
