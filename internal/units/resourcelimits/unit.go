package resourcelimits

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/linux"
)

// Check names reported by Verify.
const (
	CheckDesktopServiceCeilings = contract.CheckName("resources.desktop_service_ceilings")
	CheckContainerSliceDropIns  = contract.CheckName("resources.container_slice_dropins")
	CheckContainerCgroupVerify  = contract.CheckName("resources.container_cgroup_ancestry")
	CheckIntendedConfig         = contract.CheckName("resources.intended_config")
	CheckMacOSQoSAndGaps        = contract.CheckName("resources.macos_qos_and_vm_gaps")
	CheckMacOSContainerVMCaps   = contract.CheckName("resources.macos_container_vm_caps")
)

const (
	maxCachedPlans        = 32
	xattrTargetMarker     = "#xattr:"
	loadStateLoaded       = "loaded"
	loadStateNotFound     = "not-found"
	loadStateError        = "error"
	loadStateBad          = "bad-setting"
	loadStateMasked       = "masked"
	activeStateActive     = "active"
	activeStatePreview    = "preview"
	activeStateNotInst    = "not-installed"
	envXDGRuntimeDir      = "XDG_RUNTIME_DIR"
	envDBusSessionBus     = "DBUS_SESSION_BUS_ADDRESS"
	runtimeDocker         = "docker"
	runtimePodman         = "podman"
	unitDockerService     = "docker.service"
	unitPodmanService     = "podman.service"
	binOrb                = "orb"
	argInfo               = "info"
	argContext            = "--context"
	dockerDesktopContext  = "desktop-linux"
	argFormat             = "--format"
	argConfig             = "config"
	argGet                = "get"
	argMemoryMiB          = "memory_mib"
	argDockerInfoFormat   = "{{.OperatingSystem}}\t{{.MemTotal}}"
	sharedDirMode         = fs.FileMode(0o755)
	sharedFileMode        = fs.FileMode(0o644)
	daemonReloadTimeout   = 30 * time.Second
	macOSLaunchdNote      = "On macOS, launchd agents cannot be memory-capped; desktop-service drop-ins are skipped and runaway helpers are reported by doctor."
	macOSVMSharedNote     = "On macOS, Docker Desktop and OrbStack run separate Linux VMs; their separately configured VM memory caps do not form one shared agent-work ceiling with the rest of agent work."
	notRunningUsageText   = "not running (no current measurement)"
	previewOnlyUsageText  = "preview only (target host not queried)"
	notInstalledUsageText = "not installed (optional service absent)"
	slicePrereqNote       = "agent-work.slice is not loaded yet (provisioned by TSK-030); capped jobs omit --slice=agent-work.slice and container slice charging waits until the slice is active."
)

// Sentinel errors returned by the resource-limits unit.
var (
	ErrInvalidConfig    = errors.New("invalid resource-limits configuration")
	ErrPlanUnknown      = errors.New("unknown resource-limits plan")
	ErrPlanDrifted      = errors.New("resource-limits target drifted")
	ErrBackupMissing    = errors.New("resource-limits backup unavailable")
	ErrChecksumMismatch = errors.New("resource-limits backup digest mismatch")
	ErrFileTxRequired   = errors.New("resource-limits requires file transactions")
)

// BackupReader is an optional in-process backup fallback for test fakes that do
// not implement contract.FileTx.
type BackupReader interface {
	Backup(ref contract.BackupRef) ([]byte, bool)
}

// Options configures a resource-limits Unit instance.
type Options struct {
	OS                   string
	Scope                contract.Scope
	UID                  int
	UserHome             string
	XDGConfigHome        string
	UserUnitDir          string
	DockerConfigPath     string
	PodmanConfDir        string
	FSRoot               string
	Runner               platform.CommandRunner
	ProcRoot             string
	CgroupRoot           string
	RunUserRoot          string
	Machine              string
	Account              string
	SliceName            string
	Bin                  linux.Binaries
	LaunchctlBin         string
	TaskpolicyBin        string
	DockerBin            string
	OrbBin               string
	DockerDesktopAppPath string
	OrbStackAppPath      string
	Owner                *contract.Owner
	PreviewOnly          bool
	// ManagedChangeForPath optionally queries kit receipts to confirm whether
	// resource-limits previously created or modified a shared file such as
	// rootless daemon.json. Without ownership evidence, opt-out leaves shared
	// operator files untouched.
	ManagedChangeForPath func(path string) (contract.AppliedChange, bool, error)
	// ManagedBackupForChange optionally reads the pre-apply backup bytes for a
	// managed AppliedChange so opt-out can confirm the kit introduced
	// "cgroup-parent" rather than stripping a pre-existing operator key.
	ManagedBackupForChange func(change contract.AppliedChange) ([]byte, bool, error)
}

// ServiceCeilingPreview pairs a planned service ceiling with its measured normal use.
type ServiceCeilingPreview struct {
	Unit        string
	DisplayName string
	MemoryHigh  string
	MemoryMax   string
	CPUQuota    string
	Restart     string
	NormalUse   string
	ActiveState string
	Reason      string
	SourceURL   string
	Overridden  bool
	ExceedsHigh bool
}

// ContainerSlicePreview describes one container runtime service configured for agent-work.slice.
type ContainerSlicePreview struct {
	Unit                   string
	Runtime                string
	Slice                  string
	ConfigPath             string
	Reason                 string
	SourceURL              string
	ActiveState            string
	CurrentSlice           string
	NeedsRestartTransition bool
	TransitionNote         string
}

// PlanReport provides human-readable and structured preview details for Plan.
type PlanReport struct {
	OS                     string
	DesktopCeilingsEnabled bool
	AgentJobsInCeiling     bool
	SliceName              string
	SliceLoaded            bool
	SlicePrerequisiteNote  string
	DesktopServices        []ServiceCeilingPreview
	ContainerServices      []ContainerSlicePreview
	MacOSAgentQoS          string
	MacOSVMMemoryGiB       int
	MacOSNotes             []string
	Handovers              []contract.Handover
	ManualSteps            []ManualStep
}

// RestartRequest represents an explicit person-triggered service restart.
type RestartRequest struct {
	Service           string
	TriggeredByPerson bool
}

// JobRequest describes an agent job launched through the capped job runner.
type JobRequest struct {
	ScopeName string
	Command   []string
	Env       []string
	Dir       string
	Stdin     io.Reader
	Stdout    io.Writer
	Stderr    io.Writer
	DirectIO  bool
}

// JobResult reports the outcome and placement of a RunAgentJob execution.
type JobResult struct {
	Exec    platform.ExecResult
	InSlice bool
	QoS     string
	Enabled bool
}

// JobPreview reports the resolved argv and placement for a job without executing it.
type JobPreview struct {
	Argv      []string `json:"argv"`
	InSlice   bool     `json:"in_slice"`
	SliceName string   `json:"slice_name,omitempty"`
	QoS       string   `json:"qos,omitempty"`
	Enabled   bool     `json:"enabled"`
}

type fileSnapshot struct {
	exists  bool
	regular bool
	symlink bool
	mode    fs.FileMode
	data    []byte
}

type plannedDropIn struct {
	logicalPath    string
	unit           string
	isDesktop      bool
	isConfigFile   bool
	runtimeName    string
	ceiling        linux.ServiceCeiling
	slice          string
	normalUse      string
	transitionNote string
	before         fileSnapshot
	beforeDigest   contract.Digest
	want           []byte
	action         contract.ChangeAction
}

type planBundle struct {
	osName                 string
	desktopCeilingsEnabled bool
	agentJobsInCeiling     bool
	dropIns                []plannedDropIn
	report                 PlanReport
}

// Unit implements contract.Unit for contract.UnitResourceLimits (TSK-044).
type Unit struct {
	opts  Options
	mu    sync.Mutex
	plans map[contract.PlanID]planBundle
	order []contract.PlanID
}

var _ contract.Unit = (*Unit)(nil)

// New constructs a resource-limits Unit with opts.
func New(opts Options) *Unit {
	return &Unit{
		opts:  opts,
		plans: make(map[contract.PlanID]planBundle),
	}
}

// ID returns contract.UnitResourceLimits.
func (u *Unit) ID() contract.UnitID { return contract.UnitResourceLimits }

func (u *Unit) targetOS() string {
	if u.opts.OS != "" {
		return u.opts.OS
	}
	return runtime.GOOS
}

func (u *Unit) sliceName() string {
	if u.opts.SliceName != "" {
		return u.opts.SliceName
	}
	return linux.AgentWorkSlice
}

func (u *Unit) resolvedConfigOwner() *contract.Owner {
	if u.opts.Owner != nil {
		owner := *u.opts.Owner
		return &owner
	}
	if u.opts.UID > 0 {
		if acct, err := user.LookupId(strconv.Itoa(u.opts.UID)); err == nil {
			if gid, gerr := strconv.Atoi(acct.Gid); gerr == nil && gid >= 0 {
				return &contract.Owner{UID: u.opts.UID, GID: gid}
			}
		}
	}
	return nil
}

func (u *Unit) resolvedUserHome() string {
	if strings.TrimSpace(u.opts.UserHome) != "" {
		return u.opts.UserHome
	}
	if u.opts.UID >= 0 {
		if acct, err := user.LookupId(strconv.Itoa(u.opts.UID)); err == nil && strings.TrimSpace(acct.HomeDir) != "" {
			return acct.HomeDir
		}
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return home
	}
	if u.opts.Account != "" {
		return filepath.Join("/home", u.opts.Account)
	}
	return filepath.Join("/home", "uid-"+strconv.Itoa(u.opts.UID))
}

func (u *Unit) dockerPriorCgroupParent(dockerPath, slice string) (managedCh contract.AppliedChange, owned bool, priorRaw json.RawMessage, hasPrior bool, err error) {
	if u.opts.ManagedChangeForPath == nil {
		return contract.AppliedChange{}, false, nil, false, nil
	}
	managedCh, owned, err = u.opts.ManagedChangeForPath(dockerPath)
	if err != nil {
		return contract.AppliedChange{}, false, nil, false, fmt.Errorf("check ownership of %s: %w", dockerPath, err)
	}
	if !owned || managedCh.Action != contract.ActionReplace || u.opts.ManagedBackupForChange == nil {
		return managedCh, owned, nil, false, nil
	}
	orig, hasOrig, berr := u.opts.ManagedBackupForChange(managedCh)
	if berr != nil {
		return contract.AppliedChange{}, false, nil, false, fmt.Errorf("inspect backup ownership of %s: %w", dockerPath, berr)
	}
	if !hasOrig {
		return managedCh, owned, nil, false, nil
	}
	hadKey, matchesSlice := linux.DockerDaemonHasCgroupParent(orig, slice)
	if hadKey && matchesSlice {
		return managedCh, false, nil, false, nil
	}
	if hadKey {
		priorRaw, hasPrior = linux.DockerDaemonCgroupParentRaw(orig)
	}
	return managedCh, owned, priorRaw, hasPrior, nil
}

func (u *Unit) dockerConfigPath() string {
	if u.opts.DockerConfigPath != "" {
		return u.opts.DockerConfigPath
	}
	return linux.RootlessDockerDaemonConfigPath(u.resolvedUserHome(), u.opts.XDGConfigHome)
}

func (u *Unit) podmanConfPath() string {
	dir := u.opts.PodmanConfDir
	if dir == "" {
		dir = linux.RootlessPodmanConfDir(u.resolvedUserHome(), u.opts.XDGConfigHome)
	}
	return filepath.Join(dir, linux.DropInFileName)
}

func (u *Unit) systemd() *linux.UserSystemd {
	return &linux.UserSystemd{
		Runner:      u.opts.Runner,
		Bin:         u.opts.Bin,
		UID:         u.opts.UID,
		RunUserRoot: u.opts.RunUserRoot,
		UserUnitDir: u.opts.UserUnitDir,
	}
}

func (u *Unit) launchd() *darwin.UserLaunchd {
	return &darwin.UserLaunchd{
		Runner:       u.opts.Runner,
		LaunchctlBin: u.opts.LaunchctlBin,
		UID:          u.opts.UID,
	}
}

func (u *Unit) hostPath(logical string) string {
	if u.opts.FSRoot == "" {
		return logical
	}
	return filepath.Join(u.opts.FSRoot, filepath.FromSlash(strings.TrimPrefix(logical, "/")))
}

// Describe declares the owned paths and metadata of the resource-limits unit.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}
	defs, err := LoadDefaults()
	if err != nil {
		return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
	}

	owned := []string{}
	declaredEnv := []string{}
	if u.targetOS() == platform.Linux {
		sysd := u.systemd()
		for _, svc := range defs.DesktopServices {
			p, err := sysd.DropInPath(svc.Unit)
			if err != nil {
				return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
			}
			owned = append(owned, p)
		}
		for _, svc := range defs.ContainerServices {
			p, err := sysd.DropInPath(svc.Unit)
			if err != nil {
				return contract.Description{}, fmt.Errorf("describe %s: %w", u.ID(), err)
			}
			owned = append(owned, p)
		}
		owned = append(owned, u.dockerConfigPath(), u.podmanConfPath())
		declaredEnv = []string{envXDGRuntimeDir, envDBusSessionBus}
	}

	scope := u.opts.Scope
	if scope == "" {
		scope = contract.ScopeRoot
	}
	return contract.Description{
		Unit:           u.ID(),
		Scope:          scope,
		DependsOn:      []contract.UnitID{contract.UnitBaseline},
		Capabilities:   []contract.Capability{},
		OwnedPaths:     owned,
		OwnedStateKeys: []contract.StateKey{},
		Irreversible:   []string{},
		DeclaredEnv:    declaredEnv,
	}, nil
}

// Plan computes the planned drop-in changes and macOS hand-over details.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	p, _, err := u.PlanDetail(ctx, in)
	return p, err
}

// PlanDetail computes both the contract.Plan and structured PlanReport.
func (u *Unit) PlanDetail(ctx context.Context, in contract.Inputs) (contract.Plan, PlanReport, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}
	defs, err := LoadDefaults()
	if err != nil {
		return contract.Plan{}, PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	osName := in.Platform.OS
	if osName == "" {
		osName = u.targetOS()
	}

	nonDefaults := []contract.ConfigKey{}
	desktopOn := defs.DesktopServiceCeilings
	if raw, ok := in.Config[KeyDesktopServiceCeilings]; ok {
		parsed, err := parseBoolConfig(KeyDesktopServiceCeilings, raw)
		if err != nil {
			return contract.Plan{}, PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if parsed != desktopOn {
			nonDefaults = append(nonDefaults, KeyDesktopServiceCeilings)
		}
		desktopOn = parsed
	}

	jobsOn := defs.AgentJobsInCeiling
	if raw, ok := in.Config[KeyAgentJobsInCeiling]; ok {
		parsed, err := parseBoolConfig(KeyAgentJobsInCeiling, raw)
		if err != nil {
			return contract.Plan{}, PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
		if parsed != jobsOn {
			nonDefaults = append(nonDefaults, KeyAgentJobsInCeiling)
		}
		jobsOn = parsed
	}

	qos := defs.MacOSAgentQoS
	if raw, ok := in.Config[KeyMacOSAgentQoS]; ok {
		if !darwin.QoSClass(raw).Valid() {
			return contract.Plan{}, PlanReport{}, fmt.Errorf("plan %s: %w: %q", u.ID(), darwin.ErrInvalidQoS, raw)
		}
		if raw != qos {
			nonDefaults = append(nonDefaults, KeyMacOSAgentQoS)
		}
		qos = raw
	}

	vmGiB := defs.MacOSContainerVMMemoryGiB
	if raw, ok := in.Config[KeyMacOSContainerVMMemoryGiB]; ok {
		parsed, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || parsed <= 0 {
			return contract.Plan{}, PlanReport{}, fmt.Errorf("plan %s: %w: %s=%q", u.ID(), ErrInvalidConfig, KeyMacOSContainerVMMemoryGiB, raw)
		}
		if parsed != vmGiB {
			nonDefaults = append(nonDefaults, KeyMacOSContainerVMMemoryGiB)
		}
		vmGiB = parsed
	}

	if err := validateDesktopOverrideKeys(in.Config, defs); err != nil {
		return contract.Plan{}, PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
	}

	report := PlanReport{
		OS:                     osName,
		DesktopCeilingsEnabled: desktopOn,
		AgentJobsInCeiling:     jobsOn,
		MacOSAgentQoS:          qos,
		MacOSVMMemoryGiB:       vmGiB,
	}

	var changes []contract.Change
	var dropIns []plannedDropIn

	switch osName {
	case platform.Linux:
		var err error
		changes, dropIns, nonDefaults, err = u.planLinux(ctx, in.Config, defs, desktopOn, jobsOn, &report, nonDefaults)
		if err != nil {
			return contract.Plan{}, PlanReport{}, fmt.Errorf("plan %s: %w", u.ID(), err)
		}
	case platform.Darwin:
		report.MacOSNotes = []string{macOSLaunchdNote, macOSVMSharedNote}
		if jobsOn {
			handovers, steps := MacOSContainerHandovers(u.opts.Machine, u.opts.Account, vmGiB)
			report.Handovers = handovers
			report.ManualSteps = steps
		}
		changes = []contract.Change{}
	default:
		return contract.Plan{}, PlanReport{}, fmt.Errorf("plan %s: %w: unsupported OS %q", u.ID(), ErrInvalidConfig, osName)
	}

	slices.Sort(nonDefaults)
	bundle := planBundle{
		osName:                 osName,
		desktopCeilingsEnabled: desktopOn,
		agentJobsInCeiling:     jobsOn,
		dropIns:                dropIns,
		report:                 report,
	}
	planID, planDigest := computePlanID(bundle)
	u.cachePlan(planID, bundle)

	plan := contract.Plan{
		ID:          planID,
		Unit:        u.ID(),
		Digest:      planDigest,
		Changes:     changes,
		NonDefaults: nonDefaults,
		BlockedBy:   []string{},
		CannotUndo:  []string{},
	}
	return plan, clonePlanReport(report), nil
}

// CheckPreconditions implements the engine's RootUnit precondition check.
// It reconstructs the approved bundle from verified staged inputs when present
// and verifies that no target has drifted on disk before mutation begins.
func (u *Unit) CheckPreconditions(ctx context.Context, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("check preconditions %s: %w", u.ID(), err)
	}
	b, err := u.resolveBundle(ctx, p)
	if err != nil {
		return fmt.Errorf("check preconditions %s: %w", u.ID(), err)
	}
	if b.osName != platform.Linux {
		return nil
	}
	for _, d := range b.dropIns {
		cur, err := readFileSnapshot(u.hostPath(d.logicalPath))
		if err != nil {
			return fmt.Errorf("check preconditions %s: inspect %s: %w", u.ID(), d.logicalPath, err)
		}
		if cur.exists && (cur.symlink || !cur.regular) {
			return fmt.Errorf("check preconditions %s: %w: %s is not a regular file", u.ID(), ErrPlanDrifted, d.logicalPath)
		}
		if err := checkExistingParentsNoSymlink(filepath.Dir(u.hostPath(d.logicalPath))); err != nil {
			return fmt.Errorf("check preconditions %s: %w", u.ID(), err)
		}
		var liveDigest contract.Digest
		if cur.exists {
			liveDigest = digestBytes(cur.data)
		}
		if liveDigest != d.beforeDigest {
			return fmt.Errorf("check preconditions %s: %w: %s changed since plan", u.ID(), ErrPlanDrifted, d.logicalPath)
		}
	}
	return nil
}

func (u *Unit) resolveBundle(ctx context.Context, p contract.Plan) (planBundle, error) {
	if p.Unit != u.ID() {
		return planBundle{}, fmt.Errorf("%w: plan unit %q does not match %q", ErrInvalidConfig, p.Unit, u.ID())
	}
	if p.StagedInputs != nil {
		return u.reconstructBundleFromStaged(ctx, p, *p.StagedInputs)
	}
	return u.lookupPlan(p.ID)
}

func (u *Unit) reconstructBundleFromStaged(ctx context.Context, p contract.Plan, in contract.Inputs) (planBundle, error) {
	if err := ctx.Err(); err != nil {
		return planBundle{}, fmt.Errorf("reconstruct staged plan %s: %w", p.ID, err)
	}
	defs, err := LoadDefaults()
	if err != nil {
		return planBundle{}, err
	}
	osName := in.Platform.OS
	if osName == "" {
		osName = u.targetOS()
	}

	desktopOn := defs.DesktopServiceCeilings
	if raw, ok := in.Config[KeyDesktopServiceCeilings]; ok {
		parsed, err := parseBoolConfig(KeyDesktopServiceCeilings, raw)
		if err != nil {
			return planBundle{}, err
		}
		desktopOn = parsed
	}
	jobsOn := defs.AgentJobsInCeiling
	if raw, ok := in.Config[KeyAgentJobsInCeiling]; ok {
		parsed, err := parseBoolConfig(KeyAgentJobsInCeiling, raw)
		if err != nil {
			return planBundle{}, err
		}
		jobsOn = parsed
	}
	qos := defs.MacOSAgentQoS
	if raw, ok := in.Config[KeyMacOSAgentQoS]; ok {
		if !darwin.QoSClass(raw).Valid() {
			return planBundle{}, fmt.Errorf("%w: %q", darwin.ErrInvalidQoS, raw)
		}
		qos = raw
	}
	vmGiB := defs.MacOSContainerVMMemoryGiB
	if raw, ok := in.Config[KeyMacOSContainerVMMemoryGiB]; ok {
		parsed, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || parsed <= 0 {
			return planBundle{}, fmt.Errorf("%w: %s=%q", ErrInvalidConfig, KeyMacOSContainerVMMemoryGiB, raw)
		}
		vmGiB = parsed
	}

	if err := validateDesktopOverrideKeys(in.Config, defs); err != nil {
		return planBundle{}, err
	}

	report := PlanReport{
		OS:                     osName,
		DesktopCeilingsEnabled: desktopOn,
		AgentJobsInCeiling:     jobsOn,
		MacOSAgentQoS:          qos,
		MacOSVMMemoryGiB:       vmGiB,
	}

	var dropIns []plannedDropIn
	switch osName {
	case platform.Linux:
		sysd := u.systemd()
		if desktopOn {
			for _, svc := range defs.DesktopServices {
				ceiling, overridden, _, err := resolveServiceCeiling(svc, in.Config)
				if err != nil {
					return planBundle{}, err
				}
				want, err := linux.RenderServiceCeilingDropIn(ceiling)
				if err != nil {
					return planBundle{}, fmt.Errorf("render ceiling for %s: %w", svc.Unit, err)
				}
				path, err := sysd.DropInPath(svc.Unit)
				if err != nil {
					return planBundle{}, fmt.Errorf("drop-in path for %s: %w", svc.Unit, err)
				}
				dropIns = append(dropIns, plannedDropIn{
					logicalPath: path,
					unit:        svc.Unit,
					isDesktop:   true,
					ceiling:     ceiling,
					normalUse:   notRunningUsageText,
					want:        want,
				})
				report.DesktopServices = append(report.DesktopServices, ServiceCeilingPreview{
					Unit:        svc.Unit,
					DisplayName: svc.DisplayName,
					MemoryHigh:  ceiling.MemoryHigh,
					MemoryMax:   ceiling.MemoryMax,
					CPUQuota:    ceiling.CPUQuota,
					Restart:     ceiling.Restart,
					NormalUse:   notRunningUsageText,
					Reason:      svc.Reason,
					SourceURL:   defs.Sources[svc.SourceID].URL,
					Overridden:  overridden,
				})
			}
		} else {
			for _, svc := range defs.DesktopServices {
				path, err := sysd.DropInPath(svc.Unit)
				if err != nil {
					return planBundle{}, fmt.Errorf("drop-in path for %s: %w", svc.Unit, err)
				}
				if hasPlannedTarget(p.Changes, path) {
					dropIns = append(dropIns, plannedDropIn{
						logicalPath: path,
						unit:        svc.Unit,
						isDesktop:   true,
						want:        nil,
					})
				}
			}
		}
		if jobsOn {
			slice := u.sliceName()
			report.SliceName = slice
			for _, svc := range defs.ContainerServices {
				want, err := linux.RenderContainerSliceDropIn(svc.Unit, slice)
				if err != nil {
					return planBundle{}, fmt.Errorf("render slice drop-in for %s: %w", svc.Unit, err)
				}
				path, err := sysd.DropInPath(svc.Unit)
				if err != nil {
					return planBundle{}, fmt.Errorf("drop-in path for %s: %w", svc.Unit, err)
				}
				cfgPath := u.dockerConfigPath()
				if svc.Runtime == runtimePodman {
					cfgPath = u.podmanConfPath()
				}
				transitionNote := ""
				if !u.opts.PreviewOnly && (u.opts.Runner != nil || runtime.GOOS == platform.Linux) {
					if st, ierr := sysd.InspectServiceLimits(ctx, svc.Unit); ierr == nil &&
						st.LoadState != loadStateNotFound && st.ActiveState == activeStateActive && st.Slice != slice {
						transitionNote = containerTransitionSequence(svc.Runtime, svc.Unit, st.Slice, slice)
					}
				}
				dropIns = append(dropIns, plannedDropIn{
					logicalPath:    path,
					unit:           svc.Unit,
					isDesktop:      false,
					runtimeName:    svc.Runtime,
					slice:          slice,
					transitionNote: transitionNote,
					want:           want,
				})
				report.ContainerServices = append(report.ContainerServices, ContainerSlicePreview{
					Unit:                   svc.Unit,
					Runtime:                svc.Runtime,
					Slice:                  slice,
					ConfigPath:             cfgPath,
					Reason:                 svc.Reason,
					SourceURL:              defs.Sources[svc.SourceID].URL,
					NeedsRestartTransition: transitionNote != "",
					TransitionNote:         transitionNote,
				})
			}

			// Rootless Docker daemon.json cgroup-parent config.
			dockerPath := u.dockerConfigPath()
			curDocker, err := readFileSnapshot(u.hostPath(dockerPath))
			if err != nil {
				return planBundle{}, fmt.Errorf("inspect %s: %w", dockerPath, err)
			}
			var wantDocker []byte
			dockerIdx := len(dropIns)
			if dockerIdx < len(p.Changes) && curDocker.exists && digestBytes(curDocker.data) == p.Changes[dockerIdx].After {
				// Post-apply Verify: validate existing file parses as daemon.json with the expected cgroup-parent.
				reRendered, rerr := linux.RenderDockerDaemonConfig(curDocker.data, slice)
				if rerr != nil {
					return planBundle{}, fmt.Errorf("verify docker config %s: %w", dockerPath, rerr)
				}
				wantDocker = reRendered
			} else {
				wantDocker, err = linux.RenderDockerDaemonConfig(curDocker.data, slice)
				if err != nil {
					return planBundle{}, fmt.Errorf("render docker config %s: %w", dockerPath, err)
				}
			}
			dropIns = append(dropIns, plannedDropIn{
				logicalPath:  dockerPath,
				unit:         unitDockerService,
				isConfigFile: true,
				runtimeName:  runtimeDocker,
				slice:        slice,
				want:         wantDocker,
			})

			// Rootless Podman containers.conf.d drop-in.
			podmanPath := u.podmanConfPath()
			wantPodman, err := linux.RenderPodmanContainersConfDropIn(slice)
			if err != nil {
				return planBundle{}, fmt.Errorf("render podman config %s: %w", podmanPath, err)
			}
			dropIns = append(dropIns, plannedDropIn{
				logicalPath:  podmanPath,
				unit:         unitPodmanService,
				isConfigFile: true,
				runtimeName:  runtimePodman,
				slice:        slice,
				want:         wantPodman,
			})
		} else {
			slice := u.sliceName()
			for _, svc := range defs.ContainerServices {
				path, err := sysd.DropInPath(svc.Unit)
				if err != nil {
					return planBundle{}, fmt.Errorf("drop-in path for %s: %w", svc.Unit, err)
				}
				if hasPlannedTarget(p.Changes, path) {
					dropIns = append(dropIns, plannedDropIn{
						logicalPath: path,
						unit:        svc.Unit,
						runtimeName: svc.Runtime,
						slice:       slice,
						want:        nil,
					})
				}
			}
			dockerPath := u.dockerConfigPath()
			if ch, ok := findPlannedChange(p.Changes, dockerPath); ok {
				var wantDocker []byte
				if ch.Action == contract.ActionReplace {
					curDocker, err := readFileSnapshot(u.hostPath(dockerPath))
					if err != nil {
						return planBundle{}, fmt.Errorf("inspect %s: %w", dockerPath, err)
					}
					if curDocker.exists && digestBytes(curDocker.data) == ch.After {
						wantDocker = curDocker.data
					} else {
						_, _, priorParentRaw, hasPriorParent, err := u.dockerPriorCgroupParent(dockerPath, slice)
						if err != nil {
							return planBundle{}, err
						}
						if hasPriorParent {
							cleaned, _, rerr := linux.RestoreDockerCgroupParent(curDocker.data, slice, priorParentRaw)
							if rerr != nil {
								return planBundle{}, fmt.Errorf("restore docker config %s: %w", dockerPath, rerr)
							}
							wantDocker = cleaned
						} else {
							cleaned, _, removeFile, cerr := linux.RemoveDockerCgroupParent(curDocker.data, slice)
							if cerr != nil {
								return planBundle{}, fmt.Errorf("clean docker config %s: %w", dockerPath, cerr)
							}
							if removeFile {
								cleaned = []byte("{}\n")
							}
							wantDocker = cleaned
						}
					}
				}
				dropIns = append(dropIns, plannedDropIn{
					logicalPath:  dockerPath,
					unit:         unitDockerService,
					isConfigFile: true,
					runtimeName:  runtimeDocker,
					slice:        slice,
					want:         wantDocker,
				})
			}
			podmanPath := u.podmanConfPath()
			if hasPlannedTarget(p.Changes, podmanPath) {
				dropIns = append(dropIns, plannedDropIn{
					logicalPath:  podmanPath,
					unit:         unitPodmanService,
					isConfigFile: true,
					runtimeName:  runtimePodman,
					slice:        slice,
					want:         nil,
				})
			}
		}
	case platform.Darwin:
		report.MacOSNotes = []string{macOSLaunchdNote, macOSVMSharedNote}
		if jobsOn {
			handovers, steps := MacOSContainerHandovers(u.opts.Machine, u.opts.Account, vmGiB)
			report.Handovers = handovers
			report.ManualSteps = steps
		}
	default:
		return planBundle{}, fmt.Errorf("%w: unsupported OS %q", ErrInvalidConfig, osName)
	}

	if len(dropIns) != len(p.Changes) {
		return planBundle{}, fmt.Errorf("%w: staged plan change count %d does not match %d", ErrPlanDrifted, len(p.Changes), len(dropIns))
	}
	for i := range dropIns {
		ch := p.Changes[i]
		var wantDigest contract.Digest
		if dropIns[i].want != nil {
			wantDigest = digestBytes(dropIns[i].want)
		}
		if dropIns[i].logicalPath != ch.Target || wantDigest != ch.After {
			return planBundle{}, fmt.Errorf("%w: staged plan target %q does not match approved change %q", ErrPlanDrifted, dropIns[i].logicalPath, ch.Target)
		}
		dropIns[i].beforeDigest = ch.Before
		dropIns[i].action = ch.Action
	}

	bundle := planBundle{
		osName:                 osName,
		desktopCeilingsEnabled: desktopOn,
		agentJobsInCeiling:     jobsOn,
		dropIns:                dropIns,
		report:                 report,
	}
	planID, _ := computePlanID(bundle)
	if p.ID != "" && planID != p.ID {
		return planBundle{}, fmt.Errorf("%w: reconstructed plan ID %s does not match approved %s", ErrPlanDrifted, planID, p.ID)
	}
	return bundle, nil
}

func (u *Unit) planLinux(
	ctx context.Context,
	cfg map[contract.ConfigKey]string,
	defs Defaults,
	desktopOn, jobsOn bool,
	report *PlanReport,
	nonDefaults []contract.ConfigKey,
) ([]contract.Change, []plannedDropIn, []contract.ConfigKey, error) {
	sysd := u.systemd()
	changes := []contract.Change{}
	dropIns := []plannedDropIn{}

	if desktopOn {
		for _, svc := range defs.DesktopServices {
			ceiling, overridden, nd, err := resolveServiceCeiling(svc, cfg)
			if err != nil {
				return nil, nil, nil, err
			}
			nonDefaults = append(nonDefaults, nd...)

			want, err := linux.RenderServiceCeilingDropIn(ceiling)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("render ceiling for %s: %w", svc.Unit, err)
			}
			path, err := sysd.DropInPath(svc.Unit)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("drop-in path for %s: %w", svc.Unit, err)
			}
			before, err := readFileSnapshot(u.hostPath(path))
			if err != nil {
				return nil, nil, nil, fmt.Errorf("inspect %s: %w", path, err)
			}
			if before.exists && (before.symlink || !before.regular) {
				return nil, nil, nil, fmt.Errorf("%w: %s is not a regular file", ErrInvalidConfig, path)
			}

			normalUse := previewOnlyUsageText
			activeState := activeStatePreview
			exceedsHigh := false
			if !u.opts.PreviewOnly {
				usage, uerr := sysd.ProbeServiceUsage(ctx, svc.Unit)
				if uerr != nil {
					return nil, nil, nil, fmt.Errorf("probe %s: %w", svc.Unit, uerr)
				}
				if usage.LoadState == loadStateNotFound {
					activeState = activeStateNotInst
					normalUse = notInstalledUsageText
				} else {
					activeState = usage.ActiveState
					normalUse = formatNormalUse(usage)
					if usage.HasMemory {
						if highBytes, herr := linux.ParseSystemdSize(ceiling.MemoryHigh); herr == nil && usage.MemoryCurrentBytes > highBytes {
							exceedsHigh = true
						}
					}
				}
			}

			ch := buildFileChange(path, before, want)
			changes = append(changes, ch)
			dropIns = append(dropIns, plannedDropIn{
				logicalPath:  path,
				unit:         svc.Unit,
				isDesktop:    true,
				ceiling:      ceiling,
				normalUse:    normalUse,
				before:       before,
				beforeDigest: ch.Before,
				want:         want,
				action:       ch.Action,
			})
			report.DesktopServices = append(report.DesktopServices, ServiceCeilingPreview{
				Unit:        svc.Unit,
				DisplayName: svc.DisplayName,
				MemoryHigh:  ceiling.MemoryHigh,
				MemoryMax:   ceiling.MemoryMax,
				CPUQuota:    ceiling.CPUQuota,
				Restart:     ceiling.Restart,
				NormalUse:   normalUse,
				ActiveState: activeState,
				Reason:      svc.Reason,
				SourceURL:   defs.Sources[svc.SourceID].URL,
				Overridden:  overridden,
				ExceedsHigh: exceedsHigh,
			})
		}
	} else {
		// M5: Opting out of desktop_service_ceilings removes kit-managed drop-ins
		// while leaving non-kit files untouched.
		for _, svc := range defs.DesktopServices {
			path, err := sysd.DropInPath(svc.Unit)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("drop-in path for %s: %w", svc.Unit, err)
			}
			before, err := readFileSnapshot(u.hostPath(path))
			if err != nil {
				return nil, nil, nil, fmt.Errorf("inspect %s: %w", path, err)
			}
			if !before.exists || before.symlink || !before.regular || !isKitManagedDropIn(before.data) {
				continue
			}
			bd := digestBytes(before.data)
			ch := contract.Change{Target: path, Action: contract.ActionRemove, Before: bd, Risk: contract.RiskLow}
			changes = append(changes, ch)
			dropIns = append(dropIns, plannedDropIn{
				logicalPath:  path,
				unit:         svc.Unit,
				isDesktop:    true,
				before:       before,
				beforeDigest: bd,
				want:         nil,
				action:       contract.ActionRemove,
			})
		}
	}

	if jobsOn {
		slice := u.sliceName()
		report.SliceName = slice
		if u.opts.PreviewOnly {
			report.SlicePrerequisiteNote = slicePrereqNote
		} else {
			loaded, serr := sysd.SliceExists(ctx, slice)
			if serr != nil {
				return nil, nil, nil, fmt.Errorf("check %s: %w", slice, serr)
			}
			report.SliceLoaded = loaded
			if !loaded {
				report.SlicePrerequisiteNote = slicePrereqNote
			}
		}

		for _, svc := range defs.ContainerServices {
			want, err := linux.RenderContainerSliceDropIn(svc.Unit, slice)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("render slice drop-in for %s: %w", svc.Unit, err)
			}
			path, err := sysd.DropInPath(svc.Unit)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("drop-in path for %s: %w", svc.Unit, err)
			}
			before, err := readFileSnapshot(u.hostPath(path))
			if err != nil {
				return nil, nil, nil, fmt.Errorf("inspect %s: %w", path, err)
			}
			if before.exists && (before.symlink || !before.regular) {
				return nil, nil, nil, fmt.Errorf("%w: %s is not a regular file", ErrInvalidConfig, path)
			}

			activeState := activeStatePreview
			currentSlice := ""
			needsTransition := false
			transitionNote := ""
			if !u.opts.PreviewOnly {
				st, ierr := sysd.InspectServiceLimits(ctx, svc.Unit)
				if ierr != nil {
					return nil, nil, nil, fmt.Errorf("inspect %s: %w", svc.Unit, ierr)
				}
				if st.LoadState == loadStateNotFound {
					activeState = activeStateNotInst
				} else {
					activeState = st.ActiveState
					currentSlice = st.Slice
					if st.ActiveState == activeStateActive && st.Slice != slice {
						needsTransition = true
						transitionNote = containerTransitionSequence(svc.Runtime, svc.Unit, st.Slice, slice)
					}
				}
			}

			cfgPath := u.dockerConfigPath()
			if svc.Runtime == runtimePodman {
				cfgPath = u.podmanConfPath()
			}
			ch := buildFileChange(path, before, want)
			changes = append(changes, ch)
			dropIns = append(dropIns, plannedDropIn{
				logicalPath:    path,
				unit:           svc.Unit,
				isDesktop:      false,
				runtimeName:    svc.Runtime,
				slice:          slice,
				transitionNote: transitionNote,
				before:         before,
				beforeDigest:   ch.Before,
				want:           want,
				action:         ch.Action,
			})
			report.ContainerServices = append(report.ContainerServices, ContainerSlicePreview{
				Unit:                   svc.Unit,
				Runtime:                svc.Runtime,
				Slice:                  slice,
				ConfigPath:             cfgPath,
				Reason:                 svc.Reason,
				SourceURL:              defs.Sources[svc.SourceID].URL,
				ActiveState:            activeState,
				CurrentSlice:           currentSlice,
				NeedsRestartTransition: needsTransition,
				TransitionNote:         transitionNote,
			})
		}

		// Plan Docker daemon.json cgroup-parent setting so new container scopes land in agent-work.slice.
		dockerPath := u.dockerConfigPath()
		beforeDocker, err := readFileSnapshot(u.hostPath(dockerPath))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("inspect %s: %w", dockerPath, err)
		}
		if beforeDocker.exists && (beforeDocker.symlink || !beforeDocker.regular) {
			return nil, nil, nil, fmt.Errorf("%w: %s is not a regular file", ErrInvalidConfig, dockerPath)
		}
		wantDocker, err := linux.RenderDockerDaemonConfig(beforeDocker.data, slice)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("render docker config %s: %w", dockerPath, err)
		}
		chDocker := buildFileChange(dockerPath, beforeDocker, wantDocker)
		changes = append(changes, chDocker)
		dropIns = append(dropIns, plannedDropIn{
			logicalPath:  dockerPath,
			unit:         unitDockerService,
			isConfigFile: true,
			runtimeName:  runtimeDocker,
			slice:        slice,
			before:       beforeDocker,
			beforeDigest: chDocker.Before,
			want:         wantDocker,
			action:       chDocker.Action,
		})

		// Plan Podman containers.conf.d drop-in enforcing systemd cgroup manager.
		podmanPath := u.podmanConfPath()
		beforePodman, err := readFileSnapshot(u.hostPath(podmanPath))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("inspect %s: %w", podmanPath, err)
		}
		if beforePodman.exists && (beforePodman.symlink || !beforePodman.regular) {
			return nil, nil, nil, fmt.Errorf("%w: %s is not a regular file", ErrInvalidConfig, podmanPath)
		}
		wantPodman, err := linux.RenderPodmanContainersConfDropIn(slice)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("render podman config %s: %w", podmanPath, err)
		}
		chPodman := buildFileChange(podmanPath, beforePodman, wantPodman)
		changes = append(changes, chPodman)
		dropIns = append(dropIns, plannedDropIn{
			logicalPath:  podmanPath,
			unit:         unitPodmanService,
			isConfigFile: true,
			runtimeName:  runtimePodman,
			slice:        slice,
			before:       beforePodman,
			beforeDigest: chPodman.Before,
			want:         wantPodman,
			action:       chPodman.Action,
		})
	} else {
		// M5: Opting out of agent_jobs_in_ceiling removes kit-managed container
		// drop-ins and strips our cgroup-parent entry from rootless daemon.json.
		slice := u.sliceName()
		for _, svc := range defs.ContainerServices {
			path, err := sysd.DropInPath(svc.Unit)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("drop-in path for %s: %w", svc.Unit, err)
			}
			before, err := readFileSnapshot(u.hostPath(path))
			if err != nil {
				return nil, nil, nil, fmt.Errorf("inspect %s: %w", path, err)
			}
			if !before.exists || before.symlink || !before.regular || !isKitManagedDropIn(before.data) {
				continue
			}
			bd := digestBytes(before.data)
			ch := contract.Change{Target: path, Action: contract.ActionRemove, Before: bd, Risk: contract.RiskLow}
			changes = append(changes, ch)
			dropIns = append(dropIns, plannedDropIn{
				logicalPath:  path,
				unit:         svc.Unit,
				runtimeName:  svc.Runtime,
				slice:        slice,
				before:       before,
				beforeDigest: bd,
				want:         nil,
				action:       contract.ActionRemove,
			})
		}
		dockerPath := u.dockerConfigPath()
		managedCh, owned, priorParentRaw, hasPriorParent, merr := u.dockerPriorCgroupParent(dockerPath, slice)
		if merr != nil {
			return nil, nil, nil, merr
		}
		if owned {
			beforeDocker, err := readFileSnapshot(u.hostPath(dockerPath))
			if err != nil {
				return nil, nil, nil, fmt.Errorf("inspect %s: %w", dockerPath, err)
			}
			if beforeDocker.exists && beforeDocker.regular && !beforeDocker.symlink {
				var (
					cleaned    []byte
					changed    bool
					removeFile bool
					cerr       error
				)
				if hasPriorParent {
					cleaned, changed, cerr = linux.RestoreDockerCgroupParent(beforeDocker.data, slice, priorParentRaw)
				} else {
					cleaned, changed, removeFile, cerr = linux.RemoveDockerCgroupParent(beforeDocker.data, slice)
				}
				if cerr == nil && changed {
					bd := digestBytes(beforeDocker.data)
					if removeFile && managedCh.Action == contract.ActionCreate {
						changes = append(changes, contract.Change{Target: dockerPath, Action: contract.ActionRemove, Before: bd, Risk: contract.RiskLow})
						dropIns = append(dropIns, plannedDropIn{
							logicalPath:  dockerPath,
							unit:         unitDockerService,
							isConfigFile: true,
							runtimeName:  runtimeDocker,
							slice:        slice,
							before:       beforeDocker,
							beforeDigest: bd,
							want:         nil,
							action:       contract.ActionRemove,
						})
					} else {
						if removeFile {
							cleaned = []byte("{}\n")
						}
						ad := digestBytes(cleaned)
						changes = append(changes, contract.Change{Target: dockerPath, Action: contract.ActionReplace, Before: bd, After: ad, Risk: contract.RiskLow})
						dropIns = append(dropIns, plannedDropIn{
							logicalPath:  dockerPath,
							unit:         unitDockerService,
							isConfigFile: true,
							runtimeName:  runtimeDocker,
							slice:        slice,
							before:       beforeDocker,
							beforeDigest: bd,
							want:         cleaned,
							action:       contract.ActionReplace,
						})
					}
				}
			}
		}
		podmanPath := u.podmanConfPath()
		beforePodman, err := readFileSnapshot(u.hostPath(podmanPath))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("inspect %s: %w", podmanPath, err)
		}
		if beforePodman.exists && beforePodman.regular && !beforePodman.symlink && isKitManagedDropIn(beforePodman.data) {
			bd := digestBytes(beforePodman.data)
			changes = append(changes, contract.Change{Target: podmanPath, Action: contract.ActionRemove, Before: bd, Risk: contract.RiskLow})
			dropIns = append(dropIns, plannedDropIn{
				logicalPath:  podmanPath,
				unit:         unitPodmanService,
				isConfigFile: true,
				runtimeName:  runtimePodman,
				slice:        slice,
				before:       beforePodman,
				beforeDigest: bd,
				want:         nil,
				action:       contract.ActionRemove,
			})
		}
	}

	return changes, dropIns, nonDefaults, nil
}

func resolveServiceCeiling(svc DesktopServiceDefault, cfg map[contract.ConfigKey]string) (linux.ServiceCeiling, bool, []contract.ConfigKey, error) {
	c := linux.ServiceCeiling{
		Unit:       svc.Unit,
		MemoryHigh: svc.MemoryHigh,
		MemoryMax:  svc.MemoryMax,
		CPUQuota:   svc.CPUQuota,
		Restart:    svc.Restart,
	}
	slug := strings.TrimSuffix(svc.Unit, ".service")
	var nd []contract.ConfigKey
	overridden := false

	lookup := func(field string) (contract.ConfigKey, string, bool, error) {
		k1 := contract.ConfigKey(KeyDesktopServicePrefix + slug + "." + field)
		v1, ok1 := cfg[k1]
		k2 := contract.ConfigKey(KeyDesktopServicePrefix + svc.Unit + "." + field)
		v2, ok2 := cfg[k2]
		if ok1 && ok2 {
			return "", "", false, fmt.Errorf("%w: duplicate override for %s.%s (%q and %q)", ErrInvalidConfig, svc.Unit, field, k1, k2)
		}
		if ok1 {
			return k1, v1, true, nil
		}
		if ok2 {
			return k2, v2, true, nil
		}
		return "", "", false, nil
	}

	if k, v, ok, err := lookup("memory_high"); err != nil {
		return linux.ServiceCeiling{}, false, nil, err
	} else if ok {
		if v != c.MemoryHigh {
			nd = append(nd, k)
			overridden = true
		}
		c.MemoryHigh = v
	}
	if k, v, ok, err := lookup("memory_max"); err != nil {
		return linux.ServiceCeiling{}, false, nil, err
	} else if ok {
		if v != c.MemoryMax {
			nd = append(nd, k)
			overridden = true
		}
		c.MemoryMax = v
	}
	if k, v, ok, err := lookup("cpu_quota"); err != nil {
		return linux.ServiceCeiling{}, false, nil, err
	} else if ok {
		if v != c.CPUQuota {
			nd = append(nd, k)
			overridden = true
		}
		c.CPUQuota = v
	}
	if _, err := linux.RenderServiceCeilingDropIn(c); err != nil {
		return linux.ServiceCeiling{}, false, nil, fmt.Errorf("invalid ceiling for %s: %w", svc.Unit, err)
	}
	return c, overridden, nd, nil
}

func formatNormalUse(u linux.ServiceUsage) string {
	parts := []string{}
	if u.HasMemory {
		parts = append(parts, linux.FormatBytesHuman(u.MemoryCurrentBytes)+" memory")
	}
	if u.HasCPU {
		secs := float64(u.CPUUsageNSec) / 1e9
		parts = append(parts, fmt.Sprintf("%.1fs CPU", secs))
	}
	if len(parts) == 0 {
		if u.ActiveState != "" {
			return u.ActiveState + " (no current measurement)"
		}
		return notRunningUsageText
	}
	return strings.Join(parts, ", ")
}

// Apply writes planned drop-ins and reloads the user service manager on Linux,
// or emits guided hand-over events on macOS.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply %s: %w", u.ID(), err)
	}
	b, err := u.resolveBundle(ctx, p)
	if err != nil {
		return fmt.Errorf("apply %s: %w: %w", u.ID(), contract.ErrApplyPreflight, err)
	}

	if b.osName == platform.Darwin {
		for _, note := range b.report.MacOSNotes {
			tx.Emit(contract.Event{
				Unit: u.ID(),
				Step: contract.StepApply,
				Kind: contract.EventWarning,
				Text: note,
			})
		}
		if len(b.report.ManualSteps) > 0 {
			formatted := strings.TrimSuffix(FormatManualSteps(u.opts.Machine, u.opts.Account, b.report.ManualSteps), "\n")
			for _, line := range strings.Split(formatted, "\n") {
				tx.Emit(contract.Event{
					Unit: u.ID(),
					Step: contract.StepApply,
					Kind: contract.EventHandover,
					Text: line,
				})
			}
		}
		return nil
	}

	files, ok := tx.(contract.FileTx)
	if !ok {
		return fmt.Errorf("apply %s: %w: %w", u.ID(), contract.ErrApplyPreflight, ErrFileTxRequired)
	}

	// Re-check file drift before mutating any drop-in.
	for _, d := range b.dropIns {
		cur, err := readFileSnapshot(u.hostPath(d.logicalPath))
		if err != nil {
			return fmt.Errorf("apply %s: %w: inspect %s: %w", u.ID(), contract.ErrApplyPreflight, d.logicalPath, err)
		}
		if cur.exists && (cur.symlink || !cur.regular) {
			return fmt.Errorf("apply %s: %w: %w: %s is not a regular file", u.ID(), contract.ErrApplyPreflight, ErrPlanDrifted, d.logicalPath)
		}
		var liveDigest contract.Digest
		if cur.exists {
			liveDigest = digestBytes(cur.data)
		}
		if liveDigest != d.beforeDigest {
			return fmt.Errorf("apply %s: %w: %w: %s changed since plan", u.ID(), contract.ErrApplyPreflight, ErrPlanDrifted, d.logicalPath)
		}
	}

	guarded, hasGuarded := tx.(contract.GuardedCreateTx)
	for _, d := range b.dropIns {
		if d.action != contract.ActionNone {
			var werr error
			if d.want != nil && hasGuarded {
				mode := contract.FileCreateMode{
					FilePerm: sharedFileMode,
					DirPerm:  sharedDirMode,
				}
				if d.isConfigFile {
					if owner := u.resolvedConfigOwner(); owner != nil {
						mode.Owner = owner
					}
				}
				werr = guarded.ReplaceFileWithMode(ctx, d.logicalPath, d.beforeDigest, d.want, mode)
			} else {
				werr = files.ReplaceFile(ctx, d.logicalPath, d.beforeDigest, d.want)
			}
			if werr != nil {
				return fmt.Errorf("apply %s: write %s: %w", u.ID(), d.logicalPath, werr)
			}
		}
		var text string
		switch {
		case d.action == contract.ActionRemove:
			text = fmt.Sprintf("removed kit-managed resource-limits file %s after opt-out", d.logicalPath)
		case d.isDesktop:
			text = fmt.Sprintf(
				"applied desktop ceiling for %s (normal use: %s; MemoryHigh=%s MemoryMax=%s CPUQuota=%s Restart=%s)",
				d.unit, d.normalUse, d.ceiling.MemoryHigh, d.ceiling.MemoryMax, d.ceiling.CPUQuota, d.ceiling.Restart,
			)
		case d.isConfigFile && !b.agentJobsInCeiling:
			text = fmt.Sprintf("removed cgroup-parent for %s from %s after opt-out", d.slice, d.logicalPath)
		case d.isConfigFile:
			text = fmt.Sprintf("configured %s container cgroup parent for %s at %s", d.runtimeName, d.slice, d.logicalPath)
		default:
			text = fmt.Sprintf("configured Slice=%s drop-in for %s (reload applied; running workloads move after person-triggered restart)", d.slice, d.unit)
		}
		tx.Emit(contract.Event{
			Unit: u.ID(),
			Step: contract.StepApply,
			Kind: contract.EventChange,
			Text: text,
			Data: map[contract.DataKey]string{
				contract.DataPath:   d.logicalPath,
				contract.DataAction: string(d.action),
			},
		})
		if d.transitionNote != "" {
			tx.Emit(contract.Event{
				Unit: u.ID(),
				Step: contract.StepApply,
				Kind: contract.EventHandover,
				Text: d.transitionNote,
				Data: map[contract.DataKey]string{
					contract.DataPath: d.logicalPath,
				},
			})
		}
	}

	// Reload user systemd manager under recorded command containment so every
	// drop-in (including already-present ones) is loaded.
	if len(b.dropIns) > 0 {
		if err := u.runContainedDaemonReload(ctx, tx); err != nil {
			return fmt.Errorf("apply %s: %w", u.ID(), err)
		}
	}
	return nil
}

func (u *Unit) runContainedDaemonReload(ctx context.Context, tx contract.Tx) error {
	if u.opts.UID < 0 {
		return fmt.Errorf("%w: target UID %d must be non-negative for daemon-reload", ErrInvalidConfig, u.opts.UID)
	}
	res, err := tx.Run(ctx, contract.Command{
		Argv:           u.systemd().DaemonReloadArgv(),
		EnvKeys:        []string{envXDGRuntimeDir, envDBusSessionBus},
		EnvOverrides:   u.systemd().TargetBusEnv(),
		Timeout:        daemonReloadTimeout,
		NoFileMutation: true,
	})
	if err != nil {
		return fmt.Errorf("systemctl --user daemon-reload: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: systemctl --user daemon-reload exited %d", linux.ErrSystemctlFailed, res.ExitCode)
	}
	return nil
}

// Verify checks live drop-ins, systemd limits, and Linux container cgroup ancestry.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}
	b, err := u.resolveBundle(ctx, p)
	if err != nil {
		return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
	}

	if b.osName == platform.Darwin {
		return u.verifyDarwin(ctx, b)
	}

	sysd := u.systemd()
	var desktopIssues, containerDropInIssues, cgroupIssues []string
	var cgroupTransitionPending bool

	for _, d := range b.dropIns {
		snap, err := readFileSnapshot(u.hostPath(d.logicalPath))
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: read %s: %w", u.ID(), d.logicalPath, err)
		}
		if d.action == contract.ActionRemove {
			if snap.exists {
				msg := fmt.Sprintf("%s still exists after opt-out removal", d.logicalPath)
				if d.isDesktop {
					desktopIssues = append(desktopIssues, msg)
				} else {
					containerDropInIssues = append(containerDropInIssues, msg)
				}
			}
			continue
		}
		if !snap.exists || snap.symlink || !snap.regular || !bytes.Equal(snap.data, d.want) {
			msg := fmt.Sprintf("%s missing or differs from planned drop-in", d.logicalPath)
			if d.isDesktop {
				desktopIssues = append(desktopIssues, msg)
			} else {
				containerDropInIssues = append(containerDropInIssues, msg)
			}
			continue
		}
		if d.isConfigFile {
			continue
		}
		st, err := sysd.InspectServiceLimits(ctx, d.unit)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: inspect %s: %w", u.ID(), d.unit, err)
		}
		switch st.LoadState {
		case loadStateNotFound:
			// Optional service is not installed on this host; managed drop-in is present on disk.
			continue
		case loadStateLoaded:
			if d.isDesktop {
				desktopIssues = append(desktopIssues, verifyDesktopLimits(d.ceiling, st)...)
			} else if st.Slice != d.slice {
				containerDropInIssues = append(containerDropInIssues, fmt.Sprintf("%s Slice=%q, want %q", d.unit, st.Slice, d.slice))
			}
		default:
			msg := fmt.Sprintf("%s has systemd LoadState=%q", d.unit, st.LoadState)
			if d.isDesktop {
				desktopIssues = append(desktopIssues, msg)
			} else {
				containerDropInIssues = append(containerDropInIssues, msg)
			}
		}
	}

	if b.agentJobsInCeiling {
		verifier := &linux.CgroupVerifier{
			ProcRoot:   u.opts.ProcRoot,
			CgroupRoot: u.opts.CgroupRoot,
			TargetUID:  u.opts.UID,
			SliceName:  u.sliceName(),
		}
		rep, err := verifier.VerifyContainerWorkloads(ctx)
		if err != nil {
			return contract.Result{}, fmt.Errorf("verify %s: %w", u.ID(), err)
		}
		if !rep.OK {
			cgroupIssues = append(cgroupIssues, rep.Issues...)
			// When all drop-ins/configs are in place and every in-slice workload
			// is properly charged, existing container processes still running
			// outside the slice require a person-controlled stop/restart/recreate
			// transition rather than rolling back the new drop-ins.
			if len(desktopIssues) == 0 && len(containerDropInIssues) == 0 &&
				len(rep.Uncharged) == 0 && len(rep.OutsideSlice) > 0 {
				cgroupTransitionPending = true
				cgroupIssues = append(cgroupIssues, containerTransitionHandoverSummary(rep.OutsideSlice, u.sliceName()))
			}
		}
	}

	checks := []contract.CheckResult{}
	if b.desktopCeilingsEnabled || len(desktopIssues) > 0 {
		checks = append(checks, contract.CheckResult{
			Name:   CheckDesktopServiceCeilings,
			OK:     len(desktopIssues) == 0,
			Detail: detailOrOK(desktopIssues),
		})
	}
	if b.agentJobsInCeiling {
		checks = append(checks,
			contract.CheckResult{
				Name:   CheckContainerSliceDropIns,
				OK:     len(containerDropInIssues) == 0,
				Detail: detailOrOK(containerDropInIssues),
			},
			contract.CheckResult{
				Name:   CheckContainerCgroupVerify,
				OK:     len(cgroupIssues) == 0,
				Detail: detailOrOK(cgroupIssues),
			},
		)
	} else if len(containerDropInIssues) > 0 {
		checks = append(checks, contract.CheckResult{
			Name:   CheckContainerSliceDropIns,
			OK:     false,
			Detail: detailOrOK(containerDropInIssues),
		})
	}

	outcome := contract.OutcomeVerified
	if cgroupTransitionPending {
		outcome = contract.OutcomeDeferred
	} else {
		for _, ch := range checks {
			if !ch.OK {
				outcome = contract.OutcomeFailed
				break
			}
		}
	}
	return contract.Result{Unit: u.ID(), Outcome: outcome, Checks: checks}, nil
}

func verifyDesktopLimits(want linux.ServiceCeiling, got linux.ServiceLimitsState) []string {
	var issues []string
	if wantHigh, err := linux.ParseSystemdSize(want.MemoryHigh); err == nil {
		if got.MemoryHigh != strconv.FormatUint(wantHigh, 10) {
			issues = append(issues, fmt.Sprintf("%s MemoryHigh=%q, want %d", want.Unit, got.MemoryHigh, wantHigh))
		}
	}
	if wantMax, err := linux.ParseSystemdSize(want.MemoryMax); err == nil {
		if got.MemoryMax != strconv.FormatUint(wantMax, 10) {
			issues = append(issues, fmt.Sprintf("%s MemoryMax=%q, want %d", want.Unit, got.MemoryMax, wantMax))
		}
	}
	if !linux.CPUQuotaMatchesUSec(want.CPUQuota, got.CPUQuotaPerSecUSec) {
		issues = append(issues, fmt.Sprintf("%s CPUQuotaPerSecUSec=%q does not match %s", want.Unit, got.CPUQuotaPerSecUSec, want.CPUQuota))
	}
	if got.Restart != want.Restart {
		issues = append(issues, fmt.Sprintf("%s Restart=%q, want %q", want.Unit, got.Restart, want.Restart))
	}
	return issues
}

// Revert removes only kit-created drop-ins and restores replaced files from backup.
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	if r.Unit != u.ID() || r.RunID == "" {
		return fmt.Errorf("revert %s: %w: receipt must belong to %s with a non-empty run_id", u.ID(), ErrInvalidConfig, u.ID())
	}
	desc, err := u.Describe(ctx)
	if err != nil {
		return fmt.Errorf("revert %s: %w", u.ID(), err)
	}
	owned := make(map[string]bool, len(desc.OwnedPaths))
	for _, p := range desc.OwnedPaths {
		owned[p] = true
	}

	fileTx, hasFileTx := tx.(contract.FileTx)
	backupReader, hasBackupReader := tx.(BackupReader)

	restores := make(map[int][]byte, len(r.Changes))
	beforeDigests := make(map[int]contract.Digest, len(r.Changes))
	skip := make([]bool, len(r.Changes))

	for i, ch := range r.Changes {
		if isOwnedXattrTarget(ch.Target, owned) {
			skip[i] = true
			continue
		}
		if !owned[ch.Target] {
			return fmt.Errorf("revert %s: %w: undeclared target %q", u.ID(), contract.ErrUndeclaredTarget, ch.Target)
		}
		switch ch.Action {
		case contract.ActionCreate:
			cur, err := readFileSnapshot(u.hostPath(ch.Target))
			if err != nil {
				return fmt.Errorf("revert %s: inspect %s: %w", u.ID(), ch.Target, err)
			}
			if !cur.exists {
				skip[i] = true
				continue
			}
			if cur.symlink || !cur.regular || (ch.After != "" && digestBytes(cur.data) != ch.After) {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			beforeDigests[i] = digestBytes(cur.data)
		case contract.ActionReplace:
			orig, err := readRevertBackup(ctx, fileTx, hasFileTx, backupReader, hasBackupReader, r.RunID, ch)
			if err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
			if ch.Before != "" && digestBytes(orig) != ch.Before {
				return fmt.Errorf("revert %s: %w: backup for %s does not match receipt Before digest", u.ID(), ErrChecksumMismatch, ch.Target)
			}
			cur, err := readFileSnapshot(u.hostPath(ch.Target))
			if err != nil {
				return fmt.Errorf("revert %s: inspect %s: %w", u.ID(), ch.Target, err)
			}
			if !cur.exists || cur.symlink || !cur.regular {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			if bytes.Equal(cur.data, orig) {
				skip[i] = true
				continue
			}
			if ch.After != "" && digestBytes(cur.data) != ch.After {
				return fmt.Errorf("revert %s: %w: %s was modified after apply", u.ID(), ErrPlanDrifted, ch.Target)
			}
			restores[i] = orig
			beforeDigests[i] = digestBytes(cur.data)
		case contract.ActionRemove:
			orig, err := readRevertBackup(ctx, fileTx, hasFileTx, backupReader, hasBackupReader, r.RunID, ch)
			if err != nil {
				return fmt.Errorf("revert %s: %w", u.ID(), err)
			}
			if ch.Before != "" && digestBytes(orig) != ch.Before {
				return fmt.Errorf("revert %s: %w: backup for %s does not match receipt Before digest", u.ID(), ErrChecksumMismatch, ch.Target)
			}
			cur, err := readFileSnapshot(u.hostPath(ch.Target))
			if err != nil {
				return fmt.Errorf("revert %s: inspect %s: %w", u.ID(), ch.Target, err)
			}
			if cur.exists {
				if cur.regular && !cur.symlink && bytes.Equal(cur.data, orig) {
					skip[i] = true
					continue
				}
				return fmt.Errorf("revert %s: %w: %s was recreated after removal", u.ID(), ErrPlanDrifted, ch.Target)
			}
			restores[i] = orig
			beforeDigests[i] = ""
		case contract.ActionNone, contract.ActionSet:
			skip[i] = true
		}
	}

	hasMutation := false
	for i := range r.Changes {
		if !skip[i] {
			hasMutation = true
			break
		}
	}
	if hasMutation && !hasFileTx {
		return fmt.Errorf("revert %s: %w", u.ID(), ErrFileTxRequired)
	}

	guarded, hasGuarded := tx.(contract.GuardedCreateTx)
	backupRestore, hasBackupRestore := tx.(contract.BackupRestoreTx)
	for i := len(r.Changes) - 1; i >= 0; i-- {
		if skip[i] {
			continue
		}
		ch := r.Changes[i]
		switch ch.Action {
		case contract.ActionCreate:
			if err := fileTx.ReplaceFile(ctx, ch.Target, beforeDigests[i], nil); err != nil {
				return fmt.Errorf("revert %s: remove %s: %w", u.ID(), ch.Target, err)
			}
		case contract.ActionReplace:
			if err := fileTx.ReplaceFile(ctx, ch.Target, beforeDigests[i], restores[i]); err != nil {
				return fmt.Errorf("revert %s: restore %s: %w", u.ID(), ch.Target, err)
			}
		case contract.ActionRemove:
			var rerr error
			if hasBackupRestore {
				rerr = backupRestore.RestoreBackup(ctx, r.RunID, ch.Target, beforeDigests[i])
			} else if hasGuarded {
				rerr = guarded.ReplaceFileWithMode(ctx, ch.Target, beforeDigests[i], restores[i], contract.FileCreateMode{
					FilePerm: sharedFileMode,
					DirPerm:  sharedDirMode,
				})
			} else {
				rerr = fileTx.ReplaceFile(ctx, ch.Target, beforeDigests[i], restores[i])
			}
			if rerr != nil {
				return fmt.Errorf("revert %s: recreate %s: %w", u.ID(), ch.Target, rerr)
			}
		case contract.ActionNone, contract.ActionSet:
		}
	}

	if u.targetOS() == platform.Linux {
		if err := u.runContainedDaemonReload(ctx, tx); err != nil {
			return fmt.Errorf("revert %s: %w", u.ID(), err)
		}
	}
	return nil
}

// PreviewAgentJob resolves the wrapped argv for req.Command without executing
// the requested payload.
func (u *Unit) PreviewAgentJob(ctx context.Context, in contract.Inputs, req JobRequest) (JobPreview, error) {
	if err := ctx.Err(); err != nil {
		return JobPreview{}, fmt.Errorf("preview agent job: %w", err)
	}
	osName, jobsOn, qos, err := u.resolveJobSettings(in)
	if err != nil {
		return JobPreview{}, fmt.Errorf("preview agent job: %w", err)
	}
	switch osName {
	case platform.Linux:
		jr := &linux.CappedJobRunner{
			Systemd:   u.systemd(),
			SliceName: u.sliceName(),
			Disabled:  !jobsOn,
		}
		argv, inSlice, err := jr.BuildArgv(ctx, req.ScopeName, req.Command)
		if err != nil {
			return JobPreview{}, fmt.Errorf("preview linux agent job: %w", err)
		}
		return JobPreview{
			Argv:      argv,
			InSlice:   inSlice,
			SliceName: u.sliceName(),
			Enabled:   jobsOn,
		}, nil
	case platform.Darwin:
		jr := &darwin.QoSJobRunner{
			TaskpolicyBin: u.opts.TaskpolicyBin,
			QoS:           darwin.QoSClass(qos),
			Disabled:      !jobsOn,
		}
		argv, err := jr.BuildArgv(req.Command)
		if err != nil {
			return JobPreview{}, fmt.Errorf("preview macos agent job: %w", err)
		}
		return JobPreview{
			Argv:    argv,
			QoS:     qos,
			Enabled: jobsOn,
		}, nil
	default:
		return JobPreview{}, fmt.Errorf("preview agent job: %w: unsupported OS %q", ErrInvalidConfig, osName)
	}
}

func (u *Unit) resolveJobSettings(in contract.Inputs) (osName string, jobsOn bool, qos string, err error) {
	defs, err := LoadDefaults()
	if err != nil {
		return "", false, "", err
	}
	osName = in.Platform.OS
	if osName == "" {
		osName = u.targetOS()
	}
	jobsOn = defs.AgentJobsInCeiling
	if raw, ok := in.Config[KeyAgentJobsInCeiling]; ok {
		parsed, err := parseBoolConfig(KeyAgentJobsInCeiling, raw)
		if err != nil {
			return "", false, "", err
		}
		jobsOn = parsed
	}
	qos = defs.MacOSAgentQoS
	if raw, ok := in.Config[KeyMacOSAgentQoS]; ok {
		if !darwin.QoSClass(raw).Valid() {
			return "", false, "", fmt.Errorf("%w: %q", darwin.ErrInvalidQoS, raw)
		}
		qos = raw
	}
	return osName, jobsOn, qos, nil
}

// RunAgentJob launches req.Command through the resolved agent_jobs_in_ceiling
// and macOS QoS settings (linux.CappedJobRunner on Linux, darwin.QoSJobRunner
// on macOS).
func (u *Unit) RunAgentJob(ctx context.Context, in contract.Inputs, req JobRequest) (JobResult, error) {
	if err := ctx.Err(); err != nil {
		return JobResult{}, fmt.Errorf("run agent job: %w", err)
	}
	osName, jobsOn, qos, err := u.resolveJobSettings(in)
	if err != nil {
		return JobResult{}, fmt.Errorf("run agent job: %w", err)
	}

	switch osName {
	case platform.Linux:
		jr := &linux.CappedJobRunner{
			Systemd:   u.systemd(),
			SliceName: u.sliceName(),
			Disabled:  !jobsOn,
		}
		execRes, inSlice, err := jr.RunWithIO(ctx, req.ScopeName, req.Command, req.Env, req.Dir, linux.JobIO{
			Stdin:    req.Stdin,
			Stdout:   req.Stdout,
			Stderr:   req.Stderr,
			DirectIO: req.DirectIO,
		})
		if err != nil {
			return JobResult{Exec: execRes, InSlice: inSlice, Enabled: jobsOn}, fmt.Errorf("run linux agent job: %w", err)
		}
		return JobResult{Exec: execRes, InSlice: inSlice, Enabled: jobsOn}, nil
	case platform.Darwin:
		jr := &darwin.QoSJobRunner{
			Runner:        u.opts.Runner,
			TaskpolicyBin: u.opts.TaskpolicyBin,
			QoS:           darwin.QoSClass(qos),
			Disabled:      !jobsOn,
		}
		execRes, err := jr.RunWithIO(ctx, req.Command, req.Env, req.Dir, darwin.JobIO{
			Stdin:    req.Stdin,
			Stdout:   req.Stdout,
			Stderr:   req.Stderr,
			DirectIO: req.DirectIO,
		})
		if err != nil {
			return JobResult{Exec: execRes, QoS: qos, Enabled: jobsOn}, fmt.Errorf("run macos agent job: %w", err)
		}
		return JobResult{Exec: execRes, QoS: qos, Enabled: jobsOn}, nil
	default:
		return JobResult{}, fmt.Errorf("run agent job: %w: unsupported OS %q", ErrInvalidConfig, osName)
	}
}

func currentSliceOrUnknown(slice string) string {
	if strings.TrimSpace(slice) == "" {
		return "unknown slice"
	}
	return slice
}

func (u *Unit) verifyDarwin(ctx context.Context, b planBundle) (contract.Result, error) {
	qosRunner := &darwin.QoSJobRunner{
		TaskpolicyBin: u.opts.TaskpolicyBin,
		QoS:           darwin.QoSClass(b.report.MacOSAgentQoS),
		Disabled:      !b.agentJobsInCeiling,
	}
	if _, err := qosRunner.BuildArgv([]string{"/usr/bin/true"}); err != nil {
		return contract.Result{
			Unit:    u.ID(),
			Outcome: contract.OutcomeFailed,
			Checks: []contract.CheckResult{
				{Name: CheckMacOSQoSAndGaps, OK: false, Detail: err.Error()},
			},
		}, nil
	}
	qosDetail := fmt.Sprintf("macOS QoS=%s; %s %s", b.report.MacOSAgentQoS, macOSLaunchdNote, macOSVMSharedNote)
	checks := []contract.CheckResult{
		{Name: CheckMacOSQoSAndGaps, OK: true, Detail: qosDetail},
	}
	if !b.agentJobsInCeiling {
		return contract.Result{Unit: u.ID(), Outcome: contract.OutcomeVerified, Checks: checks}, nil
	}

	runner := u.opts.Runner
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	vmGiB := b.report.MacOSVMMemoryGiB
	if vmGiB <= 0 {
		vmGiB = defaultMacOSVMMemoryGiB
	}
	expectedBytes := uint64(vmGiB) << 30
	expectedMiB := vmGiB * mibPerGiB

	appsKnown, dockerAppInstalled, orbAppInstalled := u.inspectDarwinAppInstallations()
	var confirmed, pending []string

	dockerBin := u.opts.DockerBin
	if dockerBin == "" {
		dockerBin = runtimeDocker
	}
	dRes, dErr := runner.Run(ctx, platform.ExecSpec{
		Argv: []string{dockerBin, argContext, dockerDesktopContext, argInfo, argFormat, argDockerInfoFormat},
	})
	switch {
	case ctx.Err() != nil:
		return contract.Result{}, fmt.Errorf("verify %s: probe Docker Desktop VM cap: %w", u.ID(), ctx.Err())
	case dErr != nil && (errors.Is(dErr, exec.ErrNotFound) || errors.Is(dErr, fs.ErrNotExist)):
		if dockerAppInstalled {
			pending = append(pending, "docker-desktop-memory pending (Docker Desktop app is installed, but docker CLI was not found)")
		} else if !appsKnown {
			pending = append(pending, "docker-desktop-memory pending (cannot confirm whether Docker Desktop is installed: /Applications unavailable and docker CLI not found)")
		}
	case dErr != nil:
		pending = append(pending, fmt.Sprintf("docker-desktop-memory pending (probe failed: %v)", dErr))
	case dRes.ExitCode != 0:
		lowerErr := strings.ToLower(dRes.Stderr + " " + dRes.Stdout)
		contextMissing := strings.Contains(lowerErr, "does not exist") || strings.Contains(lowerErr, "not found")
		if dockerAppInstalled || !appsKnown || !contextMissing {
			pending = append(pending, fmt.Sprintf("docker-desktop-memory pending (docker --context desktop-linux info exited %d; set cap to %d GiB and re-verify)", dRes.ExitCode, vmGiB))
		}
	default:
		osLabel, memStr, hasSep := strings.Cut(strings.TrimSpace(dRes.Stdout), "\t")
		gotBytes, perr := strconv.ParseUint(strings.TrimSpace(memStr), 10, 64)
		const dockerVMMarginBytes = 64 << 20
		isDockerDesktop := hasSep && strings.Contains(strings.ToLower(osLabel), "docker desktop")
		switch {
		case !isDockerDesktop:
			pending = append(pending, fmt.Sprintf("docker-desktop-memory pending (endpoint identity %q is not Docker Desktop; confirm desktop-linux context and cap %d GiB)", strings.TrimSpace(dRes.Stdout), vmGiB))
		case perr != nil || gotBytes == 0 || gotBytes < expectedBytes*85/100 || gotBytes > expectedBytes+dockerVMMarginBytes:
			pending = append(pending, fmt.Sprintf("docker-desktop-memory pending (Docker Desktop reported %q bytes, want ~%d GiB / %d bytes)", strings.TrimSpace(memStr), vmGiB, expectedBytes))
		default:
			confirmed = append(confirmed, fmt.Sprintf("docker-desktop-memory confirmed (%s, %s <= %d GiB)", strings.TrimSpace(osLabel), linux.FormatBytesHuman(gotBytes), vmGiB))
		}
	}

	orbBin := u.opts.OrbBin
	if orbBin == "" {
		orbBin = binOrb
	}
	oRes, oErr := runner.Run(ctx, platform.ExecSpec{
		Argv: []string{orbBin, argConfig, argGet, argMemoryMiB},
	})
	switch {
	case ctx.Err() != nil:
		return contract.Result{}, fmt.Errorf("verify %s: probe OrbStack VM cap: %w", u.ID(), ctx.Err())
	case oErr != nil && (errors.Is(oErr, exec.ErrNotFound) || errors.Is(oErr, fs.ErrNotExist)):
		if orbAppInstalled {
			pending = append(pending, "orbstack-memory pending (OrbStack app is installed, but orb CLI was not found)")
		} else if !appsKnown {
			pending = append(pending, "orbstack-memory pending (cannot confirm whether OrbStack is installed: /Applications unavailable and orb CLI not found)")
		}
	case oErr != nil:
		pending = append(pending, fmt.Sprintf("orbstack-memory pending (probe failed: %v)", oErr))
	case oRes.ExitCode != 0:
		pending = append(pending, fmt.Sprintf("orbstack-memory pending (orb config get exited %d; set cap to %d MiB and re-verify)", oRes.ExitCode, expectedMiB))
	default:
		gotMiB, perr := strconv.Atoi(strings.TrimSpace(oRes.Stdout))
		if perr != nil || gotMiB != expectedMiB {
			pending = append(pending, fmt.Sprintf("orbstack-memory pending (reported %q MiB, want %d MiB)", strings.TrimSpace(oRes.Stdout), expectedMiB))
		} else {
			confirmed = append(confirmed, fmt.Sprintf("orbstack-memory confirmed (%d MiB)", gotMiB))
		}
	}

	if len(pending) > 0 {
		checks = append(checks, contract.CheckResult{
			Name:   CheckMacOSContainerVMCaps,
			OK:     false,
			Detail: strings.Join(pending, "; "),
		})
		return contract.Result{Unit: u.ID(), Outcome: contract.OutcomeDeferred, Checks: checks}, nil
	}

	vmDetail := "neither Docker Desktop nor OrbStack installed"
	if len(confirmed) > 0 {
		vmDetail = strings.Join(confirmed, "; ")
	}
	checks = append(checks, contract.CheckResult{
		Name:   CheckMacOSContainerVMCaps,
		OK:     true,
		Detail: vmDetail,
	})
	return contract.Result{Unit: u.ID(), Outcome: contract.OutcomeVerified, Checks: checks}, nil
}

func (u *Unit) inspectDarwinAppInstallations() (appsKnown, dockerApp, orbApp bool) {
	appsDir := u.hostPath("/Applications")
	sysAppsKnown := false
	if info, err := os.Stat(appsDir); err == nil && info.IsDir() {
		sysAppsKnown = true
	}

	home := strings.TrimSpace(u.resolvedUserHome())
	userAppsDir := ""
	userAppsKnown := false
	if home != "" {
		userHomeHost := u.hostPath(home)
		if hInfo, herr := os.Stat(userHomeHost); herr == nil && hInfo.IsDir() {
			userAppsDir = filepath.Join(userHomeHost, "Applications")
			if uaInfo, uerr := os.Stat(userAppsDir); uerr == nil && uaInfo.IsDir() {
				userAppsKnown = true
			} else if errors.Is(uerr, fs.ErrNotExist) {
				userAppsKnown = true
			}
		}
	}
	if u.opts.DockerDesktopAppPath != "" && u.opts.OrbStackAppPath != "" {
		appsKnown = sysAppsKnown
	} else {
		appsKnown = sysAppsKnown && userAppsKnown
	}

	checkApp := func(explicit, name string) bool {
		if explicit != "" {
			if _, err := os.Stat(u.hostPath(explicit)); err == nil {
				return true
			}
			return false
		}
		if _, err := os.Stat(filepath.Join(appsDir, name)); err == nil {
			return true
		}
		if userAppsDir != "" {
			if _, err := os.Stat(filepath.Join(userAppsDir, name)); err == nil {
				return true
			}
		}
		return false
	}
	dockerApp = checkApp(u.opts.DockerDesktopAppPath, "Docker.app")
	orbApp = checkApp(u.opts.OrbStackAppPath, "OrbStack.app")
	return appsKnown, dockerApp, orbApp
}

func readRevertBackup(
	ctx context.Context,
	fileTx contract.FileTx,
	hasFileTx bool,
	backupReader BackupReader,
	hasBackupReader bool,
	runID contract.RunID,
	ch contract.AppliedChange,
) ([]byte, error) {
	if hasFileTx {
		orig, err := fileTx.ReadBackup(ctx, runID, ch.Target)
		if err != nil {
			return nil, fmt.Errorf("read backup for %s: %w", ch.Target, err)
		}
		if orig == nil {
			return nil, fmt.Errorf("%w: backup for %s is absent", ErrBackupMissing, ch.Target)
		}
		return orig, nil
	}
	if hasBackupReader && ch.Backup != "" {
		orig, ok := backupReader.Backup(ch.Backup)
		if !ok {
			return nil, fmt.Errorf("%w: backup %s for %s", ErrBackupMissing, ch.Backup, ch.Target)
		}
		return orig, nil
	}
	return nil, fmt.Errorf("%w: no backup reader for %s", ErrBackupMissing, ch.Target)
}

func isOwnedXattrTarget(target string, owned map[string]bool) bool {
	sep := strings.LastIndex(target, xattrTargetMarker)
	if sep < 0 {
		return false
	}
	base, attr := target[:sep], target[sep+len(xattrTargetMarker):]
	return attr != "" && !strings.ContainsRune(attr, '/') && owned[base]
}

// Status reports whether managed drop-ins are currently in place.
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	if u.targetOS() == platform.Darwin {
		return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{}}, nil
	}
	desc, err := u.Describe(ctx)
	if err != nil {
		return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
	}
	present := 0
	var missing []string
	for _, p := range desc.OwnedPaths {
		snap, err := readFileSnapshot(u.hostPath(p))
		if err != nil {
			return contract.Status{}, fmt.Errorf("status %s: %w", u.ID(), err)
		}
		if snap.exists && snap.regular && !snap.symlink {
			present++
		} else {
			missing = append(missing, p+" missing")
		}
	}
	if present == 0 {
		return contract.Status{Unit: u.ID(), Applied: false, Drift: []string{}}, nil
	}
	if present == len(desc.OwnedPaths) {
		return contract.Status{Unit: u.ID(), Applied: true, Drift: []string{}}, nil
	}
	return contract.Status{Unit: u.ID(), Applied: false, Drift: missing}, nil
}

// RestartService restarts an allowlisted restart-safe service only when triggered by a person.
func (u *Unit) RestartService(ctx context.Context, tx contract.Tx, req RestartRequest) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("restart %s: %w", req.Service, err)
	}
	defs, err := LoadDefaults()
	if err != nil {
		return fmt.Errorf("restart %s: %w", req.Service, err)
	}

	switch u.targetOS() {
	case platform.Linux:
		allowlist := make([]string, 0, len(defs.DesktopServices))
		for _, svc := range defs.DesktopServices {
			if svc.RestartSafe {
				allowlist = append(allowlist, svc.Unit)
			}
		}
		if err := u.systemd().RestartAllowlistedService(ctx, req.Service, allowlist, req.TriggeredByPerson); err != nil {
			return fmt.Errorf("restart %s: %w", req.Service, err)
		}
	case platform.Darwin:
		allowlist := make([]string, 0, len(defs.MacOSRestartAllowlist))
		for _, ag := range defs.MacOSRestartAllowlist {
			allowlist = append(allowlist, ag.Label)
		}
		if err := u.launchd().RestartAllowlistedAgent(ctx, req.Service, allowlist, req.TriggeredByPerson); err != nil {
			return fmt.Errorf("restart %s: %w", req.Service, err)
		}
	default:
		return fmt.Errorf("restart %s: %w: unsupported OS %q", req.Service, ErrInvalidConfig, u.targetOS())
	}

	if tx != nil {
		tx.Emit(contract.Event{
			Unit: u.ID(),
			Step: contract.StepApply,
			Kind: contract.EventCommand,
			Text: "restarted allowlisted user service " + req.Service + " at person trigger",
			Data: map[contract.DataKey]string{
				contract.DataAction: "restart",
				contract.DataPath:   req.Service,
			},
		})
	}
	return nil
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
	u.plans[id] = clonePlanBundle(b)
}

func (u *Unit) lookupPlan(id contract.PlanID) (planBundle, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, ok := u.plans[id]
	if !ok {
		return planBundle{}, fmt.Errorf("%w: %s", ErrPlanUnknown, id)
	}
	return clonePlanBundle(b), nil
}

func clonePlanBundle(b planBundle) planBundle {
	out := b
	if len(b.dropIns) > 0 {
		out.dropIns = make([]plannedDropIn, len(b.dropIns))
		for i, d := range b.dropIns {
			d.before.data = bytes.Clone(d.before.data)
			d.want = bytes.Clone(d.want)
			out.dropIns[i] = d
		}
	}
	out.report = clonePlanReport(b.report)
	return out
}

func clonePlanReport(r PlanReport) PlanReport {
	out := r
	out.DesktopServices = slices.Clone(r.DesktopServices)
	out.ContainerServices = slices.Clone(r.ContainerServices)
	out.MacOSNotes = slices.Clone(r.MacOSNotes)
	if len(r.Handovers) > 0 {
		out.Handovers = make([]contract.Handover, len(r.Handovers))
		for i, ho := range r.Handovers {
			ho.Command.Argv = slices.Clone(ho.Command.Argv)
			ho.Verify.Argv = slices.Clone(ho.Verify.Argv)
			if ho.Undo != nil {
				undoCopy := *ho.Undo
				ho.Undo = &undoCopy
			}
			if ho.Probe != nil {
				probeCopy := *ho.Probe
				probeCopy.Argv = slices.Clone(ho.Probe.Argv)
				ho.Probe = &probeCopy
			}
			out.Handovers[i] = ho
		}
	}
	if len(r.ManualSteps) > 0 {
		out.ManualSteps = make([]ManualStep, len(r.ManualSteps))
		for i, st := range r.ManualSteps {
			st.Steps = slices.Clone(st.Steps)
			st.VerifyArgv = slices.Clone(st.VerifyArgv)
			out.ManualSteps[i] = st
		}
	}
	return out
}

func parseBoolConfig(key contract.ConfigKey, raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("%w: %s=%q must be true or false", ErrInvalidConfig, key, raw)
	}
}

func readFileSnapshot(path string) (fileSnapshot, error) {
	info, err := os.Lstat(path)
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
	data, err := os.ReadFile(path) //nolint:gosec // path is a declared drop-in path
	if err != nil {
		return fileSnapshot{}, fmt.Errorf("read %s: %w", path, err)
	}
	snap.data = data
	return snap, nil
}

func checkExistingParentsNoSymlink(dir string) error {
	clean := filepath.Clean(dir)
	cur := clean
	for {
		info, err := os.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("%w: %s is a symlink or not a directory", ErrInvalidConfig, cur)
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("lstat %s: %w", cur, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
}

func buildFileChange(target string, before fileSnapshot, want []byte) contract.Change {
	after := digestBytes(want)
	if !before.exists {
		return contract.Change{Target: target, Action: contract.ActionCreate, After: after, Risk: contract.RiskLow}
	}
	beforeDigest := digestBytes(before.data)
	if beforeDigest == after {
		return contract.Change{Target: target, Action: contract.ActionNone, Before: beforeDigest, After: after, Risk: contract.RiskLow}
	}
	return contract.Change{Target: target, Action: contract.ActionReplace, Before: beforeDigest, After: after, Risk: contract.RiskLow}
}

func computePlanID(b planBundle) (contract.PlanID, contract.Digest) {
	h := sha256.New()
	_, _ = h.Write([]byte(b.osName + "\x00"))
	if b.desktopCeilingsEnabled {
		_, _ = h.Write([]byte("desktop=1\x00"))
	} else {
		_, _ = h.Write([]byte("desktop=0\x00"))
	}
	if b.agentJobsInCeiling {
		_, _ = h.Write([]byte("jobs=1\x00"))
	} else {
		_, _ = h.Write([]byte("jobs=0\x00"))
	}
	_, _ = h.Write([]byte(b.report.MacOSAgentQoS + "\x00" + strconv.Itoa(b.report.MacOSVMMemoryGiB) + "\x00"))
	for _, d := range b.dropIns {
		_, _ = h.Write([]byte(d.logicalPath + "\x00" + string(d.action) + "\x00"))
		_, _ = h.Write(d.want)
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(d.beforeDigest))
		_, _ = h.Write([]byte{0})
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return contract.PlanID("resourcelimits-" + sum[:16]), contract.Digest(sum)
}

func digestBytes(b []byte) contract.Digest {
	sum := sha256.Sum256(b)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

func detailOrOK(issues []string) string {
	if len(issues) == 0 {
		return "ok"
	}
	return strings.Join(issues, "; ")
}

func isKitManagedDropIn(data []byte) bool {
	return strings.HasPrefix(strings.TrimSpace(string(data)), linux.ManagedHeaderPrefix)
}

func hasPlannedTarget(changes []contract.Change, path string) bool {
	_, ok := findPlannedChange(changes, path)
	return ok
}

func findPlannedChange(changes []contract.Change, path string) (contract.Change, bool) {
	for _, ch := range changes {
		if ch.Target == path {
			return ch, true
		}
	}
	return contract.Change{}, false
}

func validateDesktopOverrideKeys(cfg map[contract.ConfigKey]string, defs Defaults) error {
	if len(cfg) == 0 {
		return nil
	}
	byName := make(map[string]string, len(defs.DesktopServices)*2)
	for _, svc := range defs.DesktopServices {
		byName[svc.Unit] = svc.Unit
		byName[strings.TrimSuffix(svc.Unit, ".service")] = svc.Unit
	}
	keys := make([]string, 0, len(cfg))
	for k := range cfg {
		keys = append(keys, string(k))
	}
	slices.Sort(keys)
	seen := make(map[string]string, len(keys))
	for _, raw := range keys {
		rest, ok := strings.CutPrefix(raw, KeyDesktopServicePrefix)
		if !ok {
			continue
		}
		dot := strings.LastIndexByte(rest, '.')
		if dot <= 0 || dot >= len(rest)-1 {
			return fmt.Errorf("%w: invalid desktop service override key %q", ErrInvalidConfig, raw)
		}
		svcName, field := rest[:dot], rest[dot+1:]
		canonUnit, ok := byName[svcName]
		if !ok {
			return fmt.Errorf("%w: unknown desktop service %q in override %q", ErrInvalidConfig, svcName, raw)
		}
		switch field {
		case "memory_high", "memory_max", "cpu_quota":
		default:
			return fmt.Errorf("%w: unknown override field %q in %q (want memory_high, memory_max, or cpu_quota)", ErrInvalidConfig, field, raw)
		}
		canonKey := canonUnit + "." + field
		if prev, dup := seen[canonKey]; dup {
			return fmt.Errorf("%w: duplicate desktop service override for %s (%q and %q)", ErrInvalidConfig, canonKey, prev, raw)
		}
		seen[canonKey] = raw
	}
	return nil
}

func containerTransitionSequence(runtimeName, unitName, currentSlice, targetSlice string) string {
	return fmt.Sprintf(
		"%s is currently active in %s; person-controlled transition to %s: "+
			"1. Stop running %s containers outside %s (`%s stop <containers>`). "+
			"2. Restart the rootless user service (`systemctl --user restart %s`). "+
			"3. Recreate containers so new scopes inherit %s. "+
			"4. Re-run `wskit resource-limits verify`.",
		unitName, currentSliceOrUnknown(currentSlice), targetSlice,
		runtimeName, targetSlice, runtimeName,
		unitName, targetSlice,
	)
}

func containerTransitionHandoverSummary(outside []linux.ContainerProcess, targetSlice string) string {
	runtimes := []string{}
	for _, p := range outside {
		if p.Runtime != "" && !slices.Contains(runtimes, p.Runtime) {
			runtimes = append(runtimes, p.Runtime)
		}
	}
	slices.Sort(runtimes)
	parts := make([]string, 0, len(runtimes))
	for _, rt := range runtimes {
		unitName := unitDockerService
		if rt == runtimePodman {
			unitName = unitPodmanService
		}
		parts = append(parts, fmt.Sprintf(
			"transition %s into %s: 1. stop existing containers (`%s stop <containers>`), 2. restart (`systemctl --user restart %s`), 3. recreate containers, 4. re-run `wskit resource-limits verify`",
			rt, targetSlice, rt, unitName,
		))
	}
	return strings.Join(parts, "; ")
}
