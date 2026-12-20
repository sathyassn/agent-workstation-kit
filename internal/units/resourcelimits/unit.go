package resourcelimits

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// Managed systemd unit, ancestor drop-in, and runtime policy paths on Linux.
const (
	PathAgentWorkSlice     = "/etc/systemd/user/agent-work.slice"
	PathAgentJobsSlice     = "/etc/systemd/user/agent-work-jobs.slice"
	PathAgentParentDrop    = "/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf"
	PathSessionLowDropIn   = "/etc/systemd/user/session.slice.d/50-agent-workstation-kit.conf"
	PathAppLowDropIn       = "/etc/systemd/user/app.slice.d/50-agent-workstation-kit.conf"
	PathUserSliceLowDropIn = "/etc/systemd/system/user.slice.d/50-agent-workstation-kit-memory-low.conf"
	PathResourcePolicyConf = "/etc/agent-workstation-kit/resource-limits.conf"

	memoryLowDropInName    = "50-agent-workstation-kit-memory-low.conf"
	oomFloorDropInName     = "50-agent-workstation-kit-oom-floor.conf"
	userSliceCeilingDropIn = "50-agent-workstation.conf"
)

// UserUIDSliceLowDropInPath returns the system-manager drop-in path that
// propagates MemoryLow protection through user-<uid>.slice.
func UserUIDSliceLowDropInPath(uid int) string {
	return fmt.Sprintf("/etc/systemd/system/user-%d.slice.d/%s", uid, memoryLowDropInName)
}

// UserServiceLowDropInPath returns the system-manager drop-in path that
// propagates MemoryLow protection through user@<uid>.service.
func UserServiceLowDropInPath(uid int) string {
	return fmt.Sprintf("/etc/systemd/system/user@%d.service.d/%s", uid, memoryLowDropInName)
}

// UserServiceOOMFloorDropInPath returns the system-manager drop-in path that
// establishes the negative non-immune OOMScoreAdjust floor on user@<uid>.service
// so agent CLI sessions can launch with negative OOMScoreAdjust unprivileged.
func UserServiceOOMFloorDropInPath(uid int) string {
	return fmt.Sprintf("/etc/systemd/system/user@%d.service.d/%s", uid, oomFloorDropInName)
}

// UserSliceCeilingDropInPath returns the root-owned system drop-in path on
// user-<uid>.slice enforcing the hard ceiling in separate-account topology
// (TSK-030).
func UserSliceCeilingDropInPath(uid int) string {
	return fmt.Sprintf("/etc/systemd/system/user-%d.slice.d/%s", uid, userSliceCeilingDropIn)
}

// Configuration keys recognised in contract.Inputs.Config.
const (
	ConfigReserveFixedGiB  contract.ConfigKey = "resources.reserve_fixed_gib"
	ConfigReservePercent   contract.ConfigKey = "resources.os_memory_reserve_percent"
	ConfigDesktopMemoryLow contract.ConfigKey = "resources.desktop_memory_low"
	ConfigJobMemoryMaxGiB  contract.ConfigKey = "resources.job_memory_max_gib"
	ConfigAgentOOMScoreAdj contract.ConfigKey = "resources.agent_oom_score_adjust"
	ConfigCPUWeight        contract.ConfigKey = "resources.cpu_weight"
	ConfigReserveCores     contract.ConfigKey = "resources.reserve_cores"
	ConfigOOMDPressurePct  contract.ConfigKey = "resources.oomd_pressure_percent"
	ConfigPressureFreeze   contract.ConfigKey = "resources.pressure_freeze_largest_job"
)

// Check names reported by Verify.
const (
	CheckManagedFiles      contract.CheckName = "resource-limits.managed_files"
	CheckEffectiveLimits   contract.CheckName = "resource-limits.effective_limits"
	CheckOOMDTargeting     contract.CheckName = "resource-limits.oomd_targeting"
	CheckMemoryLowCgroups  contract.CheckName = "resource-limits.memory_low_cgroups"
	CheckSessionOOMGroup   contract.CheckName = "resource-limits.session_oom_group"
	CheckSessionOOMFloor   contract.CheckName = "resource-limits.session_oom_floor"
	CheckUserOverrides     contract.CheckName = "resource-limits.user_overrides"
	CheckProcessPlacement  contract.CheckName = "resource-limits.process_placement"
	CheckDarwinPressureGap contract.CheckName = "resource-limits.darwin_pressure_policy"
)

const (
	osLinux  = "linux"
	osDarwin = "darwin"
	osMacOS  = "macos"

	maxCachedPlans      = 32
	reloadTimeout       = 30 * time.Second
	cmdDaemonReload     = "daemon-reload"
	flagSystemctlUser   = "--user"
	oomdActionKill      = "kill"
	oomdStateTarget     = "systemd-oomd:systemd-oomd.service"
	xattrSeparator      = "#xattr:"
	etcSystemdSystemDir = "/etc/systemd/system"
	rootSliceDropInDir  = "/etc/systemd/system/-.slice.d"
	userSvcDropInDir    = "/etc/systemd/system/user@.service.d"
)

const (
	unitFilePerm  fs.FileMode = 0o644
	dropInDirPerm fs.FileMode = 0o755
)

// FileState summarises one host file inspected without following symlinks.
type FileState struct {
	Exists  bool
	Regular bool
	Symlink bool
	Mode    fs.FileMode
	Data    []byte
}

// HostMetrics carries read-only facts gathered from the target machine.
type HostMetrics struct {
	AgentUser         string
	AgentUID          int
	AgentHome         string
	TotalRAMBytes     uint64
	TotalSwapBytes    uint64
	PageSize          uint64
	CPUCores          int
	Role              HostRole
	Baseline          Baseline
	OOMDAvailable     bool
	OOMDEnabled       bool
	OOMDActive        bool
	UserManagerActive bool
}

// Host is the narrow consumer-side interface the resource-limits unit reads.
type Host interface {
	OS() string
	Owner(ctx context.Context) (contract.Owner, error)
	ReadFile(ctx context.Context, path string) (FileState, error)
	EnsureDir(ctx context.Context, dir string, perm fs.FileMode) error
	RemoveEmptyDir(ctx context.Context, dir string) error
	ReadMetrics(ctx context.Context) (HostMetrics, error)
	ReadResearchNote(ctx context.Context) ([]byte, error)
	CgroupRoot() string
	VendorOOMDDropIns() []linux.OOMDVendorDropIn
	SessionScopeDir() string
	SystemctlBin() string
	OOMDProvider() contract.StateProvider
	DecodeOOMDSnapshot(data []byte) (string, error)
	ResolveOOMDStateByDigest(d contract.Digest) (string, bool)
}

// BackupReader is the optional backup lookup interface implemented by
// contracttest.FakeTx alongside contract.FileTx (implemented by engine.Tx).
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// BackupMetaTx is the optional backup-metadata lookup implemented by engine.tx
// so Revert restores original permissions and ownership on replaced or removed
// files (including private 0600 files).
type BackupMetaTx interface {
	ReadBackupMeta(ctx context.Context, run contract.RunID, path string) (fs.FileMode, contract.Owner, bool, error)
}

// BackupMetaReader is the optional backup-metadata lookup implemented by
// contracttest.FakeTx.
type BackupMetaReader interface {
	BackupMeta(ref contract.BackupRef) (fs.FileMode, contract.Owner, bool)
}

// BackupMetaDetailsTx is the optional extended backup-metadata inspection
// implemented by engine.tx to detect xattrs, ACLs, and dropped OS-protected
// attributes before any revert mutation runs.
type BackupMetaDetailsTx interface {
	ReadBackupMetaDetails(ctx context.Context, run contract.RunID, path string) (hasExtraMeta bool, droppedXattrs []string, err error)
}

// BackupRestorerTx is the optional metadata-preserving backup restore interface
// implemented by engine.tx so Revert atomically restores bytes, mode, owner,
// extended attributes, and ACLs from the verified run manifest.
type BackupRestorerTx interface {
	RestoreBackupFile(ctx context.Context, run contract.RunID, path string) error
}

// EffectiveOOMDHost is optionally implemented by Host adapters (including
// OSHost) to verify effective ManagedOOM properties across systemd managers and
// drop-in precedence (TSK-045 AC-4).
type EffectiveOOMDHost interface {
	EffectiveOOMDState(ctx context.Context, agentUser string, agentUID int, userMgrActive bool) (linux.EffectiveOOMDState, error)
}

// UserManagerStateHost is optionally implemented by Host adapters (including
// OSHost) to probe live user@<uid>.service activity during Verify while
// distinguishing probe failures from genuine inactivity (TSK-045 H2).
type UserManagerStateHost interface {
	UserManagerActiveState(ctx context.Context, uid int) (bool, error)
}

// PageSizeHost is optionally implemented by Host adapters (including OSHost) to
// report the target host's kernel page size (e.g. 4096 or 65536).
type PageSizeHost interface {
	PageSize() uint64
}

// SessionOOMFloorHost is optionally implemented by Host adapters (including
// OSHost) to inspect user@<uid>.service's configured and live OOMScoreAdjust
// floor (TSK-045 B3).
type SessionOOMFloorHost interface {
	UserServiceOOMFloor(ctx context.Context, uid int) (linux.UserServiceOOMFloorState, error)
}

// EffectiveLimitsHost is optionally implemented by Host adapters (including
// OSHost) to verify cgroup v2 controllers, delegation, and effective systemd
// slice ceilings for agent-work.slice, agent.slice, and user-<uid>.slice
// (TSK-030 / TSK-045 B2).
type EffectiveLimitsHost interface {
	EffectiveSliceProperties(ctx context.Context, agentUser string, uid int) (linux.EffectiveSliceState, error)
}

// PlacementVerifyHost is optionally implemented by Host adapters (including
// OSHost by default) to check TSK-030 AC-3 user overrides and agent process
// placement.
type PlacementVerifyHost interface {
	UserSliceOverrides(ctx context.Context, agentHome string, uid int) ([]string, error)
	AgentProcessesOutsideSlice(ctx context.Context, uid int) ([]linux.ProcessOutsideSlice, error)
}

type plannedFile struct {
	path   string
	before FileState
	after  []byte
	remove bool
}

type planBundle struct {
	osName          string
	topology        contract.Topology
	userSlicePath   string
	metrics         HostMetrics
	summary         PlanSummary
	files           []plannedFile
	needOOMDEnable  bool
	oomdBeforeState string
	vendorDropIns   []linux.OOMDVendorDropIn
}

// Unit implements contract.Unit and engine.RootUnit for contract.UnitResourceLimits.
type Unit struct {
	host  Host
	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var (
	_ contract.Unit   = (*Unit)(nil)
	_ engine.RootUnit = (*Unit)(nil)
)

// New constructs a resource-limits Unit backed by host.
func New(host Host) *Unit {
	return &Unit{
		host:  host,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitResourceLimits.
func (*Unit) ID() contract.UnitID { return contract.UnitResourceLimits }

// Describe declares the root scope, baseline dependency, owned file paths, and
// owned systemd-oomd.service state key.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	desc := contract.Description{
		Unit:           u.ID(),
		Scope:          contract.ScopeRoot,
		DependsOn:      []contract.UnitID{contract.UnitBaseline},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     []string{},
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    []string{},
	}
	if normaliseOS(u.host.OS()) == osLinux {
		paths := []string{
			PathAgentWorkSlice,
			PathAgentJobsSlice,
			PathAgentParentDrop,
			PathResourcePolicyConf,
			PathSessionLowDropIn,
			PathAppLowDropIn,
			PathUserSliceLowDropIn,
		}
		if metrics, err := u.host.ReadMetrics(ctx); err == nil && metrics.AgentUser != "" && metrics.AgentUID >= 0 {
			paths = append(paths,
				UserUIDSliceLowDropInPath(metrics.AgentUID),
				UserServiceLowDropInPath(metrics.AgentUID),
				UserServiceOOMFloorDropInPath(metrics.AgentUID),
				UserSliceCeilingDropInPath(metrics.AgentUID),
			)
		}
		for _, v := range u.host.VendorOOMDDropIns() {
			if v.OverridePath != "" && !slices.Contains(paths, v.OverridePath) {
				paths = append(paths, v.OverridePath)
			}
		}
		desc.OwnedPaths = paths
		desc.OwnedStateKeys = []contract.StateKey{linux.StateKeyOOMDService}
	}
	return desc, nil
}

// Plan computes the softer memory limits, validates the freeze research gate,
// inspects current files read-only, and returns a digest-bound preview plan.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	b, planID, planDigest, changes, nonDefaults, err := u.buildPlan(ctx, in)
	if err != nil {
		return contract.Plan{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	u.cachePlan(planID, b)
	return contract.Plan{
		ID:          planID,
		Unit:        u.ID(),
		Digest:      planDigest,
		Changes:     changes,
		NonDefaults: nonDefaults,
		BlockedBy:   []string{},
		CannotUndo:  []string{},
	}, nil
}

// CheckPreconditions implements engine.RootUnit so root apply and recovery
// reconstruct from verified staged inputs under host and journal locks,
// compare live host facts and files against the approved plan, and refuse any
// drift before mutation.
func (u *Unit) CheckPreconditions(ctx context.Context, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("check preconditions %s: %w", u.ID(), err)
	}
	if _, err := u.resolveForCheckOrApply(ctx, p); err != nil {
		return fmt.Errorf("%w: %w", ErrPreconditionFailed, err)
	}
	return nil
}

// Apply writes the approved systemd slice units, ancestor MemoryLow drop-ins,
// vendor oomd overrides, and runtime policy config atomically via tx, ensures
// drop-in directories exist with user-readable permissions (0755), activates
// systemd-oomd.service when needed, and reloads systemd managers.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	b, err := u.resolveForCheckOrApply(ctx, p)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	if b.osName == osDarwin {
		return nil
	}
	owner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("apply %s: read owner: %w", u.ID(), err)
	}
	for _, f := range b.files {
		if f.remove {
			if f.before.Exists {
				if err := tx.Remove(ctx, f.path); err != nil {
					return fmt.Errorf("apply %s: remove %s: %w", u.ID(), f.path, err)
				}
			}
			continue
		}
		if f.before.Exists && bytes.Equal(f.before.Data, f.after) {
			continue
		}
		if err := u.host.EnsureDir(ctx, filepath.Dir(f.path), dropInDirPerm); err != nil {
			return fmt.Errorf("apply %s: ensure dir for %s: %w", u.ID(), f.path, err)
		}
		perm := unitFilePerm
		if f.before.Exists && f.before.Mode != 0 {
			perm = f.before.Mode
		}
		if err := tx.WriteFile(ctx, f.path, f.after, perm, owner); err != nil {
			return fmt.Errorf("apply %s: write %s: %w", u.ID(), f.path, err)
		}
	}
	if b.needOOMDEnable {
		prov := u.host.OOMDProvider()
		if prov == nil {
			return fmt.Errorf("apply %s: %w: no systemd-oomd state provider configured", u.ID(), ErrPreconditionFailed)
		}
		if err := tx.SetState(ctx, prov, linux.StateKeyOOMDService, contract.State{Value: linux.OOMDStateEnabledActive}); err != nil {
			return fmt.Errorf("apply %s: enable systemd-oomd: %w", u.ID(), err)
		}
	}
	if err := u.reloadManagers(ctx, tx, b.metrics.AgentUser, b.metrics.UserManagerActive); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	if err := u.activateUserSlices(ctx, tx, b.metrics.AgentUser, b.metrics.UserManagerActive); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	return nil
}

// Verify checks managed files, systemd-oomd activation and effective targeting
// (both user@.service.d [Service] and -.slice.d [Slice] vendor drop-ins),
// cgroup v2 MemoryLow desktop and ancestor protection, and session scope
// memory.oom.group=0 on Linux, or confirms the macOS policy note.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.resolveForVerify(ctx, p)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	if b.osName == osDarwin {
		return contract.Result{
			Unit:    u.ID(),
			Outcome: contract.OutcomeVerified,
			Checks: []contract.CheckResult{
				{Name: CheckDarwinPressureGap, OK: true, Detail: "macOS has no group memory limit; memory-pressure runner policy applies"},
			},
		}, nil
	}

	var fileIssues []string
	for _, f := range b.files {
		cur, err := u.host.ReadFile(ctx, f.path)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		if f.remove {
			if cur.Exists {
				fileIssues = append(fileIssues, f.path+" still exists")
			}
			continue
		}
		if !cur.Exists || cur.Symlink || !cur.Regular || !bytes.Equal(cur.Data, f.after) {
			fileIssues = append(fileIssues, f.path+" missing or differs from approved plan")
		}
	}

	liveUserMgrActive, userMgrProbeErr := u.resolveLiveUserManagerActive(ctx, b)
	oomdIssues := u.verifyOOMDTargeting(ctx, b, liveUserMgrActive, userMgrProbeErr)

	checks := []contract.CheckResult{
		{Name: CheckManagedFiles, OK: len(fileIssues) == 0, Detail: joinOrOK(fileIssues)},
		{Name: CheckOOMDTargeting, OK: len(oomdIssues) == 0, Detail: joinOrOK(oomdIssues)},
	}
	allOK := len(fileIssues) == 0 && len(oomdIssues) == 0

	if effHost, ok := u.host.(EffectiveLimitsHost); ok && b.metrics.AgentUser != "" && b.metrics.AgentUID >= 0 {
		effIssues, effDetail := u.verifyEffectiveLimits(ctx, effHost, b, liveUserMgrActive, userMgrProbeErr)
		if len(effIssues) > 0 {
			allOK = false
		}
		checks = append(checks, contract.CheckResult{Name: CheckEffectiveLimits, OK: len(effIssues) == 0, Detail: effDetail})
	}
	if b.summary.DesktopProtection && u.host.CgroupRoot() != "" {
		pageSize := u.effectivePageSize(b.metrics)
		lowRes, err := linux.VerifyMemoryLowProtectionWithPageSize(ctx, u.host.CgroupRoot(), b.metrics.AgentUID, b.summary.Limits.SessionMemoryLowBytes, b.summary.Limits.AppMemoryLowBytes, pageSize)
		ok := err == nil
		detail := "verified: " + strings.Join(lowRes.VerifiedSlices, ", ")
		if err != nil {
			detail = err.Error()
			allOK = false
		} else if lowRes.PendingActivation() {
			detail = fmt.Sprintf("pending activation (%s); verified live (%s); managed drop-ins installed",
				strings.Join(lowRes.PendingSlices, ", "), strings.Join(lowRes.VerifiedSlices, ", "))
		}
		checks = append(checks, contract.CheckResult{Name: CheckMemoryLowCgroups, OK: ok, Detail: detail})
	}
	if floorHost, ok := u.host.(SessionOOMFloorHost); ok && b.metrics.AgentUser != "" && b.metrics.AgentUID >= 0 {
		floorOK, floorDetail := u.verifySessionOOMFloor(ctx, floorHost, b)
		if !floorOK {
			allOK = false
		}
		checks = append(checks, contract.CheckResult{Name: CheckSessionOOMFloor, OK: floorOK, Detail: floorDetail})
	}
	if dir := u.host.SessionScopeDir(); dir != "" {
		err := linux.VerifySessionOOMGroupOff(ctx, dir)
		ok := err == nil
		detail := "ok"
		if err != nil {
			detail = err.Error()
			allOK = false
		}
		checks = append(checks, contract.CheckResult{Name: CheckSessionOOMGroup, OK: ok, Detail: detail})
	}
	if pv, ok := u.host.(PlacementVerifyHost); ok && b.metrics.AgentUID >= 0 {
		if b.metrics.AgentHome != "" {
			overrides, err := pv.UserSliceOverrides(ctx, b.metrics.AgentHome, b.metrics.AgentUID)
			if err != nil {
				return contract.Result{}, fmt.Errorf("verify %s: user overrides: %w", u.ID(), err)
			}
			if len(overrides) > 0 {
				allOK = false
				var issues []string
				for _, p := range overrides {
					issues = append(issues, "user-level override affects /etc/systemd/user slice limits: "+p)
				}
				checks = append(checks, contract.CheckResult{Name: CheckUserOverrides, OK: false, Detail: joinOrOK(issues)})
			}
		}
		outside, err := pv.AgentProcessesOutsideSlice(ctx, b.metrics.AgentUID)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: process placement: %w", u.ID(), err)
		}
		if len(outside) > 0 {
			allOK = false
			var issues []string
			for _, proc := range outside {
				issues = append(issues, fmt.Sprintf("agent process outside agent-work.slice: PID %d %s (%s)", proc.PID, proc.Name, proc.Cgroup))
			}
			checks = append(checks, contract.CheckResult{Name: CheckProcessPlacement, OK: false, Detail: joinOrOK(issues)})
		}
	}

	outcome := contract.OutcomeVerified
	if !allOK {
		outcome = contract.OutcomeFailed
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

// Revert requires a complete verified receipt, pre-validates every digest,
// backup, and original file permission before mutating any file or service
// state, restores replaced and removed files with their exact original bytes
// and permissions, removes created files and empty managed drop-in directories,
// restores systemd-oomd.service state, reloads systemd managers, and is
// retry-safe if interrupted mid-revert.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	if r.Unit != u.ID() || r.RunID == "" || r.Outcome != contract.OutcomeVerified {
		return fmt.Errorf("revert %s: %w: requires a verified %s receipt with a non-empty run ID", u.ID(), ErrInvalidReceipt, u.ID())
	}
	defaultOwner, err := u.host.Owner(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: read owner: %w", u.ID(), err)
	}
	fileTx, _ := tx.(contract.FileTx)
	backupReader, _ := tx.(BackupReader)
	metaTx, _ := tx.(BackupMetaTx)
	metaReader, _ := tx.(BackupMetaReader)
	metaDetailsTx, _ := tx.(BackupMetaDetailsTx)
	restorerTx, _ := tx.(BackupRestorerTx)

	type restoreFile struct {
		data         []byte
		perm         fs.FileMode
		owner        contract.Owner
		hasExtraMeta bool
	}
	preloaded := make(map[int]restoreFile, len(r.Changes))
	preloadedOOMD := make(map[int]string)
	alreadyDone := make([]bool, len(r.Changes))
	revertAgentAccount := ""

	for i, ch := range r.Changes {
		if base, ok := stripXattrTarget(ch.Target); ok {
			if !u.isAllowedRevertTarget(base) {
				return fmt.Errorf("revert %s: %w: unknown xattr target %q", u.ID(), ErrInvalidReceipt, ch.Target)
			}
			return fmt.Errorf("revert %s: %w: %s dropped OS-protected extended attribute %q that cannot be restored automatically",
				u.ID(), ErrBackupMissing, base, ch.Target[strings.LastIndex(ch.Target, xattrSeparator)+len(xattrSeparator):])
		}
		if !u.isAllowedRevertTarget(ch.Target) {
			return fmt.Errorf("revert %s: %w: unknown target %q", u.ID(), ErrInvalidReceipt, ch.Target)
		}
		if ch.Target == oomdStateTarget {
			if ch.Action == contract.ActionNone {
				alreadyDone[i] = true
				continue
			}
			if ch.Action != contract.ActionSet || ch.Before == "" || ch.After == "" {
				return fmt.Errorf("revert %s: %w: incomplete oomd state receipt entry", u.ID(), ErrInvalidReceipt)
			}
			prior, err := u.resolvePriorOOMDState(ch, backupReader)
			if err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
			preloadedOOMD[i] = prior
			continue
		}

		switch ch.Action {
		case contract.ActionCreate:
			if ch.After == "" || ch.Before != "" {
				return fmt.Errorf("revert %s: %w: create entry for %s must have after digest and no before digest", u.ID(), ErrInvalidReceipt, ch.Target)
			}
			cur, err := u.host.ReadFile(ctx, ch.Target)
			if err != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, err)
			}
			if !cur.Exists {
				alreadyDone[i] = true
				continue
			}
			if cur.Symlink || !cur.Regular || digestBytes(cur.Data) != ch.After {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if ch.Target == PathAgentWorkSlice && revertAgentAccount == "" {
				revertAgentAccount = parseConditionUser(cur.Data)
			}

		case contract.ActionReplace, contract.ActionRemove:
			if ch.Before == "" {
				return fmt.Errorf("revert %s: %w: %s entry for %s missing before digest", u.ID(), ErrInvalidReceipt, ch.Action, ch.Target)
			}
			if ch.Action == contract.ActionReplace && ch.After == "" {
				return fmt.Errorf("revert %s: %w: replace entry for %s missing after digest", u.ID(), ErrInvalidReceipt, ch.Target)
			}
			if ch.Action == contract.ActionRemove && ch.After != "" {
				return fmt.Errorf("revert %s: %w: remove entry for %s must not carry after digest", u.ID(), ErrInvalidReceipt, ch.Target)
			}
			orig, err := readBackupBytes(ctx, fileTx, backupReader, r.RunID, ch)
			if err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
			if digestBytes(orig) != ch.Before {
				return fmt.Errorf("revert %s: %w: backup for %s differs from receipt before digest", u.ID(), ErrChecksumMismatch, ch.Target)
			}

			cur, err := u.host.ReadFile(ctx, ch.Target)
			if err != nil {
				return fmt.Errorf("revert %s: read %s: %w", u.ID(), ch.Target, err)
			}
			if cur.Exists && (cur.Symlink || !cur.Regular) {
				return fmt.Errorf("revert %s: %w: %s is not a regular file", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if ch.Target == PathAgentWorkSlice && revertAgentAccount == "" && cur.Exists {
				revertAgentAccount = parseConditionUser(cur.Data)
			}

			perm, owner, hasMeta, err := readBackupMeta(ctx, metaTx, metaReader, r.RunID, ch)
			if err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
			if !hasMeta {
				if ch.Action == contract.ActionRemove {
					return fmt.Errorf("revert %s: %w: original file permissions for removed %s unavailable", u.ID(), ErrBackupMissing, ch.Target)
				}
				if cur.Exists && cur.Mode != 0 {
					perm = cur.Mode
					owner = defaultOwner
				} else {
					return fmt.Errorf("revert %s: %w: original file permissions for %s unavailable", u.ID(), ErrBackupMissing, ch.Target)
				}
			}
			if perm == 0 {
				return fmt.Errorf("revert %s: %w: zero file mode for %s", u.ID(), ErrBackupMissing, ch.Target)
			}
			var hasExtraMeta bool
			if metaDetailsTx != nil {
				extra, dropped, err := metaDetailsTx.ReadBackupMetaDetails(ctx, r.RunID, ch.Target)
				if err != nil {
					return fmt.Errorf("revert %s: %w: read extended metadata for %s: %w", u.ID(), ErrBackupMissing, ch.Target, err)
				}
				if len(dropped) > 0 {
					return fmt.Errorf("revert %s: %w: %s had OS-protected extended attributes (%s) that cannot be restored",
						u.ID(), ErrBackupMissing, ch.Target, strings.Join(dropped, ", "))
				}
				if extra && restorerTx == nil {
					return fmt.Errorf("revert %s: %w: %s has extended attributes or ACLs that this transaction cannot restore",
						u.ID(), ErrBackupMissing, ch.Target)
				}
				hasExtraMeta = extra
			}
			preloaded[i] = restoreFile{data: orig, perm: perm, owner: owner, hasExtraMeta: hasExtraMeta}

			if !hasExtraMeta && cur.Exists && bytes.Equal(cur.Data, orig) && cur.Mode == perm {
				alreadyDone[i] = true
				continue
			}
			if ch.Action == contract.ActionReplace {
				if !cur.Exists {
					return fmt.Errorf("revert %s: %w: %s was removed after apply", u.ID(), ErrPlanDrifted, ch.Target)
				}
				curDigest := digestBytes(cur.Data)
				if curDigest != ch.After && (!hasExtraMeta || curDigest != ch.Before) {
					return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
				}
			}
			if ch.Action == contract.ActionRemove && cur.Exists && (!hasExtraMeta || digestBytes(cur.Data) != ch.Before) {
				return fmt.Errorf("revert %s: %w: %s was recreated after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}

		case contract.ActionNone:
			alreadyDone[i] = true

		default:
			return fmt.Errorf("revert %s: %w: unsupported action %q for %s", u.ID(), ErrInvalidReceipt, ch.Action, ch.Target)
		}
	}

	agentUser, userMgrActive := u.resolveRevertManagerInfo(ctx, revertAgentAccount)

	for i := len(r.Changes) - 1; i >= 0; i-- {
		if alreadyDone[i] {
			continue
		}
		ch := r.Changes[i]
		if ch.Target == oomdStateTarget {
			prov := u.host.OOMDProvider()
			if prov == nil {
				return fmt.Errorf("revert %s: %w: no systemd-oomd state provider configured", u.ID(), ErrPreconditionFailed)
			}
			if err := tx.SetState(ctx, prov, linux.StateKeyOOMDService, contract.State{Value: preloadedOOMD[i]}); err != nil {
				return fmt.Errorf("revert %s: restore systemd-oomd: %w", u.ID(), err)
			}
			continue
		}
		switch ch.Action {
		case contract.ActionCreate:
			if err := tx.Remove(ctx, ch.Target); err != nil {
				return fmt.Errorf("revert %s: remove %s: %w", u.ID(), ch.Target, err)
			}
			if isManagedDropInDir(filepath.Dir(ch.Target)) {
				if err := u.host.RemoveEmptyDir(ctx, filepath.Dir(ch.Target)); err != nil {
					return fmt.Errorf("revert %s: clean empty dir %s: %w", u.ID(), filepath.Dir(ch.Target), err)
				}
			}
		case contract.ActionReplace, contract.ActionRemove:
			rf := preloaded[i]
			if err := u.host.EnsureDir(ctx, filepath.Dir(ch.Target), dropInDirPerm); err != nil {
				return fmt.Errorf("revert %s: ensure dir for %s: %w", u.ID(), ch.Target, err)
			}
			if restorerTx != nil {
				if err := restorerTx.RestoreBackupFile(ctx, r.RunID, ch.Target); err != nil {
					return fmt.Errorf("revert %s: restore %s with metadata: %w", u.ID(), ch.Target, err)
				}
			} else {
				if err := tx.WriteFile(ctx, ch.Target, rf.data, rf.perm, rf.owner); err != nil {
					return fmt.Errorf("revert %s: restore %s: %w", u.ID(), ch.Target, err)
				}
			}
		case contract.ActionNone, contract.ActionSet:
		}
	}

	if normaliseOS(u.host.OS()) == osLinux {
		if err := u.reloadManagers(ctx, tx, agentUser, userMgrActive); err != nil {
			return fmt.Errorf("revert %s: %w", u.ID(), err)
		}
	}
	return nil
}

// Status reports whether the Linux slice files exist on disk.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if normaliseOS(u.host.OS()) == osDarwin {
		return contract.Status{Unit: u.ID(), Applied: true, Drift: []string{}}, nil
	}
	work, err := u.host.ReadFile(ctx, PathAgentWorkSlice)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	jobs, err := u.host.ReadFile(ctx, PathAgentJobsSlice)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	var drift []string
	if work.Exists != jobs.Exists {
		if !work.Exists {
			drift = append(drift, PathAgentWorkSlice+" missing")
		}
		if !jobs.Exists {
			drift = append(drift, PathAgentJobsSlice+" missing")
		}
	}
	return contract.Status{
		Unit:    u.ID(),
		Applied: work.Exists && jobs.Exists,
		Drift:   drift,
	}, nil
}

// ExplainPlan returns the formatted plan explanation for a cached plan ID.
func (u *Unit) ExplainPlan(id contract.PlanID) (string, error) {
	b, err := u.lookup(id)
	if err != nil {
		return "", err
	}
	return FormatPlanExplanation(b.summary), nil
}

// PlanSummary returns the structured summary for a cached plan ID.
func (u *Unit) PlanSummary(id contract.PlanID) (PlanSummary, error) {
	b, err := u.lookup(id)
	if err != nil {
		return PlanSummary{}, err
	}
	return b.summary, nil
}

func (u *Unit) buildPlan(ctx context.Context, in contract.Inputs) (planBundle, contract.PlanID, contract.Digest, []contract.Change, []contract.ConfigKey, error) {
	targetOS := normaliseOS(u.host.OS())
	if in.Platform.OS != "" && normaliseOS(in.Platform.OS) != targetOS {
		return planBundle{}, "", "", nil, nil, fmt.Errorf("%w: plan platform %q differs from host %q", ErrInvalidConfig, in.Platform.OS, u.host.OS())
	}
	if targetOS != osLinux && targetOS != osDarwin {
		return planBundle{}, "", "", nil, nil, fmt.Errorf("%w: %q", ErrUnsupportedPlatform, u.host.OS())
	}
	if in.Topology != "" && !in.Topology.Valid() {
		return planBundle{}, "", "", nil, nil, fmt.Errorf("%w: unknown topology %q", ErrInvalidConfig, in.Topology)
	}
	topology := in.Topology
	if topology == "" {
		// Fail closed to separate topology when omitted so the root-owned
		// user-<uid>.slice hard ceiling is never silently dropped (TSK-030).
		topology = contract.TopologySeparate
	}

	metrics, err := u.host.ReadMetrics(ctx)
	if err != nil {
		return planBundle{}, "", "", nil, nil, fmt.Errorf("read host metrics: %w", err)
	}
	metrics.PageSize = u.effectivePageSize(metrics)
	sizingIn, freezeOn, nonDefaults, err := parseConfig(in.Config, metrics)
	if err != nil {
		return planBundle{}, "", "", nil, nil, err
	}
	if freezeOn {
		note, err := u.host.ReadResearchNote(ctx)
		if err != nil {
			return planBundle{}, "", "", nil, nil, fmt.Errorf("%w: %w", ErrFreezeResearchRequired, err)
		}
		if err := ValidateFreezeResearchNote(note); err != nil {
			return planBundle{}, "", "", nil, nil, err
		}
	}

	lim, err := ComputeLimits(sizingIn)
	if err != nil {
		return planBundle{}, "", "", nil, nil, err
	}

	summary := PlanSummary{
		OS:                targetOS,
		Limits:            lim,
		DesktopProtection: lim.DesktopProtectionOn,
		OOMDEnabled:       metrics.OOMDAvailable && targetOS == osLinux,
		PressureFreezeOn:  freezeOn,
	}

	var files []plannedFile
	var changes []contract.Change
	var vendorDropIns []linux.OOMDVendorDropIn
	var needOOMDEnable bool
	var oomdBeforeState string

	var userSlicePath string
	if targetOS == osLinux {
		if topology == contract.TopologySeparate && metrics.AgentUser != "" && metrics.AgentUID >= 0 {
			userSlicePath = UserSliceCeilingDropInPath(metrics.AgentUID)
		}
		files, changes, vendorDropIns, err = u.planLinuxFiles(ctx, metrics, lim, freezeOn, topology)
		if err != nil {
			return planBundle{}, "", "", nil, nil, err
		}
		if metrics.OOMDAvailable {
			curState, err := u.readOOMDState(ctx, metrics)
			if err != nil {
				return planBundle{}, "", "", nil, nil, err
			}
			oomdBeforeState = curState
			needOOMDEnable = curState != linux.OOMDStateEnabledActive
			oomdChange := contract.Change{
				Target: oomdStateTarget,
				Action: contract.ActionNone,
				Before: digestBytes([]byte(curState)),
				After:  digestBytes([]byte(curState)),
				Risk:   contract.RiskLow,
			}
			if needOOMDEnable {
				oomdChange.Action = contract.ActionSet
				oomdChange.After = digestBytes([]byte(linux.OOMDStateEnabledActive))
			}
			changes = append(changes, oomdChange)
		}
	}

	b := planBundle{
		osName:          targetOS,
		topology:        topology,
		userSlicePath:   userSlicePath,
		metrics:         metrics,
		summary:         summary,
		files:           files,
		needOOMDEnable:  needOOMDEnable,
		oomdBeforeState: oomdBeforeState,
		vendorDropIns:   vendorDropIns,
	}
	planID, planDigest := computePlanID(b)
	return b, planID, planDigest, changes, nonDefaults, nil
}

func (u *Unit) resolveForCheckOrApply(ctx context.Context, p contract.Plan) (planBundle, error) {
	if p.Unit != u.ID() {
		return planBundle{}, fmt.Errorf("%w: plan belongs to %q", ErrInvalidConfig, p.Unit)
	}
	if p.StagedInputs != nil {
		b, planID, _, changes, nonDefaults, err := u.buildPlan(ctx, *p.StagedInputs)
		if err != nil {
			return planBundle{}, err
		}
		if planID != p.ID || !changesEqual(changes, p.Changes) || !slices.Equal(nonDefaults, p.NonDefaults) {
			return planBundle{}, fmt.Errorf("%w: live host facts or target files no longer match approved plan %s", ErrPlanDrifted, p.ID)
		}
		u.cachePlan(p.ID, b)
		return b, nil
	}

	b, err := u.lookup(p.ID)
	if err != nil {
		return planBundle{}, err
	}
	if b.summary.PressureFreezeOn {
		note, err := u.host.ReadResearchNote(ctx)
		if err != nil {
			return planBundle{}, fmt.Errorf("%w: %w", ErrFreezeResearchRequired, err)
		}
		if err := ValidateFreezeResearchNote(note); err != nil {
			return planBundle{}, err
		}
	}
	liveMetrics, err := u.host.ReadMetrics(ctx)
	if err != nil {
		return planBundle{}, fmt.Errorf("read live metrics: %w", err)
	}
	if !metricsMatchForPlan(b.metrics, liveMetrics) {
		return planBundle{}, fmt.Errorf("%w: host metrics changed since plan %s", ErrPlanDrifted, p.ID)
	}
	for _, f := range b.files {
		if err := verifyFileUnchanged(ctx, u.host, f.path, f.before); err != nil {
			return planBundle{}, err
		}
	}
	return b, nil
}

func (u *Unit) resolveForVerify(ctx context.Context, p contract.Plan) (planBundle, error) {
	if p.Unit != u.ID() {
		return planBundle{}, fmt.Errorf("%w: plan belongs to %q", ErrInvalidConfig, p.Unit)
	}
	if b, err := u.lookup(p.ID); err == nil {
		return b, nil
	}
	if p.StagedInputs == nil {
		return planBundle{}, fmt.Errorf("%w: %s", ErrPlanUnknown, p.ID)
	}
	b, _, _, _, _, err := u.buildPlan(ctx, *p.StagedInputs)
	if err != nil {
		return planBundle{}, err
	}
	if err := verifyReconstructedTargetsMatchPlan(b, p); err != nil {
		return planBundle{}, err
	}
	return b, nil
}

func verifyReconstructedTargetsMatchPlan(b planBundle, p contract.Plan) error {
	plannedByTarget := make(map[string]contract.Change, len(p.Changes))
	for _, ch := range p.Changes {
		plannedByTarget[ch.Target] = ch
	}
	for _, f := range b.files {
		ch, ok := plannedByTarget[f.path]
		if !ok {
			return fmt.Errorf("%w: target %s missing from approved plan %s", ErrPlanDrifted, f.path, p.ID)
		}
		if f.remove {
			if ch.Action != contract.ActionRemove && ch.Action != contract.ActionNone {
				return fmt.Errorf("%w: target %s action mismatch in plan %s", ErrPlanDrifted, f.path, p.ID)
			}
			continue
		}
		if digestBytes(f.after) != ch.After {
			return fmt.Errorf("%w: target %s desired digest differs from approved plan %s", ErrPlanDrifted, f.path, p.ID)
		}
	}
	return nil
}

func (u *Unit) readOOMDState(ctx context.Context, metrics HostMetrics) (string, error) {
	if prov := u.host.OOMDProvider(); prov != nil {
		st, err := prov.Read(ctx, linux.StateKeyOOMDService)
		if err != nil {
			return "", fmt.Errorf("read systemd-oomd.service state: %w", err)
		}
		return st.Value, nil
	}
	en := "disabled"
	if metrics.OOMDEnabled {
		en = "enabled"
	}
	ac := "inactive"
	if metrics.OOMDActive {
		ac = "active"
	}
	return en + ":" + ac, nil
}

func (u *Unit) resolveLiveUserManagerActive(ctx context.Context, b planBundle) (bool, error) {
	if b.metrics.AgentUID < 0 {
		return false, nil
	}
	if stateHost, ok := u.host.(UserManagerStateHost); ok {
		active, err := stateHost.UserManagerActiveState(ctx, b.metrics.AgentUID)
		if err != nil {
			return false, fmt.Errorf("probe user@%d.service activity: %w", b.metrics.AgentUID, err)
		}
		return active, nil
	}
	liveMetrics, err := u.host.ReadMetrics(ctx)
	if err != nil {
		return false, fmt.Errorf("read live metrics for user manager state: %w", err)
	}
	return liveMetrics.UserManagerActive, nil
}

func (u *Unit) verifyOOMDTargeting(ctx context.Context, b planBundle, liveUserMgrActive bool, userMgrProbeErr error) []string {
	if !b.metrics.OOMDAvailable {
		return nil
	}
	var issues []string
	liveMetrics, err := u.host.ReadMetrics(ctx)
	if err != nil {
		issues = append(issues, fmt.Sprintf("read live metrics: %v", err))
	} else {
		st, err := u.readOOMDState(ctx, liveMetrics)
		if err != nil {
			issues = append(issues, err.Error())
		} else if st != linux.OOMDStateEnabledActive {
			issues = append(issues, fmt.Sprintf("systemd-oomd.service state is %q, want %q", st, linux.OOMDStateEnabledActive))
		}
	}

	if jobs, err := u.host.ReadFile(ctx, PathAgentJobsSlice); err != nil || !jobs.Exists || !strings.Contains(string(jobs.Data), "ManagedOOMMemoryPressure=kill") {
		issues = append(issues, PathAgentJobsSlice+" does not enable ManagedOOMMemoryPressure=kill")
	}
	if work, err := u.host.ReadFile(ctx, PathAgentWorkSlice); err != nil || !work.Exists || !strings.Contains(string(work.Data), "ManagedOOMMemoryPressure=auto") {
		issues = append(issues, PathAgentWorkSlice+" does not keep ManagedOOMMemoryPressure=auto")
	}
	for _, v := range b.vendorDropIns {
		sec := v.Section
		if sec == "" {
			inferred, err := linux.SectionForVendorDropIn(v.OverridePath)
			if err != nil {
				issues = append(issues, err.Error())
				continue
			}
			sec = inferred
		}
		cur, err := u.host.ReadFile(ctx, v.OverridePath)
		if err != nil || !cur.Exists || cur.Symlink || !cur.Regular {
			issues = append(issues, v.OverridePath+" missing")
			continue
		}
		text := string(cur.Data)
		if !strings.Contains(text, "["+sec+"]") || !strings.Contains(text, "ManagedOOMMemoryPressure=auto") || !strings.Contains(text, "ManagedOOMSwap=auto") {
			issues = append(issues, fmt.Sprintf("%s missing [%s] ManagedOOMMemoryPressure=auto / ManagedOOMSwap=auto", v.OverridePath, sec))
		}
	}

	// Verify effective systemd manager properties (including conflicting later
	// drop-ins on -.slice, user@.service, agent-work.slice, or agent-work-jobs.slice).
	if effHost, ok := u.host.(EffectiveOOMDHost); ok {
		if userMgrProbeErr != nil {
			issues = append(issues, userMgrProbeErr.Error())
		} else {
			eff, err := effHost.EffectiveOOMDState(ctx, b.metrics.AgentUser, b.metrics.AgentUID, liveUserMgrActive)
			if err != nil {
				issues = append(issues, fmt.Sprintf("read effective oomd properties: %v", err))
			} else {
				if eff.RootSlice.MemoryPressure == oomdActionKill || eff.RootSlice.Swap == oomdActionKill {
					issues = append(issues, fmt.Sprintf("effective -.slice enables broad oomd kills (MemoryPressure=%q Swap=%q)", eff.RootSlice.MemoryPressure, eff.RootSlice.Swap))
				}
				if eff.UserService.MemoryPressure == oomdActionKill || eff.UserService.Swap == oomdActionKill {
					issues = append(issues, fmt.Sprintf("effective user@%d.service enables broad oomd kills (MemoryPressure=%q Swap=%q)", b.metrics.AgentUID, eff.UserService.MemoryPressure, eff.UserService.Swap))
				}
				if eff.AgentWorkSlice.MemoryPressure == oomdActionKill || eff.AgentWorkSlice.Swap == oomdActionKill {
					issues = append(issues, fmt.Sprintf("effective %s enables oomd kills (MemoryPressure=%q Swap=%q); must stay auto", linux.AgentWorkSliceName, eff.AgentWorkSlice.MemoryPressure, eff.AgentWorkSlice.Swap))
				}
				if eff.AgentJobsSlice.MemoryPressure != oomdActionKill {
					issues = append(issues, fmt.Sprintf("effective %s ManagedOOMMemoryPressure=%q, want kill", linux.AgentJobsSliceName, eff.AgentJobsSlice.MemoryPressure))
				}
				if eff.AgentJobsSlice.Swap == oomdActionKill {
					issues = append(issues, fmt.Sprintf("effective %s enables ManagedOOMSwap=kill", linux.AgentJobsSliceName))
				}
			}
		}
	}
	return issues
}

func (u *Unit) verifyEffectiveLimits(ctx context.Context, effHost EffectiveLimitsHost, b planBundle, liveUserMgrActive bool, userMgrProbeErr error) ([]string, string) {
	eff, err := effHost.EffectiveSliceProperties(ctx, b.metrics.AgentUser, b.metrics.AgentUID)
	if err != nil {
		msg := fmt.Sprintf("inspect effective limits: %v", err)
		return []string{msg}, msg
	}
	var issues []string
	var pending []string
	for _, ctrl := range []string{"cpu", "memory"} {
		if !slices.Contains(eff.AvailableControllers, ctrl) {
			issues = append(issues, fmt.Sprintf("cgroup v2 %s controller is not available", ctrl))
		}
		if !slices.Contains(eff.DelegatedControllers, ctrl) {
			issues = append(issues, fmt.Sprintf("user@%d.service does not delegate %s controller", b.metrics.AgentUID, ctrl))
		}
	}
	lim := b.summary.Limits
	if b.userSlicePath != "" {
		userSlice := fmt.Sprintf("user-%d.slice", b.metrics.AgentUID)
		issues = append(issues, verifyCeilingProperties(userSlice, eff.UserSliceProperties, eff.UserSliceReadErr, lim)...)
	}
	switch {
	case userMgrProbeErr != nil:
		issues = append(issues, userMgrProbeErr.Error())
	case liveUserMgrActive:
		issues = append(issues, verifyCeilingProperties(linux.AgentWorkSliceName, eff.WorkProperties, eff.WorkReadErr, lim)...)
		if eff.ParentReadErr != "" {
			issues = append(issues, eff.ParentReadErr)
		} else {
			wantWeight := strconv.Itoa(lim.CPUWeight)
			if got := eff.ParentProperties["CPUWeight"]; got != wantWeight {
				issues = append(issues, fmt.Sprintf("%s CPUWeight=%q, want %s", linux.AgentSliceName, got, wantWeight))
			}
		}
	default:
		pending = append(pending, linux.AgentWorkSliceName, linux.AgentSliceName)
	}
	if len(issues) > 0 {
		return issues, strings.Join(issues, "; ")
	}
	if len(pending) > 0 {
		return nil, "pending user-manager activation (" + strings.Join(pending, ", ") + "); system limits and controllers verified"
	}
	return nil, "ok"
}

func verifyCeilingProperties(unitName string, props map[string]string, readErr string, lim DerivedLimits) []string {
	if readErr != "" {
		return []string{readErr}
	}
	var issues []string
	wantHigh := strconv.FormatUint(lim.MemoryHighBytes, 10)
	if got := props["MemoryHigh"]; got != wantHigh {
		issues = append(issues, fmt.Sprintf("%s MemoryHigh=%q, want %s", unitName, got, wantHigh))
	}
	wantMax := strconv.FormatUint(lim.MemoryMaxBytes, 10)
	if got := props["MemoryMax"]; got != wantMax {
		issues = append(issues, fmt.Sprintf("%s MemoryMax=%q, want %s", unitName, got, wantMax))
	}
	wantTasks := strconv.Itoa(lim.TasksMax)
	if got := props["TasksMax"]; got != wantTasks {
		issues = append(issues, fmt.Sprintf("%s TasksMax=%q, want %s", unitName, got, wantTasks))
	}
	rawQuota := props["CPUQuotaPerSecUSec"]
	wantQuotaUsec := int64(lim.CPUQuotaPercent) * 10_000
	gotUsec, isInf, perr := linux.ParseSystemdTimespanUsec(rawQuota)
	if perr != nil || isInf || gotUsec != wantQuotaUsec {
		issues = append(issues, fmt.Sprintf("%s CPUQuotaPerSecUSec=%q, want %dus", unitName, rawQuota, wantQuotaUsec))
	}
	return issues
}

func (u *Unit) verifySessionOOMFloor(ctx context.Context, floorHost SessionOOMFloorHost, b planBundle) (bool, string) {
	want := b.summary.Limits.AgentOOMScoreAdjust
	st, err := floorHost.UserServiceOOMFloor(ctx, b.metrics.AgentUID)
	if err != nil {
		return false, fmt.Sprintf("read user@%d.service OOMScoreAdjust: %v", b.metrics.AgentUID, err)
	}
	if !st.HasConfigured {
		return false, fmt.Sprintf("user@%d.service has no configured OOMScoreAdjust floor (want %d)", b.metrics.AgentUID, want)
	}
	if st.ConfiguredScore < linux.MinAgentOOMScoreAdjust || st.ConfiguredScore > want {
		return false, fmt.Sprintf("user@%d.service configured OOMScoreAdjust=%d, want %d (non-immune)", b.metrics.AgentUID, st.ConfiguredScore, want)
	}
	if st.HasLiveScore {
		if st.LiveScore < linux.MinAgentOOMScoreAdjust {
			return false, fmt.Sprintf("user@%d.service live pid %d oom_score_adj=%d is OOM-immune (forbidden)", b.metrics.AgentUID, st.MainPID, st.LiveScore)
		}
		if st.LiveScore > want {
			return true, fmt.Sprintf("pending activation: user@%d.service pid %d needs a fresh session (live oom_score_adj=%d, configured %d)",
				b.metrics.AgentUID, st.MainPID, st.LiveScore, st.ConfiguredScore)
		}
		return true, fmt.Sprintf("verified live: user@%d.service pid %d oom_score_adj=%d (configured %d)",
			b.metrics.AgentUID, st.MainPID, st.LiveScore, st.ConfiguredScore)
	}
	return true, fmt.Sprintf("pending activation: user@%d.service not running (configured OOMScoreAdjust=%d)",
		b.metrics.AgentUID, st.ConfiguredScore)
}

func (u *Unit) effectivePageSize(metrics HostMetrics) uint64 {
	if metrics.PageSize > 0 {
		return metrics.PageSize
	}
	if psh, ok := u.host.(PageSizeHost); ok {
		if ps := psh.PageSize(); ps > 0 {
			return ps
		}
	}
	return linux.HostPageSize()
}

func (u *Unit) activateUserSlices(ctx context.Context, tx contract.Tx, agentUser string, userMgrActive bool) error {
	if !userMgrActive || agentUser == "" {
		return nil
	}
	bin := u.host.SystemctlBin()
	res, err := tx.Run(ctx, contract.Command{
		Argv:    []string{bin, flagSystemctlUser, "--machine=" + agentUser + "@", "start", linux.AgentWorkSliceName, linux.AgentJobsSliceName},
		Timeout: reloadTimeout,
	})
	if err != nil {
		return fmt.Errorf("activate user slices: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: systemctl --user start %s %s exited %d", ErrPreconditionFailed, linux.AgentWorkSliceName, linux.AgentJobsSliceName, res.ExitCode)
	}
	return nil
}

func (u *Unit) reloadManagers(ctx context.Context, tx contract.Tx, agentUser string, userMgrActive bool) error {
	bin := u.host.SystemctlBin()
	res, err := tx.Run(ctx, contract.Command{
		Argv:    []string{bin, cmdDaemonReload},
		Timeout: reloadTimeout,
	})
	if err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: systemctl daemon-reload exited %d", ErrPreconditionFailed, res.ExitCode)
	}
	if userMgrActive && agentUser != "" {
		res, err := tx.Run(ctx, contract.Command{
			Argv:    []string{bin, flagSystemctlUser, "--machine=" + agentUser + "@", cmdDaemonReload},
			Timeout: reloadTimeout,
		})
		if err != nil {
			return fmt.Errorf("user systemctl daemon-reload: %w", err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("%w: user systemctl daemon-reload exited %d", ErrPreconditionFailed, res.ExitCode)
		}
	}
	return nil
}

func (u *Unit) resolveRevertManagerInfo(ctx context.Context, accountFromSlice string) (string, bool) {
	if metrics, err := u.host.ReadMetrics(ctx); err == nil {
		user := metrics.AgentUser
		if user == "" {
			user = accountFromSlice
		}
		return user, metrics.UserManagerActive
	}
	return accountFromSlice, false
}

func (u *Unit) resolvePriorOOMDState(ch contract.AppliedChange, reader BackupReader) (string, error) {
	if reader != nil && ch.Backup != "" {
		if snapData, ok := reader.Backup(ch.Backup); ok {
			if decoded, err := u.host.DecodeOOMDSnapshot(snapData); err == nil {
				return decoded, nil
			}
			// FakeTx may store the state string directly when snapshotted via a test double.
			raw := strings.TrimSpace(string(snapData))
			if slices.Contains(linux.AllOOMDStates(), raw) {
				return raw, nil
			}
		}
	}
	if ch.Before != "" {
		if st, ok := u.host.ResolveOOMDStateByDigest(ch.Before); ok {
			return st, nil
		}
	}
	return "", fmt.Errorf("%w: cannot resolve prior systemd-oomd.service state for revert", ErrBackupMissing)
}

func (u *Unit) planLinuxFiles(ctx context.Context, metrics HostMetrics, lim DerivedLimits, freezeOn bool, topology contract.Topology) ([]plannedFile, []contract.Change, []linux.OOMDVendorDropIn, error) {
	risk := contract.RiskLow
	if freezeOn {
		risk = contract.RiskHigh
	}
	pageSize := u.effectivePageSize(metrics)
	type spec struct {
		path   string
		data   []byte
		remove bool
	}
	sliceCfg := linux.AgentWorkSliceConfig{
		ConditionUser:     metrics.AgentUser,
		MemoryHighBytes:   lim.MemoryHighBytes,
		MemoryMaxBytes:    lim.MemoryMaxBytes,
		MemorySwapMaxByte: lim.MemorySwapMaxBytes,
		CPUQuotaPercent:   lim.CPUQuotaPercent,
		TasksMax:          lim.TasksMax,
	}
	specs := []spec{
		{
			path: PathAgentWorkSlice,
			data: linux.RenderAgentWorkSlice(sliceCfg),
		},
		{
			path: PathAgentJobsSlice,
			data: linux.RenderAgentJobsSlice(linux.AgentJobsSliceConfig{
				ConditionUser:       metrics.AgentUser,
				OOMDEnabled:         metrics.OOMDAvailable,
				OOMDPressurePercent: lim.OOMDPressurePercent,
			}),
		},
		{
			path: PathAgentParentDrop,
			data: linux.RenderAgentParentDropIn(lim.CPUWeight),
		},
		{
			path: PathResourcePolicyConf,
			data: linux.RenderResourcePolicyConfigWithPageSize(linux.ResourcePolicyConfig{
				DesktopMemoryLow:         lim.DesktopProtectionOn,
				PressureFreezeLargestJob: freezeOn,
				JobMemoryHighBytes:       lim.JobMemoryHighBytes,
				JobMemoryMaxBytes:        lim.JobMemoryMaxBytes,
				AgentOOMScoreAdjust:      lim.AgentOOMScoreAdjust,
				OOMDPressurePercent:      lim.OOMDPressurePercent,
			}, pageSize),
		},
	}

	if metrics.AgentUser != "" && metrics.AgentUID >= 0 {
		oomFloorData, err := linux.RenderUserServiceOOMFloorDropIn(lim.AgentOOMScoreAdjust)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("render user@%d.service OOM floor drop-in: %w", metrics.AgentUID, err)
		}
		specs = append(specs, spec{
			path: UserServiceOOMFloorDropInPath(metrics.AgentUID),
			data: oomFloorData,
		})
		if topology == contract.TopologySeparate {
			specs = append(specs, spec{
				path: UserSliceCeilingDropInPath(metrics.AgentUID),
				data: linux.RenderUserSliceCeilingDropIn(sliceCfg),
			})
		}
	}

	if lim.DesktopProtectionOn {
		userSliceData, err := linux.RenderAncestorMemoryLowDropInWithPageSize(linux.UserSliceName, linux.OOMDSectionSlice, lim.AncestorMemoryLowBytes, pageSize)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("render %s MemoryLow drop-in: %w", linux.UserSliceName, err)
		}
		specs = append(specs,
			spec{path: PathSessionLowDropIn, data: linux.RenderMemoryLowDropInWithPageSize(linux.SessionSliceName, lim.SessionMemoryLowBytes, pageSize)},
			spec{path: PathAppLowDropIn, data: linux.RenderMemoryLowDropInWithPageSize(linux.AppSliceName, lim.AppMemoryLowBytes, pageSize)},
			spec{path: PathUserSliceLowDropIn, data: userSliceData},
		)
		if metrics.AgentUser != "" && metrics.AgentUID >= 0 {
			uidSliceName := fmt.Sprintf("user-%d.slice", metrics.AgentUID)
			uidSliceData, err := linux.RenderAncestorMemoryLowDropInWithPageSize(uidSliceName, linux.OOMDSectionSlice, lim.AncestorMemoryLowBytes, pageSize)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("render %s MemoryLow drop-in: %w", uidSliceName, err)
			}
			uidSvcName := fmt.Sprintf("user@%d.service", metrics.AgentUID)
			uidSvcData, err := linux.RenderAncestorMemoryLowDropInWithPageSize(uidSvcName, linux.OOMDSectionService, lim.AncestorMemoryLowBytes, pageSize)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("render %s MemoryLow drop-in: %w", uidSvcName, err)
			}
			specs = append(specs,
				spec{path: UserUIDSliceLowDropInPath(metrics.AgentUID), data: uidSliceData},
				spec{path: UserServiceLowDropInPath(metrics.AgentUID), data: uidSvcData},
			)
		}
	} else {
		specs = append(specs,
			spec{path: PathSessionLowDropIn, remove: true},
			spec{path: PathAppLowDropIn, remove: true},
			spec{path: PathUserSliceLowDropIn, remove: true},
		)
		if metrics.AgentUser != "" && metrics.AgentUID >= 0 {
			specs = append(specs,
				spec{path: UserUIDSliceLowDropInPath(metrics.AgentUID), remove: true},
				spec{path: UserServiceLowDropInPath(metrics.AgentUID), remove: true},
			)
		}
	}

	var vendorDropIns []linux.OOMDVendorDropIn
	if metrics.OOMDAvailable {
		for _, v := range u.host.VendorOOMDDropIns() {
			sec := v.Section
			if sec == "" {
				inferred, err := linux.SectionForVendorDropIn(v.OverridePath)
				if err != nil {
					return nil, nil, nil, fmt.Errorf("vendor oomd drop-in %s: %w", v.OverridePath, err)
				}
				sec = inferred
			}
			data, err := linux.RenderOOMDVendorOverride(sec)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("render vendor oomd drop-in %s: %w", v.OverridePath, err)
			}
			vendorDropIns = append(vendorDropIns, linux.OOMDVendorDropIn{OverridePath: v.OverridePath, Section: sec})
			specs = append(specs, spec{path: v.OverridePath, data: data})
		}
	}

	files := make([]plannedFile, 0, len(specs))
	changes := make([]contract.Change, 0, len(specs))
	for _, sp := range specs {
		st, err := u.host.ReadFile(ctx, sp.path)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("read %s: %w", sp.path, err)
		}
		if st.Exists && (st.Symlink || !st.Regular) {
			return nil, nil, nil, fmt.Errorf("%w: %s is a symlink or not a regular file", ErrInvalidConfig, sp.path)
		}
		pf := plannedFile{path: sp.path, before: st, after: sp.data, remove: sp.remove}
		files = append(files, pf)
		changes = append(changes, plannedChange(pf, risk))
	}
	return files, changes, vendorDropIns, nil
}

func plannedChange(pf plannedFile, risk contract.Risk) contract.Change {
	if pf.remove {
		if !pf.before.Exists {
			return contract.Change{Target: pf.path, Action: contract.ActionNone, Risk: risk}
		}
		return contract.Change{Target: pf.path, Action: contract.ActionRemove, Before: digestBytes(pf.before.Data), Risk: risk}
	}
	after := digestBytes(pf.after)
	if !pf.before.Exists {
		return contract.Change{Target: pf.path, Action: contract.ActionCreate, After: after, Risk: risk}
	}
	before := digestBytes(pf.before.Data)
	if before == after {
		return contract.Change{Target: pf.path, Action: contract.ActionNone, Before: before, After: after, Risk: risk}
	}
	return contract.Change{Target: pf.path, Action: contract.ActionReplace, Before: before, After: after, Risk: risk}
}

func parseConfig(cfg map[contract.ConfigKey]string, metrics HostMetrics) (SizingInputs, bool, []contract.ConfigKey, error) {
	in := SizingInputs{
		TotalRAMBytes:  metrics.TotalRAMBytes,
		TotalSwapBytes: metrics.TotalSwapBytes,
		PageSize:       metrics.PageSize,
		CPUCores:       metrics.CPUCores,
		Role:           metrics.Role,
		Baseline:       metrics.Baseline,
	}
	var nonDefaults []contract.ConfigKey
	freezeOn := false

	if raw, ok := cfg[ConfigReserveFixedGiB]; ok && strings.TrimSpace(raw) != "" {
		v, err := parsePositiveGiB(raw)
		if err != nil {
			return SizingInputs{}, false, nil, fmt.Errorf("%s: %w", ConfigReserveFixedGiB, err)
		}
		in.ExplicitFixedReserve = &v
		nonDefaults = append(nonDefaults, ConfigReserveFixedGiB)
	}
	if raw, ok := cfg[ConfigReservePercent]; ok && strings.TrimSpace(raw) != "" {
		v, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return SizingInputs{}, false, nil, fmt.Errorf("%w: %s=%q", ErrInvalidConfig, ConfigReservePercent, raw)
		}
		in.ExplicitReservePercent = &v
		nonDefaults = append(nonDefaults, ConfigReservePercent)
	}
	if raw, ok := cfg[ConfigDesktopMemoryLow]; ok && strings.TrimSpace(raw) != "" {
		v, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return SizingInputs{}, false, nil, fmt.Errorf("%w: %s=%q", ErrInvalidConfig, ConfigDesktopMemoryLow, raw)
		}
		in.DesktopProtection = &v
		if !v {
			nonDefaults = append(nonDefaults, ConfigDesktopMemoryLow)
		}
	}
	if raw, ok := cfg[ConfigJobMemoryMaxGiB]; ok && strings.TrimSpace(raw) != "" {
		v, err := parsePositiveGiB(raw)
		if err != nil {
			return SizingInputs{}, false, nil, fmt.Errorf("%s: %w", ConfigJobMemoryMaxGiB, err)
		}
		in.ExplicitJobMemoryMax = &v
		nonDefaults = append(nonDefaults, ConfigJobMemoryMaxGiB)
	}
	if raw, ok := cfg[ConfigAgentOOMScoreAdj]; ok && strings.TrimSpace(raw) != "" {
		v, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return SizingInputs{}, false, nil, fmt.Errorf("%w: %s=%q", ErrInvalidConfig, ConfigAgentOOMScoreAdj, raw)
		}
		in.AgentOOMScoreAdjust = &v
		nonDefaults = append(nonDefaults, ConfigAgentOOMScoreAdj)
	}
	if raw, ok := cfg[ConfigCPUWeight]; ok && strings.TrimSpace(raw) != "" {
		v, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return SizingInputs{}, false, nil, fmt.Errorf("%w: %s=%q", ErrInvalidConfig, ConfigCPUWeight, raw)
		}
		in.CPUWeight = &v
		nonDefaults = append(nonDefaults, ConfigCPUWeight)
	}
	if raw, ok := cfg[ConfigReserveCores]; ok && strings.TrimSpace(raw) != "" {
		v, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return SizingInputs{}, false, nil, fmt.Errorf("%w: %s=%q", ErrInvalidConfig, ConfigReserveCores, raw)
		}
		in.ReserveCores = &v
		nonDefaults = append(nonDefaults, ConfigReserveCores)
	}
	if raw, ok := cfg[ConfigOOMDPressurePct]; ok && strings.TrimSpace(raw) != "" {
		v, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return SizingInputs{}, false, nil, fmt.Errorf("%w: %s=%q", ErrInvalidConfig, ConfigOOMDPressurePct, raw)
		}
		in.OOMDPressurePercent = &v
		nonDefaults = append(nonDefaults, ConfigOOMDPressurePct)
	}
	if raw, ok := cfg[ConfigPressureFreeze]; ok && strings.TrimSpace(raw) != "" {
		v, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return SizingInputs{}, false, nil, fmt.Errorf("%w: %s=%q", ErrInvalidConfig, ConfigPressureFreeze, raw)
		}
		freezeOn = v
		if freezeOn {
			nonDefaults = append(nonDefaults, ConfigPressureFreeze)
		}
	}
	return in, freezeOn, nonDefaults, nil
}

func parsePositiveGiB(raw string) (uint64, error) {
	f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || f <= 0 {
		return 0, fmt.Errorf("%w: expected positive GiB number, got %q", ErrInvalidConfig, raw)
	}
	kib := uint64(f * 1024 * 1024)
	if kib == 0 {
		return 0, fmt.Errorf("%w: GiB value %q too small", ErrInvalidConfig, raw)
	}
	return kib * bytesPerKiB, nil
}

func readBackupBytes(ctx context.Context, fileTx contract.FileTx, reader BackupReader, runID contract.RunID, ch contract.AppliedChange) ([]byte, error) {
	if fileTx != nil && runID != "" {
		data, err := fileTx.ReadBackup(ctx, runID, ch.Target)
		if err == nil {
			if data == nil {
				return nil, fmt.Errorf("%w: %s was absent in backup for run %s", ErrBackupMissing, ch.Target, runID)
			}
			return data, nil
		}
		if reader == nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrBackupMissing, ch.Target, err)
		}
	}
	if reader != nil {
		if data, ok := reader.Backup(ch.Backup); ok {
			return data, nil
		}
	}
	return nil, fmt.Errorf("%w: backup %s for %s", ErrBackupMissing, ch.Backup, ch.Target)
}

func readBackupMeta(ctx context.Context, metaTx BackupMetaTx, metaReader BackupMetaReader, runID contract.RunID, ch contract.AppliedChange) (fs.FileMode, contract.Owner, bool, error) {
	if metaTx != nil && runID != "" {
		perm, owner, ok, err := metaTx.ReadBackupMeta(ctx, runID, ch.Target)
		if err == nil && ok {
			return perm, owner, true, nil
		}
		if err != nil && metaReader == nil {
			return 0, contract.Owner{}, false, fmt.Errorf("%w: read metadata for %s: %w", ErrBackupMissing, ch.Target, err)
		}
	}
	if metaReader != nil && ch.Backup != "" {
		if perm, owner, ok := metaReader.BackupMeta(ch.Backup); ok {
			return perm, owner, true, nil
		}
	}
	return 0, contract.Owner{}, false, nil
}

func (u *Unit) isAllowedRevertTarget(target string) bool {
	if target == oomdStateTarget {
		return true
	}
	clean := filepath.Clean(target)
	switch clean {
	case PathAgentWorkSlice, PathAgentJobsSlice, PathAgentParentDrop,
		PathResourcePolicyConf, PathSessionLowDropIn, PathAppLowDropIn,
		PathUserSliceLowDropIn:
		return true
	}
	for _, v := range u.host.VendorOOMDDropIns() {
		if filepath.Clean(v.OverridePath) == clean {
			return true
		}
	}
	dir := filepath.Dir(clean)
	base := filepath.Base(clean)
	if (base == memoryLowDropInName || base == userSliceCeilingDropIn) && isUserUIDSliceDropDir(dir) {
		return true
	}
	if (base == memoryLowDropInName || base == oomFloorDropInName) && isUserUIDServiceDropDir(dir) {
		return true
	}
	if strings.HasSuffix(base, ".conf") && (dir == userSvcDropInDir || dir == rootSliceDropInDir) {
		return true
	}
	return false
}

func stripXattrTarget(target string) (string, bool) {
	sep := strings.LastIndex(target, xattrSeparator)
	if sep < 0 {
		return "", false
	}
	attr := target[sep+len(xattrSeparator):]
	if attr == "" || strings.ContainsRune(attr, '/') {
		return "", false
	}
	return target[:sep], true
}

func isManagedDropInDir(dir string) bool {
	clean := filepath.Clean(dir)
	switch clean {
	case "/etc/systemd/user/agent.slice.d",
		"/etc/systemd/user/session.slice.d",
		"/etc/systemd/user/app.slice.d",
		"/etc/systemd/system/user.slice.d",
		userSvcDropInDir,
		rootSliceDropInDir,
		"/etc/agent-workstation-kit":
		return true
	default:
		return isUserUIDSliceDropDir(clean) || isUserUIDServiceDropDir(clean)
	}
}

func isUserUIDSliceDropDir(dir string) bool {
	if filepath.Dir(dir) != etcSystemdSystemDir {
		return false
	}
	name := filepath.Base(dir)
	trimmed, ok := strings.CutPrefix(name, "user-")
	if !ok {
		return false
	}
	digits, ok := strings.CutSuffix(trimmed, ".slice.d")
	return ok && isAllDigits(digits)
}

func isUserUIDServiceDropDir(dir string) bool {
	if filepath.Dir(dir) != etcSystemdSystemDir {
		return false
	}
	name := filepath.Base(dir)
	trimmed, ok := strings.CutPrefix(name, "user@")
	if !ok {
		return false
	}
	digits, ok := strings.CutSuffix(trimmed, ".service.d")
	return ok && isAllDigits(digits)
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseConditionUser(data []byte) string {
	for _, line := range strings.Split(string(data), "\n") {
		if val, ok := strings.CutPrefix(strings.TrimSpace(line), "ConditionUser="); ok {
			return strings.TrimSpace(val)
		}
	}
	return ""
}

func metricsMatchForPlan(a, b HostMetrics) bool {
	return a.AgentUser == b.AgentUser &&
		a.AgentUID == b.AgentUID &&
		a.TotalRAMBytes == b.TotalRAMBytes &&
		a.TotalSwapBytes == b.TotalSwapBytes &&
		a.CPUCores == b.CPUCores &&
		a.Role == b.Role &&
		a.OOMDAvailable == b.OOMDAvailable &&
		a.OOMDEnabled == b.OOMDEnabled &&
		a.OOMDActive == b.OOMDActive &&
		a.UserManagerActive == b.UserManagerActive &&
		a.Baseline.Source == b.Baseline.Source &&
		slices.Equal(a.Baseline.Samples, b.Baseline.Samples)
}

func changesEqual(a, b []contract.Change) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func verifyFileUnchanged(ctx context.Context, host Host, path string, planned FileState) error {
	cur, err := host.ReadFile(ctx, path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if cur.Exists != planned.Exists || cur.Regular != planned.Regular || cur.Symlink != planned.Symlink || !bytes.Equal(cur.Data, planned.Data) {
		return fmt.Errorf("%w: %s changed since plan", ErrPlanDrifted, path)
	}
	return nil
}

func normaliseOS(osName string) string {
	switch strings.ToLower(strings.TrimSpace(osName)) {
	case osMacOS, osDarwin:
		return osDarwin
	default:
		return strings.ToLower(strings.TrimSpace(osName))
	}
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

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	h := sha256.New()
	_, _ = h.Write([]byte(b.osName + "\x00" + b.metrics.AgentUser + "\x00" + strconv.Itoa(b.metrics.AgentUID) + "\x00"))
	_, _ = h.Write([]byte(FormatPlanExplanation(b.summary)))
	for _, f := range b.files {
		_, _ = h.Write([]byte("\x00" + f.path + "\x00"))
		if f.before.Exists {
			_, _ = h.Write([]byte("1:"))
			_, _ = h.Write(f.before.Data)
		} else {
			_, _ = h.Write([]byte("0:"))
		}
		_, _ = h.Write([]byte("\x00"))
		if f.remove {
			_, _ = h.Write([]byte("rm"))
		} else {
			_, _ = h.Write(f.after)
		}
	}
	if b.needOOMDEnable {
		_, _ = h.Write([]byte("\x00oomd=1:" + b.oomdBeforeState))
	} else {
		_, _ = h.Write([]byte("\x00oomd=0:" + b.oomdBeforeState))
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return contract.PlanID("resource-limits-" + sum[:16]), contract.Digest(sum)
}

func digestBytes(data []byte) contract.Digest {
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func joinOrOK(issues []string) string {
	if len(issues) == 0 {
		return "ok"
	}
	return strings.Join(issues, "; ")
}
