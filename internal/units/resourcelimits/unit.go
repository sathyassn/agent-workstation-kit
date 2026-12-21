package resourcelimits

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// Check names reported by Verify.
const (
	CheckSliceFiles          contract.CheckName = "resourcelimits.slice_files"
	CheckEffectiveProperties contract.CheckName = "resourcelimits.effective_properties"
	CheckOOMD                contract.CheckName = "resourcelimits.oomd"
	CheckSwapAndZram         contract.CheckName = "resourcelimits.swap_zram"
	CheckTmpPolicy           contract.CheckName = "resourcelimits.tmp_policy"
	CheckDiskFreeFloors      contract.CheckName = "resourcelimits.disk_free_floors"
	CheckOutsideProcesses    contract.CheckName = "resourcelimits.outside_processes"
	CheckUserOverrides       contract.CheckName = "resourcelimits.user_overrides"
)

const (
	osLinux           = "linux"
	sliceFilePerm     = fs.FileMode(0o644)
	dropInDirPerm     = fs.FileMode(0o755)
	maxCachedPlans    = 32
	oomdTargetName    = string(linux.ProviderOOMD) + ":" + string(linux.OomdServiceStateKey)
	sysctlTargetName  = string(contract.ProviderSysctl) + ":" + string(linux.SwappinessSysctlStateKey)
	tmpMaskTargetName = string(contract.ProviderUnitMasks) + ":" + string(linux.TmpMountMaskStateKey)
	xattrMarker       = "#xattr:"
	skipNonLinux      = "Linux agent-work ceiling runs on Linux only; macOS resource equivalents are handled separately"
	oomdKillPolicy    = "kill"
	checkDetailOK     = "ok"
	rebootItemZram    = "zram"
	rebootItemTmp     = "/tmp"
)

// Host abstracts Linux filesystem, systemd, cgroup, swap, /tmp, disk-usage and
// process inspection so the unit can be tested cleanly on both Linux and macOS
// without touching the real host.
type Host interface {
	Probe(ctx context.Context, agentAccount string) (linux.ResourceHostInfo, error)
	LookupAccount(ctx context.Context, agentAccount string) (linux.AccountInfo, error)
	DiscoverOOMDVendorOverrides(ctx context.Context) ([]string, error)
	ReadFile(ctx context.Context, logicalPath string) (linux.ResourceFileState, error)
	ReadSwappiness(ctx context.Context) (int, bool, error)
	ReadTmpMaskState(ctx context.Context) (string, error)
	DiskUsage(ctx context.Context, logicalPaths []string) ([]linux.DiskUsage, error)
	EnsureDir(ctx context.Context, logicalDir string, perm fs.FileMode) error
	RemoveEmptyDir(ctx context.Context, logicalDir string) error
	Owner(ctx context.Context) (contract.Owner, error)
	ReloadManagers(ctx context.Context, agentAccount string, uid int) error
	EffectiveSliceProperties(ctx context.Context, agentAccount string, uid int) (linux.SliceProperties, error)
	ProcessesOutsideSlice(ctx context.Context, uid int) ([]linux.OutsideProcess, error)
	UserSliceOverrides(ctx context.Context, agentHome string, uid int) ([]linux.UserOverride, error)
}

// BackupReader is the optional backup-lookup capability exposed by in-memory
// test transactions such as contracttest.FakeTx.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// Options configures a resource-limits Unit.
type Options struct {
	// AgentAccount is the fallback agent account when accounts.agent is not set
	// in Plan inputs.
	AgentAccount string
	// Host is the Linux platform adapter (required).
	Host Host
	// OOMDProvider manages systemd-oomd.service state through Tx.SetState.
	OOMDProvider contract.StateProvider
	// SysctlProvider manages live vm.swappiness state through Tx.SetState.
	SysctlProvider contract.StateProvider
	// UnitMaskProvider manages systemd unit masks (tmp.mount) through Tx.SetState.
	UnitMaskProvider contract.StateProvider
}

// PlanDetails exposes the human-readable preview, computed ceiling, disk alerts
// and vendor overrides for a cached PlanID.
type PlanDetails struct {
	AgentAccount    string
	Ceiling         Ceiling
	VendorOverrides []string
	DiskAlerts      []DiskFloorAlert
	Summary         string
}

type plannedFile struct {
	path   string
	want   []byte
	before linux.ResourceFileState
}

type planBundle struct {
	account         linux.AccountInfo
	ceiling         Ceiling
	files           []plannedFile
	vendorPaths     []string
	oomdBefore      string
	oomdNeedsSet    bool
	sysctlManaged   bool
	sysctlBefore    string
	sysctlWant      string
	sysctlNeedsSet  bool
	tmpMaskManaged  bool
	tmpMaskBefore   string
	tmpMaskNeedsSet bool
	tmpIsTmpfs      bool
	diskAlerts      []DiskFloorAlert
	summary         string
}

// Unit implements contract.Unit and engine.RootUnit for
// contract.UnitResourceLimits (EPC-010, TSK-030 and TSK-031).
type Unit struct {
	defaultAgent     string
	host             Host
	oomdProvider     contract.StateProvider
	sysctlProvider   contract.StateProvider
	unitMaskProvider contract.StateProvider

	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a resource-limits Unit.
func New(opts Options) (*Unit, error) {
	if opts.Host == nil {
		return nil, fmt.Errorf("%w: host adapter is required", ErrInvalidConfig)
	}
	if opts.AgentAccount != "" {
		if err := linux.ValidateUnixAccount(opts.AgentAccount); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
		}
	}
	return &Unit{
		defaultAgent:     opts.AgentAccount,
		host:             opts.Host,
		oomdProvider:     opts.OOMDProvider,
		sysctlProvider:   opts.SysctlProvider,
		unitMaskProvider: opts.UnitMaskProvider,
		plans:            make(map[contract.PlanID]planBundle),
	}, nil
}

// ID returns contract.UnitResourceLimits.
func (*Unit) ID() contract.UnitID { return contract.UnitResourceLimits }

// Describe declares every file path and state key the resource-limits unit may touch.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	vendorOverrides, err := u.host.DiscoverOOMDVendorOverrides(ctx)
	if err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	paths := make([]string, 0, 6+len(vendorOverrides))
	paths = append(paths,
		linux.AgentParentSliceDropInPath,
		linux.AgentWorkSlicePath,
		linux.SwappinessSysctlPath,
		linux.ZramGeneratorConfPath,
		linux.TmpCacheProfilePath,
		linux.ResourceFloorsConfPath,
	)
	paths = append(paths, vendorOverrides...)
	slices.Sort(paths)
	paths = slices.Compact(paths)

	return contract.Description{
		Unit:         u.ID(),
		Scope:        contract.ScopeRoot,
		DependsOn:    []contract.UnitID{contract.UnitBaseline},
		Capabilities: []contract.Capability{},
		OwnedPaths:   paths,
		OwnedStateKeys: []contract.StateKey{
			linux.OomdServiceStateKey,
			linux.SwappinessSysctlStateKey,
			linux.TmpMountMaskStateKey,
		},
		Irreversible: []string{},
		DeclaredEnv:  []string{},
	}, nil
}

// PlanDetails returns the computed ceiling, disk alerts and formatted preview
// text for id.
func (u *Unit) PlanDetails(id contract.PlanID) (PlanDetails, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, ok := u.plans[id]
	if !ok {
		return PlanDetails{}, false
	}
	return PlanDetails{
		AgentAccount:    b.account.Name,
		Ceiling:         b.ceiling,
		VendorOverrides: slices.Clone(b.vendorPaths),
		DiskAlerts:      slices.Clone(b.diskAlerts),
		Summary:         b.summary,
	}, true
}

// Plan probes host RAM, CPU cores, role, swap, zram, /tmp, disk usage and
// systemd-oomd status, computes the reserve-based ceiling and policies with
// labelled overrides, and binds each planned change to its before and after
// digests.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	if in.Platform.OS != "" && in.Platform.OS != osLinux {
		outcome := contract.OutcomeSkipped
		sum := digestBytes([]byte("skip:" + in.Platform.OS))
		return contract.Plan{
			ID:          contract.PlanID("resource-limits-skip-" + string(sum[:12])),
			Unit:        u.ID(),
			Digest:      sum,
			Changes:     []contract.Change{},
			NonDefaults: []contract.ConfigKey{},
			BlockedBy:   []string{skipNonLinux},
			CannotUndo:  []string{},
			Outcome:     &outcome,
		}, nil
	}

	b, changes, planID, planDigest, err := u.buildPlan(ctx, in)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	u.cachePlan(planID, b)

	return contract.Plan{
		ID:          planID,
		Unit:        u.ID(),
		Digest:      planDigest,
		Changes:     changes,
		NonDefaults: slices.Clone(b.ceiling.NonDefaults),
		BlockedBy:   []string{},
		CannotUndo:  []string{},
	}, nil
}

func (u *Unit) buildPlan(ctx context.Context, in contract.Inputs) (planBundle, []contract.Change, contract.PlanID, contract.Digest, error) {
	cfg, err := ParseConfig(in.Config, u.defaultAgent)
	if err != nil {
		return planBundle{}, nil, "", "", err
	}
	info, err := u.host.Probe(ctx, cfg.AgentAccount)
	if err != nil {
		return planBundle{}, nil, "", "", fmt.Errorf("%w: %w", ErrPrecondition, err)
	}

	ceiling, err := ComputeCeiling(HostSpec{
		MemTotalKiB:   info.MemTotalKiB,
		CPUCores:      info.CPUCores,
		Role:          info.Role,
		RoleReason:    info.RoleReason,
		OOMDAvailable: info.OOMD.Available,
		FormFactor:    in.FormFactor,
		AgentHomeDir:  info.Account.HomeDir,
		Swap:          info.Swap,
		Tmp:           info.Tmp,
	}, cfg)
	if err != nil {
		return planBundle{}, nil, "", "", err
	}

	type desiredItem struct {
		path string
		data []byte
	}
	desired := []desiredItem{
		{path: linux.AgentParentSliceDropInPath, data: RenderAgentParentDropIn(ceiling)},
		{path: linux.AgentWorkSlicePath, data: RenderAgentWorkSlice(info.Account.Name, ceiling)},
	}
	var vendorPaths []string
	if ceiling.OOMDEnabled {
		vendorPaths = slices.Clone(info.OOMD.VendorOverrides)
		slices.Sort(vendorPaths)
		for _, ov := range vendorPaths {
			desired = append(desired, desiredItem{path: ov, data: RenderOOMDVendorOverride(ov)})
		}
	}
	if ceiling.SwappinessManaged {
		desired = append(desired, desiredItem{
			path: linux.SwappinessSysctlPath,
			data: RenderSwappinessSysctl(ceiling.Swappiness),
		})
	}
	if ceiling.ZramPercent > 0 {
		desired = append(desired, desiredItem{
			path: linux.ZramGeneratorConfPath,
			data: RenderZramGeneratorConf(ceiling.ZramPercent),
		})
	}
	if ceiling.TmpAction == TmpActionRedirectCaches {
		profileData, renderErr := RenderTmpCacheProfile(info.Account.Name, ceiling.TmpCacheTmpDir, ceiling.TmpCacheXDGDir)
		if renderErr != nil {
			return planBundle{}, nil, "", "", renderErr
		}
		desired = append(desired, desiredItem{
			path: linux.TmpCacheProfilePath,
			data: profileData,
		})
	}
	if ceiling.DiskFloorEnabled {
		desired = append(desired, desiredItem{
			path: linux.ResourceFloorsConfPath,
			data: RenderResourceFloorsConf(ceiling),
		})
	}

	files := make([]plannedFile, 0, len(desired))
	changes := make([]contract.Change, 0, len(desired)+3)
	for _, item := range desired {
		st, readErr := u.host.ReadFile(ctx, item.path)
		if readErr != nil {
			return planBundle{}, nil, "", "", fmt.Errorf("read %s: %w", item.path, readErr)
		}
		if st.Exists && (st.Symlink || !st.Regular) {
			return planBundle{}, nil, "", "", fmt.Errorf("%w: %s", ErrUnsafeTarget, item.path)
		}
		files = append(files, plannedFile{path: item.path, want: item.data, before: st})
		changes = append(changes, buildFileChange(item.path, st, item.data))
	}

	oomdBefore := linux.CanonicalOomdState(info.OOMD.Enabled, info.OOMD.Active)
	oomdNeedsSet := false
	if ceiling.OOMDEnabled {
		oomdAction := contract.ActionNone
		if !info.OOMD.Enabled || !info.OOMD.Active {
			oomdNeedsSet = true
			oomdAction = contract.ActionSet
		}
		changes = append(changes, contract.Change{
			Target: oomdTargetName,
			Action: oomdAction,
			Before: digestBytes([]byte(oomdBefore)),
			After:  digestBytes([]byte(linux.OomdStateEnabledActive)),
			Risk:   contract.RiskMedium,
		})
	}

	var (
		sysctlManaged  bool
		sysctlBefore   string
		sysctlWant     string
		sysctlNeedsSet bool
	)
	if ceiling.SwappinessManaged && info.Swap.SwappinessAvailable {
		sysctlManaged = true
		sysctlBefore = strconv.Itoa(info.Swap.Swappiness)
		sysctlWant = strconv.Itoa(ceiling.Swappiness)
		sysctlAction := contract.ActionNone
		if info.Swap.Swappiness != ceiling.Swappiness {
			sysctlNeedsSet = true
			sysctlAction = contract.ActionSet
		}
		changes = append(changes, contract.Change{
			Target: sysctlTargetName,
			Action: sysctlAction,
			Before: digestBytes([]byte(sysctlBefore)),
			After:  digestBytes([]byte(sysctlWant)),
			Risk:   contract.RiskMedium,
		})
	}

	var (
		tmpMaskManaged  bool
		tmpMaskBefore   string
		tmpMaskNeedsSet bool
	)
	if ceiling.TmpAction == TmpActionMaskTmpMount {
		tmpMaskManaged = true
		tmpMaskBefore = linux.TmpMaskStateUnmasked
		tmpMaskAction := contract.ActionSet
		tmpMaskNeedsSet = true
		if info.Tmp.Masked {
			tmpMaskBefore = linux.TmpMaskStateMasked
			tmpMaskAction = contract.ActionNone
			tmpMaskNeedsSet = false
		}
		changes = append(changes, contract.Change{
			Target: tmpMaskTargetName,
			Action: tmpMaskAction,
			Before: digestBytes([]byte(tmpMaskBefore)),
			After:  digestBytes([]byte(linux.TmpMaskStateMasked)),
			Risk:   contract.RiskMedium,
		})
	}

	var diskAlerts []DiskFloorAlert
	if ceiling.DiskFloorEnabled {
		usages, usageErr := u.host.DiskUsage(ctx, monitoredDiskPaths(info.Account.HomeDir, info.Tmp.IsTmpfs))
		if usageErr != nil {
			return planBundle{}, nil, "", "", fmt.Errorf("inspect disk free space: %w", usageErr)
		}
		diskAlerts = EvaluateDiskFloors(usages, ceiling)
	}

	b := planBundle{
		account:         info.Account,
		ceiling:         ceiling,
		files:           files,
		vendorPaths:     vendorPaths,
		oomdBefore:      oomdBefore,
		oomdNeedsSet:    oomdNeedsSet,
		sysctlManaged:   sysctlManaged,
		sysctlBefore:    sysctlBefore,
		sysctlWant:      sysctlWant,
		sysctlNeedsSet:  sysctlNeedsSet,
		tmpMaskManaged:  tmpMaskManaged,
		tmpMaskBefore:   tmpMaskBefore,
		tmpMaskNeedsSet: tmpMaskNeedsSet,
		tmpIsTmpfs:      info.Tmp.IsTmpfs,
		diskAlerts:      diskAlerts,
		summary:         ceiling.FormatPlanWithAlerts(info.Account.Name, len(vendorPaths), diskAlerts),
	}
	planID, planDigest := computePlanID(b)
	return b, changes, planID, planDigest, nil
}

// CheckPreconditions satisfies engine.RootUnit so root plans staged with
// StageRootPlan are validated under the host and journal locks immediately
// before ApplyRoot mutates the host, including across fresh processes with an
// empty in-memory plan cache.
func (u *Unit) CheckPreconditions(ctx context.Context, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("check preconditions %s: %w", u.ID(), err)
	}
	if p.Unit != u.ID() {
		return fmt.Errorf("%w: plan belongs to %q", ErrInvalidConfig, p.Unit)
	}
	if isSkippedPlan(p) {
		return nil
	}
	b, err := u.resolveBundleForApply(ctx, p)
	if err != nil {
		return err
	}
	return u.checkBundlePreconditions(ctx, b)
}

func (u *Unit) resolveBundleForApply(ctx context.Context, p contract.Plan) (planBundle, error) {
	if b, err := u.lookup(p.ID); err == nil {
		return b, nil
	}
	if p.StagedInputs == nil {
		return planBundle{}, fmt.Errorf("%w: %s", ErrPlanUnknown, p.ID)
	}
	b, changes, planID, _, err := u.buildPlan(ctx, *p.StagedInputs)
	if err != nil {
		return planBundle{}, err
	}
	if planID != p.ID || !changesMatchPlan(changes, p.Changes) {
		return planBundle{}, fmt.Errorf("%w: host state no longer matches staged plan %s", ErrPlanDrifted, p.ID)
	}
	u.cachePlan(planID, b)
	return b, nil
}

func (u *Unit) checkBundlePreconditions(ctx context.Context, b planBundle) error {
	for _, f := range b.files {
		if err := verifyFileUnchanged(ctx, u.host, f.path, f.before); err != nil {
			return err
		}
	}
	if b.ceiling.OOMDEnabled && b.oomdNeedsSet && u.oomdProvider == nil {
		return fmt.Errorf("%w: systemd-oomd state provider is required", ErrPrecondition)
	}
	if b.sysctlNeedsSet {
		if u.sysctlProvider == nil {
			return fmt.Errorf("%w: sysctl state provider is required", ErrPrecondition)
		}
		cur, avail, err := u.host.ReadSwappiness(ctx)
		if err != nil {
			return fmt.Errorf("read vm.swappiness: %w", err)
		}
		if !avail || strconv.Itoa(cur) != b.sysctlBefore {
			return fmt.Errorf("%w: vm.swappiness changed since plan", ErrPlanDrifted)
		}
	}
	if b.tmpMaskNeedsSet {
		if u.unitMaskProvider == nil {
			return fmt.Errorf("%w: unit-masks state provider is required", ErrPrecondition)
		}
		cur, err := u.host.ReadTmpMaskState(ctx)
		if err != nil {
			return fmt.Errorf("read tmp.mount mask state: %w", err)
		}
		if cur != b.tmpMaskBefore {
			return fmt.Errorf("%w: tmp.mount mask state changed since plan", ErrPlanDrifted)
		}
	}
	return nil
}

// Apply verifies pre-apply state has not drifted, writes the slice, sysctl,
// zram, /tmp cache and disk-floor files through tx, updates systemd-oomd,
// vm.swappiness and tmp.mount mask states when configured, reloads systemd
// managers, and emits warnings for fallbacks or low disk space.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if p.Unit != u.ID() {
		return fmt.Errorf("%w: %w: plan belongs to %q", contract.ErrApplyPreflight, ErrInvalidConfig, p.Unit)
	}
	if isSkippedPlan(p) {
		return nil
	}
	b, err := u.resolveBundleForApply(ctx, p)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	if err := u.checkBundlePreconditions(ctx, b); err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}

	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
	}

	mutated := false
	for _, f := range b.files {
		if f.before.Exists && bytes.Equal(f.before.Data, f.want) {
			continue
		}
		if err := u.host.EnsureDir(ctx, filepath.Dir(f.path), dropInDirPerm); err != nil {
			return fmt.Errorf("apply %s: ensure dir for %s: %w", u.ID(), f.path, err)
		}
		perm := sliceFilePerm
		if f.before.Exists && f.before.Mode != 0 {
			perm = f.before.Mode
		}
		if err := tx.WriteFile(ctx, f.path, f.want, perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), f.path, err)
		}
		mutated = true
	}

	if b.ceiling.OOMDEnabled && b.oomdNeedsSet {
		if err := tx.SetState(ctx, u.oomdProvider, linux.OomdServiceStateKey, contract.State{Value: linux.OomdStateEnabledActive}); err != nil {
			return fmt.Errorf("apply %s: enable %s: %w", u.ID(), linux.OomdServiceStateKey, err)
		}
		mutated = true
	}
	if b.sysctlNeedsSet {
		if err := tx.SetState(ctx, u.sysctlProvider, linux.SwappinessSysctlStateKey, contract.State{Value: b.sysctlWant}); err != nil {
			return fmt.Errorf("apply %s: set %s: %w", u.ID(), linux.SwappinessSysctlStateKey, err)
		}
		mutated = true
	}
	if b.tmpMaskNeedsSet {
		if err := tx.SetState(ctx, u.unitMaskProvider, linux.TmpMountMaskStateKey, contract.State{Value: linux.TmpMaskStateMasked}); err != nil {
			return fmt.Errorf("apply %s: mask %s: %w", u.ID(), linux.TmpMountMaskStateKey, err)
		}
		mutated = true
	}

	if mutated {
		if err := u.host.ReloadManagers(ctx, b.account.Name, b.account.UID); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}

	var rebootItems []string
	if b.ceiling.ZramPercent > 0 {
		rebootItems = append(rebootItems, rebootItemZram)
	}
	if b.ceiling.TmpAction == TmpActionMaskTmpMount {
		rebootItems = append(rebootItems, rebootItemTmp)
	}
	rebootNote := ""
	if len(rebootItems) > 0 {
		rebootNote = fmt.Sprintf("; %s take(s) effect at the next boot", strings.Join(rebootItems, " and "))
	}
	tx.Emit(contract.Event{
		Kind: contract.EventOutput,
		Text: fmt.Sprintf("applied agent-work ceiling for %s: MemoryMax=%dK MemoryHigh=%dK MemorySwapMax=%dK CPUQuota=%d%% CPUWeight=%d%s",
			b.account.Name, b.ceiling.MemoryMaxKiB, b.ceiling.MemoryHighKiB, b.ceiling.SwapMaxKiB, b.ceiling.CPUQuotaPercent, b.ceiling.CPUWeight, rebootNote),
	})
	if !b.ceiling.OOMDEnabled {
		tx.Emit(contract.Event{
			Kind: contract.EventWarning,
			Text: "oomd fallback: " + b.ceiling.OOMDFallback,
		})
	}
	if b.ceiling.TmpWarning != "" {
		tx.Emit(contract.Event{
			Kind: contract.EventWarning,
			Text: b.ceiling.TmpWarning,
		})
	}
	for _, alert := range b.diskAlerts {
		tx.Emit(contract.Event{
			Kind: contract.EventWarning,
			Text: alert.Message,
		})
	}
	return nil
}

// Verify checks the installed policy files, live effective systemd properties,
// systemd-oomd state, swap/swappiness/zram configuration, /tmp policy, disk
// free-space floors, any agent work started outside agent-work.slice, and any
// user-level override that outranks /etc/systemd/user.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if p.Unit != u.ID() {
		return contract.Result{}, fmt.Errorf("verify %s: %w: plan belongs to %q", u.ID(), ErrInvalidConfig, p.Unit)
	}
	if isSkippedPlan(p) {
		return contract.Result{Unit: u.ID(), Outcome: contract.OutcomeSkipped}, nil
	}
	if b, err := u.lookup(p.ID); err == nil {
		return u.verifyWithBundle(ctx, b)
	}
	return u.verifyFromPlan(ctx, p)
}

func (u *Unit) verifyWithBundle(ctx context.Context, b planBundle) (contract.Result, error) {
	var fileIssues []string
	for _, f := range b.files {
		st, readErr := u.host.ReadFile(ctx, f.path)
		if readErr != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), readErr)
		}
		if !st.Exists || st.Symlink || !st.Regular || !bytes.Equal(st.Data, f.want) {
			fileIssues = append(fileIssues, f.path+" missing, unsafe, or differs from approved plan")
		}
	}

	propIssues := u.verifyEffectiveProperties(ctx, b.account, b.ceiling)
	oomdIssues, oomdDetail := u.verifyOOMD(ctx, b.ceiling.OOMDEnabled, b.ceiling.OOMDFallback)
	swapCheck := u.verifySwapAndZram(ctx, b.ceiling.SwappinessManaged, b.ceiling.Swappiness, b.sysctlManaged, b.ceiling.ZramPercent)
	tmpCheck := u.verifyTmpPolicy(ctx, b.ceiling.TmpAction)
	diskCheck := u.verifyDiskFloors(ctx, b.account.HomeDir, b.tmpIsTmpfs, b.ceiling)
	outsideIssues, overrideIssues, err := u.verifyOutsideAndOverrides(ctx, b.account)
	if err != nil {
		return contract.Result{}, err
	}
	return u.buildVerifyResult(fileIssues, propIssues, oomdIssues, oomdDetail, swapCheck, tmpCheck, diskCheck, outsideIssues, overrideIssues), nil
}

func (u *Unit) verifyFromPlan(ctx context.Context, p contract.Plan) (contract.Result, error) {
	var (
		fileChanges    []contract.Change
		oomdPlanned    bool
		sysctlPlanned  bool
		tmpMaskPlanned bool
		hasWork        bool
		hasParent      bool
	)
	for _, ch := range p.Changes {
		if strings.Contains(ch.Target, xattrMarker) {
			continue
		}
		switch ch.Target {
		case oomdTargetName:
			oomdPlanned = true
			continue
		case sysctlTargetName:
			sysctlPlanned = true
			continue
		case tmpMaskTargetName:
			tmpMaskPlanned = true
			continue
		}
		fileChanges = append(fileChanges, ch)
		if ch.Target == linux.AgentWorkSlicePath {
			hasWork = true
		}
		if ch.Target == linux.AgentParentSliceDropInPath {
			hasParent = true
		}
	}
	if !hasWork || !hasParent {
		return contract.Result{}, fmt.Errorf("verify %s: %w: %s", u.ID(), ErrPlanUnknown, p.ID)
	}

	var (
		fileIssues    []string
		workData      []byte
		parentData    []byte
		sysctlData    []byte
		zramData      []byte
		floorsData    []byte
		hasSysctlFile bool
		hasZramFile   bool
		hasTmpCache   bool
		hasFloorsFile bool
		hintAgent     string
	)
	for _, ch := range fileChanges {
		switch ch.Target {
		case linux.SwappinessSysctlPath:
			hasSysctlFile = true
		case linux.ZramGeneratorConfPath:
			hasZramFile = true
		case linux.TmpCacheProfilePath:
			hasTmpCache = true
		case linux.ResourceFloorsConfPath:
			hasFloorsFile = true
		}
		st, readErr := u.host.ReadFile(ctx, ch.Target)
		if readErr != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), readErr)
		}
		if ch.Target == linux.AgentWorkSlicePath && st.Exists && !st.Symlink && st.Regular {
			hintAgent = parseConditionUser(st.Data)
		}
		valid := st.Exists && !st.Symlink && st.Regular && ch.After != "" && digestBytes(st.Data) == ch.After
		if !valid {
			fileIssues = append(fileIssues, ch.Target+" missing, unsafe, or differs from approved plan")
			continue
		}
		switch ch.Target {
		case linux.AgentWorkSlicePath:
			workData = st.Data
		case linux.AgentParentSliceDropInPath:
			parentData = st.Data
		case linux.SwappinessSysctlPath:
			sysctlData = st.Data
		case linux.ZramGeneratorConfPath:
			zramData = st.Data
		case linux.ResourceFloorsConfPath:
			floorsData = st.Data
		}
	}

	ceiling, parsedAgent, parsedOK := parseApprovedSliceCeiling(workData, parentData, oomdPlanned, p.NonDefaults)
	accountName := parsedAgent
	if accountName == "" && p.StagedInputs != nil {
		if v := strings.TrimSpace(p.StagedInputs.Config[KeyAgentAccount]); v != "" {
			accountName = v
		}
	}
	if accountName == "" {
		accountName = u.defaultAgent
	}
	if accountName == "" {
		accountName = hintAgent
	}
	if accountName == "" {
		return contract.Result{}, fmt.Errorf("verify %s: %w: cannot determine agent account", u.ID(), ErrPrecondition)
	}
	acct, err := u.host.LookupAccount(ctx, accountName)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	var propIssues []string
	if parsedOK {
		propIssues = u.verifyEffectiveProperties(ctx, acct, ceiling)
	} else {
		propIssues = []string{"cannot verify effective properties: installed slice files are missing or differ from approved plan"}
	}

	fallback := oomdFallbackForPlan(p.NonDefaults)
	oomdIssues, oomdDetail := u.verifyOOMD(ctx, oomdPlanned, fallback)

	var (
		wantSwappiness int
		swappinessOK   bool
		wantZramPct    int
	)
	if hasSysctlFile {
		wantSwappiness, swappinessOK = parseSwappinessConf(sysctlData)
	}
	if hasZramFile {
		wantZramPct, _ = parseZramConf(zramData)
	}
	swapCheck := u.verifySwapAndZram(ctx, hasSysctlFile && swappinessOK, wantSwappiness, sysctlPlanned && swappinessOK, wantZramPct)
	if hasSysctlFile && !swappinessOK {
		swapCheck = contract.CheckResult{
			Name:   CheckSwapAndZram,
			OK:     false,
			Detail: linux.SwappinessSysctlPath + " missing or unparseable",
		}
	}

	tmpAction := TmpActionUnchanged
	switch {
	case tmpMaskPlanned:
		tmpAction = TmpActionMaskTmpMount
	case hasTmpCache:
		tmpAction = TmpActionRedirectCaches
	}
	tmpCheck := u.verifyTmpPolicy(ctx, tmpAction)

	var diskCheck contract.CheckResult
	if hasFloorsFile {
		floorCeiling, floorOK := parseResourceFloorsConf(floorsData)
		if !floorOK {
			diskCheck = contract.CheckResult{
				Name:   CheckDiskFreeFloors,
				OK:     false,
				Detail: linux.ResourceFloorsConfPath + " missing or unparseable",
			}
		} else {
			diskCheck = u.verifyDiskFloors(ctx, acct.HomeDir, tmpAction != TmpActionUnchanged, floorCeiling)
		}
	} else {
		diskCheck = contract.CheckResult{
			Name:   CheckDiskFreeFloors,
			OK:     true,
			Detail: fmt.Sprintf("disabled by %s=0", KeyDiskFreeFloorPercent),
		}
	}

	outsideIssues, overrideIssues, err := u.verifyOutsideAndOverrides(ctx, acct)
	if err != nil {
		return contract.Result{}, err
	}
	return u.buildVerifyResult(fileIssues, propIssues, oomdIssues, oomdDetail, swapCheck, tmpCheck, diskCheck, outsideIssues, overrideIssues), nil
}

func (u *Unit) verifyEffectiveProperties(ctx context.Context, acct linux.AccountInfo, c Ceiling) []string {
	var propIssues []string
	props, propErr := u.host.EffectiveSliceProperties(ctx, acct.Name, acct.UID)
	if propErr != nil {
		return append(propIssues, propErr.Error())
	}
	wantMaxBytes := c.MemoryMaxKiB * 1024
	wantHighBytes := c.MemoryHighKiB * 1024
	wantSwapMaxBytes := c.SwapMaxKiB * 1024
	wantQuotaUSec := uint64(c.CPUQuotaPercent) * 10_000 //nolint:gosec // CPUQuotaPercent >= 100
	wantTasks := uint64(c.TasksMax)                     //nolint:gosec // TasksMax >= 4096
	wantWeight := uint64(c.CPUWeight)                   //nolint:gosec // CPUWeight >= 1

	if props.MemoryMaxBytes != wantMaxBytes {
		propIssues = append(propIssues, fmt.Sprintf("MemoryMax=%d (want %d)", props.MemoryMaxBytes, wantMaxBytes))
	}
	if props.MemoryHighBytes != wantHighBytes {
		propIssues = append(propIssues, fmt.Sprintf("MemoryHigh=%d (want %d)", props.MemoryHighBytes, wantHighBytes))
	}
	if props.MemorySwapMaxBytes != wantSwapMaxBytes {
		if props.MemorySwapMaxBytes == math.MaxUint64 {
			propIssues = append(propIssues, fmt.Sprintf("MemorySwapMax=infinity (want %d)", wantSwapMaxBytes))
		} else {
			propIssues = append(propIssues, fmt.Sprintf("MemorySwapMax=%d (want %d)", props.MemorySwapMaxBytes, wantSwapMaxBytes))
		}
	}
	if props.TasksMax != wantTasks {
		propIssues = append(propIssues, fmt.Sprintf("TasksMax=%d (want %d)", props.TasksMax, wantTasks))
	}
	if props.CPUQuotaPerSecUSec != wantQuotaUSec {
		propIssues = append(propIssues, fmt.Sprintf("CPUQuotaPerSecUSec=%d (want %d)", props.CPUQuotaPerSecUSec, wantQuotaUSec))
	}
	if props.CPUWeight != wantWeight {
		propIssues = append(propIssues, fmt.Sprintf("agent.slice CPUWeight=%d (want %d)", props.CPUWeight, wantWeight))
	}
	if c.OOMDEnabled {
		if props.ManagedOOMMemoryPressure != oomdKillPolicy {
			propIssues = append(propIssues, fmt.Sprintf("ManagedOOMMemoryPressure=%q (want %q)", props.ManagedOOMMemoryPressure, oomdKillPolicy))
		}
		wantLimit := fmt.Sprintf("%d%%", c.OOMDPressurePercent)
		if props.ManagedOOMPressureLimit != wantLimit {
			propIssues = append(propIssues, fmt.Sprintf("ManagedOOMMemoryPressureLimit=%q (want %q)", props.ManagedOOMPressureLimit, wantLimit))
		}
	}
	return propIssues
}

func (u *Unit) verifyOOMD(ctx context.Context, enabled bool, fallback string) (issues []string, detail string) {
	detail = checkDetailOK
	if enabled {
		if u.oomdProvider != nil {
			st, readErr := u.oomdProvider.Read(ctx, linux.OomdServiceStateKey)
			if readErr != nil {
				issues = append(issues, readErr.Error())
			} else if st.Value != linux.OomdStateEnabledActive {
				issues = append(issues, fmt.Sprintf("systemd-oomd.service is %q (want %q)", st.Value, linux.OomdStateEnabledActive))
			}
		}
	} else {
		detail = "fallback: " + fallback
	}
	if len(issues) > 0 {
		detail = strings.Join(issues, "; ")
	}
	return issues, detail
}

func (u *Unit) verifySwapAndZram(ctx context.Context, swappinessManaged bool, wantSwappiness int, checkLiveSysctl bool, zramPct int) contract.CheckResult {
	var issues []string
	var notes []string

	if swappinessManaged && checkLiveSysctl {
		var (
			gotVal  string
			readErr error
		)
		if u.sysctlProvider != nil {
			st, err := u.sysctlProvider.Read(ctx, linux.SwappinessSysctlStateKey)
			gotVal, readErr = st.Value, err
		} else {
			cur, avail, err := u.host.ReadSwappiness(ctx)
			readErr = err
			if err == nil && avail {
				gotVal = strconv.Itoa(cur)
			}
		}
		wantStr := strconv.Itoa(wantSwappiness)
		switch {
		case readErr != nil:
			issues = append(issues, fmt.Sprintf("read vm.swappiness: %v", readErr))
		case gotVal != wantStr:
			issues = append(issues, fmt.Sprintf("live vm.swappiness=%q (want %q)", gotVal, wantStr))
		default:
			notes = append(notes, fmt.Sprintf("vm.swappiness=%d", wantSwappiness))
		}
	} else if swappinessManaged {
		notes = append(notes, fmt.Sprintf("vm.swappiness=%d configured in %s", wantSwappiness, linux.SwappinessSysctlPath))
	}

	if zramPct > 0 {
		notes = append(notes, fmt.Sprintf("zram0 configured at %d%% of RAM (takes effect at next boot)", zramPct))
	}

	if len(issues) > 0 {
		return contract.CheckResult{Name: CheckSwapAndZram, OK: false, Detail: strings.Join(issues, "; ")}
	}
	if len(notes) == 0 {
		return contract.CheckResult{Name: CheckSwapAndZram, OK: true, Detail: checkDetailOK}
	}
	return contract.CheckResult{Name: CheckSwapAndZram, OK: true, Detail: strings.Join(notes, "; ")}
}

func (u *Unit) verifyTmpPolicy(ctx context.Context, action TmpAction) contract.CheckResult {
	switch action {
	case TmpActionMaskTmpMount:
		var (
			gotState string
			readErr  error
		)
		if u.unitMaskProvider != nil {
			st, err := u.unitMaskProvider.Read(ctx, linux.TmpMountMaskStateKey)
			gotState, readErr = st.Value, err
		} else {
			gotState, readErr = u.host.ReadTmpMaskState(ctx)
		}
		if readErr != nil {
			return contract.CheckResult{Name: CheckTmpPolicy, OK: false, Detail: readErr.Error()}
		}
		if gotState != linux.TmpMaskStateMasked {
			return contract.CheckResult{
				Name:   CheckTmpPolicy,
				OK:     false,
				Detail: fmt.Sprintf("tmp.mount mask state is %q (want %q)", gotState, linux.TmpMaskStateMasked),
			}
		}
		return contract.CheckResult{
			Name:   CheckTmpPolicy,
			OK:     true,
			Detail: "tmp.mount masked (disk-backed /tmp takes effect at next boot)",
		}
	case TmpActionRedirectCaches:
		return contract.CheckResult{
			Name:   CheckTmpPolicy,
			OK:     true,
			Detail: "agent caches redirected off tmpfs via " + linux.TmpCacheProfilePath,
		}
	default:
		return contract.CheckResult{Name: CheckTmpPolicy, OK: true, Detail: checkDetailOK}
	}
}

func (u *Unit) verifyDiskFloors(ctx context.Context, agentHome string, tmpIsTmpfs bool, c Ceiling) contract.CheckResult {
	if !c.DiskFloorEnabled {
		return contract.CheckResult{
			Name:   CheckDiskFreeFloors,
			OK:     true,
			Detail: fmt.Sprintf("disabled by %s=0", KeyDiskFreeFloorPercent),
		}
	}
	usages, err := u.host.DiskUsage(ctx, monitoredDiskPaths(agentHome, tmpIsTmpfs))
	if err != nil {
		return contract.CheckResult{Name: CheckDiskFreeFloors, OK: false, Detail: err.Error()}
	}
	alerts := EvaluateDiskFloors(usages, c)
	if len(alerts) == 0 {
		return contract.CheckResult{Name: CheckDiskFreeFloors, OK: true, Detail: checkDetailOK}
	}
	msgs := make([]string, 0, len(alerts))
	for _, a := range alerts {
		msgs = append(msgs, a.Message)
	}
	return contract.CheckResult{
		Name:   CheckDiskFreeFloors,
		OK:     true,
		Detail: strings.Join(msgs, "; "),
	}
}

func (u *Unit) verifyOutsideAndOverrides(ctx context.Context, acct linux.AccountInfo) (outsideIssues, overrideIssues []string, err error) {
	outside, err := u.host.ProcessesOutsideSlice(ctx, acct.UID)
	if err != nil {
		return nil, nil, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	for _, proc := range outside {
		outsideIssues = append(outsideIssues, fmt.Sprintf("pid %d (%s) runs outside %s in %s", proc.PID, proc.Name, linux.AgentWorkSliceName, proc.Cgroup))
	}

	overrides, err := u.host.UserSliceOverrides(ctx, acct.HomeDir, acct.UID)
	if err != nil {
		return nil, nil, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	for _, ov := range overrides {
		overrideIssues = append(overrideIssues, fmt.Sprintf("user-level override %s outranks /etc/systemd/user/%s", ov.Path, ov.Unit))
	}
	return outsideIssues, overrideIssues, nil
}

func (u *Unit) buildVerifyResult(
	fileIssues, propIssues, oomdIssues []string,
	oomdDetail string,
	swapCheck, tmpCheck, diskCheck contract.CheckResult,
	outsideIssues, overrideIssues []string,
) contract.Result {
	checks := []contract.CheckResult{
		{Name: CheckSliceFiles, OK: len(fileIssues) == 0, Detail: detailOrOK(fileIssues)},
		{Name: CheckEffectiveProperties, OK: len(propIssues) == 0, Detail: detailOrOK(propIssues)},
		{Name: CheckOOMD, OK: len(oomdIssues) == 0, Detail: oomdDetail},
		swapCheck,
		tmpCheck,
		diskCheck,
		{Name: CheckOutsideProcesses, OK: len(outsideIssues) == 0, Detail: detailOrOK(outsideIssues)},
		{Name: CheckUserOverrides, OK: len(overrideIssues) == 0, Detail: detailOrOK(overrideIssues)},
	}

	outcome := contract.OutcomeVerified
	for _, ch := range checks {
		if !ch.OK {
			outcome = contract.OutcomeFailed
			break
		}
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}
}

// Revert pre-validates post-apply drift and backups before mutating anything,
// then restores every managed slice, sysctl, zram, /tmp cache, disk-floor file,
// vendor oomd override, systemd-oomd service, live vm.swappiness, and tmp.mount
// mask state byte-for-byte to its pre-apply state. It is retry-safe if
// interrupted mid-revert and states clearly which restored changes take effect
// only after a reboot.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	if r.Unit != u.ID() {
		return fmt.Errorf("revert %s: %w: receipt belongs to %q", u.ID(), ErrInvalidConfig, r.Unit)
	}
	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: read owner: %w", u.ID(), err)
	}

	fileTx, _ := tx.(contract.FileTx)
	backupReader, _ := tx.(BackupReader)

	preloadedFiles := make(map[int][]byte, len(r.Changes))
	preloadedOOMD := make(map[int]string, 1)
	preloadedSysctl := make(map[int]string, 1)
	preloadedTmpMask := make(map[int]string, 1)
	alreadyDone := make([]bool, len(r.Changes))
	sliceAgent := ""

	for i, ch := range r.Changes {
		if strings.Contains(ch.Target, xattrMarker) {
			alreadyDone[i] = true
			continue
		}
		switch ch.Target {
		case oomdTargetName:
			if ch.Action != contract.ActionSet {
				alreadyDone[i] = true
				continue
			}
			if u.oomdProvider == nil {
				return fmt.Errorf("revert %s: %w: systemd-oomd state provider is required", u.ID(), ErrPrecondition)
			}
			priorState, resolveErr := resolvePriorOOMDState(ch, backupReader)
			if resolveErr != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), resolveErr)
			}
			curState, readErr := u.oomdProvider.Read(ctx, linux.OomdServiceStateKey)
			if readErr != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), linux.OomdServiceStateKey, readErr)
			}
			if curState.Value == priorState {
				alreadyDone[i] = true
				continue
			}
			preloadedOOMD[i] = priorState
			continue
		case sysctlTargetName:
			if ch.Action != contract.ActionSet {
				alreadyDone[i] = true
				continue
			}
			if u.sysctlProvider == nil {
				return fmt.Errorf("revert %s: %w: sysctl state provider is required", u.ID(), ErrPrecondition)
			}
			priorVal, resolveErr := resolvePriorSwappinessState(ch, backupReader)
			if resolveErr != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), resolveErr)
			}
			curState, readErr := u.sysctlProvider.Read(ctx, linux.SwappinessSysctlStateKey)
			if readErr != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), linux.SwappinessSysctlStateKey, readErr)
			}
			if curState.Value == priorVal {
				alreadyDone[i] = true
				continue
			}
			preloadedSysctl[i] = priorVal
			continue
		case tmpMaskTargetName:
			if ch.Action != contract.ActionSet {
				alreadyDone[i] = true
				continue
			}
			if u.unitMaskProvider == nil {
				return fmt.Errorf("revert %s: %w: unit-masks state provider is required", u.ID(), ErrPrecondition)
			}
			priorMask, resolveErr := resolvePriorTmpMaskState(ch, backupReader)
			if resolveErr != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), resolveErr)
			}
			curState, readErr := u.unitMaskProvider.Read(ctx, linux.TmpMountMaskStateKey)
			if readErr != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), linux.TmpMountMaskStateKey, readErr)
			}
			if curState.Value == priorMask {
				alreadyDone[i] = true
				continue
			}
			preloadedTmpMask[i] = priorMask
			continue
		}

		switch ch.Action {
		case contract.ActionCreate:
			cur, readErr := u.host.ReadFile(ctx, ch.Target)
			if readErr != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, readErr)
			}
			if !cur.Exists {
				alreadyDone[i] = true
				continue
			}
			if cur.Symlink || !cur.Regular || (ch.After != "" && digestBytes(cur.Data) != ch.After) {
				return fmt.Errorf("revert %s: %w: %s changed after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if ch.Target == linux.AgentWorkSlicePath {
				sliceAgent = parseConditionUser(cur.Data)
			}
		case contract.ActionReplace:
			orig, loadErr := readFileBackup(ctx, r.RunID, ch, fileTx, backupReader)
			if loadErr != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), loadErr)
			}
			if ch.Before != "" && digestBytes(orig) != ch.Before {
				return fmt.Errorf("revert %s: %w: backup for %s does not match receipt before digest", u.ID(), ErrChecksumMismatch, ch.Target)
			}
			cur, readErr := u.host.ReadFile(ctx, ch.Target)
			if readErr != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, readErr)
			}
			if !cur.Exists || cur.Symlink || !cur.Regular {
				return fmt.Errorf("revert %s: %w: %s changed after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if ch.Target == linux.AgentWorkSlicePath {
				sliceAgent = parseConditionUser(cur.Data)
			}
			if bytes.Equal(cur.Data, orig) {
				alreadyDone[i] = true
				continue
			}
			if ch.After != "" && digestBytes(cur.Data) != ch.After {
				return fmt.Errorf("revert %s: %w: %s changed after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			preloadedFiles[i] = orig
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
			alreadyDone[i] = true
		}
	}

	var reloadAcct linux.AccountInfo
	if slices.Contains(alreadyDone, false) {
		var acctErr error
		reloadAcct, acctErr = u.resolveAccountForRevert(ctx, r.PlanDigest, sliceAgent)
		if acctErr != nil {
			return fmt.Errorf("revert %s: %w", u.ID(), acctErr)
		}
	}

	mutated := false
	var rebootItems []string
	addRebootItem := func(item string) {
		if !slices.Contains(rebootItems, item) {
			rebootItems = append(rebootItems, item)
		}
	}
	for i := len(r.Changes) - 1; i >= 0; i-- {
		ch := r.Changes[i]
		if ch.Target == linux.ZramGeneratorConfPath && (ch.Action == contract.ActionCreate || ch.Action == contract.ActionReplace) {
			addRebootItem(rebootItemZram)
		}
		if ch.Target == tmpMaskTargetName && ch.Action == contract.ActionSet {
			addRebootItem(rebootItemTmp)
		}
		if alreadyDone[i] {
			continue
		}
		switch ch.Target {
		case oomdTargetName:
			if err := tx.SetState(ctx, u.oomdProvider, linux.OomdServiceStateKey, contract.State{Value: preloadedOOMD[i]}); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), linux.OomdServiceStateKey, err)
			}
			mutated = true
			continue
		case sysctlTargetName:
			if err := tx.SetState(ctx, u.sysctlProvider, linux.SwappinessSysctlStateKey, contract.State{Value: preloadedSysctl[i]}); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), linux.SwappinessSysctlStateKey, err)
			}
			mutated = true
			continue
		case tmpMaskTargetName:
			if err := tx.SetState(ctx, u.unitMaskProvider, linux.TmpMountMaskStateKey, contract.State{Value: preloadedTmpMask[i]}); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), linux.TmpMountMaskStateKey, err)
			}
			mutated = true
			continue
		}
		switch ch.Action {
		case contract.ActionCreate:
			if err := tx.Remove(ctx, ch.Target); err != nil {
				return fmt.Errorf("revert %s: remove %s: %w", u.ID(), ch.Target, err)
			}
			dir := filepath.Dir(ch.Target)
			if isManagedDropInDir(dir) {
				if err := u.host.RemoveEmptyDir(ctx, dir); err != nil {
					return fmt.Errorf("revert %s: remove empty dir %s: %w", u.ID(), dir, err)
				}
			}
			mutated = true
		case contract.ActionReplace:
			perm := sliceFilePerm
			if cur, readErr := u.host.ReadFile(ctx, ch.Target); readErr == nil && cur.Exists && cur.Regular && cur.Mode != 0 {
				perm = cur.Mode
			}
			if err := tx.WriteFile(ctx, ch.Target, preloadedFiles[i], perm, owner); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), ch.Target, err)
			}
			mutated = true
		case contract.ActionNone, contract.ActionRemove, contract.ActionSet:
		}
	}

	if mutated {
		if err := u.host.ReloadManagers(ctx, reloadAcct.Name, reloadAcct.UID); err != nil {
			return fmt.Errorf("revert %s: %w", u.ID(), err)
		}
	}

	if len(rebootItems) > 0 {
		slices.Sort(rebootItems)
		tx.Emit(contract.Event{
			Kind: contract.EventOutput,
			Text: fmt.Sprintf("reverted resource policy: live sysctl and systemd units restored at once; running agent work keeps its cgroup until restart; %s return(s) to earlier state only after a reboot",
				strings.Join(rebootItems, " and ")),
		})
	} else {
		tx.Emit(contract.Event{
			Kind: contract.EventOutput,
			Text: "reverted resource policy: live sysctl and systemd units restored at once; running agent work keeps its cgroup until restart; no reboot required for reverted settings",
		})
	}
	return nil
}

// StatusWithReceipt reports Status, with no drift until the kit holds a
// verified receipt for this unit: slices the kit has not written yet have not
// drifted from anything the kit left there.
func (u *Unit) StatusWithReceipt(ctx context.Context, last *contract.Receipt) (contract.Status, error) {
	st, err := u.Status(ctx)
	if err != nil {
		return contract.Status{}, err
	}
	if last == nil {
		st.Drift = []string{}
	}
	return st, nil
}

// Status reports whether both agent-work.slice and the agent.slice drop-in are
// currently present on the machine.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	work, err := u.host.ReadFile(ctx, linux.AgentWorkSlicePath)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	parent, err := u.host.ReadFile(ctx, linux.AgentParentSliceDropInPath)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	drift := []string{}
	if work.Exists != parent.Exists {
		if !work.Exists {
			drift = append(drift, linux.AgentWorkSlicePath+" missing")
		}
		if !parent.Exists {
			drift = append(drift, linux.AgentParentSliceDropInPath+" missing")
		}
	}
	if work.Symlink {
		drift = append(drift, linux.AgentWorkSlicePath+" is a symbolic link")
	}
	if parent.Symlink {
		drift = append(drift, linux.AgentParentSliceDropInPath+" is a symbolic link")
	}
	return contract.Status{
		Unit:    u.ID(),
		Applied: work.Exists && work.Regular && parent.Exists && parent.Regular && len(drift) == 0,
		Drift:   drift,
	}, nil
}

func monitoredDiskPaths(agentHome string, tmpIsTmpfs bool) []string {
	paths := []string{"/", "/var"}
	if !tmpIsTmpfs {
		paths = append(paths, tmpDirPrefix)
	}
	if agentHome != "" && !slices.Contains(paths, agentHome) {
		paths = append(paths, agentHome)
	}
	return paths
}

func changesMatchPlan(got, want []contract.Change) bool {
	filteredWant := make([]contract.Change, 0, len(want))
	for _, ch := range want {
		if strings.Contains(ch.Target, xattrMarker) {
			continue
		}
		filteredWant = append(filteredWant, ch)
	}
	if len(got) != len(filteredWant) {
		return false
	}
	for i := range got {
		if got[i] != filteredWant[i] {
			return false
		}
	}
	return true
}

func (u *Unit) lookupAccountByPlanDigest(planDigest contract.Digest) (linux.AccountInfo, bool) {
	if planDigest == "" {
		return linux.AccountInfo{}, false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, id := range u.order {
		b := u.plans[id]
		if _, d := computePlanID(b); d == planDigest {
			return b.account, true
		}
	}
	return linux.AccountInfo{}, false
}

func (u *Unit) resolveAccountForRevert(ctx context.Context, planDigest contract.Digest, sliceAgent string) (linux.AccountInfo, error) {
	if acct, ok := u.lookupAccountByPlanDigest(planDigest); ok {
		return acct, nil
	}
	accountName := sliceAgent
	if accountName == "" {
		st, err := u.host.ReadFile(ctx, linux.AgentWorkSlicePath)
		if err != nil {
			return linux.AccountInfo{}, fmt.Errorf("read %s: %w", linux.AgentWorkSlicePath, err)
		}
		if st.Exists && !st.Symlink && st.Regular {
			accountName = parseConditionUser(st.Data)
		}
	}
	if accountName == "" {
		accountName = u.defaultAgent
	}
	if accountName == "" {
		return linux.AccountInfo{}, fmt.Errorf("%w: cannot determine agent account to reload systemd managers", ErrPrecondition)
	}
	acct, err := u.host.LookupAccount(ctx, accountName)
	if err != nil {
		return linux.AccountInfo{}, fmt.Errorf("lookup account %s: %w", accountName, err)
	}
	return acct, nil
}

func parseConditionUser(data []byte) string {
	section := ""
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line
			continue
		}
		if section != unitSectionHeader {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != "ConditionUser" {
			continue
		}
		acct := strings.TrimSpace(v)
		if err := linux.ValidateUnixAccount(acct); err == nil {
			return acct
		}
	}
	return ""
}

func parseApprovedSliceCeiling(
	workData, parentData []byte,
	oomdPlanned bool,
	nonDefaults []contract.ConfigKey,
) (Ceiling, string, bool) {
	if len(workData) == 0 || len(parentData) == 0 {
		return Ceiling{}, "", false
	}
	acct := parseConditionUser(workData)
	if acct == "" {
		return Ceiling{}, "", false
	}
	var (
		c            Ceiling
		hasMax       bool
		hasHigh      bool
		hasSwapMax   bool
		hasTasks     bool
		hasQuota     bool
		hasWeight    bool
		hasOOMDKill  bool
		hasOOMDLimit bool
	)

	section := ""
	for _, rawLine := range strings.Split(string(workData), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line
			continue
		}
		if section != sliceSectionHeader {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "MemoryMax":
			if kibStr, cutOK := strings.CutSuffix(v, "K"); cutOK {
				if kib, err := strconv.ParseUint(kibStr, 10, 64); err == nil && kib > 0 {
					c.MemoryMaxKiB = kib
					hasMax = true
				}
			}
		case "MemoryHigh":
			if kibStr, cutOK := strings.CutSuffix(v, "K"); cutOK {
				if kib, err := strconv.ParseUint(kibStr, 10, 64); err == nil && kib > 0 {
					c.MemoryHighKiB = kib
					hasHigh = true
				}
			}
		case "MemorySwapMax":
			if kibStr, cutOK := strings.CutSuffix(v, "K"); cutOK {
				if kib, err := strconv.ParseUint(kibStr, 10, 64); err == nil {
					c.SwapMaxKiB = kib
					hasSwapMax = true
				}
			}
		case "TasksMax":
			if tasks, err := strconv.Atoi(v); err == nil && tasks >= MinTasksMax {
				c.TasksMax = tasks
				hasTasks = true
			}
		case "CPUQuota":
			if pctStr, cutOK := strings.CutSuffix(v, "%"); cutOK {
				if pct, err := strconv.Atoi(pctStr); err == nil && pct >= 100 {
					c.CPUQuotaPercent = pct
					hasQuota = true
				}
			}
		case "ManagedOOMMemoryPressure":
			if v == oomdKillPolicy {
				hasOOMDKill = true
			}
		case "ManagedOOMMemoryPressureLimit":
			if pctStr, cutOK := strings.CutSuffix(v, "%"); cutOK {
				if pct, err := strconv.Atoi(pctStr); err == nil && pct >= minOOMDPressurePercent && pct <= maxOOMDPressurePercent {
					c.OOMDPressurePercent = pct
					hasOOMDLimit = true
				}
			}
		}
	}

	section = ""
	for _, rawLine := range strings.Split(string(parentData), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line
			continue
		}
		if section != sliceSectionHeader {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(k) == "CPUWeight" {
			if w, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && w >= minCPUWeight && w <= maxCPUWeight {
				c.CPUWeight = w
				hasWeight = true
			}
		}
	}

	if !hasMax || !hasHigh || !hasSwapMax || !hasTasks || !hasQuota || !hasWeight {
		return Ceiling{}, "", false
	}
	if oomdPlanned {
		if !hasOOMDKill || !hasOOMDLimit {
			return Ceiling{}, "", false
		}
		c.OOMDEnabled = true
	} else {
		c.OOMDEnabled = false
		c.OOMDFallback = oomdFallbackForPlan(nonDefaults)
	}
	return c, acct, true
}

func parseSwappinessConf(data []byte) (int, bool) {
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != "vm.swappiness" {
			continue
		}
		n, err := parseStrictInt(strings.TrimSpace(v), linux.MinSwappiness, linux.MaxSwappiness)
		if err == nil {
			return n, true
		}
	}
	return 0, false
}

func parseZramConf(data []byte) (int, bool) {
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) != "zram-size" {
			continue
		}
		fields := strings.Fields(strings.TrimSpace(v))
		// Expected format: ram * <N> / 100
		if len(fields) == 5 && fields[0] == "ram" && fields[1] == "*" && fields[3] == "/" && fields[4] == "100" {
			if n, err := parseStrictInt(fields[2], 1, maxZramPercent); err == nil {
				return n, true
			}
		}
	}
	return 0, false
}

func parseResourceFloorsConf(data []byte) (Ceiling, bool) {
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "disk_free_floor_percent":
			if n, err := parseStrictInt(v, 1, maxDiskFreeFloorPercent); err == nil {
				return Ceiling{DiskFloorEnabled: true, DiskFloorPercent: n}, true
			}
		case "disk_free_floor_gib":
			if norm, kib, err := parseStrictGiB(v); err == nil {
				return Ceiling{DiskFloorEnabled: true, DiskFloorBytes: kib * 1024, DiskFloorGiBText: norm}, true
			}
		}
	}
	return Ceiling{}, false
}

func oomdFallbackForPlan(nonDefaults []contract.ConfigKey) string {
	if slices.Contains(nonDefaults, KeyOOMDMode) {
		return oomdFallbackOptOut
	}
	return oomdFallbackUnavailable
}

func (u *Unit) cachePlan(id contract.PlanID, b planBundle) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, exists := u.plans[id]; !exists {
		if len(u.order) >= maxCachedPlans {
			delete(u.plans, u.order[0])
			u.order = u.order[1:]
		}
		u.order = append(u.order, id)
	}
	u.plans[id] = b
}

func (u *Unit) lookup(id contract.PlanID) (planBundle, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, ok := u.plans[id]
	if !ok {
		return planBundle{}, fmt.Errorf("%w: %s", ErrPlanUnknown, id)
	}
	return b, nil
}

func readFileBackup(
	ctx context.Context,
	runID contract.RunID,
	ch contract.AppliedChange,
	fileTx contract.FileTx,
	backupReader BackupReader,
) ([]byte, error) {
	if fileTx != nil && runID != "" {
		orig, err := fileTx.ReadBackup(ctx, runID, ch.Target)
		if err != nil {
			return nil, fmt.Errorf("read backup for %s: %w", ch.Target, err)
		}
		if orig == nil {
			return nil, fmt.Errorf("%w: backup for %s is absent", ErrBackupMissing, ch.Target)
		}
		return orig, nil
	}
	if backupReader != nil {
		orig, ok := backupReader.Backup(ch.Backup)
		if !ok {
			return nil, fmt.Errorf("%w: backup %s for %s", ErrBackupMissing, ch.Backup, ch.Target)
		}
		return orig, nil
	}
	return nil, fmt.Errorf("%w: no backup reader available for %s", ErrBackupMissing, ch.Target)
}

func resolvePriorOOMDState(ch contract.AppliedChange, backupReader BackupReader) (string, error) {
	if backupReader != nil && ch.Backup != "" {
		if raw, ok := backupReader.Backup(ch.Backup); ok {
			var snap struct {
				Version int    `json:"version"`
				State   string `json:"state"`
			}
			if err := json.Unmarshal(raw, &snap); err == nil {
				if _, _, valid := linux.ParseOomdState(snap.State); valid {
					return snap.State, nil
				}
			}
			if _, _, valid := linux.ParseOomdState(string(raw)); valid {
				return string(raw), nil
			}
		}
	}
	for _, candidate := range []string{
		linux.OomdStateDisabledInactive,
		linux.OomdStateDisabledActive,
		linux.OomdStateEnabledInactive,
		linux.OomdStateEnabledActive,
	} {
		if ch.Before != "" && digestBytes([]byte(candidate)) == ch.Before {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: cannot determine prior %s state from receipt", ErrBackupMissing, linux.OomdServiceStateKey)
}

func resolvePriorSwappinessState(ch contract.AppliedChange, backupReader BackupReader) (string, error) {
	if backupReader != nil && ch.Backup != "" {
		if raw, ok := backupReader.Backup(ch.Backup); ok {
			var snap struct {
				Version int    `json:"version"`
				Value   string `json:"value"`
			}
			if err := json.Unmarshal(raw, &snap); err == nil {
				if _, parseErr := parseStrictInt(snap.Value, linux.MinSwappiness, linux.MaxSwappiness); parseErr == nil {
					return snap.Value, nil
				}
			}
			trimmed := strings.TrimSpace(string(raw))
			if _, parseErr := parseStrictInt(trimmed, linux.MinSwappiness, linux.MaxSwappiness); parseErr == nil {
				return trimmed, nil
			}
		}
	}
	if ch.Before != "" {
		for v := linux.MinSwappiness; v <= linux.MaxSwappiness; v++ {
			s := strconv.Itoa(v)
			if digestBytes([]byte(s)) == ch.Before {
				return s, nil
			}
		}
	}
	return "", fmt.Errorf("%w: cannot determine prior %s state from receipt", ErrBackupMissing, linux.SwappinessSysctlStateKey)
}

func resolvePriorTmpMaskState(ch contract.AppliedChange, backupReader BackupReader) (string, error) {
	if backupReader != nil && ch.Backup != "" {
		if raw, ok := backupReader.Backup(ch.Backup); ok {
			var snap struct {
				Version int    `json:"version"`
				State   string `json:"state"`
			}
			if err := json.Unmarshal(raw, &snap); err == nil &&
				(snap.State == linux.TmpMaskStateMasked || snap.State == linux.TmpMaskStateUnmasked) {
				return snap.State, nil
			}
			trimmed := strings.TrimSpace(string(raw))
			if trimmed == linux.TmpMaskStateMasked || trimmed == linux.TmpMaskStateUnmasked {
				return trimmed, nil
			}
		}
	}
	for _, candidate := range []string{linux.TmpMaskStateUnmasked, linux.TmpMaskStateMasked} {
		if ch.Before != "" && digestBytes([]byte(candidate)) == ch.Before {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: cannot determine prior %s state from receipt", ErrBackupMissing, linux.TmpMountMaskStateKey)
}

func isManagedDropInDir(dir string) bool {
	return dir == linux.AgentParentSliceDir ||
		dir == "/etc/systemd/system/user@.service.d" ||
		dir == "/etc/systemd/system/-.slice.d" ||
		dir == linux.ResourceFloorsDir
}

func isSkippedPlan(p contract.Plan) bool {
	return p.Outcome != nil && *p.Outcome == contract.OutcomeSkipped && len(p.Changes) == 0
}

func buildFileChange(target string, before linux.ResourceFileState, want []byte) contract.Change {
	after := digestBytes(want)
	if !before.Exists {
		return contract.Change{Target: target, Action: contract.ActionCreate, After: after, Risk: contract.RiskMedium}
	}
	beforeDigest := digestBytes(before.Data)
	if beforeDigest == after {
		return contract.Change{Target: target, Action: contract.ActionNone, Before: beforeDigest, After: after, Risk: contract.RiskLow}
	}
	return contract.Change{Target: target, Action: contract.ActionReplace, Before: beforeDigest, After: after, Risk: contract.RiskMedium}
}

func verifyFileUnchanged(ctx context.Context, host Host, path string, planned linux.ResourceFileState) error {
	cur, err := host.ReadFile(ctx, path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if cur.Symlink {
		return fmt.Errorf("%w: %s is a symbolic link", ErrUnsafeTarget, path)
	}
	if cur.Exists != planned.Exists || cur.Regular != planned.Regular || !bytes.Equal(cur.Data, planned.Data) {
		return fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, path)
	}
	return nil
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	h := sha256.New()
	_, _ = h.Write([]byte(b.account.Name + "\x00"))
	_, _ = h.Write([]byte(b.ceiling.FormatPlan(b.account.Name, len(b.vendorPaths)) + "\x00"))
	_, _ = h.Write([]byte(b.oomdBefore + "\x00"))
	if b.oomdNeedsSet {
		_, _ = h.Write([]byte("oomd-set=1\x00"))
	} else {
		_, _ = h.Write([]byte("oomd-set=0\x00"))
	}
	if b.sysctlManaged {
		_, _ = h.Write([]byte("sysctl=" + b.sysctlBefore + "->" + b.sysctlWant + "\x00"))
	} else {
		_, _ = h.Write([]byte("sysctl=none\x00"))
	}
	if b.tmpMaskManaged {
		_, _ = h.Write([]byte("tmpmask=" + b.tmpMaskBefore + "\x00"))
	} else {
		_, _ = h.Write([]byte("tmpmask=none\x00"))
	}
	for _, f := range b.files {
		_, _ = h.Write([]byte(f.path + "\x00"))
		_, _ = h.Write(f.want)
		_, _ = h.Write([]byte{0})
		if f.before.Exists {
			_, _ = h.Write([]byte("1:"))
			_, _ = h.Write(f.before.Data)
		} else {
			_, _ = h.Write([]byte("0:"))
		}
		_, _ = h.Write([]byte{0})
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return contract.PlanID("resource-limits-" + sum[:16]), contract.Digest(sum)
}

func digestBytes(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func detailOrOK(issues []string) string {
	if len(issues) == 0 {
		return checkDetailOK
	}
	return strings.Join(issues, "; ")
}
