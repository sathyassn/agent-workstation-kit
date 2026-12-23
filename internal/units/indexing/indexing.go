package indexing

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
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
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
	"github.com/sathyassn/agent-workstation-kit/internal/registry"
)

// Configuration keys accepted by the indexing unit in contract.Inputs.Config.
const (
	// KeyMacOSDevelopmentVolumes controls whether indexing is turned off ("off",
	// best-practice default) or kept on ("on", opt-out) on macOS development
	// volumes.
	KeyMacOSDevelopmentVolumes contract.ConfigKey = "indexing.macos_development_volumes"
	// KeyKeepSpotlight keeps Spotlight indexing enabled and turns off only the
	// FSEvents on-disk log when "true" (default "false").
	KeyKeepSpotlight contract.ConfigKey = "indexing.keep_spotlight"
	// KeyVolumePath selects an explicit dedicated APFS volume mount point under
	// /Volumes/<Name>.
	KeyVolumePath contract.ConfigKey = "indexing.volume_path"
	// KeyVolumeConfirmed records interview or flag confirmation ("true") to
	// adopt a detected dedicated APFS development volume.
	KeyVolumeConfirmed contract.ConfigKey = "indexing.volume_confirmed"
	// KeyCreateVolume requests creating a dedicated APFS development volume in
	// the system container when none exists ("true" or "false").
	KeyCreateVolume contract.ConfigKey = "indexing.create_volume"
	// KeyCreateVolumeName names the new APFS volume when KeyCreateVolume is
	// "true" (default "Dev").
	KeyCreateVolumeName contract.ConfigKey = "indexing.create_volume_name"
	// KeyDevFolders lists comma-separated development folders for the System
	// Settings Spotlight Privacy hand-over when no dedicated volume exists.
	KeyDevFolders contract.ConfigKey = "indexing.dev_folders"
	// KeyWorkspaceDir names the code workspace probed by the AC-6 Spotlight
	// hand-over verification.
	KeyWorkspaceDir contract.ConfigKey = "indexing.workspace_dir"
	// KeyKitCacheDirs lists comma-separated kit-owned cache or build-output
	// directories that may receive a `.noindex` marker when no dedicated volume
	// exists. User source folders must never be listed here.
	KeyKitCacheDirs contract.ConfigKey = "indexing.kit_cache_dirs"
	// KeyPresetPurpose carries the resolved preset purpose ("developer" or "agent-host").
	KeyPresetPurpose contract.ConfigKey = "preset.purpose"
	// KeyPresetTier carries the resolved preset tier ("minimal", "standard", "full").
	KeyPresetTier contract.ConfigKey = "preset.tier"
)

// Canonical setting values for KeyMacOSDevelopmentVolumes.
const (
	ModeVolumesOff = "off"
	ModeVolumesOn  = "on"
)

const (
	osMacOS                      = "macos"
	osDarwin                     = "darwin"
	defaultNewVolumeName         = "Dev"
	defaultMachineLabel          = "macos-host"
	defaultUserAccount           = "operator"
	noIndexFileName              = ".noindex"
	noIndexMode                  = fs.FileMode(0o644)
	maxMarkerBytes               = 4096
	defaultDiskutilPath          = "/usr/sbin/diskutil"
	defaultMdutilPath            = "/usr/bin/mdutil"
	cmdOpen                      = "open"
	diskutilSubAPFS              = "apfs"
	spotlightSettingsURL         = "x-apple.systempreferences:com.apple.Spotlight-Settings.extension"
	boolTrue                     = "true"
	boolFalse                    = "false"
	defaultPresetSource          = "registry/presets.toml ([defaults.indexing]) and registry/sources.toml"
	defaultPresetReason          = "on by default for developer and agent-host at every tier (principle 13) so heavy file churn in repositories, worktrees and node_modules does not stall Spotlight and fseventsd"
	fseventsPerFolderNote        = "FSEvents history cannot be turned off per folder on macOS, only per volume (.fseventsd/no_log); hosts without a dedicated APFS development volume keep the FSEvents log."
	liveMacOSGapNote             = "Automated verification uses fake macOS system tools; physical Apple Silicon macOS host qualification remains required before release."
	checkSpotlightProbe          = contract.CheckName("indexing.spotlight_probe")
	checkKitNoIndex              = contract.CheckName("indexing.kit_noindex")
	checkIndexingPlan            = contract.CheckName("indexing.plan")
	revertStepRestoreState       = "restore-state"
	revertStepRemoveMarkers      = "remove-markers"
	revertStepRemoveManagedState = "remove-managed-state"
	revertStepRemoveFirstReceipt = "remove-first-receipt"
)

type createdFileRecorder interface {
	RecordCreatedFile(ctx context.Context, path, tempName string, parentDev, parentIno, fileDev, fileIno uint64, size int64, sum contract.Digest) error
	UnrecordCreatedFile(ctx context.Context, path string, fileDev, fileIno uint64) error
}

type revertStepTracker interface {
	CompletedSteps() []string
	CompleteStep(ctx context.Context, step string) error
}

// Sentinel errors returned by the indexing unit. They are for errors.Is and
// are never reassigned.
var (
	// ErrInvalidConfig reports an unsupported config value passed to indexing.
	ErrInvalidConfig = errors.New("invalid indexing configuration")
	// ErrPlanBlocked reports an Apply attempt against a blocked plan (for
	// example an unconfirmed volume or File Provider refusal).
	ErrPlanBlocked = errors.New("indexing plan is blocked and cannot be applied")
	// ErrPlanMismatch reports that a plan passed to CheckPreconditions or Apply
	// does not match its verified staged inputs or immutable plan binding.
	ErrPlanMismatch = errors.New("indexing plan does not match verified binding")
	// ErrReceiptIncompatible reports that an existing first-apply receipt uses a
	// different mode or lacks baseline state required for the requested change.
	ErrReceiptIncompatible = errors.New("existing indexing first-apply receipt is incompatible with requested change")
	// ErrFirstReceiptMissing reports a Revert attempt with no first-apply receipt.
	ErrFirstReceiptMissing = errors.New("indexing first-apply receipt not found")
	// ErrCorruptReceipt reports an unreadable or invalid first-apply receipt.
	ErrCorruptReceipt = errors.New("corrupt indexing first-apply receipt")
	// ErrUntrustedState reports a state directory or file that failed ownership,
	// symlink, or permission trust checks (B5).
	ErrUntrustedState = errors.New("indexing state directory or file is not trusted")
	// ErrPlanDrift reports that live volume state drifted after a no-change
	// preview and requires replanning and re-approval (H8).
	ErrPlanDrift = errors.New("live indexing state drifted from approved plan")
	// ErrCreateRecoveryAmbiguous reports an interrupted APFS volume creation
	// that cannot be uniquely reconciled to one newly created UUID (H13).
	ErrCreateRecoveryAmbiguous = errors.New("APFS volume creation recovery is ambiguous")
)

// PlanMode classifies the execution mode chosen by Unit.Plan.
type PlanMode string

// Plan modes.
const (
	ModeSkippedPlatform     PlanMode = "skipped-platform"
	ModeOptedOut            PlanMode = "opted-out"
	ModeNeedsConfirmation   PlanMode = "needs-confirmation"
	ModeRefusedFileProvider PlanMode = "refused-file-provider"
	ModeDedicatedVolume     PlanMode = "dedicated-volume"
	ModeCreateVolume        PlanMode = "create-volume"
	ModeNoVolumeHandover    PlanMode = "no-volume-handover"
)

// PlanReport carries structured preview details alongside contract.Plan so
// callers and tests can inspect preset defaults, cloud sync roots and System
// Settings hand-overs without breaking contract.Plan schema fidelity.
type PlanReport struct {
	Mode                  PlanMode                 `json:"mode"`
	Purpose               registry.PresetPurpose   `json:"purpose"`
	Tier                  registry.PresetTier      `json:"tier"`
	DefaultEnabled        bool                     `json:"default_enabled"`
	DefaultReason         string                   `json:"default_reason"`
	DefaultSource         string                   `json:"default_source"`
	Sources               []contract.ExplainSource `json:"sources,omitempty"`
	TargetVolume          string                   `json:"target_volume,omitempty"`
	TargetVolumeUUID      string                   `json:"target_volume_uuid,omitempty"`
	SystemContainer       string                   `json:"system_container,omitempty"`
	CreateVolumeName      string                   `json:"create_volume_name,omitempty"`
	KeepSpotlight         bool                     `json:"keep_spotlight"`
	TimeMachineHasDest    bool                     `json:"time_machine_has_dest"`
	Candidates            []darwin.APFSVolume      `json:"candidates,omitempty"`
	CloudSyncRoots        []darwin.CloudSyncRoot   `json:"cloud_sync_roots,omitempty"`
	Handover              *contract.Handover       `json:"handover,omitempty"`
	KitNoIndexPaths       []string                 `json:"kit_noindex_paths,omitempty"`
	FSEventsLimitNote     string                   `json:"fsevents_limit_note,omitempty"`
	LiveQualificationNote string                   `json:"live_qualification_note"`
}

// Options configures an indexing Unit. Zero values use real macOS system tools.
type Options struct {
	// Root prefixes filesystem checks in tests; empty uses the real root.
	Root string
	// StateDir is the logical directory storing the durable first-apply receipt
	// (default /private/var/db/agent-workstation-kit/indexing). When Root is set,
	// the file lives under filepath.Join(Root, StateDir).
	StateDir               string
	Runner                 platform.CommandRunner
	DiskutilBin            string
	FileProviderCtlBin     string
	FileProviderMaxDepth   int
	FileProviderMaxEntries int
	MdutilBin              string
	MdfindBin              string
	MdlsBin                string
	TmutilBin              string
	LaunchctlBin           string
	ControlDir             string
	ProbePollAttempts      int
	ProbePollInterval      time.Duration
	WorkspacePollAttempts  int
	WorkspacePollInterval  time.Duration
	// AllowedKitCacheRoots optionally extends the built-in kit-owned cache root
	// allowlist for tests or custom fleet layouts.
	AllowedKitCacheRoots []string
	// Machine and Account label hand-over records (neutral placeholders by default).
	Machine string
	Account string
	// Owner is applied to managed files (first receipt and `.noindex` markers).
	Owner contract.Owner
	// Now is the clock used to timestamp first-apply receipts; nil uses time.Now.
	Now func() time.Time
	// InitialVolume, InitialContainer and InitialVolumeUUID pre-bind the unit's
	// IndexingStateProvider for fresh-process status or revert.
	InitialVolume     string
	InitialContainer  string
	InitialVolumeUUID string
	// DefaultWorkspaceDir optionally supplies a concrete default workspace
	// directory for AC-6 hand-overs when indexing.workspace_dir and
	// indexing.dev_folders are unset (M4).
	DefaultWorkspaceDir string
	// HomeDir optionally supplies the operator's concrete home directory so
	// default AC-6 hand-overs can resolve <HomeDir>/workspace (M4).
	HomeDir string
	// BeforeNoIndexCreate is a test-only deterministic hook invoked immediately
	// before no-replace .noindex creation (H12). Nil in production.
	BeforeNoIndexCreate func(path string)
	// AfterNoIndexLink is a test-only deterministic hook invoked immediately
	// after Linkat publishes .noindex and before the temporary link is unlinked (M9).
	// Nil in production.
	AfterNoIndexLink func(path string)
	// UnlinkNoIndexTemp is a test-only hook replacing the unlink of the temporary
	// staging link after Linkat so tests can inject cleanup failures (M9). Nil in
	// production.
	UnlinkNoIndexTemp func(parentFD int, tempName string) error
	// SyncNoIndexDir is a test-only hook replacing parentDir.Sync() during
	// .noindex creation so tests can verify sync ordering and inject fsync
	// failures (M9). Nil in production.
	SyncNoIndexDir func(dir *os.File) error
	// BeforeNoIndexUnlink is a test-only deterministic hook invoked between
	// marker validation and deletion during Revert (H18). Nil in production.
	BeforeNoIndexUnlink func(path string)
	// AfterAddVolume is a test-only deterministic hook invoked immediately after
	// diskutil apfs addVolume succeeds and before validation/provenance writes (H13).
	AfterAddVolume func()
	// AfterWriteCreatedVolume is a test-only deterministic hook invoked
	// immediately after writing created-volume provenance and before clearing
	// the create-volume intent file (B7). Nil in production.
	AfterWriteCreatedVolume func()
}

// Unit implements contract.Unit for macOS development-volume indexing.
type Unit struct {
	opts     Options
	provider *darwin.IndexingStateProvider

	mu                sync.RWMutex
	plans             map[contract.PlanID]resolvedPlan
	activePlanID      contract.PlanID
	createdByPlan     map[contract.PlanID]darwin.VolumeIdentity
	lastReport        PlanReport
	revertActive      bool
	revertResuming    bool
	revertCompleted   []string
	revertHadStagedMS bool
	revertStagedFirst []byte
	revertStagedMS    []byte
}

var _ contract.Unit = (*Unit)(nil)

type planBinding struct {
	Mode               PlanMode `json:"mode"`
	TargetVolume       string   `json:"target_volume,omitempty"`
	TargetVolumeUUID   string   `json:"target_volume_uuid,omitempty"`
	SystemContainer    string   `json:"system_container,omitempty"`
	CreateVolumeName   string   `json:"create_volume_name,omitempty"`
	KeepSpotlight      bool     `json:"keep_spotlight,omitempty"`
	TimeMachineHasDest bool     `json:"time_machine_has_dest,omitempty"`
	KitNoIndexPaths    []string `json:"kit_noindex_paths,omitempty"`
	WorkspaceDir       string   `json:"workspace_dir,omitempty"`
	DevFolders         []string `json:"dev_folders,omitempty"`
}

type resolvedPlan struct {
	id                         contract.PlanID
	mode                       PlanMode
	targetVolume               string
	targetVolumeUUID           string
	systemContainer            string
	createVolumeName           string
	keepSpotlight              bool
	timeMachineHasDest         bool
	kitNoIndexPaths            []string
	workspaceDir               string
	devFolders                 []string
	cloudSyncRoots             []darwin.CloudSyncRoot
	blockedBy                  []string
	handover                   *contract.Handover
	hadSpotlightOn             bool
	createdVolumeAlreadyExists bool
	changes                    []contract.Change
	outcome                    *contract.Outcome
	planned                    bool
}

func (rp resolvedPlan) binding() planBinding {
	return planBinding{
		Mode:               rp.mode,
		TargetVolume:       rp.targetVolume,
		TargetVolumeUUID:   strings.ToUpper(rp.targetVolumeUUID),
		SystemContainer:    rp.systemContainer,
		CreateVolumeName:   rp.createVolumeName,
		KeepSpotlight:      rp.keepSpotlight,
		TimeMachineHasDest: rp.timeMachineHasDest,
		KitNoIndexPaths:    slices.Clone(rp.kitNoIndexPaths),
		WorkspaceDir:       rp.workspaceDir,
		DevFolders:         slices.Clone(rp.devFolders),
	}
}

func computePlanID(rp resolvedPlan) contract.PlanID {
	raw, err := json.Marshal(rp.binding())
	if err != nil {
		return contract.PlanID("indexing-" + string(rp.mode))
	}
	sum := sha256.Sum256(raw)
	return contract.PlanID("indexing-" + string(rp.mode) + "-" + hex.EncodeToString(sum[:8]))
}

func (rp resolvedPlan) managedKeys() []contract.StateKey {
	if rp.mode != ModeDedicatedVolume && rp.mode != ModeCreateVolume {
		return nil
	}
	if rp.keepSpotlight {
		return []contract.StateKey{darwin.IndexingKeyFSEventsNoLog}
	}
	keys := []contract.StateKey{
		darwin.IndexingKeyFSEventsNoLog,
		darwin.IndexingKeySpotlight,
	}
	if rp.timeMachineHasDest {
		keys = append(keys, darwin.IndexingKeyTimeMachineExclusion)
	}
	slices.Sort(keys)
	return keys
}

// New constructs a new indexing Unit wired to opts.
func New(opts Options) *Unit {
	if opts.Root != "" {
		if resolved, err := filepath.EvalSymlinks(opts.Root); err == nil {
			opts.Root = resolved
		}
	}
	if opts.Machine == "" {
		opts.Machine = defaultMachineLabel
	}
	if opts.Account == "" {
		opts.Account = defaultUserAccount
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	stateDir := opts.StateDir
	if stateDir == "" {
		stateDir = defaultStateDir
	}
	stateDir = filepath.Clean(stateDir)
	prov := &darwin.IndexingStateProvider{
		Volume:       opts.InitialVolume,
		Container:    opts.InitialContainer,
		VolumeUUID:   opts.InitialVolumeUUID,
		Root:         opts.Root,
		StateDir:     stateDir,
		Runner:       opts.Runner,
		DiskutilBin:  opts.DiskutilBin,
		MdutilBin:    opts.MdutilBin,
		TmutilBin:    opts.TmutilBin,
		LaunchctlBin: opts.LaunchctlBin,
	}
	return &Unit{
		opts:          opts,
		provider:      prov,
		plans:         make(map[contract.PlanID]resolvedPlan),
		createdByPlan: make(map[contract.PlanID]darwin.VolumeIdentity),
	}
}

// BindVolumeIdentity binds the unit's IndexingStateProvider to a persisted APFS
// volume identity.
func (u *Unit) BindVolumeIdentity(id darwin.VolumeIdentity) {
	u.provider.Bind(id.Volume, id.Container, id.VolumeUUID, false, nil)
}

// ID returns contract.UnitIndexing.
func (*Unit) ID() contract.UnitID { return contract.UnitIndexing }

// Provider returns the unit's IndexingStateProvider for registration in
// engine.Options.Providers under contract.ProviderIndexing.
func (u *Unit) Provider() *darwin.IndexingStateProvider { return u.provider }

// LastReport returns a copy of the PlanReport produced by the most recent Plan call.
func (u *Unit) LastReport() PlanReport {
	u.mu.RLock()
	defer u.mu.RUnlock()
	r := u.lastReport
	r.Candidates = slices.Clone(r.Candidates)
	r.CloudSyncRoots = slices.Clone(r.CloudSyncRoots)
	r.KitNoIndexPaths = slices.Clone(r.KitNoIndexPaths)
	r.Sources = slices.Clone(r.Sources)
	return r
}

// Describe declares the exact paths, state keys and irreversible operations
// for the unit's active planned mode.
func (u *Unit) Describe(ctx context.Context) (contract.Description, error) {
	if err := ctx.Err(); err != nil {
		return contract.Description{}, fmt.Errorf("describe indexing: %w", err)
	}
	u.mu.RLock()
	rp, hasActive := u.plans[u.activePlanID]
	revertActive := u.revertActive
	u.mu.RUnlock()

	desc := contract.Description{
		Unit:      contract.UnitIndexing,
		Scope:     contract.ScopeRoot,
		DependsOn: []contract.UnitID{contract.UnitBaseline},
		Capabilities: []contract.Capability{
			"macos.apfs",
			"macos.spotlight",
			"macos.fsevents",
			"macos.timemachine",
			"macos.fileprovider",
		},
		Irreversible: []string{
			"Spotlight index directory removal (.Spotlight-V100 via mdutil -X) cannot be undone; macOS rebuilds it when re-enabled",
		},
	}

	if revertActive {
		desc.OwnedPaths = []string{u.FirstReceiptPath(), u.ManagedStatePath()}
		desc.OwnedStateKeys = darwin.AllIndexingStateKeys()
		desc.Irreversible = nil
		return desc, nil
	}

	if !hasActive {
		desc.OwnedPaths = []string{u.FirstReceiptPath(), u.ManagedStatePath()}
		desc.OwnedStateKeys = darwin.AllIndexingStateKeys()
		return desc, nil
	}

	switch rp.mode {
	case ModeDedicatedVolume, ModeCreateVolume:
		desc.OwnedPaths = []string{u.FirstReceiptPath(), u.ManagedStatePath()}
		if rp.keepSpotlight {
			desc.OwnedStateKeys = []contract.StateKey{darwin.IndexingKeyFSEventsNoLog}
			desc.Irreversible = nil
		} else {
			desc.OwnedStateKeys = []contract.StateKey{
				darwin.IndexingKeySpotlight,
				darwin.IndexingKeyFSEventsNoLog,
				darwin.IndexingKeyTimeMachineExclusion,
			}
		}
		if rp.mode == ModeCreateVolume {
			desc.Irreversible = append(desc.Irreversible,
				"Creating the dedicated APFS development volume is not deleted on revert; remove it explicitly through Disk Utility or diskutil if unwanted")
		}
	case ModeNoVolumeHandover:
		// Do NOT declare `.noindex` marker paths as unconditional OwnedPaths:
		// markers are created with no-replace and tracked via KindCreated so
		// rollback never deletes a concurrent creator's file or overwrites a
		// pre-existing file (B6).
		desc.OwnedPaths = []string{u.FirstReceiptPath(), u.ManagedStatePath()}
		desc.Irreversible = nil
	case ModeSkippedPlatform, ModeOptedOut, ModeNeedsConfirmation, ModeRefusedFileProvider:
		desc.Irreversible = nil
	default:
		desc.OwnedPaths = []string{u.FirstReceiptPath(), u.ManagedStatePath()}
		desc.OwnedStateKeys = darwin.AllIndexingStateKeys()
	}
	return desc, nil
}

// Plan resolves best-practice defaults from registry/presets.toml, inspects
// APFS development volumes and File Provider domains, and returns the exact
// contract.Plan without mutating the machine.
func (u *Unit) Plan(ctx context.Context, in contract.Inputs) (contract.Plan, error) {
	plan, rp, rep, err := u.buildPlan(ctx, in, true)
	if err != nil {
		return contract.Plan{}, err
	}
	u.storePlan(rp, rep, true)
	return plan, nil
}

func (u *Unit) buildPlan(ctx context.Context, in contract.Inputs, recordReportOnErr bool) (contract.Plan, resolvedPlan, PlanReport, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("plan indexing: %w", err)
	}
	presets, err := registry.LoadEmbeddedPresets()
	if err != nil {
		return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("load presets for indexing: %w", err)
	}
	sources, err := registry.LoadEmbeddedSources()
	if err != nil {
		return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("load sources for indexing: %w", err)
	}
	cfg, err := u.parseInputs(in.Config, presets)
	if err != nil {
		return contract.Plan{}, resolvedPlan{}, PlanReport{}, err
	}
	defaultOn, err := presets.IncludesUnit(cfg.purpose, cfg.tier, contract.UnitIndexing)
	if err != nil {
		return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("check preset membership: %w", err)
	}

	report := PlanReport{
		Purpose:               cfg.purpose,
		Tier:                  cfg.tier,
		DefaultEnabled:        defaultOn,
		DefaultReason:         defaultPresetReason,
		DefaultSource:         defaultPresetSource,
		Sources:               registry.SourcesForUnit(sources, contract.UnitIndexing),
		KeepSpotlight:         cfg.keepSpotlight,
		LiveQualificationNote: liveMacOSGapNote,
	}

	plan := contract.Plan{
		Unit:        contract.UnitIndexing,
		Changes:     []contract.Change{},
		NonDefaults: cfg.nonDefaults,
		BlockedBy:   []string{},
		CannotUndo:  []string{},
	}

	if in.Platform.OS != "" && !isMacOS(in.Platform.OS) {
		out := contract.OutcomeSkipped
		plan.Outcome = &out
		report.Mode = ModeSkippedPlatform
		rp := resolvedPlan{mode: ModeSkippedPlatform, outcome: &out, planned: true}
		plan.ID = computePlanID(rp)
		rp.id = plan.ID
		return plan, rp, report, nil
	}

	if cfg.mode == ModeVolumesOn {
		out := contract.OutcomeSkipped
		plan.Outcome = &out
		report.Mode = ModeOptedOut
		rp := resolvedPlan{mode: ModeOptedOut, outcome: &out, planned: true}
		plan.ID = computePlanID(rp)
		rp.id = plan.ID
		return plan, rp, report, nil
	}

	// Resolve any existing first-apply receipt and durable creation provenance
	// BEFORE choosing a mode or attempting creation (H6).
	existing, hasExisting, err := u.readFirstReceipt()
	if err != nil {
		return contract.Plan{}, resolvedPlan{}, PlanReport{}, err
	}
	createdProv, hasCreatedProv, err := u.readCreatedVolume()
	if err != nil {
		return contract.Plan{}, resolvedPlan{}, PlanReport{}, err
	}

	disc, err := darwin.DetectDevVolumes(ctx, u.apfsOptions())
	if err != nil {
		return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("detect macOS APFS volumes: %w", err)
	}
	report.SystemContainer = disc.SystemContainer
	report.Candidates = disc.Candidates

	if hasExisting {
		return u.planWithExistingReceipt(ctx, existing, disc, cfg, plan, report, recordReportOnErr)
	}

	if cfg.volumePath != "" {
		// Explicit volume path requires either durable creation provenance for
		// that exact VolumeUUID or live development adoption evidence (H1).
		vol, err := u.validateExplicitVolumeTarget(ctx, cfg.volumePath, disc, createdProv, hasCreatedProv)
		if err != nil {
			return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("validate target volume %q: %w", cfg.volumePath, err)
		}
		if !cfg.volumeConfirmed && !matchesCreatedProvenance(vol, createdProv, hasCreatedProv) {
			p, rp, rep := u.planNeedsConfirmation(vol.MountPoint, []darwin.APFSVolume{vol}, plan, report)
			return p, rp, rep, nil
		}
		return u.planDedicatedVolume(ctx, vol, cfg, nil, plan, report, recordReportOnErr)
	}

	if len(disc.Candidates) > 0 {
		if !cfg.volumeConfirmed || len(disc.Candidates) > 1 {
			target := ""
			if len(disc.Candidates) == 1 {
				target = disc.Candidates[0].MountPoint
			}
			p, rp, rep := u.planNeedsConfirmation(target, disc.Candidates, plan, report)
			return p, rp, rep, nil
		}
		return u.planDedicatedVolume(ctx, disc.Candidates[0], cfg, nil, plan, report, recordReportOnErr)
	}

	if cfg.createVolume {
		mountPoint := "/Volumes/" + cfg.createVolumeName
		// Always check existing created-volume provenance BEFORE any creation
		// intent so a vanished/replaced volume never overwrites known UUID
		// provenance (B7).
		if hasCreatedProv && createdProv.VolumeIdentity.Volume == mountPoint {
			vol, verErr := darwin.VerifyVolumeIdentity(ctx,
				createdProv.VolumeIdentity.Volume,
				createdProv.VolumeIdentity.Container,
				createdProv.VolumeIdentity.VolumeUUID,
				u.apfsOptions())
			if verErr != nil {
				conflictErr := fmt.Errorf(
					"%w: previously created volume %s (%s) is no longer verified at %s (%w); inspect `diskutil apfs list` before proceeding",
					ErrCreateRecoveryAmbiguous, createdProv.VolumeIdentity.Volume, createdProv.VolumeIdentity.VolumeUUID, mountPoint, verErr,
				)
				p, rp, rep := u.planCreateRecoveryHandover(&CreateVolumeIntent{
					Container:        createdProv.VolumeIdentity.Container,
					VolumeName:       cfg.createVolumeName,
					TargetMountPoint: mountPoint,
				}, conflictErr, plan, report)
				return p, rp, rep, nil
			}
			return u.planDedicatedVolume(ctx, vol, cfg, nil, plan, report, recordReportOnErr)
		}
		// Check any interrupted APFS volume creation intent BEFORE deciding
		// whether to create fresh or emit a confirmation hand-over (H13, B7).
		// Without persisted UUID provenance, an observed volume cannot be
		// proven to be this creation and must be handed over for confirmation.
		if intent, hasIntent, intentErr := u.readCreateIntent(); intentErr != nil {
			return contract.Plan{}, resolvedPlan{}, PlanReport{}, intentErr
		} else if hasIntent && intent.TargetMountPoint == mountPoint {
			if recErr := u.checkCreateIntentClean(ctx, intent); recErr != nil {
				if errors.Is(recErr, ErrCreateRecoveryAmbiguous) {
					p, rp, rep := u.planCreateRecoveryHandover(intent, recErr, plan, report)
					return p, rp, rep, nil
				}
				return contract.Plan{}, resolvedPlan{}, PlanReport{}, recErr
			}
		}
		return u.planCreateVolume(ctx, disc.SystemContainer, cfg, plan, report)
	}

	p, rp, rep := u.planNoVolumeHandover(cfg, plan, report)
	return p, rp, rep, nil
}

func (u *Unit) planWithExistingReceipt(
	ctx context.Context,
	existing *FirstApplyReceipt,
	disc darwin.DevVolumeDiscovery,
	cfg parsedConfig,
	plan contract.Plan,
	report PlanReport,
	recordReportOnErr bool,
) (contract.Plan, resolvedPlan, PlanReport, error) {
	switch existing.Mode {
	case ModeDedicatedVolume, ModeCreateVolume:
		if cfg.volumePath != "" && cfg.volumePath != existing.VolumeIdentity.Volume {
			return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf(
				"%w: existing first-apply receipt targets %s (%s), refusing target %s",
				ErrReceiptIncompatible, existing.VolumeIdentity.Volume, existing.VolumeIdentity.VolumeUUID, cfg.volumePath)
		}
		if cfg.createVolume && "/Volumes/"+cfg.createVolumeName != existing.VolumeIdentity.Volume {
			return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf(
				"%w: existing first-apply receipt targets %s (%s), refusing creating %s",
				ErrReceiptIncompatible, existing.VolumeIdentity.Volume, existing.VolumeIdentity.VolumeUUID, "/Volumes/"+cfg.createVolumeName)
		}
		if !cfg.createVolume && cfg.volumePath == "" && len(disc.Candidates) == 0 && len(cfg.kitCacheDirs) > 0 {
			return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf(
				"%w: existing first-apply receipt is for dedicated volume %s; revert before switching to no-volume fallback",
				ErrReceiptIncompatible, existing.VolumeIdentity.Volume)
		}
		vol, err := darwin.VerifyVolumeIdentity(ctx,
			existing.VolumeIdentity.Volume,
			existing.VolumeIdentity.Container,
			existing.VolumeIdentity.VolumeUUID,
			u.apfsOptions())
		if err != nil {
			return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("verify existing receipt volume %s: %w", existing.VolumeIdentity.Volume, err)
		}
		return u.planDedicatedVolume(ctx, vol, cfg, existing, plan, report, recordReportOnErr)

	case ModeNoVolumeHandover:
		if cfg.createVolume || cfg.volumePath != "" {
			return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf(
				"%w: existing first-apply receipt is in %s mode; revert before switching to a dedicated APFS volume",
				ErrReceiptIncompatible, existing.Mode)
		}
		p, rp, rep := u.planNoVolumeHandover(cfg, plan, report)
		return p, rp, rep, nil

	default:
		return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("%w: unsupported existing receipt mode %q", ErrCorruptReceipt, existing.Mode)
	}
}

func (u *Unit) validateExplicitVolumeTarget(
	ctx context.Context,
	mountPoint string,
	disc darwin.DevVolumeDiscovery,
	createdProv *CreatedVolumeProvenance,
	hasCreatedProv bool,
) (darwin.APFSVolume, error) {
	if hasCreatedProv && createdProv.VolumeIdentity.Volume == mountPoint {
		vol, err := darwin.VerifyVolumeIdentity(ctx,
			createdProv.VolumeIdentity.Volume,
			createdProv.VolumeIdentity.Container,
			createdProv.VolumeIdentity.VolumeUUID,
			u.apfsOptions())
		if err == nil {
			return vol, nil
		}
	}
	vol, err := darwin.ValidateAdoptionTarget(mountPoint, disc, u.opts.Root)
	if err != nil {
		return darwin.APFSVolume{}, fmt.Errorf("validate adoption target %q: %w", mountPoint, err)
	}
	return vol, nil
}

func matchesCreatedProvenance(vol darwin.APFSVolume, prov *CreatedVolumeProvenance, has bool) bool {
	return has && prov != nil &&
		prov.VolumeIdentity.Volume == vol.MountPoint &&
		prov.VolumeIdentity.Container == vol.Container &&
		strings.EqualFold(prov.VolumeIdentity.VolumeUUID, vol.UUID)
}

func (u *Unit) planNeedsConfirmation(
	target string,
	candidates []darwin.APFSVolume,
	plan contract.Plan,
	report PlanReport,
) (contract.Plan, resolvedPlan, PlanReport) {
	report.Mode = ModeNeedsConfirmation
	report.TargetVolume = target
	report.Candidates = candidates

	var names []string
	for _, c := range candidates {
		names = append(names, fmt.Sprintf("%s (markers: %s)", c.MountPoint, strings.Join(c.DevMarkers, ", ")))
	}
	msg := fmt.Sprintf("confirm adopting dedicated APFS development volume (%s) with %s=true, or set %s=on to opt out",
		strings.Join(names, "; "), KeyVolumeConfirmed, KeyMacOSDevelopmentVolumes)
	if len(candidates) > 1 {
		msg = fmt.Sprintf("multiple APFS development volumes detected (%s); select one with %s and confirm with %s=true",
			strings.Join(names, "; "), KeyVolumePath, KeyVolumeConfirmed)
	}
	plan.BlockedBy = append(plan.BlockedBy, msg)
	rp := resolvedPlan{
		mode:         ModeNeedsConfirmation,
		targetVolume: target,
		blockedBy:    slices.Clone(plan.BlockedBy),
		planned:      true,
	}
	plan.ID = computePlanID(rp)
	rp.id = plan.ID
	rp.changes = slices.Clone(plan.Changes)
	return plan, rp, report
}

func (u *Unit) scopedProviderFor(vol, container, uuid string, keys []contract.StateKey) *darwin.IndexingStateProvider {
	return &darwin.IndexingStateProvider{
		Volume:       vol,
		Container:    container,
		VolumeUUID:   uuid,
		Root:         u.opts.Root,
		StateDir:     u.stateDir(),
		ManagedKeys:  slices.Clone(keys),
		Runner:       u.runner(),
		DiskutilBin:  u.opts.DiskutilBin,
		MdutilBin:    u.opts.MdutilBin,
		TmutilBin:    u.opts.TmutilBin,
		LaunchctlBin: u.opts.LaunchctlBin,
	}
}

func (u *Unit) planDedicatedVolume(
	ctx context.Context,
	vol darwin.APFSVolume,
	cfg parsedConfig,
	existing *FirstApplyReceipt,
	plan contract.Plan,
	report PlanReport,
	recordReportOnErr bool,
) (contract.Plan, resolvedPlan, PlanReport, error) {
	report.TargetVolume = vol.MountPoint
	report.TargetVolumeUUID = vol.UUID

	fpOpts := u.fileProviderOptions()
	fpOpts.VolumeUUID = vol.UUID
	fp, err := darwin.CheckFileProvider(ctx, vol.MountPoint, fpOpts)
	if err != nil {
		// Retain any cloud sync roots discovered before the scan became incomplete (H2).
		report.CloudSyncRoots = slices.Clone(fp.CloudSyncRoots)
		if recordReportOnErr {
			u.mu.Lock()
			u.lastReport = report
			u.mu.Unlock()
		}
		if fp.HasFileProvider() {
			return contract.Plan{}, resolvedPlan{}, report, fmt.Errorf("check file provider on %s (discovered roots: %s): %w",
				vol.MountPoint, formatCloudSyncRoots(fp.CloudSyncRoots), err)
		}
		return contract.Plan{}, resolvedPlan{}, report, fmt.Errorf("check file provider on %s: %w", vol.MountPoint, err)
	}
	if fp.HasFileProvider() {
		report.Mode = ModeRefusedFileProvider
		report.CloudSyncRoots = fp.CloudSyncRoots
		for _, r := range fp.CloudSyncRoots {
			plan.BlockedBy = append(plan.BlockedBy, fmt.Sprintf("File Provider cloud sync root on %s: %s", vol.MountPoint, r.String()))
		}
		rp := resolvedPlan{
			mode:             ModeRefusedFileProvider,
			targetVolume:     vol.MountPoint,
			targetVolumeUUID: vol.UUID,
			systemContainer:  vol.Container,
			cloudSyncRoots:   slices.Clone(fp.CloudSyncRoots),
			blockedBy:        slices.Clone(plan.BlockedBy),
			planned:          true,
		}
		plan.ID = computePlanID(rp)
		rp.id = plan.ID
		rp.changes = slices.Clone(plan.Changes)
		return plan, rp, report, nil
	}

	tmHasDest, err := darwin.HasTimeMachineDestination(ctx, u.runner(), u.opts.TmutilBin)
	if err != nil {
		return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("check time machine destinations: %w", err)
	}

	// Refuse uncaptured Time Machine exclusion if a destination appeared after
	// a full first apply whose baseline did not capture Time Machine (H3).
	if existing != nil && existing.StateSnapshot != nil && !cfg.keepSpotlight && tmHasDest {
		if err := u.checkTimeMachineBaselineCompatibility(ctx, existing, vol, tmHasDest); err != nil {
			return contract.Plan{}, resolvedPlan{}, PlanReport{}, err
		}
	}

	// Use a local read-only provider instance during planning so concurrent Plan
	// calls never race on u.provider fields (B1).
	readProv := u.scopedProviderFor(vol.MountPoint, vol.Container, vol.UUID, nil)
	report.TimeMachineHasDest = tmHasDest
	report.Mode = ModeDedicatedVolume

	hadSpotlightOn := false
	if !cfg.keepSpotlight {
		spotState, err := readProv.Read(ctx, darwin.IndexingKeySpotlight)
		if err != nil {
			return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("read Spotlight state on %s: %w", vol.MountPoint, err)
		}
		hadSpotlightOn = spotState.Value == darwin.SpotlightOn
		spotAction := contract.ActionSet
		if !hadSpotlightOn {
			spotAction = contract.ActionNone
		}
		plan.Changes = append(plan.Changes, contract.Change{
			Target: string(contract.ProviderIndexing) + ":" + string(darwin.IndexingKeySpotlight),
			Action: spotAction,
			Before: strDigest(spotState.Value),
			After:  strDigest(darwin.SpotlightOff),
			Risk:   contract.RiskMedium,
		})

		storeExists, err := darwin.CheckSpotlightStore(vol.MountPoint, u.opts.Root)
		if err != nil {
			return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("check Spotlight store on %s: %w", vol.MountPoint, err)
		}
		eraseAction := contract.ActionNone
		if hadSpotlightOn || storeExists {
			eraseAction = contract.ActionRemove
		}
		plan.Changes = append(plan.Changes, contract.Change{
			Target: filepath.Join(vol.MountPoint, ".Spotlight-V100"),
			Action: eraseAction,
			Risk:   contract.RiskMedium,
		})
		plan.CannotUndo = append(plan.CannotUndo,
			fmt.Sprintf("Spotlight index directory on %s (.Spotlight-V100) is removed by mdutil -X and cannot be undone (macOS rebuilds it when Spotlight is re-enabled)", vol.MountPoint))
	}

	fsState, err := readProv.Read(ctx, darwin.IndexingKeyFSEventsNoLog)
	if err != nil {
		return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("read FSEvents no_log state on %s: %w", vol.MountPoint, err)
	}
	fsAction := contract.ActionSet
	if fsState.Value == darwin.FSEventsNoLogPresent {
		fsAction = contract.ActionNone
	}
	plan.Changes = append(plan.Changes, contract.Change{
		Target: string(contract.ProviderIndexing) + ":" + string(darwin.IndexingKeyFSEventsNoLog),
		Action: fsAction,
		Before: strDigest(fsState.Value),
		After:  strDigest(darwin.FSEventsNoLogPresent),
		Risk:   contract.RiskLow,
	})

	if !cfg.keepSpotlight && tmHasDest {
		tmState, err := readProv.Read(ctx, darwin.IndexingKeyTimeMachineExclusion)
		if err != nil {
			return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("read Time Machine exclusion on %s: %w", vol.MountPoint, err)
		}
		tmAction := contract.ActionSet
		if tmState.Value == darwin.TimeMachineExcluded {
			tmAction = contract.ActionNone
		}
		plan.Changes = append(plan.Changes, contract.Change{
			Target: string(contract.ProviderIndexing) + ":" + string(darwin.IndexingKeyTimeMachineExclusion),
			Action: tmAction,
			Before: strDigest(tmState.Value),
			After:  strDigest(darwin.TimeMachineExcluded),
			Risk:   contract.RiskLow,
		})
	}

	rp := resolvedPlan{
		mode:               ModeDedicatedVolume,
		targetVolume:       vol.MountPoint,
		targetVolumeUUID:   vol.UUID,
		systemContainer:    vol.Container,
		keepSpotlight:      cfg.keepSpotlight,
		timeMachineHasDest: tmHasDest,
		hadSpotlightOn:     hadSpotlightOn,
		planned:            true,
	}
	plan.ID = computePlanID(rp)
	rp.id = plan.ID
	rp.changes = slices.Clone(plan.Changes)
	return plan, rp, report, nil
}

func (u *Unit) checkTimeMachineBaselineCompatibility(ctx context.Context, existing *FirstApplyReceipt, vol darwin.APFSVolume, tmHasDest bool) error {
	if existing == nil || existing.StateSnapshot == nil || !tmHasDest {
		return nil
	}
	meta, err := darwin.InspectSnapshot(*existing.StateSnapshot)
	if err != nil {
		return fmt.Errorf("inspect first-apply snapshot: %w", err)
	}
	// If the first apply was keep-only (never captured Time Machine or Spotlight),
	// a later full apply captures Time Machine's pre-first-touch baseline in
	// ManagedState.AddedBaseline. If the first apply WAS a full apply (included
	// Spotlight) with no TM destination at baseline, SameTarget fails closed (H3).
	if !slices.Contains(meta.ManagedKeys, darwin.IndexingKeySpotlight) {
		return nil
	}
	curProv := u.scopedProviderFor(vol.MountPoint, vol.Container, vol.UUID, darwin.AllIndexingStateKeys())
	curSnap, err := curProv.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("snapshot current state for Time Machine baseline check: %w", err)
	}
	same, err := curProv.SameTarget(*existing.StateSnapshot, curSnap)
	if err != nil {
		return fmt.Errorf("compare Time Machine baseline compatibility: %w", err)
	}
	if !same {
		return fmt.Errorf("%w: a Time Machine destination appeared after the first apply on %s so pre-apply Time Machine exclusion was not captured; revert and re-apply to manage Time Machine exclusion",
			ErrReceiptIncompatible, vol.MountPoint)
	}
	return nil
}

func (u *Unit) planCreateVolume(
	ctx context.Context,
	container string,
	cfg parsedConfig,
	plan contract.Plan,
	report PlanReport,
) (contract.Plan, resolvedPlan, PlanReport, error) {
	if err := darwin.ValidateNewVolumeName(cfg.createVolumeName); err != nil {
		return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("validate new APFS volume name: %w", err)
	}
	mountPoint := "/Volumes/" + cfg.createVolumeName
	if _, err := darwin.ListSystemContainerVolumeUUIDs(ctx, container, mountPoint, u.apfsOptions()); err != nil {
		return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("check mount target %s before volume creation: %w", mountPoint, err)
	}
	tmHasDest, err := darwin.HasTimeMachineDestination(ctx, u.runner(), u.opts.TmutilBin)
	if err != nil {
		return contract.Plan{}, resolvedPlan{}, PlanReport{}, fmt.Errorf("check time machine destinations: %w", err)
	}

	report.Mode = ModeCreateVolume
	report.TargetVolume = mountPoint
	report.CreateVolumeName = cfg.createVolumeName
	report.TimeMachineHasDest = tmHasDest

	plan.Changes = append(plan.Changes, contract.Change{
		Target: mountPoint,
		Action: contract.ActionCreate,
		Risk:   contract.RiskMedium,
	})
	plan.CannotUndo = append(plan.CannotUndo,
		fmt.Sprintf("APFS volume %s in container %s is not deleted on revert; remove it explicitly through Disk Utility or diskutil if unwanted", mountPoint, container))

	if !cfg.keepSpotlight {
		plan.Changes = append(plan.Changes,
			contract.Change{
				Target: string(contract.ProviderIndexing) + ":" + string(darwin.IndexingKeySpotlight),
				Action: contract.ActionSet,
				Before: strDigest(darwin.SpotlightOn),
				After:  strDigest(darwin.SpotlightOff),
				Risk:   contract.RiskMedium,
			},
			contract.Change{
				Target: filepath.Join(mountPoint, ".Spotlight-V100"),
				Action: contract.ActionRemove,
				Risk:   contract.RiskMedium,
			},
		)
		plan.CannotUndo = append(plan.CannotUndo,
			fmt.Sprintf("Spotlight index directory on %s (.Spotlight-V100) is removed by mdutil -X and cannot be undone (macOS rebuilds it when Spotlight is re-enabled)", mountPoint))
	}

	plan.Changes = append(plan.Changes, contract.Change{
		Target: string(contract.ProviderIndexing) + ":" + string(darwin.IndexingKeyFSEventsNoLog),
		Action: contract.ActionSet,
		Before: strDigest(darwin.FSEventsNoLogAbsent),
		After:  strDigest(darwin.FSEventsNoLogPresent),
		Risk:   contract.RiskLow,
	})

	if !cfg.keepSpotlight && tmHasDest {
		plan.Changes = append(plan.Changes, contract.Change{
			Target: string(contract.ProviderIndexing) + ":" + string(darwin.IndexingKeyTimeMachineExclusion),
			Action: contract.ActionSet,
			Before: strDigest(darwin.TimeMachineIncluded),
			After:  strDigest(darwin.TimeMachineExcluded),
			Risk:   contract.RiskLow,
		})
	}

	rp := resolvedPlan{
		mode:               ModeCreateVolume,
		targetVolume:       mountPoint,
		systemContainer:    container,
		createVolumeName:   cfg.createVolumeName,
		keepSpotlight:      cfg.keepSpotlight,
		timeMachineHasDest: tmHasDest,
		hadSpotlightOn:     true,
		planned:            true,
	}
	plan.ID = computePlanID(rp)
	rp.id = plan.ID
	rp.changes = slices.Clone(plan.Changes)
	return plan, rp, report, nil
}

func (u *Unit) resolveDefaultWorkspaceDir() string {
	if u.opts.DefaultWorkspaceDir != "" {
		if clean, err := validateCleanAbsDir(KeyWorkspaceDir, u.opts.DefaultWorkspaceDir); err == nil {
			return clean
		}
	}
	if u.opts.HomeDir != "" {
		if cleanHome, err := validateCleanAbsDir(KeyWorkspaceDir, u.opts.HomeDir); err == nil {
			return filepath.Join(cleanHome, "workspace")
		}
	}
	if u.opts.Root == "" && os.Geteuid() != 0 {
		if home, err := os.UserHomeDir(); err == nil {
			if cleanHome, err := validateCleanAbsDir(KeyWorkspaceDir, home); err == nil {
				return filepath.Join(cleanHome, "workspace")
			}
		}
	}
	return ""
}

func (u *Unit) planNoVolumeHandover(
	cfg parsedConfig,
	plan contract.Plan,
	report PlanReport,
) (contract.Plan, resolvedPlan, PlanReport) {
	report.Mode = ModeNoVolumeHandover
	report.FSEventsLimitNote = fseventsPerFolderNote

	noIndexPaths := make([]string, 0, len(cfg.kitCacheDirs))
	for _, dir := range cfg.kitCacheDirs {
		p := filepath.Join(dir, noIndexFileName)
		noIndexPaths = append(noIndexPaths, p)
		action := contract.ActionCreate
		if u.hostFileExists(p) {
			action = contract.ActionNone
		}
		plan.Changes = append(plan.Changes, contract.Change{
			Target: p,
			Action: action,
			After:  strDigest(""),
			Risk:   contract.RiskLow,
		})
	}
	report.KitNoIndexPaths = noIndexPaths

	folders := slices.Clone(cfg.devFolders)
	probeTarget := cfg.workspaceDir
	if probeTarget == "" && len(folders) > 0 {
		probeTarget = folders[0]
	}
	if probeTarget == "" {
		probeTarget = u.resolveDefaultWorkspaceDir()
	}
	if len(folders) == 0 && probeTarget != "" {
		folders = []string{probeTarget}
	}

	undoNote := "Remove the listed folders from System Settings -> Siri & Spotlight -> Spotlight Privacy."
	var ho *contract.Handover
	if probeTarget != "" {
		ho = &contract.Handover{
			SchemaVersion: 1,
			Machine:       u.opts.Machine,
			Account:       u.opts.Account,
			Step: fmt.Sprintf(
				"Add development folders (%s) to System Settings -> Siri & Spotlight -> Spotlight Privacy. %s",
				strings.Join(folders, ", "), fseventsPerFolderNote,
			),
			Command: contract.HandoverCommand{
				Argv:    []string{cmdOpen, spotlightSettingsURL},
				Display: fmt.Sprintf("Open System Settings -> Siri & Spotlight -> Spotlight Privacy and add: %s", strings.Join(folders, ", ")),
			},
			Why: "No dedicated APFS development volume was adopted or approved for creation; volume-level settings are never applied to the system volume.",
			Verify: contract.HandoverVerify{
				Argv: []string{"wskit", "indexing", "verify", "--workspace", probeTarget},
			},
			Undo: &undoNote,
			Probe: &contract.Probe{
				Argv: []string{"mdfind", "-onlyin", probeTarget, "<probe-token>"},
			},
			Status: contract.HandoverOpen,
		}
	} else {
		// No concrete workspace path was configured or resolvable; do NOT emit a
		// broken literal "$HOME/workspace" placeholder or bare `wskit indexing verify` (M4).
		ho = &contract.Handover{
			SchemaVersion: 1,
			Machine:       u.opts.Machine,
			Account:       u.opts.Account,
			Step: fmt.Sprintf(
				"Configure a concrete development workspace path with %s (or %s), add your development folders to System Settings -> Siri & Spotlight -> Spotlight Privacy, then verify with `wskit indexing verify --workspace <path>`. %s",
				KeyWorkspaceDir, KeyDevFolders, fseventsPerFolderNote,
			),
			Command: contract.HandoverCommand{
				Argv:    []string{cmdOpen, spotlightSettingsURL},
				Display: "Open System Settings -> Siri & Spotlight -> Spotlight Privacy, add your development folders, and verify with: wskit indexing verify --workspace <path>",
			},
			Why:    "No dedicated APFS development volume was adopted or approved for creation, and no concrete workspace directory was configured for automated Spotlight probing.",
			Verify: contract.HandoverVerify{},
			Undo:   &undoNote,
			Status: contract.HandoverOpen,
		}
	}
	report.Handover = ho
	out := contract.OutcomeDeferred
	plan.Outcome = &out

	rp := resolvedPlan{
		mode:            ModeNoVolumeHandover,
		kitNoIndexPaths: noIndexPaths,
		workspaceDir:    probeTarget,
		devFolders:      folders,
		handover:        ho,
		outcome:         &out,
		planned:         true,
	}
	plan.ID = computePlanID(rp)
	rp.id = plan.ID
	rp.changes = slices.Clone(plan.Changes)
	return plan, rp, report
}

func (u *Unit) resolvePlanForExecution(ctx context.Context, p contract.Plan, rebuildFromStaged bool) (resolvedPlan, error) {
	if p.Unit != contract.UnitIndexing {
		return resolvedPlan{}, fmt.Errorf("%w: plan is for %q, want %q", ErrInvalidConfig, p.Unit, contract.UnitIndexing)
	}
	if p.ID == "" {
		return resolvedPlan{}, fmt.Errorf("%w: plan is missing ID", ErrPlanMismatch)
	}
	if p.StagedInputs != nil && rebuildFromStaged {
		// When resuming an approved ModeCreateVolume plan after an interruption
		// right across addVolume (Boundary 1: CreateVolumeIntent) or after
		// writeCreatedVolume (Boundary 2: CreatedVolumeProvenance), reconcile
		// the already-created UUID and keep the approved create plan binding so
		// root Resume never fails its ID comparison and never creates a second
		// volume (H13).
		if strings.HasPrefix(string(p.ID), "indexing-"+string(ModeCreateVolume)+"-") {
			if rp, rep, ok, err := u.resolveCreateVolumeResume(ctx, p); err != nil {
				return resolvedPlan{}, err
			} else if ok {
				u.storePlan(rp, rep, false)
				return rp, nil
			}
		}
		rebuilt, rp, rep, err := u.buildPlan(ctx, *p.StagedInputs, false)
		if err != nil {
			return resolvedPlan{}, err
		}
		if rebuilt.ID != p.ID {
			return resolvedPlan{}, fmt.Errorf("%w: approved plan %s does not match reconstructed plan %s from staged inputs",
				ErrPlanMismatch, p.ID, rebuilt.ID)
		}
		if !planMatchesResolved(p, rp) {
			return resolvedPlan{}, fmt.Errorf("%w: approved plan %s changes/outcome do not match reconstructed plan", ErrPlanMismatch, p.ID)
		}
		u.storePlan(rp, rep, false)
		return rp, nil
	}

	u.mu.RLock()
	rp, ok := u.plans[p.ID]
	u.mu.RUnlock()
	if ok {
		if !planMatchesResolved(p, rp) {
			return resolvedPlan{}, fmt.Errorf("%w: plan %s was modified after preview", ErrPlanMismatch, p.ID)
		}
		return rp, nil
	}

	// Fresh process fallback when verified staged inputs are attached.
	if p.StagedInputs != nil {
		if strings.HasPrefix(string(p.ID), "indexing-"+string(ModeCreateVolume)+"-") {
			if rp, rep, ok, err := u.resolveCreateVolumeResume(ctx, p); err != nil {
				return resolvedPlan{}, err
			} else if ok {
				u.storePlan(rp, rep, false)
				return rp, nil
			}
		}
		rebuilt, rp, rep, err := u.buildPlan(ctx, *p.StagedInputs, false)
		if err != nil {
			return resolvedPlan{}, err
		}
		if rebuilt.ID != p.ID {
			return resolvedPlan{}, fmt.Errorf("%w: plan %s does not match reconstructed plan %s", ErrPlanMismatch, p.ID, rebuilt.ID)
		}
		u.storePlan(rp, rep, false)
		return rp, nil
	}
	return resolvedPlan{}, fmt.Errorf("%w: unknown or unverified plan ID %q (Plan must run before execution)", ErrPlanBlocked, p.ID)
}

func createIntentMatchesPlan(intent *CreateVolumeIntent, p contract.Plan, mountPoint, container string) error {
	if intent.TargetMountPoint != mountPoint {
		return fmt.Errorf("%w: create intent targets %s, approved plan targets %s", ErrCreateRecoveryAmbiguous, intent.TargetMountPoint, mountPoint)
	}
	if intent.PlanID != p.ID {
		return fmt.Errorf("%w: create intent belongs to plan %s, approved plan is %s", ErrCreateRecoveryAmbiguous, intent.PlanID, p.ID)
	}
	if p.Digest != "" && intent.PlanDigest != p.Digest {
		return fmt.Errorf("%w: create intent digest %s does not match approved plan digest %s", ErrCreateRecoveryAmbiguous, intent.PlanDigest, p.Digest)
	}
	if container != "" && intent.Container != container {
		return fmt.Errorf("%w: create intent container %s does not match %s", ErrCreateRecoveryAmbiguous, intent.Container, container)
	}
	return nil
}

func createdProvenanceMatchesPlan(prov *CreatedVolumeProvenance, p contract.Plan, mountPoint string) error {
	if prov.VolumeIdentity.Volume != mountPoint {
		return fmt.Errorf("%w: created volume provenance targets %s, approved plan targets %s", ErrCreateRecoveryAmbiguous, prov.VolumeIdentity.Volume, mountPoint)
	}
	if prov.PlanID != "" && prov.PlanID != p.ID {
		return fmt.Errorf("%w: created volume provenance belongs to plan %s, approved plan is %s", ErrCreateRecoveryAmbiguous, prov.PlanID, p.ID)
	}
	if prov.PlanDigest != "" && p.Digest != "" && prov.PlanDigest != p.Digest {
		return fmt.Errorf("%w: created volume provenance digest %s does not match approved plan digest %s", ErrCreateRecoveryAmbiguous, prov.PlanDigest, p.Digest)
	}
	return nil
}

func (u *Unit) resolveCreateVolumeResume(ctx context.Context, p contract.Plan) (resolvedPlan, PlanReport, bool, error) {
	if p.StagedInputs == nil {
		return resolvedPlan{}, PlanReport{}, false, nil
	}
	presets, err := registry.LoadEmbeddedPresets()
	if err != nil {
		return resolvedPlan{}, PlanReport{}, false, fmt.Errorf("load presets for indexing resume: %w", err)
	}
	cfg, err := u.parseInputs(p.StagedInputs.Config, presets)
	if err != nil || !cfg.createVolume || cfg.mode == ModeVolumesOn {
		return resolvedPlan{}, PlanReport{}, false, err
	}
	mountPoint := "/Volumes/" + cfg.createVolumeName

	// Read BOTH durable creation provenance and creation intent BEFORE any write (B7).
	prov, hasProv, err := u.readCreatedVolume()
	if err != nil {
		return resolvedPlan{}, PlanReport{}, false, err
	}
	intent, hasIntent, err := u.readCreateIntent()
	if err != nil {
		return resolvedPlan{}, PlanReport{}, false, err
	}

	var createdVol darwin.APFSVolume
	haveCreated := false

	// Boundary 2 FIRST: existing provenance is authoritative for the created UUID.
	// If volume A disappeared and volume B mounted at mountPoint, fail closed and
	// NEVER fall through to reconcileCreateIntent or overwrite A's provenance (B7).
	if hasProv && prov.VolumeIdentity.Volume == mountPoint {
		if err := createdProvenanceMatchesPlan(prov, p, mountPoint); err != nil {
			return resolvedPlan{}, PlanReport{}, false, err
		}
		if hasIntent {
			if err := createIntentMatchesPlan(intent, p, mountPoint, prov.VolumeIdentity.Container); err != nil {
				return resolvedPlan{}, PlanReport{}, false, err
			}
		}
		vol, verErr := darwin.VerifyVolumeIdentity(ctx,
			prov.VolumeIdentity.Volume,
			prov.VolumeIdentity.Container,
			prov.VolumeIdentity.VolumeUUID,
			u.apfsOptions())
		if verErr != nil {
			return resolvedPlan{}, PlanReport{}, false, fmt.Errorf("%w: verify created volume provenance %s (%s): %w",
				ErrCreateRecoveryAmbiguous, mountPoint, prov.VolumeIdentity.VolumeUUID, verErr)
		}
		createdVol = vol
		haveCreated = true
	} else if hasIntent {
		// Boundary 1 (no persisted UUID provenance yet): validate the intent's
		// plan ID and digest, and allow auto-resume ONLY when zero new volumes
		// appeared and the mount is still cleanly absent. Any observed volume
		// lacks durable proof linking its UUID to this creation and must fail
		// closed to an explicit confirmation hand-over (B7).
		if err := createIntentMatchesPlan(intent, p, mountPoint, ""); err != nil {
			return resolvedPlan{}, PlanReport{}, false, err
		}
		if recErr := u.checkCreateIntentClean(ctx, intent); recErr != nil {
			return resolvedPlan{}, PlanReport{}, false, recErr
		}
	}

	if !haveCreated {
		return resolvedPlan{}, PlanReport{}, false, nil
	}

	// Re-check File Provider presence on the already-created volume before resuming.
	fpOpts := u.fileProviderOptions()
	fpOpts.VolumeUUID = createdVol.UUID
	fp, err := darwin.CheckFileProvider(ctx, createdVol.MountPoint, fpOpts)
	if err != nil {
		return resolvedPlan{}, PlanReport{}, false, fmt.Errorf("check file provider on resumed created volume %s: %w", createdVol.MountPoint, err)
	}
	if fp.HasFileProvider() {
		return resolvedPlan{}, PlanReport{}, false, fmt.Errorf("%w: %s holds cloud sync roots (%s)",
			darwin.ErrFileProviderPresent, createdVol.MountPoint, formatCloudSyncRoots(fp.CloudSyncRoots))
	}

	tmHasDest, err := darwin.HasTimeMachineDestination(ctx, u.runner(), u.opts.TmutilBin)
	if err != nil {
		return resolvedPlan{}, PlanReport{}, false, fmt.Errorf("check time machine destinations: %w", err)
	}

	// Reconstruct the exact ModeCreateVolume plan binding and compare against p.ID
	// and p.Changes so tampering or config drift is still refused fail-closed.
	rebuiltPlan := contract.Plan{
		Unit:        contract.UnitIndexing,
		Changes:     []contract.Change{},
		NonDefaults: cfg.nonDefaults,
		BlockedBy:   []string{},
		CannotUndo:  []string{},
	}
	rebuiltPlan.Changes = append(rebuiltPlan.Changes, contract.Change{
		Target: mountPoint,
		Action: contract.ActionCreate,
		Risk:   contract.RiskMedium,
	})
	if !cfg.keepSpotlight {
		rebuiltPlan.Changes = append(rebuiltPlan.Changes,
			contract.Change{
				Target: string(contract.ProviderIndexing) + ":" + string(darwin.IndexingKeySpotlight),
				Action: contract.ActionSet,
				Before: strDigest(darwin.SpotlightOn),
				After:  strDigest(darwin.SpotlightOff),
				Risk:   contract.RiskMedium,
			},
			contract.Change{
				Target: filepath.Join(mountPoint, ".Spotlight-V100"),
				Action: contract.ActionRemove,
				Risk:   contract.RiskMedium,
			},
		)
	}
	rebuiltPlan.Changes = append(rebuiltPlan.Changes, contract.Change{
		Target: string(contract.ProviderIndexing) + ":" + string(darwin.IndexingKeyFSEventsNoLog),
		Action: contract.ActionSet,
		Before: strDigest(darwin.FSEventsNoLogAbsent),
		After:  strDigest(darwin.FSEventsNoLogPresent),
		Risk:   contract.RiskLow,
	})
	if !cfg.keepSpotlight && tmHasDest {
		rebuiltPlan.Changes = append(rebuiltPlan.Changes, contract.Change{
			Target: string(contract.ProviderIndexing) + ":" + string(darwin.IndexingKeyTimeMachineExclusion),
			Action: contract.ActionSet,
			Before: strDigest(darwin.TimeMachineIncluded),
			After:  strDigest(darwin.TimeMachineExcluded),
			Risk:   contract.RiskLow,
		})
	}

	rp := resolvedPlan{
		mode:               ModeCreateVolume,
		targetVolume:       mountPoint,
		systemContainer:    createdVol.Container,
		createVolumeName:   cfg.createVolumeName,
		keepSpotlight:      cfg.keepSpotlight,
		timeMachineHasDest: tmHasDest,
		hadSpotlightOn:     true,
		planned:            true,
	}
	rp.id = computePlanID(rp)
	rp.changes = slices.Clone(rebuiltPlan.Changes)
	if rp.id != p.ID || !planMatchesResolved(p, rp) {
		return resolvedPlan{}, PlanReport{}, false, fmt.Errorf("%w: resumed creation plan %s does not match approved plan %s",
			ErrPlanMismatch, rp.id, p.ID)
	}
	rp.targetVolumeUUID = createdVol.UUID
	rp.createdVolumeAlreadyExists = true
	rep := PlanReport{
		Mode:                  ModeCreateVolume,
		TargetVolume:          createdVol.MountPoint,
		TargetVolumeUUID:      createdVol.UUID,
		SystemContainer:       createdVol.Container,
		CreateVolumeName:      cfg.createVolumeName,
		KeepSpotlight:         cfg.keepSpotlight,
		TimeMachineHasDest:    tmHasDest,
		LiveQualificationNote: liveMacOSGapNote,
	}
	return rp, rep, true, nil
}

// checkCreateIntentClean verifies that an interrupted create-volume intent left
// no new APFS volume in the container and that the target mount point is still
// unoccupied. Without durable UUID provenance written after addVolume, any
// observed volume cannot be linked to this creation and fails closed with
// ErrCreateRecoveryAmbiguous so the operator confirms explicitly (B7).
func (u *Unit) checkCreateIntentClean(ctx context.Context, intent *CreateVolumeIntent) error {
	beforeSet := make(map[string]bool, len(intent.BeforeUUIDs))
	for _, id := range intent.BeforeUUIDs {
		beforeSet[id] = true
	}
	afterUUIDs, listErr := darwin.ListSystemContainerVolumeUUIDs(ctx, intent.Container, intent.TargetMountPoint, u.apfsOptions())
	if listErr == nil {
		newCount := 0
		for id := range afterUUIDs {
			if !beforeSet[id] {
				newCount++
			}
		}
		if newCount == 0 {
			return nil
		}
		return fmt.Errorf(
			"%w: interrupted APFS creation for %s in %s found %d unverified new volume(s) before UUID provenance was persisted; run `diskutil apfs list` and confirm explicitly before retrying",
			ErrCreateRecoveryAmbiguous, intent.TargetMountPoint, intent.Container, newCount,
		)
	}
	return fmt.Errorf(
		"%w: interrupted APFS creation for %s in %s occurred before created volume UUID provenance was persisted (%w); run `diskutil apfs list` to inspect the container and either adopt the verified volume explicitly or remove the leftover intent file after confirming host state",
		ErrCreateRecoveryAmbiguous, intent.TargetMountPoint, intent.Container, listErr,
	)
}

func (u *Unit) planCreateRecoveryHandover(
	intent *CreateVolumeIntent,
	recErr error,
	plan contract.Plan,
	report PlanReport,
) (contract.Plan, resolvedPlan, PlanReport) {
	report.Mode = ModeNeedsConfirmation
	report.TargetVolume = intent.TargetMountPoint
	report.SystemContainer = intent.Container
	report.CreateVolumeName = intent.VolumeName
	ho := &contract.Handover{
		SchemaVersion: 1,
		Machine:       u.opts.Machine,
		Account:       u.opts.Account,
		Step: fmt.Sprintf(
			"Inspect APFS container %s with `diskutil apfs list` to resolve ambiguous interrupted creation of %s, then explicitly confirm adoption with %s=%s and %s=true or delete any unwanted volume.",
			intent.Container, intent.TargetMountPoint, KeyVolumePath, intent.TargetMountPoint, KeyVolumeConfirmed,
		),
		Command: contract.HandoverCommand{
			Argv:    []string{defaultDiskutilPath, diskutilSubAPFS, "list"},
			Display: fmt.Sprintf("diskutil apfs list (verify %s in container %s before retrying)", intent.TargetMountPoint, intent.Container),
		},
		Why:    recErr.Error(),
		Verify: contract.HandoverVerify{},
		Status: contract.HandoverBlocked,
	}
	report.Handover = ho
	plan.BlockedBy = append(plan.BlockedBy, recErr.Error())
	rp := resolvedPlan{
		mode:            ModeNeedsConfirmation,
		targetVolume:    intent.TargetMountPoint,
		systemContainer: intent.Container,
		blockedBy:       slices.Clone(plan.BlockedBy),
		handover:        ho,
		planned:         true,
	}
	plan.ID = computePlanID(rp)
	rp.id = plan.ID
	rp.changes = slices.Clone(plan.Changes)
	return plan, rp, report
}

func planMatchesResolved(p contract.Plan, rp resolvedPlan) bool {
	if p.ID != rp.id {
		return false
	}
	if (p.Outcome == nil) != (rp.outcome == nil) {
		return false
	}
	if p.Outcome != nil && *p.Outcome != *rp.outcome {
		return false
	}
	if len(p.Changes) != len(rp.changes) {
		return false
	}
	for i := range p.Changes {
		if p.Changes[i].Target != rp.changes[i].Target || p.Changes[i].Action != rp.changes[i].Action {
			return false
		}
	}
	return true
}

func (u *Unit) bindActivePlanProvider(rp resolvedPlan) {
	u.mu.Lock()
	u.activePlanID = rp.id
	u.revertActive = false
	u.revertResuming = false
	u.revertCompleted = nil
	u.revertHadStagedMS = false
	u.revertStagedFirst = nil
	u.revertStagedMS = nil
	u.mu.Unlock()
	switch rp.mode {
	case ModeDedicatedVolume:
		u.provider.Bind(rp.targetVolume, rp.systemContainer, rp.targetVolumeUUID, false, rp.managedKeys())
	case ModeCreateVolume:
		if rp.createdVolumeAlreadyExists && rp.targetVolumeUUID != "" {
			u.provider.Bind(rp.targetVolume, rp.systemContainer, rp.targetVolumeUUID, false, rp.managedKeys())
		} else {
			u.provider.Bind(rp.targetVolume, rp.systemContainer, "", true, rp.managedKeys())
		}
	default:
		u.provider.Bind("", "", "", true, nil)
	}
}

// CheckPreconditions reconstructs and verifies the live facts for p (binding
// the approved target UUID, mode and actions from verified staged inputs) so
// the unit satisfies engine.RootUnit under root admission and fresh-process
// recovery (B1).
func (u *Unit) CheckPreconditions(ctx context.Context, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("check indexing preconditions: %w", err)
	}
	rp, err := u.resolvePlanForExecution(ctx, p, true)
	if err != nil {
		return err
	}
	if err := u.checkModePreconditions(ctx, rp); err != nil {
		return err
	}
	u.bindActivePlanProvider(rp)
	return nil
}

func (u *Unit) checkModePreconditions(ctx context.Context, rp resolvedPlan) error {
	existing, hasExisting, err := u.readFirstReceipt()
	if err != nil {
		return err
	}
	switch rp.mode {
	case ModeDedicatedVolume:
		if hasExisting && existing.Mode == ModeNoVolumeHandover {
			return fmt.Errorf("%w: existing receipt is in %s mode", ErrReceiptIncompatible, existing.Mode)
		}
		if _, err := darwin.VerifyVolumeIdentity(ctx, rp.targetVolume, rp.systemContainer, rp.targetVolumeUUID, u.apfsOptions()); err != nil {
			return fmt.Errorf("verify target volume %s: %w", rp.targetVolume, err)
		}
		fpOpts := u.fileProviderOptions()
		fpOpts.VolumeUUID = rp.targetVolumeUUID
		fp, err := darwin.CheckFileProvider(ctx, rp.targetVolume, fpOpts)
		if err != nil {
			return fmt.Errorf("re-check file provider on %s: %w", rp.targetVolume, err)
		}
		if fp.HasFileProvider() {
			return fmt.Errorf("%w: %s holds cloud sync roots (%s)",
				darwin.ErrFileProviderPresent, rp.targetVolume, formatCloudSyncRoots(fp.CloudSyncRoots))
		}
		return nil
	case ModeCreateVolume:
		if hasExisting {
			return fmt.Errorf("%w: cannot create APFS volume while existing %s receipt is present", ErrReceiptIncompatible, existing.Mode)
		}
		if rp.createdVolumeAlreadyExists {
			if _, err := darwin.VerifyVolumeIdentity(ctx, rp.targetVolume, rp.systemContainer, rp.targetVolumeUUID, u.apfsOptions()); err != nil {
				return fmt.Errorf("verify resumed created volume %s: %w", rp.targetVolume, err)
			}
			return nil
		}
		if _, err := darwin.ListSystemContainerVolumeUUIDs(ctx, rp.systemContainer, rp.targetVolume, u.apfsOptions()); err != nil {
			return fmt.Errorf("check APFS container %s before creating %s: %w", rp.systemContainer, rp.targetVolume, err)
		}
		return nil
	case ModeNoVolumeHandover:
		if hasExisting && (existing.Mode == ModeDedicatedVolume || existing.Mode == ModeCreateVolume) {
			return fmt.Errorf("%w: existing receipt targets dedicated volume %s", ErrReceiptIncompatible, existing.VolumeIdentity.Volume)
		}
		return nil
	case ModeRefusedFileProvider:
		return fmt.Errorf("%w: %s holds cloud sync roots (%s)",
			darwin.ErrFileProviderPresent, rp.targetVolume, formatCloudSyncRoots(rp.cloudSyncRoots))
	case ModeNeedsConfirmation:
		return fmt.Errorf("%w: %s", ErrPlanBlocked, strings.Join(rp.blockedBy, "; "))
	default:
		return nil
	}
}

// Apply executes the planned indexing changes inside tx. It refuses blocked,
// system-volume and File Provider targets fail-closed before any mutation,
// captures the pre-first-apply state once in the durable first-apply receipt,
// and never overwrites that first receipt on re-apply.
func (u *Unit) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("apply indexing: %w", err)
	}
	rp, err := u.resolvePlanForExecution(ctx, p, false)
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	u.bindActivePlanProvider(rp)

	switch rp.mode {
	case ModeSkippedPlatform, ModeOptedOut:
		return nil
	case ModeRefusedFileProvider:
		return fmt.Errorf("%w: %w: %s holds cloud sync roots (%s)",
			contract.ErrApplyPreflight, darwin.ErrFileProviderPresent, rp.targetVolume, formatCloudSyncRoots(rp.cloudSyncRoots))
	case ModeNeedsConfirmation:
		return fmt.Errorf("%w: %w: %s", contract.ErrApplyPreflight, ErrPlanBlocked, strings.Join(rp.blockedBy, "; "))
	case ModeNoVolumeHandover:
		return u.applyNoVolumeHandover(ctx, tx, p, rp)
	case ModeCreateVolume:
		// Guard receipt compatibility BEFORE irreversible addVolume (H6).
		if existing, exists, err := u.readFirstReceipt(); err != nil {
			return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
		} else if exists {
			return fmt.Errorf("%w: %w: refusing addVolume while existing %s receipt is present",
				contract.ErrApplyPreflight, ErrReceiptIncompatible, existing.Mode)
		}
		var vol darwin.APFSVolume
		if rp.createdVolumeAlreadyExists && rp.targetVolumeUUID != "" {
			vol, err = darwin.VerifyVolumeIdentity(ctx, rp.targetVolume, rp.systemContainer, rp.targetVolumeUUID, u.apfsOptions())
			if err != nil {
				return fmt.Errorf("%w: verify already-created APFS volume %s: %w", contract.ErrApplyPreflight, rp.targetVolume, err)
			}
			// Require existing durable provenance BEFORE clearing intent or running setters (B7).
			if prov, hasProv, pErr := u.readCreatedVolume(); pErr != nil {
				return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, pErr)
			} else if !hasProv {
				return fmt.Errorf("%w: %w: missing created volume provenance for %s (%s)",
					contract.ErrApplyPreflight, ErrCreateRecoveryAmbiguous, vol.MountPoint, vol.UUID)
			} else if !strings.EqualFold(prov.VolumeIdentity.VolumeUUID, vol.UUID) || prov.VolumeIdentity.Volume != vol.MountPoint {
				return fmt.Errorf("%w: %w: existing provenance %s (%s) conflicts with %s (%s)",
					contract.ErrApplyPreflight, ErrCreateRecoveryAmbiguous,
					prov.VolumeIdentity.Volume, prov.VolumeIdentity.VolumeUUID, vol.MountPoint, vol.UUID)
			}
			if intent, hasIntent, iErr := u.readCreateIntent(); iErr != nil {
				return iErr
			} else if hasIntent {
				if err := createIntentMatchesPlan(intent, p, vol.MountPoint, vol.Container); err != nil {
					return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
				}
				if rmErr := u.removeStateFile(u.createIntentPath()); rmErr != nil {
					return fmt.Errorf("clear reconciled create volume intent: %w", rmErr)
				}
			}
		} else {
			vol, err = u.applyCreateVolume(ctx, tx, p, rp)
			if err != nil {
				return err
			}
		}
		rp.targetVolume = vol.MountPoint
		rp.targetVolumeUUID = vol.UUID
		rp.systemContainer = vol.Container
		u.mu.Lock()
		u.createdByPlan[p.ID] = darwin.VolumeIdentity{
			Volume:     vol.MountPoint,
			Container:  vol.Container,
			VolumeUUID: vol.UUID,
		}
		u.lastReport.TargetVolumeUUID = vol.UUID
		u.mu.Unlock()
		return u.applyDedicatedVolume(ctx, tx, p, rp)
	case ModeDedicatedVolume:
		return u.applyDedicatedVolume(ctx, tx, p, rp)
	default:
		return fmt.Errorf("%w: %w: unknown indexing plan mode %q", contract.ErrApplyPreflight, ErrPlanBlocked, rp.mode)
	}
}

func (u *Unit) applyCreateVolume(ctx context.Context, tx contract.Tx, p contract.Plan, rp resolvedPlan) (darwin.APFSVolume, error) {
	// Always check existing created-volume provenance BEFORE creation intent (B7).
	if prov, hasProv, err := u.readCreatedVolume(); err != nil {
		return darwin.APFSVolume{}, fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	} else if hasProv && prov.VolumeIdentity.Volume == rp.targetVolume {
		if err := createdProvenanceMatchesPlan(prov, p, rp.targetVolume); err != nil {
			return darwin.APFSVolume{}, fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
		}
		vol, verErr := darwin.VerifyVolumeIdentity(ctx,
			prov.VolumeIdentity.Volume,
			prov.VolumeIdentity.Container,
			prov.VolumeIdentity.VolumeUUID,
			u.apfsOptions())
		if verErr != nil {
			return darwin.APFSVolume{}, fmt.Errorf("%w: %w: existing provenance %s (%s) could not be verified: %w",
				contract.ErrApplyPreflight, ErrCreateRecoveryAmbiguous, prov.VolumeIdentity.Volume, prov.VolumeIdentity.VolumeUUID, verErr)
		}
		if intent, hasIntent, iErr := u.readCreateIntent(); iErr != nil {
			return darwin.APFSVolume{}, iErr
		} else if hasIntent {
			if err := createIntentMatchesPlan(intent, p, vol.MountPoint, vol.Container); err != nil {
				return darwin.APFSVolume{}, fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
			}
			if rmErr := u.removeStateFile(u.createIntentPath()); rmErr != nil {
				return darwin.APFSVolume{}, fmt.Errorf("clear create volume intent after verified provenance: %w", rmErr)
			}
		}
		u.provider.Bind(vol.MountPoint, vol.Container, vol.UUID, false, rp.managedKeys())
		return vol, nil
	}
	// If an earlier creation intent already exists without provenance, validate
	// its plan ID/digest and confirm zero new volumes appeared before retrying (H13, B7).
	if intent, hasIntent, err := u.readCreateIntent(); err != nil {
		return darwin.APFSVolume{}, fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	} else if hasIntent {
		if err := createIntentMatchesPlan(intent, p, rp.targetVolume, rp.systemContainer); err != nil {
			return darwin.APFSVolume{}, fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
		}
		if recErr := u.checkCreateIntentClean(ctx, intent); recErr != nil {
			return darwin.APFSVolume{}, fmt.Errorf("%w: %w", contract.ErrApplyPreflight, recErr)
		}
	}
	beforeUUIDs, err := darwin.ListSystemContainerVolumeUUIDs(ctx, rp.systemContainer, rp.targetVolume, u.apfsOptions())
	if err != nil {
		return darwin.APFSVolume{}, fmt.Errorf("%w: pre-check APFS container %s before creating %s: %w",
			contract.ErrApplyPreflight, rp.systemContainer, rp.targetVolume, err)
	}
	sortedBefore := make([]string, 0, len(beforeUUIDs))
	for id := range beforeUUIDs {
		sortedBefore = append(sortedBefore, id)
	}
	slices.Sort(sortedBefore)
	// Persist creation intent BEFORE the irreversible addVolume command so a
	// crash immediately after creation can uniquely reconcile the new UUID (H13).
	if err := u.writeCreateIntent(CreateVolumeIntent{
		PlanID:           p.ID,
		PlanDigest:       p.Digest,
		Container:        rp.systemContainer,
		VolumeName:       rp.createVolumeName,
		TargetMountPoint: rp.targetVolume,
		BeforeUUIDs:      sortedBefore,
		CreatedAt:        u.opts.Now().UTC(),
	}); err != nil {
		return darwin.APFSVolume{}, fmt.Errorf("record create volume intent before addVolume: %w", err)
	}
	diskutil := u.opts.DiskutilBin
	if diskutil == "" {
		diskutil = defaultDiskutilPath
	}
	res, err := tx.Run(ctx, contract.Command{
		Argv: []string{diskutil, diskutilSubAPFS, "addVolume", rp.systemContainer, "APFS", rp.createVolumeName},
	})
	if err != nil {
		return darwin.APFSVolume{}, fmt.Errorf("create APFS volume %s: %w", rp.targetVolume, err)
	}
	if res.ExitCode != 0 {
		return darwin.APFSVolume{}, fmt.Errorf("%w: diskutil apfs addVolume %s APFS %s exited %d",
			platform.ErrProviderCommandFailed, rp.systemContainer, rp.createVolumeName, res.ExitCode)
	}
	if u.opts.AfterAddVolume != nil {
		u.opts.AfterAddVolume()
	}
	vol, err := darwin.ValidateCreatedVolume(ctx, rp.systemContainer, rp.targetVolume, beforeUUIDs, u.apfsOptions())
	if err != nil {
		return darwin.APFSVolume{}, fmt.Errorf("validate created volume %s: %w", rp.targetVolume, err)
	}
	// Persist durable creation provenance immediately so retries after an
	// interruption post-addVolume adopt this exact volume without recreating it (H6, H13).
	if err := u.writeCreatedVolume(darwin.VolumeIdentity{
		Volume:     vol.MountPoint,
		Container:  vol.Container,
		VolumeUUID: vol.UUID,
	}, p.ID, p.Digest); err != nil {
		return darwin.APFSVolume{}, fmt.Errorf("record created volume provenance: %w", err)
	}
	if u.opts.AfterWriteCreatedVolume != nil {
		u.opts.AfterWriteCreatedVolume()
	}
	if err := u.removeStateFile(u.createIntentPath()); err != nil {
		return darwin.APFSVolume{}, fmt.Errorf("clear create volume intent after provenance recorded: %w", err)
	}
	u.provider.Bind(vol.MountPoint, vol.Container, vol.UUID, false, rp.managedKeys())
	return vol, nil
}

func (u *Unit) applyDedicatedVolume(ctx context.Context, tx contract.Tx, p contract.Plan, rp resolvedPlan) error {
	// Re-verify APFS volume identity (container + VolumeUUID, non-symlink,
	// non-system role) and File Provider presence immediately before mutating
	// anything on the volume (AC-1, AC-2, AC-5). Every refusal in this
	// pre-mutation section wraps contract.ErrApplyPreflight so the engine never
	// runs state rollback setters on a refused plan (H17).
	vol, err := darwin.VerifyVolumeIdentity(ctx, rp.targetVolume, rp.systemContainer, rp.targetVolumeUUID, u.apfsOptions())
	if err != nil {
		return fmt.Errorf("%w: verify target volume %s: %w", contract.ErrApplyPreflight, rp.targetVolume, err)
	}
	fpOpts := u.fileProviderOptions()
	fpOpts.VolumeUUID = vol.UUID
	fp, err := darwin.CheckFileProvider(ctx, rp.targetVolume, fpOpts)
	if err != nil {
		return fmt.Errorf("%w: re-check file provider on %s: %w", contract.ErrApplyPreflight, rp.targetVolume, err)
	}
	if fp.HasFileProvider() {
		return fmt.Errorf("%w: %w: %s holds cloud sync roots (%s)",
			contract.ErrApplyPreflight, darwin.ErrFileProviderPresent, rp.targetVolume, formatCloudSyncRoots(fp.CloudSyncRoots))
	}

	keysThisApply := rp.managedKeys()
	u.provider.Bind(vol.MountPoint, vol.Container, vol.UUID, false, keysThisApply)

	if !rp.keepSpotlight {
		liveTMHasDest, tmErr := darwin.HasTimeMachineDestination(ctx, u.runner(), u.opts.TmutilBin)
		if tmErr != nil {
			return fmt.Errorf("%w: re-check time machine destinations before apply on %s: %w", contract.ErrApplyPreflight, rp.targetVolume, tmErr)
		}
		if liveTMHasDest != rp.timeMachineHasDest {
			return fmt.Errorf("%w: %w: Time Machine destination availability changed on %s after preview (preview=%v live=%v); replan and re-approve",
				contract.ErrApplyPreflight, ErrPlanDrift, rp.targetVolume, rp.timeMachineHasDest, liveTMHasDest)
		}
	}

	// Pre-flight drift check against every approved action in p.Changes BEFORE
	// writing receipts or issuing any mutating command (H8, H17).
	spotTarget := string(contract.ProviderIndexing) + ":" + string(darwin.IndexingKeySpotlight)
	storeTarget := filepath.Join(rp.targetVolume, ".Spotlight-V100")
	fsTarget := string(contract.ProviderIndexing) + ":" + string(darwin.IndexingKeyFSEventsNoLog)
	tmTarget := string(contract.ProviderIndexing) + ":" + string(darwin.IndexingKeyTimeMachineExclusion)

	var (
		needSetSpotlight bool
		needEraseStore   bool
		needSetFSEvents  bool
		needSetTM        bool
	)
	if !rp.keepSpotlight {
		spotAction := approvedChangeAction(p.Changes, spotTarget)
		spotState, err := u.provider.Read(ctx, darwin.IndexingKeySpotlight)
		if err != nil {
			return fmt.Errorf("%w: read live Spotlight state on %s: %w", contract.ErrApplyPreflight, rp.targetVolume, err)
		}
		switch spotAction {
		case contract.ActionNone:
			if spotState.Value != darwin.SpotlightOff {
				return fmt.Errorf("%w: %w: Spotlight became enabled on %s after a no-change preview; replan and re-approve",
					contract.ErrApplyPreflight, ErrPlanDrift, rp.targetVolume)
			}
		case contract.ActionSet:
			needSetSpotlight = spotState.Value != darwin.SpotlightOff
		default:
			return fmt.Errorf("%w: %w: missing approved Spotlight action for %s",
				contract.ErrApplyPreflight, ErrPlanMismatch, rp.targetVolume)
		}

		storeAction := approvedChangeAction(p.Changes, storeTarget)
		storeExists, storeErr := darwin.CheckSpotlightStore(rp.targetVolume, u.opts.Root)
		if storeErr != nil {
			return fmt.Errorf("%w: check Spotlight store on %s: %w", contract.ErrApplyPreflight, rp.targetVolume, storeErr)
		}
		switch storeAction {
		case contract.ActionNone:
			if storeExists {
				return fmt.Errorf("%w: %w: .Spotlight-V100 store appeared on %s after a no-removal preview; replan and re-approve",
					contract.ErrApplyPreflight, ErrPlanDrift, rp.targetVolume)
			}
		case contract.ActionRemove:
			needEraseStore = rp.hadSpotlightOn || storeExists
		default:
			return fmt.Errorf("%w: %w: missing approved Spotlight store action for %s",
				contract.ErrApplyPreflight, ErrPlanMismatch, rp.targetVolume)
		}
	}

	fsAction := approvedChangeAction(p.Changes, fsTarget)
	fsState, err := u.provider.Read(ctx, darwin.IndexingKeyFSEventsNoLog)
	if err != nil {
		return fmt.Errorf("%w: read live FSEvents no_log state on %s: %w", contract.ErrApplyPreflight, rp.targetVolume, err)
	}
	switch fsAction {
	case contract.ActionNone:
		if fsState.Value != darwin.FSEventsNoLogPresent {
			return fmt.Errorf("%w: %w: .fseventsd/no_log became absent on %s after a no-change preview; replan and re-approve",
				contract.ErrApplyPreflight, ErrPlanDrift, rp.targetVolume)
		}
	case contract.ActionSet:
		needSetFSEvents = fsState.Value != darwin.FSEventsNoLogPresent
	default:
		return fmt.Errorf("%w: %w: missing approved FSEvents action for %s",
			contract.ErrApplyPreflight, ErrPlanMismatch, rp.targetVolume)
	}

	if !rp.keepSpotlight && rp.timeMachineHasDest {
		tmAction := approvedChangeAction(p.Changes, tmTarget)
		tmState, err := u.provider.Read(ctx, darwin.IndexingKeyTimeMachineExclusion)
		if err != nil {
			return fmt.Errorf("%w: read live Time Machine exclusion on %s: %w", contract.ErrApplyPreflight, rp.targetVolume, err)
		}
		switch tmAction {
		case contract.ActionNone:
			if tmState.Value != darwin.TimeMachineExcluded {
				return fmt.Errorf("%w: %w: Time Machine exclusion drifted on %s after a no-change preview; replan and re-approve",
					contract.ErrApplyPreflight, ErrPlanDrift, rp.targetVolume)
			}
		case contract.ActionSet:
			needSetTM = tmState.Value != darwin.TimeMachineExcluded
		default:
			return fmt.Errorf("%w: %w: missing approved Time Machine action for %s",
				contract.ErrApplyPreflight, ErrPlanMismatch, rp.targetVolume)
		}
	}

	// Preserve the pre-first-apply state in the durable first receipt.
	// A re-apply NEVER overwrites an existing first receipt (AC-2 / EPC-033 AC-3).
	existing, exists, err := u.readFirstReceipt()
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	volID := darwin.VolumeIdentity{
		Volume:     vol.MountPoint,
		Container:  vol.Container,
		VolumeUUID: vol.UUID,
	}
	if !exists {
		snap, err := u.provider.SnapshotKeys(ctx, keysThisApply)
		if err != nil {
			return fmt.Errorf("%w: capture pre-first-apply state on %s: %w", contract.ErrApplyPreflight, rp.targetVolume, err)
		}
		if err := u.ensureStateDir(); err != nil {
			return err
		}
		data, err := encodeFirstReceipt(FirstApplyReceipt{
			Mode:           rp.mode,
			PlanID:         p.ID,
			PlanDigest:     p.Digest,
			RecordedAt:     u.opts.Now().UTC(),
			VolumeIdentity: volID,
			ManagedKeys:    slices.Clone(keysThisApply),
			StateSnapshot:  &snap,
			CannotUndo:     slices.Clone(p.CannotUndo),
		})
		if err != nil {
			return err
		}
		if err := tx.WriteFile(ctx, u.FirstReceiptPath(), data, firstReceiptMode, u.opts.Owner); err != nil {
			return fmt.Errorf("write first-apply receipt: %w", err)
		}
		msData, err := encodeManagedState(ManagedState{
			Mode:           rp.mode,
			VolumeIdentity: volID,
			ManagedKeys:    slices.Clone(keysThisApply),
			UpdatedAt:      u.opts.Now().UTC(),
		})
		if err != nil {
			return err
		}
		if err := tx.WriteFile(ctx, u.ManagedStatePath(), msData, firstReceiptMode, u.opts.Owner); err != nil {
			return fmt.Errorf("write managed state ledger: %w", err)
		}
	} else {
		if existing.Mode == ModeNoVolumeHandover {
			return fmt.Errorf("%w: %w: existing first-apply receipt is in %s mode",
				contract.ErrApplyPreflight, ErrReceiptIncompatible, existing.Mode)
		}
		if existing.VolumeIdentity.Volume != vol.MountPoint ||
			existing.VolumeIdentity.Container != vol.Container ||
			!strings.EqualFold(existing.VolumeIdentity.VolumeUUID, vol.UUID) {
			return fmt.Errorf("%w: %w: existing first-apply receipt belongs to %s (%s), refusing re-apply on %s (%s)",
				contract.ErrApplyPreflight, darwin.ErrVolumeIdentityMismatch,
				existing.VolumeIdentity.Volume, existing.VolumeIdentity.VolumeUUID,
				vol.MountPoint, vol.UUID)
		}
		if !rp.keepSpotlight && rp.timeMachineHasDest {
			if err := u.checkTimeMachineBaselineCompatibility(ctx, existing, vol, rp.timeMachineHasDest); err != nil {
				return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
			}
		}
		// Update the separate managed-state ledger if this re-apply expands the
		// set of managed keys (for example keep-only -> full -> full+TM),
		// capturing each newly-managed key's first-touch baseline BEFORE
		// mutation without overwriting earlier baselines or the immutable first
		// receipt (M3, H9).
		if err := u.updateManagedStateForVolume(ctx, tx, existing, volID, keysThisApply); err != nil {
			return err
		}
	}

	if needSetSpotlight {
		if err := tx.SetState(ctx, u.provider, darwin.IndexingKeySpotlight, contract.State{Value: darwin.SpotlightOff}); err != nil {
			return fmt.Errorf("disable Spotlight on %s: %w", rp.targetVolume, err)
		}
	}
	if needEraseStore {
		// Revalidate live APFS volume identity immediately before irreversible
		// Spotlight directory removal (H7).
		if _, err := darwin.VerifyVolumeIdentity(ctx, rp.targetVolume, rp.systemContainer, rp.targetVolumeUUID, u.apfsOptions()); err != nil {
			return fmt.Errorf("revalidate volume identity before Spotlight removal on %s: %w", rp.targetVolume, err)
		}
		mdutil := u.opts.MdutilBin
		if mdutil == "" {
			mdutil = defaultMdutilPath
		}
		res, err := tx.Run(ctx, contract.Command{
			Argv: []string{mdutil, "-X", rp.targetVolume},
		})
		if err != nil {
			return fmt.Errorf("remove Spotlight index directory on %s: %w", rp.targetVolume, err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("%w: mdutil -X %s exited %d", platform.ErrProviderCommandFailed, rp.targetVolume, res.ExitCode)
		}
	}

	if needSetFSEvents {
		if err := tx.SetState(ctx, u.provider, darwin.IndexingKeyFSEventsNoLog, contract.State{Value: darwin.FSEventsNoLogPresent}); err != nil {
			return fmt.Errorf("write FSEvents no_log on %s: %w", rp.targetVolume, err)
		}
	}

	if needSetTM {
		if err := tx.SetState(ctx, u.provider, darwin.IndexingKeyTimeMachineExclusion, contract.State{Value: darwin.TimeMachineExcluded}); err != nil {
			return fmt.Errorf("exclude %s from Time Machine: %w", rp.targetVolume, err)
		}
	}
	return nil
}

func approvedChangeAction(changes []contract.Change, target string) contract.ChangeAction {
	for _, ch := range changes {
		if ch.Target == target {
			return ch.Action
		}
	}
	return ""
}

func (u *Unit) updateManagedStateForVolume(
	ctx context.Context,
	tx contract.Tx,
	existing *FirstApplyReceipt,
	volID darwin.VolumeIdentity,
	keysThisApply []contract.StateKey,
) error {
	ms, hasMS, err := u.readManagedState()
	if err != nil {
		return err
	}
	if !hasMS {
		return fmt.Errorf("%w: %w: managed state ledger %s is missing while first-apply receipt exists",
			contract.ErrApplyPreflight, ErrCorruptReceipt, u.ManagedStatePath())
	}
	var currentKeys []contract.StateKey
	addedBaselines := map[contract.StateKey]contract.Snapshot{}
	currentKeys = slices.Clone(ms.ManagedKeys)
	if len(ms.AddedBaselines) > 0 {
		addedBaselines = maps.Clone(ms.AddedBaselines)
	}
	if ms.AddedBaseline != nil {
		if meta, mErr := darwin.InspectSnapshot(*ms.AddedBaseline); mErr == nil {
			for _, k := range meta.ManagedKeys {
				if _, ok := addedBaselines[k]; !ok {
					addedBaselines[k] = *ms.AddedBaseline
				}
			}
		}
	}

	var newlyManaged []contract.StateKey
	for _, k := range keysThisApply {
		if !slices.Contains(currentKeys, k) {
			newlyManaged = append(newlyManaged, k)
		}
	}
	if len(newlyManaged) == 0 && hasMS {
		return nil
	}

	// Capture an immutable per-key first-touch baseline snapshot for EVERY newly
	// managed key without ever overwriting a previously captured baseline (H9).
	for _, k := range newlyManaged {
		if _, already := addedBaselines[k]; already {
			continue
		}
		snap, err := u.provider.SnapshotKeys(ctx, []contract.StateKey{k})
		if err != nil {
			return fmt.Errorf("capture baseline for newly managed key %q: %w", k, err)
		}
		addedBaselines[k] = snap
	}
	mergedKeys := append(currentKeys, newlyManaged...)
	slices.Sort(mergedKeys)
	mergedKeys = slices.Compact(mergedKeys)

	var persistedBaselines map[contract.StateKey]contract.Snapshot
	if len(addedBaselines) > 0 {
		persistedBaselines = addedBaselines
	}
	msData, err := encodeManagedState(ManagedState{
		Mode:           existing.Mode,
		VolumeIdentity: volID,
		ManagedKeys:    mergedKeys,
		AddedBaselines: persistedBaselines,
		UpdatedAt:      u.opts.Now().UTC(),
	})
	if err != nil {
		return err
	}
	if err := tx.WriteFile(ctx, u.ManagedStatePath(), msData, firstReceiptMode, u.opts.Owner); err != nil {
		return fmt.Errorf("update managed state ledger: %w", err)
	}
	return nil
}

func (u *Unit) applyNoVolumeHandover(ctx context.Context, tx contract.Tx, p contract.Plan, rp resolvedPlan) error {
	existing, exists, err := u.readFirstReceipt()
	if err != nil {
		return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
	}
	if exists {
		if existing.Mode != ModeNoVolumeHandover {
			return fmt.Errorf("%w: %w: existing first-apply receipt is in %s mode",
				contract.ErrApplyPreflight, ErrReceiptIncompatible, existing.Mode)
		}
		if _, hasMS, msErr := u.readManagedState(); msErr != nil {
			return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, msErr)
		} else if !hasMS {
			return fmt.Errorf("%w: %w: managed state ledger %s is missing while first-apply receipt exists",
				contract.ErrApplyPreflight, ErrCorruptReceipt, u.ManagedStatePath())
		}
	}
	// Validate every cache directory path and trust boundary BEFORE creating any marker (H17, H18).
	for _, path := range rp.kitNoIndexPaths {
		parent := filepath.Dir(path)
		if filepath.Base(path) != noIndexFileName {
			return fmt.Errorf("%w: %w: kit marker path %q must end with %s",
				contract.ErrApplyPreflight, ErrInvalidConfig, path, noIndexFileName)
		}
		if err := u.validateKitCacheDir(parent, rp.devFolders, rp.workspaceDir); err != nil {
			return fmt.Errorf("%w: %w", contract.ErrApplyPreflight, err)
		}
	}

	// Create missing `.noindex` markers with a no-replace atomic link FIRST, and
	// record ONLY markers proven created by this operation along with their exact
	// parent and file identities (H12, B5, B6). Pre-existing or concurrently
	// created markers are never overwritten, recorded, or deleted on Revert or rollback.
	var createdMarkers []MarkerIdentity
	var createdPaths []string
	rollbackCreated := func() {
		for _, m := range createdMarkers {
			_ = u.unlinkSingleVerifiedMarker(m)
		}
	}
	for _, path := range rp.kitNoIndexPaths {
		id, created, err := u.createNoIndexMarkerNoReplace(ctx, tx, path)
		if err != nil {
			rollbackCreated()
			return fmt.Errorf("create kit cache marker %s: %w", path, err)
		}
		if created {
			createdMarkers = append(createdMarkers, id)
			createdPaths = append(createdPaths, path)
			tx.Emit(contract.Event{
				Step: contract.StepApply,
				Kind: contract.EventChange,
				Data: map[contract.DataKey]string{
					contract.DataPath:   path,
					contract.DataAction: string(contract.ActionCreate),
					contract.DataDigest: string(id.SHA256),
				},
			})
		}
	}

	if !exists {
		if err := u.ensureStateDir(); err != nil {
			rollbackCreated()
			return err
		}
		data, err := encodeFirstReceipt(FirstApplyReceipt{
			Mode:           ModeNoVolumeHandover,
			PlanID:         p.ID,
			PlanDigest:     p.Digest,
			RecordedAt:     u.opts.Now().UTC(),
			CreatedNoIndex: slices.Clone(createdPaths),
			CreatedMarkers: slices.Clone(createdMarkers),
			WorkspaceDir:   rp.workspaceDir,
			DevFolders:     slices.Clone(rp.devFolders),
		})
		if err != nil {
			rollbackCreated()
			return err
		}
		if err := tx.WriteFile(ctx, u.FirstReceiptPath(), data, firstReceiptMode, u.opts.Owner); err != nil {
			rollbackCreated()
			return fmt.Errorf("write first-apply receipt: %w", err)
		}
		msData, err := encodeManagedState(ManagedState{
			Mode:           ModeNoVolumeHandover,
			CreatedNoIndex: slices.Clone(createdPaths),
			CreatedMarkers: slices.Clone(createdMarkers),
			UpdatedAt:      u.opts.Now().UTC(),
		})
		if err != nil {
			rollbackCreated()
			return err
		}
		if err := tx.WriteFile(ctx, u.ManagedStatePath(), msData, firstReceiptMode, u.opts.Owner); err != nil {
			rollbackCreated()
			return fmt.Errorf("write managed state ledger: %w", err)
		}
	} else if len(createdMarkers) > 0 {
		// Re-apply with changed cache list or recreated marker: keep first-apply
		// receipt immutable and record the current proven marker generation per
		// path in ManagedState so fresh-process Revert cleans them all (H6, H12, M7).
		ms, hasMS, err := u.readManagedState()
		if err != nil {
			rollbackCreated()
			return err
		}
		mergedPaths := slices.Clone(existing.CreatedNoIndex)
		mergedMarkers := slices.Clone(existing.CreatedMarkers)
		if hasMS {
			mergedPaths = append(mergedPaths, ms.CreatedNoIndex...)
			mergedMarkers = append(mergedMarkers, ms.CreatedMarkers...)
		}
		mergedPaths = append(mergedPaths, createdPaths...)
		slices.Sort(mergedPaths)
		mergedPaths = slices.Compact(mergedPaths)
		mergedMarkers = mergeMarkerIdentities(append(mergedMarkers, createdMarkers...))

		msData, err := encodeManagedState(ManagedState{
			Mode:           ModeNoVolumeHandover,
			CreatedNoIndex: mergedPaths,
			CreatedMarkers: mergedMarkers,
			UpdatedAt:      u.opts.Now().UTC(),
		})
		if err != nil {
			rollbackCreated()
			return err
		}
		if err := tx.WriteFile(ctx, u.ManagedStatePath(), msData, firstReceiptMode, u.opts.Owner); err != nil {
			rollbackCreated()
			return fmt.Errorf("update managed state ledger for new cache markers: %w", err)
		}
	}

	text := "System Settings Spotlight Privacy hand-over required (no dedicated APFS development volume)"
	if rp.handover != nil {
		text = rp.handover.Step
	}
	tx.Emit(contract.Event{
		Step: contract.StepApply,
		Kind: contract.EventHandover,
		Text: text,
		Data: map[contract.DataKey]string{
			contract.DataAction: "handover",
		},
	})
	return nil
}

// Verify checks live postconditions for p.
func (u *Unit) Verify(ctx context.Context, p contract.Plan) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify indexing: %w", err)
	}
	if p.Unit != contract.UnitIndexing {
		return contract.Result{}, fmt.Errorf("%w: plan is for %q, want %q", ErrInvalidConfig, p.Unit, contract.UnitIndexing)
	}
	rp, err := u.resolvePlanForVerify(ctx, p)
	if err != nil {
		return contract.Result{
			Unit:    contract.UnitIndexing,
			Outcome: contract.OutcomeFailed,
			Checks: []contract.CheckResult{{
				Name:   checkIndexingPlan,
				OK:     false,
				Detail: err.Error(),
			}},
		}, nil
	}

	res := contract.Result{Unit: contract.UnitIndexing}
	switch rp.mode {
	case ModeSkippedPlatform, ModeOptedOut:
		res.Outcome = contract.OutcomeSkipped
		res.Checks = append(res.Checks, contract.CheckResult{
			Name:   "indexing.mode",
			OK:     true,
			Detail: string(rp.mode),
		})
		return res, nil

	case ModeRefusedFileProvider, ModeNeedsConfirmation:
		res.Outcome = contract.OutcomeFailed
		res.Checks = append(res.Checks, contract.CheckResult{
			Name:   "indexing.preconditions",
			OK:     false,
			Detail: strings.Join(rp.blockedBy, "; "),
		})
		return res, nil

	case ModeNoVolumeHandover:
		allowDeferred := p.Outcome != nil && *p.Outcome == contract.OutcomeDeferred
		return u.verifyNoVolumeHandover(ctx, rp, allowDeferred)

	case ModeDedicatedVolume, ModeCreateVolume:
		return u.verifyDedicatedVolume(ctx, rp)

	default:
		res.Outcome = contract.OutcomeFailed
		res.Checks = append(res.Checks, contract.CheckResult{
			Name:   checkIndexingPlan,
			OK:     false,
			Detail: "no indexing plan has been resolved",
		})
		return res, nil
	}
}

func (u *Unit) resolvePlanForVerify(ctx context.Context, p contract.Plan) (resolvedPlan, error) {
	u.mu.RLock()
	rp, ok := u.plans[p.ID]
	createdID, hasCreated := u.createdByPlan[p.ID]
	u.mu.RUnlock()
	if ok {
		if rp.mode == ModeCreateVolume {
			if hasCreated {
				rp.targetVolume = createdID.Volume
				rp.systemContainer = createdID.Container
				rp.targetVolumeUUID = createdID.VolumeUUID
			} else if rec, exists, err := u.readFirstReceipt(); err == nil && exists && rec.VolumeIdentity.VolumeUUID != "" {
				rp.targetVolume = rec.VolumeIdentity.Volume
				rp.systemContainer = rec.VolumeIdentity.Container
				rp.targetVolumeUUID = rec.VolumeIdentity.VolumeUUID
			}
		}
		return rp, nil
	}
	if p.StagedInputs != nil {
		return u.resolvePlanForExecution(ctx, p, false)
	}
	return resolvedPlan{}, fmt.Errorf("%w: no resolved plan for %q", ErrPlanBlocked, p.ID)
}

// VerifyCurrent verifies the live indexing state on the host from an explicit
// workspace directory (AC-6 Spotlight hand-over probe, usable by the hand-over
// account without reading root-only state) or from the persisted first-apply
// receipt (M2, M4).
func (u *Unit) VerifyCurrent(ctx context.Context, workspaceOverride string) (contract.Result, error) {
	if err := ctx.Err(); err != nil {
		return contract.Result{}, fmt.Errorf("verify indexing: %w", err)
	}
	// Check an explicit --workspace override BEFORE touching root-only state so
	// a separate non-root hand-over account can probe its workspace cleanly (M4).
	if workspaceOverride != "" {
		cleanWS, err := validateCleanAbsDir(KeyWorkspaceDir, workspaceOverride)
		if err != nil {
			return contract.Result{}, err
		}
		return u.verifyNoVolumeHandover(ctx, resolvedPlan{
			mode:         ModeNoVolumeHandover,
			workspaceDir: cleanWS,
		}, false)
	}
	rec, exists, err := u.readFirstReceipt()
	if err != nil {
		return contract.Result{}, err
	}
	if !exists {
		return contract.Result{
			Unit:    contract.UnitIndexing,
			Outcome: contract.OutcomeFailed,
			Checks: []contract.CheckResult{{
				Name:   "indexing.receipt",
				OK:     false,
				Detail: "no first-apply indexing receipt found; pass --workspace <dir> to verify a System Settings Spotlight Privacy hand-over",
			}},
		}, nil
	}
	switch rec.Mode {
	case ModeNoVolumeHandover:
		markers, err := u.allCreatedNoIndex(rec)
		if err != nil {
			return contract.Result{}, err
		}
		return u.verifyNoVolumeHandover(ctx, resolvedPlan{
			mode:            ModeNoVolumeHandover,
			workspaceDir:    rec.WorkspaceDir,
			devFolders:      rec.DevFolders,
			kitNoIndexPaths: markers,
		}, false)
	case ModeDedicatedVolume, ModeCreateVolume:
		managedKeys, err := u.effectiveManagedKeys(rec)
		if err != nil {
			return contract.Result{}, err
		}
		rp := resolvedPlan{
			mode:               ModeDedicatedVolume,
			targetVolume:       rec.VolumeIdentity.Volume,
			targetVolumeUUID:   rec.VolumeIdentity.VolumeUUID,
			systemContainer:    rec.VolumeIdentity.Container,
			keepSpotlight:      !slices.Contains(managedKeys, darwin.IndexingKeySpotlight),
			timeMachineHasDest: slices.Contains(managedKeys, darwin.IndexingKeyTimeMachineExclusion),
		}
		return u.verifyDedicatedVolume(ctx, rp)
	default:
		return contract.Result{}, fmt.Errorf("%w: unsupported receipt mode %q", ErrCorruptReceipt, rec.Mode)
	}
}

func (u *Unit) verifyDedicatedVolume(ctx context.Context, rp resolvedPlan) (contract.Result, error) {
	res := contract.Result{Unit: contract.UnitIndexing, Outcome: contract.OutcomeVerified}
	fail := func(name contract.CheckName, detail string) {
		res.Outcome = contract.OutcomeFailed
		res.Checks = append(res.Checks, contract.CheckResult{Name: name, OK: false, Detail: detail})
	}
	pass := func(name contract.CheckName, detail string) {
		res.Checks = append(res.Checks, contract.CheckResult{Name: name, OK: true, Detail: detail})
	}

	if _, err := darwin.VerifyVolumeIdentity(ctx, rp.targetVolume, rp.systemContainer, rp.targetVolumeUUID, u.apfsOptions()); err != nil {
		fail("indexing.volume_identity", err.Error())
		return res, nil
	}
	pass("indexing.volume_identity", rp.targetVolume)

	fpOpts := u.fileProviderOptions()
	fpOpts.VolumeUUID = rp.targetVolumeUUID
	fp, err := darwin.CheckFileProvider(ctx, rp.targetVolume, fpOpts)
	if err != nil {
		fail("indexing.file_provider", err.Error())
		return res, nil
	}
	if fp.HasFileProvider() {
		fail("indexing.file_provider", formatCloudSyncRoots(fp.CloudSyncRoots))
		return res, nil
	}
	pass("indexing.file_provider", "no cloud sync roots found")

	prov := u.scopedProviderFor(rp.targetVolume, rp.systemContainer, rp.targetVolumeUUID, rp.managedKeys())

	fsState, err := prov.Read(ctx, darwin.IndexingKeyFSEventsNoLog)
	if err != nil {
		return res, fmt.Errorf("verify FSEvents no_log on %s: %w", rp.targetVolume, err)
	}
	if fsState.Value != darwin.FSEventsNoLogPresent {
		fail("indexing.fsevents_no_log", ".fseventsd/no_log is absent on "+rp.targetVolume)
	} else {
		pass("indexing.fsevents_no_log", ".fseventsd/no_log present on "+rp.targetVolume)
	}

	if !rp.keepSpotlight {
		spotState, err := prov.Read(ctx, darwin.IndexingKeySpotlight)
		if err != nil {
			return res, fmt.Errorf("verify Spotlight on %s: %w", rp.targetVolume, err)
		}
		if spotState.Value != darwin.SpotlightOff {
			fail("indexing.spotlight", "Spotlight indexing is still enabled on "+rp.targetVolume)
		} else {
			pass("indexing.spotlight", "Spotlight indexing disabled on "+rp.targetVolume)
		}

		storeExists, err := darwin.CheckSpotlightStore(rp.targetVolume, u.opts.Root)
		if err != nil {
			fail("indexing.spotlight_store", err.Error())
		} else if storeExists {
			fail("indexing.spotlight_store", ".Spotlight-V100 still holds index store data on "+rp.targetVolume)
		} else {
			pass("indexing.spotlight_store", ".Spotlight-V100 store absent or empty on "+rp.targetVolume)
		}

		if rp.timeMachineHasDest {
			tmState, err := prov.Read(ctx, darwin.IndexingKeyTimeMachineExclusion)
			if err != nil {
				return res, fmt.Errorf("verify Time Machine exclusion on %s: %w", rp.targetVolume, err)
			}
			if tmState.Value != darwin.TimeMachineExcluded {
				fail("indexing.timemachine", rp.targetVolume+" is not excluded from Time Machine")
			} else {
				pass("indexing.timemachine", rp.targetVolume+" excluded from Time Machine")
			}
		}
	}

	return res, nil
}

func (u *Unit) verifyNoVolumeHandover(ctx context.Context, rp resolvedPlan, allowDeferred bool) (contract.Result, error) {
	res := contract.Result{Unit: contract.UnitIndexing, Outcome: contract.OutcomeVerified}
	for _, p := range rp.kitNoIndexPaths {
		if !u.hostFileExists(p) {
			res.Outcome = contract.OutcomeFailed
			res.Checks = append(res.Checks, contract.CheckResult{
				Name:   checkKitNoIndex,
				OK:     false,
				Detail: p + " is missing",
			})
		} else {
			res.Checks = append(res.Checks, contract.CheckResult{
				Name:   checkKitNoIndex,
				OK:     true,
				Detail: p + " present",
			})
		}
	}

	probeDir := rp.workspaceDir
	if probeDir == "" && len(rp.devFolders) > 0 {
		probeDir = rp.devFolders[0]
	}
	if probeDir == "" || strings.HasPrefix(probeDir, "$") {
		if allowDeferred && res.Outcome != contract.OutcomeFailed {
			res.Outcome = contract.OutcomeDeferred
			res.Checks = append(res.Checks, contract.CheckResult{
				Name:   checkSpotlightProbe,
				OK:     false,
				Detail: "hand-over pending: configure a concrete workspace directory and verify with `wskit indexing verify --workspace <path>`",
			})
			return res, nil
		}
		res.Outcome = contract.OutcomeFailed
		res.Checks = append(res.Checks, contract.CheckResult{
			Name:   checkSpotlightProbe,
			OK:     false,
			Detail: "no concrete workspace directory configured for Spotlight exclusion probe",
		})
		return res, nil
	}

	excluded, detail, err := darwin.VerifySpotlightExcludedProbe(ctx, probeDir, darwin.ProbeOptions{
		Runner:                u.runner(),
		MdfindBin:             u.opts.MdfindBin,
		MdlsBin:               u.opts.MdlsBin,
		Root:                  u.opts.Root,
		ControlDir:            u.opts.ControlDir,
		PollAttempts:          u.opts.ProbePollAttempts,
		PollInterval:          u.opts.ProbePollInterval,
		WorkspacePollAttempts: u.opts.WorkspacePollAttempts,
		WorkspacePollInterval: u.opts.WorkspacePollInterval,
	})
	if err != nil {
		res.Outcome = contract.OutcomeFailed
		res.Checks = append(res.Checks, contract.CheckResult{
			Name:   checkSpotlightProbe,
			OK:     false,
			Detail: err.Error(),
		})
		return res, nil
	}
	res.Checks = append(res.Checks, contract.CheckResult{
		Name:   checkSpotlightProbe,
		OK:     excluded,
		Detail: detail,
	})
	if !excluded {
		res.Outcome = contract.OutcomeFailed
	}
	return res, nil
}

func isRevertibleOutcome(o contract.Outcome) bool {
	return o == contract.OutcomeVerified || o == contract.OutcomeDeferred
}

func decodeFirstReceiptStrict(raw []byte, path string) (*FirstApplyReceipt, error) {
	var rec FirstApplyReceipt
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil || rec.Version != firstReceiptVersion || rec.Unit != contract.UnitIndexing {
		return nil, fmt.Errorf("%w: invalid first-apply receipt %s", ErrCorruptReceipt, path)
	}
	return &rec, nil
}

func decodeManagedStateStrict(raw []byte, path string) (*ManagedState, error) {
	var st ManagedState
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil || st.Version != firstReceiptVersion || st.Unit != contract.UnitIndexing {
		return nil, fmt.Errorf("%w: invalid managed state %s", ErrCorruptReceipt, path)
	}
	return &st, nil
}

// PlanRevert builds a deterministic revert plan and captures the exact trusted
// state file bytes it depends on for staged root approval (B4, B5, H14).
func (u *Unit) PlanRevert(ctx context.Context, r contract.Receipt) (contract.Plan, map[string][]byte, error) {
	if err := ctx.Err(); err != nil {
		return contract.Plan{}, nil, fmt.Errorf("plan revert indexing: %w", err)
	}
	if r.Unit != contract.UnitIndexing || !isRevertibleOutcome(r.Outcome) {
		return contract.Plan{}, nil, fmt.Errorf("%w: revert requires a verified or deferred indexing receipt", ErrInvalidConfig)
	}
	firstRaw, firstExists, err := u.readRawStateFile(u.FirstReceiptPath())
	if err != nil {
		return contract.Plan{}, nil, err
	}
	if !firstExists {
		return contract.Plan{}, nil, fmt.Errorf("%w: %s", ErrFirstReceiptMissing, u.FirstReceiptPath())
	}
	rec, err := decodeFirstReceiptStrict(firstRaw, u.FirstReceiptPath())
	if err != nil {
		return contract.Plan{}, nil, err
	}

	stagedFiles := map[string][]byte{
		u.FirstReceiptPath(): firstRaw,
	}
	var ms *ManagedState
	msRaw, msExists, err := u.readRawStateFile(u.ManagedStatePath())
	if err != nil {
		return contract.Plan{}, nil, err
	}
	if msExists {
		parsedMS, err := decodeManagedStateStrict(msRaw, u.ManagedStatePath())
		if err != nil {
			return contract.Plan{}, nil, err
		}
		ms = parsedMS
		stagedFiles[u.ManagedStatePath()] = msRaw
	}

	plan := contract.Plan{
		Unit:        contract.UnitIndexing,
		Changes:     []contract.Change{},
		NonDefaults: []contract.ConfigKey{},
		BlockedBy:   []string{},
		CannotUndo:  slices.Clone(rec.CannotUndo),
	}

	switch rec.Mode {
	case ModeDedicatedVolume, ModeCreateVolume:
		if rec.StateSnapshot == nil {
			return contract.Plan{}, nil, fmt.Errorf("%w: first-apply receipt missing pre-apply state snapshot", ErrCorruptReceipt)
		}
		if _, err := darwin.VerifyVolumeIdentity(ctx, rec.VolumeIdentity.Volume, rec.VolumeIdentity.Container, rec.VolumeIdentity.VolumeUUID, u.apfsOptions()); err != nil {
			return contract.Plan{}, nil, fmt.Errorf("verify target volume for revert %s: %w", rec.VolumeIdentity.Volume, err)
		}
		managedKeys := effectiveManagedKeysFrom(rec, ms, ms != nil)
		for _, k := range managedKeys {
			plan.Changes = append(plan.Changes, contract.Change{
				Target: string(contract.ProviderIndexing) + ":" + string(k),
				Action: contract.ActionSet,
				Risk:   contract.RiskMedium,
			})
		}
	case ModeNoVolumeHandover:
		handles, err := u.validateAndOpenMarkersForRevert(rec, ms)
		if err != nil {
			return contract.Plan{}, nil, err
		}
		for _, h := range handles {
			h.close()
			plan.Changes = append(plan.Changes, contract.Change{
				Target: h.id.Path,
				Action: contract.ActionRemove,
				Risk:   contract.RiskLow,
			})
		}
	default:
		return contract.Plan{}, nil, fmt.Errorf("%w: unsupported receipt mode %q", ErrCorruptReceipt, rec.Mode)
	}

	plan.Changes = append(plan.Changes,
		contract.Change{Target: u.ManagedStatePath(), Action: contract.ActionRemove, Risk: contract.RiskLow},
		contract.Change{Target: u.FirstReceiptPath(), Action: contract.ActionRemove, Risk: contract.RiskLow},
	)

	idPayload, _ := json.Marshal(struct {
		Mode    PlanMode          `json:"mode"`
		RunID   contract.RunID    `json:"run_id"`
		Receipt contract.Digest   `json:"receipt"`
		Managed contract.Digest   `json:"managed,omitempty"`
		Changes []contract.Change `json:"changes"`
	}{
		Mode:    rec.Mode,
		RunID:   r.RunID,
		Receipt: strDigest(string(firstRaw)),
		Managed: strDigest(string(msRaw)),
		Changes: plan.Changes,
	})
	sum := sha256.Sum256(idPayload)
	plan.ID = contract.PlanID("indexing-revert-" + hex.EncodeToString(sum[:8]))

	u.mu.Lock()
	u.revertActive = true
	u.revertResuming = false
	u.revertCompleted = nil
	u.revertHadStagedMS = msExists
	u.revertStagedFirst = bytes.Clone(firstRaw)
	u.revertStagedMS = bytes.Clone(msRaw)
	u.mu.Unlock()
	return plan, stagedFiles, nil
}

// CheckRevertPreconditions revalidates trusted live state against the staged
// revert bundle and durable step completion under locks before any mutation
// (B4, B5, H14, SPC-001 lines 192-198, 329-336).
func (u *Unit) CheckRevertPreconditions(ctx context.Context, p contract.Plan, r contract.Receipt, resuming bool, completedSteps []string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("check revert preconditions: %w", err)
	}
	if p.Unit != contract.UnitIndexing || r.Unit != contract.UnitIndexing || !isRevertibleOutcome(r.Outcome) {
		return fmt.Errorf("%w: invalid revert plan or receipt", ErrPlanMismatch)
	}
	if p.StagedInputs == nil || len(p.StagedInputs.Files) == 0 {
		return fmt.Errorf("%w: revert plan missing staged state files", ErrPlanMismatch)
	}
	stagedFirst, ok := p.StagedInputs.Files[u.FirstReceiptPath()]
	if !ok || len(stagedFirst) == 0 {
		return fmt.Errorf("%w: staged revert bundle missing first-apply receipt", ErrPlanMismatch)
	}
	rec, err := decodeFirstReceiptStrict(stagedFirst, u.FirstReceiptPath())
	if err != nil {
		return err
	}
	stagedMS, hadStagedMS := p.StagedInputs.Files[u.ManagedStatePath()]
	var ms *ManagedState
	if hadStagedMS {
		ms, err = decodeManagedStateStrict(stagedMS, u.ManagedStatePath())
		if err != nil {
			return err
		}
	}

	var step1Name string
	switch rec.Mode {
	case ModeDedicatedVolume, ModeCreateVolume:
		step1Name = revertStepRestoreState
	case ModeNoVolumeHandover:
		step1Name = revertStepRemoveMarkers
	default:
		return fmt.Errorf("%w: unsupported receipt mode %q", ErrCorruptReceipt, rec.Mode)
	}
	done := func(step string) bool { return slices.Contains(completedSteps, step) }
	step1Done := resuming && done(step1Name)
	step2Done := step1Done && done(revertStepRemoveManagedState)

	liveFirst, firstExists, err := u.readRawStateFile(u.FirstReceiptPath())
	if err != nil {
		return err
	}
	liveMS, msExists, err := u.readRawStateFile(u.ManagedStatePath())
	if err != nil {
		return err
	}

	// Reject any newly appearing unstaged ManagedState ledger unconditionally
	// (even on resume) so unstaged keys or marker deletions are never accepted (H14).
	if !hadStagedMS && msExists {
		return fmt.Errorf("%w: unexpected unstaged managed state ledger present (stale approval)", ErrPlanMismatch)
	}
	if hadStagedMS && msExists && !bytes.Equal(liveMS, stagedMS) {
		return fmt.Errorf("%w: managed state diverged from staged revert bundle (stale approval)", ErrPlanMismatch)
	}
	// Missing ManagedState is allowed ONLY when resuming after step 1 durably completed!
	if hadStagedMS && !msExists && !step1Done {
		return fmt.Errorf("%w: managed state missing before undo step %q completed", ErrPlanMismatch, step1Name)
	}

	// Missing FirstReceipt is allowed ONLY when resuming after step 1 and step 2 durably completed!
	if !firstExists {
		if !step2Done || msExists {
			return fmt.Errorf("%w: first-apply receipt missing before prior undo steps completed", ErrFirstReceiptMissing)
		}
	} else if !bytes.Equal(liveFirst, stagedFirst) {
		return fmt.Errorf("%w: first-apply receipt changed since revert preview (stale approval)", ErrPlanMismatch)
	}

	if !step1Done {
		switch rec.Mode {
		case ModeDedicatedVolume, ModeCreateVolume:
			if _, err := darwin.VerifyVolumeIdentity(ctx, rec.VolumeIdentity.Volume, rec.VolumeIdentity.Container, rec.VolumeIdentity.VolumeUUID, u.apfsOptions()); err != nil {
				return fmt.Errorf("verify volume identity for revert %s: %w", rec.VolumeIdentity.Volume, err)
			}
		case ModeNoVolumeHandover:
			handles, err := u.validateAndOpenMarkersForRevert(rec, ms)
			if err != nil {
				return err
			}
			for _, h := range handles {
				h.close()
			}
		}
	}

	u.mu.Lock()
	u.revertActive = true
	u.revertResuming = resuming
	u.revertCompleted = slices.Clone(completedSteps)
	u.revertHadStagedMS = hadStagedMS
	u.revertStagedFirst = bytes.Clone(stagedFirst)
	u.revertStagedMS = bytes.Clone(stagedMS)
	u.mu.Unlock()
	return nil
}

// Revert restores Spotlight, `.fseventsd/no_log` and Time Machine exclusion (or
// kit-owned `.noindex` markers in no-volume mode) ONLY for the settings this
// unit managed, back to the exact state recorded before first touch. It is
// retry-safe and idempotent across process crashes: each undo step is durably
// recorded via the transaction step tracker, a pending fseventsd restart is
// durably persisted and replayed, and receipts are removed only after restored
// state is verified (B4, B5, H3, H4, H6, H9, H14, M3).
func (u *Unit) Revert(ctx context.Context, tx contract.Tx, r contract.Receipt) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("revert indexing: %w", err)
	}
	if r.Unit != contract.UnitIndexing || !isRevertibleOutcome(r.Outcome) {
		return fmt.Errorf("%w: revert requires a verified or deferred indexing receipt", ErrInvalidConfig)
	}

	tracker, _ := tx.(revertStepTracker)
	u.mu.RLock()
	revertActive := u.revertActive
	resuming := u.revertResuming
	stagedFirst := bytes.Clone(u.revertStagedFirst)
	stagedMS := bytes.Clone(u.revertStagedMS)
	hadStagedMS := u.revertHadStagedMS
	completed := slices.Clone(u.revertCompleted)
	u.mu.RUnlock()
	if tracker != nil {
		completed = tracker.CompletedSteps()
	}
	isDone := func(step string) bool { return slices.Contains(completed, step) }
	markDone := func(step string) error {
		if tracker != nil {
			if err := tracker.CompleteStep(ctx, step); err != nil {
				return fmt.Errorf("complete revert step %q: %w", step, err)
			}
			completed = tracker.CompletedSteps()
			return nil
		}
		if !slices.Contains(completed, step) {
			completed = append(completed, step)
		}
		return nil
	}

	var (
		rec   *FirstApplyReceipt
		ms    *ManagedState
		hasMS bool
		err   error
	)
	if revertActive && len(stagedFirst) > 0 {
		rec, err = decodeFirstReceiptStrict(stagedFirst, u.FirstReceiptPath())
		if err != nil {
			return err
		}
		if hadStagedMS {
			ms, err = decodeManagedStateStrict(stagedMS, u.ManagedStatePath())
			if err != nil {
				return err
			}
			hasMS = true
		}
	} else {
		var exists bool
		rec, exists, err = u.readFirstReceipt()
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: %s", ErrFirstReceiptMissing, u.FirstReceiptPath())
		}
		ms, hasMS, err = u.readManagedState()
		if err != nil {
			return err
		}
	}

	switch rec.Mode {
	case ModeDedicatedVolume, ModeCreateVolume:
		if !isDone(revertStepRestoreState) {
			if rec.StateSnapshot == nil {
				return fmt.Errorf("%w: first-apply receipt missing pre-apply state snapshot", ErrCorruptReceipt)
			}
			managedKeys := effectiveManagedKeysFrom(rec, ms, hasMS)
			firstMeta, err := darwin.InspectSnapshot(*rec.StateSnapshot)
			if err != nil {
				return fmt.Errorf("inspect first-apply receipt snapshot: %w", err)
			}
			var firstKeys, addedKeys []contract.StateKey
			for _, k := range managedKeys {
				if slices.Contains(firstMeta.ManagedKeys, k) {
					firstKeys = append(firstKeys, k)
				} else {
					addedKeys = append(addedKeys, k)
				}
			}

			// Resolve EVERY added key's exact first-touch baseline BEFORE mutating anything (H9).
			addedSnapshots := make(map[contract.StateKey]contract.Snapshot, len(addedKeys))
			for _, k := range addedKeys {
				snap, found := lookupAddedBaseline(ms, hasMS, k)
				if !found {
					return fmt.Errorf("%w: missing baseline snapshot for key %q added in later apply", ErrCorruptReceipt, k)
				}
				addedSnapshots[k] = snap
			}

			// Replay any pending FSEvents daemon restart recorded before a crash (H4).
			forceRestart := false
			if prog, hasProg, progErr := u.readRevertProgress(); progErr != nil {
				return progErr
			} else if hasProg && prog.PendingFSEventsRestart &&
				prog.VolumeIdentity.Volume == rec.VolumeIdentity.Volume &&
				strings.EqualFold(prog.VolumeIdentity.VolumeUUID, rec.VolumeIdentity.VolumeUUID) {
				forceRestart = true
			}

			prov := u.scopedProviderFor(rec.VolumeIdentity.Volume, rec.VolumeIdentity.Container, rec.VolumeIdentity.VolumeUUID, managedKeys)
			restoreOpts := darwin.RestoreOptions{
				ManagedKeys:          firstKeys,
				ForceFSEventsRestart: forceRestart,
				BeforeFSEventsMutation: func() error {
					return u.writeRevertProgress(rec.VolumeIdentity, true)
				},
			}
			if len(firstKeys) > 0 || forceRestart {
				if err := prov.RestoreWithOptions(ctx, *rec.StateSnapshot, restoreOpts); err != nil {
					return fmt.Errorf("restore pre-first-apply indexing state on %s: %w", rec.VolumeIdentity.Volume, err)
				}
			}
			for _, k := range addedKeys {
				snap := addedSnapshots[k]
				if err := prov.RestoreWithOptions(ctx, snap, darwin.RestoreOptions{
					ManagedKeys: []contract.StateKey{k},
				}); err != nil {
					return fmt.Errorf("restore added indexing key %q on %s: %w", k, rec.VolumeIdentity.Volume, err)
				}
			}

			// Verify restored state BEFORE recording step completion or removing receipts (H4, H9, H14).
			if len(firstKeys) > 0 {
				if err := prov.VerifyRestored(ctx, *rec.StateSnapshot, firstKeys); err != nil {
					return fmt.Errorf("verify restored indexing state on %s: %w", rec.VolumeIdentity.Volume, err)
				}
			}
			for _, k := range addedKeys {
				snap := addedSnapshots[k]
				if err := prov.VerifyRestored(ctx, snap, []contract.StateKey{k}); err != nil {
					return fmt.Errorf("verify restored added indexing key %q on %s: %w", k, rec.VolumeIdentity.Volume, err)
				}
			}
			if err := u.removeStateFile(u.revertProgressPath()); err != nil {
				return fmt.Errorf("clear revert progress after verified restore: %w", err)
			}
			if err := markDone(revertStepRestoreState); err != nil {
				return fmt.Errorf("record completed revert step %s: %w", revertStepRestoreState, err)
			}
		}

	case ModeNoVolumeHandover:
		if !isDone(revertStepRemoveMarkers) {
			// Phase 1: validate EVERY recorded marker across both state files and open
			// verified parent + file descriptors BEFORE deleting ANY file (B5, H18).
			handles, err := u.validateAndOpenMarkersForRevert(rec, ms)
			if err != nil {
				return err
			}
			defer func() {
				for _, h := range handles {
					h.close()
				}
			}()
			// Phase 2: descriptor-relative, identity-safe, no-follow deletion of verified markers.
			for _, h := range handles {
				if !h.present {
					continue
				}
				if u.opts.BeforeNoIndexUnlink != nil {
					u.opts.BeforeNoIndexUnlink(h.id.Path)
				}
				if err := h.unlinkVerified(); err != nil {
					return fmt.Errorf("remove verified kit cache marker %s: %w", h.id.Path, err)
				}
				tx.Emit(contract.Event{
					Step: contract.StepRevert,
					Kind: contract.EventChange,
					Data: map[contract.DataKey]string{
						contract.DataPath:   h.id.Path,
						contract.DataAction: string(contract.ActionRemove),
					},
				})
			}
			if err := markDone(revertStepRemoveMarkers); err != nil {
				return fmt.Errorf("record completed revert step %s: %w", revertStepRemoveMarkers, err)
			}
		}
	default:
		return fmt.Errorf("%w: unsupported receipt mode %q", ErrCorruptReceipt, rec.Mode)
	}

	if !isDone(revertStepRemoveManagedState) {
		if err := tx.Remove(ctx, u.ManagedStatePath()); err != nil {
			return fmt.Errorf("remove managed state ledger after revert: %w", err)
		}
		if err := markDone(revertStepRemoveManagedState); err != nil {
			return fmt.Errorf("record completed revert step %s: %w", revertStepRemoveManagedState, err)
		}
	}
	if !isDone(revertStepRemoveFirstReceipt) {
		if err := tx.Remove(ctx, u.FirstReceiptPath()); err != nil {
			return fmt.Errorf("remove first-apply receipt after revert: %w", err)
		}
		if err := markDone(revertStepRemoveFirstReceipt); err != nil {
			return fmt.Errorf("record completed revert step %s: %w", revertStepRemoveFirstReceipt, err)
		}
	}
	_ = resuming
	return nil
}

func lookupAddedBaseline(ms *ManagedState, hasMS bool, key contract.StateKey) (contract.Snapshot, bool) {
	if !hasMS || ms == nil {
		return contract.Snapshot{}, false
	}
	if snap, ok := ms.AddedBaselines[key]; ok {
		if meta, err := darwin.InspectSnapshot(snap); err == nil && slices.Contains(meta.ManagedKeys, key) {
			return snap, true
		}
	}
	if ms.AddedBaseline != nil {
		if meta, err := darwin.InspectSnapshot(*ms.AddedBaseline); err == nil && slices.Contains(meta.ManagedKeys, key) {
			return *ms.AddedBaseline, true
		}
	}
	return contract.Snapshot{}, false
}

// Status reports whether the indexing unit is currently applied and lists any
// drift across ALL managed settings (FSEvents, Spotlight, .Spotlight-V100, and
// Time Machine exclusion, or kit-owned `.noindex` markers) (M3).
func (u *Unit) Status(ctx context.Context) (contract.Status, error) {
	if err := ctx.Err(); err != nil {
		return contract.Status{}, fmt.Errorf("status indexing: %w", err)
	}
	st := contract.Status{Unit: contract.UnitIndexing, Drift: []string{}}
	rec, exists, err := u.readFirstReceipt()
	if err != nil {
		return st, err
	}
	if !exists {
		return st, nil
	}
	st.Applied = true
	switch rec.Mode {
	case ModeDedicatedVolume, ModeCreateVolume:
		if _, err := darwin.VerifyVolumeIdentity(ctx, rec.VolumeIdentity.Volume, rec.VolumeIdentity.Container, rec.VolumeIdentity.VolumeUUID, u.apfsOptions()); err != nil {
			st.Drift = append(st.Drift, err.Error())
			return st, nil
		}
		managedKeys, err := u.effectiveManagedKeys(rec)
		if err != nil {
			return st, err
		}
		prov := u.scopedProviderFor(rec.VolumeIdentity.Volume, rec.VolumeIdentity.Container, rec.VolumeIdentity.VolumeUUID, managedKeys)

		if slices.Contains(managedKeys, darwin.IndexingKeyFSEventsNoLog) {
			fsState, err := prov.Read(ctx, darwin.IndexingKeyFSEventsNoLog)
			if err != nil {
				return st, fmt.Errorf("status FSEvents no_log: %w", err)
			}
			if fsState.Value != darwin.FSEventsNoLogPresent {
				st.Drift = append(st.Drift, ".fseventsd/no_log missing on "+rec.VolumeIdentity.Volume)
			}
		}
		if slices.Contains(managedKeys, darwin.IndexingKeySpotlight) {
			spotState, err := prov.Read(ctx, darwin.IndexingKeySpotlight)
			if err != nil {
				return st, fmt.Errorf("status Spotlight: %w", err)
			}
			if spotState.Value != darwin.SpotlightOff {
				st.Drift = append(st.Drift, "Spotlight indexing is enabled on "+rec.VolumeIdentity.Volume)
			}
			storeExists, err := darwin.CheckSpotlightStore(rec.VolumeIdentity.Volume, u.opts.Root)
			if err != nil {
				return st, fmt.Errorf("status Spotlight store: %w", err)
			}
			if storeExists {
				st.Drift = append(st.Drift, ".Spotlight-V100 index store present on "+rec.VolumeIdentity.Volume)
			}
		}
		if slices.Contains(managedKeys, darwin.IndexingKeyTimeMachineExclusion) {
			tmHasDest, err := darwin.HasTimeMachineDestination(ctx, u.runner(), u.opts.TmutilBin)
			if err != nil {
				return st, fmt.Errorf("status Time Machine destinations: %w", err)
			}
			if !tmHasDest {
				st.Drift = append(st.Drift, "Time Machine destination is no longer configured for "+rec.VolumeIdentity.Volume)
			} else {
				tmState, err := prov.Read(ctx, darwin.IndexingKeyTimeMachineExclusion)
				if err != nil {
					return st, fmt.Errorf("status Time Machine exclusion: %w", err)
				}
				if tmState.Value != darwin.TimeMachineExcluded {
					st.Drift = append(st.Drift, "Time Machine exclusion missing on "+rec.VolumeIdentity.Volume)
				}
			}
		}
	case ModeNoVolumeHandover:
		markers, err := u.allCreatedNoIndex(rec)
		if err != nil {
			return st, err
		}
		for _, p := range markers {
			if !u.hostFileExists(p) {
				st.Drift = append(st.Drift, p+" missing")
			}
		}
	}
	return st, nil
}

func (u *Unit) effectiveManagedKeys(rec *FirstApplyReceipt) ([]contract.StateKey, error) {
	ms, hasMS, err := u.readManagedState()
	if err != nil {
		return nil, err
	}
	return effectiveManagedKeysFrom(rec, ms, hasMS), nil
}

func effectiveManagedKeysFrom(rec *FirstApplyReceipt, ms *ManagedState, hasMS bool) []contract.StateKey {
	if hasMS && ms != nil && len(ms.ManagedKeys) > 0 {
		return slices.Clone(ms.ManagedKeys)
	}
	if len(rec.ManagedKeys) > 0 {
		return slices.Clone(rec.ManagedKeys)
	}
	if rec.StateSnapshot != nil {
		meta, err := darwin.InspectSnapshot(*rec.StateSnapshot)
		if err == nil && len(meta.ManagedKeys) > 0 {
			return meta.ManagedKeys
		}
	}
	return darwin.AllIndexingStateKeys()
}

func (u *Unit) allCreatedNoIndex(rec *FirstApplyReceipt) ([]string, error) {
	out := slices.Clone(rec.CreatedNoIndex)
	ms, hasMS, err := u.readManagedState()
	if err != nil {
		return nil, err
	}
	if hasMS {
		out = append(out, ms.CreatedNoIndex...)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func (u *Unit) storePlan(rp resolvedPlan, rep PlanReport, setActive bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.plans == nil {
		u.plans = make(map[contract.PlanID]resolvedPlan)
	}
	u.plans[rp.id] = rp
	if setActive {
		u.activePlanID = rp.id
		u.lastReport = rep
	}
}

func (u *Unit) runner() platform.CommandRunner {
	if u.opts.Runner != nil {
		return u.opts.Runner
	}
	return platform.OSCommandRunner{}
}

func (u *Unit) apfsOptions() darwin.APFSOptions {
	return darwin.APFSOptions{
		Runner:      u.runner(),
		DiskutilBin: u.opts.DiskutilBin,
		Root:        u.opts.Root,
	}
}

func (u *Unit) fileProviderOptions() darwin.FileProviderOptions {
	return darwin.FileProviderOptions{
		Runner:             u.runner(),
		FileProviderCtlBin: u.opts.FileProviderCtlBin,
		Root:               u.opts.Root,
		MaxDepth:           u.opts.FileProviderMaxDepth,
		MaxEntries:         u.opts.FileProviderMaxEntries,
	}
}

func (u *Unit) hostPath(abs string) string {
	if u.opts.Root == "" {
		return abs
	}
	return filepath.Join(u.opts.Root, abs)
}

func (u *Unit) hostFileExists(abs string) bool {
	_, err := os.Lstat(u.hostPath(abs))
	return err == nil
}

func (u *Unit) ensureStateDir() error {
	dir := filepath.Dir(u.hostPath(u.FirstReceiptPath()))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("prepare indexing state dir %s: %w", filepath.Dir(u.FirstReceiptPath()), err)
	}
	return nil
}

type parsedConfig struct {
	purpose          registry.PresetPurpose
	tier             registry.PresetTier
	mode             string
	keepSpotlight    bool
	volumePath       string
	volumeConfirmed  bool
	createVolume     bool
	createVolumeName string
	devFolders       []string
	workspaceDir     string
	kitCacheDirs     []string
	nonDefaults      []contract.ConfigKey
}

func (u *Unit) parseInputs(cfg map[contract.ConfigKey]string, presets registry.Presets) (parsedConfig, error) {
	out := parsedConfig{
		purpose:          presets.DefaultPurpose,
		tier:             presets.DefaultTier,
		mode:             presets.Defaults.Indexing.MacOSDevelopmentVolumes,
		keepSpotlight:    presets.Defaults.Indexing.KeepSpotlight,
		createVolumeName: defaultNewVolumeName,
		nonDefaults:      []contract.ConfigKey{},
	}

	if v := strings.TrimSpace(cfg[KeyPresetPurpose]); v != "" {
		p := registry.PresetPurpose(v)
		if !p.Valid() {
			return parsedConfig{}, fmt.Errorf("%w: unknown %s=%q", ErrInvalidConfig, KeyPresetPurpose, v)
		}
		out.purpose = p
	}
	if v := strings.TrimSpace(cfg[KeyPresetTier]); v != "" {
		t := registry.PresetTier(v)
		if !t.Valid() {
			return parsedConfig{}, fmt.Errorf("%w: unknown %s=%q", ErrInvalidConfig, KeyPresetTier, v)
		}
		out.tier = t
	}
	if v := strings.TrimSpace(cfg[KeyMacOSDevelopmentVolumes]); v != "" {
		if v != ModeVolumesOff && v != ModeVolumesOn {
			return parsedConfig{}, fmt.Errorf("%w: %s must be %q or %q, got %q", ErrInvalidConfig, KeyMacOSDevelopmentVolumes, ModeVolumesOff, ModeVolumesOn, v)
		}
		out.mode = v
		if v != presets.Defaults.Indexing.MacOSDevelopmentVolumes {
			out.nonDefaults = append(out.nonDefaults, KeyMacOSDevelopmentVolumes)
		}
	}
	if v := strings.TrimSpace(cfg[KeyKeepSpotlight]); v != "" {
		b, err := parseBoolSetting(KeyKeepSpotlight, v)
		if err != nil {
			return parsedConfig{}, err
		}
		out.keepSpotlight = b
		if b != presets.Defaults.Indexing.KeepSpotlight {
			out.nonDefaults = append(out.nonDefaults, KeyKeepSpotlight)
		}
	}
	if v := strings.TrimSpace(cfg[KeyVolumePath]); v != "" {
		out.volumePath = v
	}
	if v := strings.TrimSpace(cfg[KeyVolumeConfirmed]); v != "" {
		b, err := parseBoolSetting(KeyVolumeConfirmed, v)
		if err != nil {
			return parsedConfig{}, err
		}
		out.volumeConfirmed = b
	}
	if v := strings.TrimSpace(cfg[KeyCreateVolume]); v != "" {
		b, err := parseBoolSetting(KeyCreateVolume, v)
		if err != nil {
			return parsedConfig{}, err
		}
		out.createVolume = b
	}
	if v := strings.TrimSpace(cfg[KeyCreateVolumeName]); v != "" {
		out.createVolumeName = v
	}
	if v := strings.TrimSpace(cfg[KeyWorkspaceDir]); v != "" {
		clean, err := validateCleanAbsDir(KeyWorkspaceDir, v)
		if err != nil {
			return parsedConfig{}, err
		}
		out.workspaceDir = clean
	}
	if v := strings.TrimSpace(cfg[KeyDevFolders]); v != "" {
		dirs, err := parseDirList(KeyDevFolders, v)
		if err != nil {
			return parsedConfig{}, err
		}
		out.devFolders = dirs
	}
	if v := strings.TrimSpace(cfg[KeyKitCacheDirs]); v != "" {
		dirs, err := parseDirList(KeyKitCacheDirs, v)
		if err != nil {
			return parsedConfig{}, err
		}
		for _, d := range dirs {
			if err := u.validateKitCacheDir(d, out.devFolders, out.workspaceDir); err != nil {
				return parsedConfig{}, err
			}
		}
		out.kitCacheDirs = dirs
	}
	return out, nil
}

func parseBoolSetting(key contract.ConfigKey, raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case boolTrue:
		return true, nil
	case boolFalse:
		return false, nil
	default:
		return false, fmt.Errorf("%w: %s must be %q or %q, got %q", ErrInvalidConfig, key, boolTrue, boolFalse, raw)
	}
}

func validateCleanAbsDir(key contract.ConfigKey, raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: %s contains NUL byte", ErrInvalidConfig, key)
	}
	clean := filepath.Clean(raw)
	if !filepath.IsAbs(clean) || clean == "/" {
		return "", fmt.Errorf("%w: %s=%q must be a non-root absolute path", ErrInvalidConfig, key, raw)
	}
	return clean, nil
}

func parseDirList(key contract.ConfigKey, raw string) ([]string, error) {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		clean, err := validateCleanAbsDir(key, trimmed)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, clean) {
			out = append(out, clean)
		}
	}
	return out, nil
}

func pathsOverlap(a, b string) bool {
	la := strings.ToLower(filepath.Clean(a))
	lb := strings.ToLower(filepath.Clean(b))
	return la == lb || strings.HasPrefix(la, lb+"/") || strings.HasPrefix(lb, la+"/")
}

func (u *Unit) resolveDeepestExistingPath(logicalPath string) string {
	host := filepath.Clean(u.hostPath(logicalPath))
	var suffix []string
	cur := host
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			if len(suffix) == 0 {
				return resolved
			}
			slices.Reverse(suffix)
			return filepath.Join(append([]string{resolved}, suffix...)...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return host
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

func (u *Unit) ancestorFileIDs(logicalPath string) map[platform.FileID]bool {
	out := map[platform.FileID]bool{}
	host := filepath.Clean(u.hostPath(logicalPath))
	rootBound := "/"
	if u.opts.Root != "" {
		rootBound = filepath.Clean(u.opts.Root)
	}
	for cur := host; ; cur = filepath.Dir(cur) {
		var st unix.Stat_t
		if err := unix.Stat(cur, &st); err == nil {
			out[platform.FileIDFromStat(st)] = true
		}
		if cur == rootBound || cur == "/" || filepath.Dir(cur) == cur {
			break
		}
	}
	return out
}

func (u *Unit) pathsOverlapOnFS(a, b string) bool {
	if pathsOverlap(a, b) {
		return true
	}
	realA := u.resolveDeepestExistingPath(a)
	realB := u.resolveDeepestExistingPath(b)
	if pathsOverlap(realA, realB) {
		return true
	}
	// Check whether b's filesystem object is an ancestor of a, or a's is an ancestor of b.
	var stA, stB unix.Stat_t
	hasA := unix.Stat(u.hostPath(a), &stA) == nil
	hasB := unix.Stat(u.hostPath(b), &stB) == nil
	if hasA {
		idA := platform.FileIDFromStat(stA)
		if u.ancestorFileIDs(b)[idA] {
			return true
		}
	}
	if hasB {
		idB := platform.FileIDFromStat(stB)
		if u.ancestorFileIDs(a)[idB] {
			return true
		}
	}
	return false
}

func (u *Unit) validateKitCacheDir(dir string, devFolders []string, workspaceDir string) error {
	if err := validateKitCacheDir(dir, devFolders, workspaceDir, u.opts.AllowedKitCacheRoots); err != nil {
		return err
	}
	if workspaceDir != "" && u.pathsOverlapOnFS(dir, workspaceDir) {
		return fmt.Errorf("%w: kit cache dir %q overlaps user workspace %q on filesystem", ErrInvalidConfig, dir, workspaceDir)
	}
	for _, dev := range devFolders {
		if u.pathsOverlapOnFS(dir, dev) {
			return fmt.Errorf("%w: kit cache dir %q overlaps user development folder %q on filesystem", ErrInvalidConfig, dir, dev)
		}
	}
	// Refuse any cache directory or existing ancestor where non-owner users
	// could replace or edit `.noindex` markers (H18).
	if err := u.checkTrustedCacheDirOrAncestor(dir); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	return nil
}

func (u *Unit) createNoIndexMarkerNoReplace(ctx context.Context, tx contract.Tx, logicalPath string) (MarkerIdentity, bool, error) {
	parentLogical := filepath.Dir(logicalPath)
	parentDir, err := u.openTrustedCacheDir(parentLogical)
	if err != nil {
		return MarkerIdentity{}, false, fmt.Errorf("open cache dir %s: %w", parentLogical, err)
	}
	defer func() { _ = parentDir.Close() }()
	parentHost := parentDir.Name()

	var parentSt unix.Stat_t
	if err := unix.Fstat(int(parentDir.Fd()), &parentSt); err != nil {
		return MarkerIdentity{}, false, fmt.Errorf("fstat cache dir %s: %w", parentLogical, err)
	}
	if parentSt.Mode&unix.S_IFMT != unix.S_IFDIR {
		return MarkerIdentity{}, false, fmt.Errorf("%w: %s is not a directory", ErrInvalidConfig, parentLogical)
	}

	var existingSt unix.Stat_t
	if err := unix.Fstatat(int(parentDir.Fd()), noIndexFileName, &existingSt, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if existingSt.Mode&unix.S_IFMT != unix.S_IFREG {
			return MarkerIdentity{}, false, fmt.Errorf("%w: existing %s is not a regular file", ErrInvalidConfig, logicalPath)
		}
		return MarkerIdentity{}, false, nil
	} else if !errors.Is(err, unix.ENOENT) {
		return MarkerIdentity{}, false, fmt.Errorf("stat %s: %w", logicalPath, err)
	}

	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return MarkerIdentity{}, false, fmt.Errorf("temp name for %s: %w", logicalPath, err)
	}
	tmpName := ".noindex.wskit-" + hex.EncodeToString(rnd[:])
	tmpFD, err := unix.Openat(int(parentDir.Fd()), tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(noIndexMode))
	if err != nil {
		return MarkerIdentity{}, false, fmt.Errorf("create temp marker %s: %w", tmpName, err)
	}
	tmpFile := os.NewFile(uintptr(tmpFD), filepath.Join(parentHost, tmpName))
	bestEffortCleanup := func() { _ = unix.Unlinkat(int(parentDir.Fd()), tmpName, 0) }
	unlinkTemp := func() error {
		var uErr error
		if u.opts.UnlinkNoIndexTemp != nil {
			uErr = u.opts.UnlinkNoIndexTemp(int(parentDir.Fd()), tmpName)
		} else {
			uErr = unix.Unlinkat(int(parentDir.Fd()), tmpName, 0)
		}
		if uErr != nil && !errors.Is(uErr, unix.ENOENT) {
			return fmt.Errorf("unlink %s: %w", tmpName, uErr)
		}
		return nil
	}
	syncParent := func() error {
		if u.opts.SyncNoIndexDir != nil {
			return u.opts.SyncNoIndexDir(parentDir)
		}
		return parentDir.Sync()
	}
	if err := tmpFile.Chmod(noIndexMode); err != nil {
		_ = tmpFile.Close()
		bestEffortCleanup()
		return MarkerIdentity{}, false, fmt.Errorf("chmod temp marker %s: %w", logicalPath, err)
	}
	var fileSt unix.Stat_t
	if err := unix.Fstat(int(tmpFile.Fd()), &fileSt); err != nil {
		_ = tmpFile.Close()
		bestEffortCleanup()
		return MarkerIdentity{}, false, fmt.Errorf("fstat temp marker %s: %w", logicalPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		bestEffortCleanup()
		return MarkerIdentity{}, false, fmt.Errorf("fsync temp marker %s: %w", logicalPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		bestEffortCleanup()
		return MarkerIdentity{}, false, fmt.Errorf("close temp marker %s: %w", logicalPath, err)
	}

	parentID := platform.FileIDFromStat(parentSt)
	fileID := platform.FileIDFromStat(fileSt)
	emptyDigest := strDigest("")

	// Record the brand-new kit inode and staging temp name in the engine
	// manifest BEFORE Linkat so a crash before OR right after Linkat rolls
	// back BOTH links cleanly, while a concurrent creator winning Linkat has
	// a different inode and is never touched by rollback (B6, M9).
	recorder, hasRecorder := tx.(createdFileRecorder)
	if hasRecorder {
		if err := recorder.RecordCreatedFile(ctx, logicalPath, tmpName, parentID.Dev, parentID.Ino, fileID.Dev, fileID.Ino, 0, emptyDigest); err != nil {
			bestEffortCleanup()
			return MarkerIdentity{}, false, fmt.Errorf("record created marker identity %s: %w", logicalPath, err)
		}
	}

	if u.opts.BeforeNoIndexCreate != nil {
		u.opts.BeforeNoIndexCreate(logicalPath)
	}
	linkErr := unix.Linkat(int(parentDir.Fd()), tmpName, int(parentDir.Fd()), noIndexFileName, 0)
	if linkErr == nil && u.opts.AfterNoIndexLink != nil {
		u.opts.AfterNoIndexLink(logicalPath)
	}
	if errors.Is(linkErr, unix.EEXIST) {
		if err := unlinkTemp(); err != nil {
			return MarkerIdentity{}, false, fmt.Errorf("remove temp marker %s after concurrent create: %w", tmpName, err)
		}
		if err := syncParent(); err != nil {
			return MarkerIdentity{}, false, fmt.Errorf("fsync cache dir %s after concurrent create: %w", parentLogical, err)
		}
		if hasRecorder {
			if err := recorder.UnrecordCreatedFile(ctx, logicalPath, fileID.Dev, fileID.Ino); err != nil {
				return MarkerIdentity{}, false, fmt.Errorf("unrecord temp marker %s: %w", logicalPath, err)
			}
		}
		// Concurrent creator won; verify it is a regular file and leave it untouched without recording ownership (H12, B6).
		if err := unix.Fstatat(int(parentDir.Fd()), noIndexFileName, &existingSt, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return MarkerIdentity{}, false, fmt.Errorf("re-stat concurrent %s: %w", logicalPath, err)
		}
		if existingSt.Mode&unix.S_IFMT != unix.S_IFREG {
			return MarkerIdentity{}, false, fmt.Errorf("%w: concurrent %s is not a regular file", ErrInvalidConfig, logicalPath)
		}
		return MarkerIdentity{}, false, nil
	}
	if linkErr != nil {
		if err := unlinkTemp(); err != nil {
			return MarkerIdentity{}, false, fmt.Errorf("link %s: %w (remove temp %s: %w)", logicalPath, linkErr, tmpName, err)
		}
		if err := syncParent(); err != nil {
			return MarkerIdentity{}, false, fmt.Errorf("link %s: %w (fsync cache dir %s: %w)", logicalPath, linkErr, parentLogical, err)
		}
		if hasRecorder {
			_ = recorder.UnrecordCreatedFile(ctx, logicalPath, fileID.Dev, fileID.Ino)
		}
		return MarkerIdentity{}, false, fmt.Errorf("link %s: %w", logicalPath, linkErr)
	}
	// Unlink the temporary link and fsync the cache directory BEFORE clearing
	// TempName from the manifest so any cleanup error or lost directory update
	// retains both identities for rollback without weakening foreign-link
	// protection (M9).
	if err := unlinkTemp(); err != nil {
		return MarkerIdentity{}, false, fmt.Errorf("remove temp marker %s: %w", tmpName, err)
	}
	if err := syncParent(); err != nil {
		return MarkerIdentity{}, false, fmt.Errorf("fsync cache dir %s: %w", parentLogical, err)
	}
	if hasRecorder {
		if err := recorder.RecordCreatedFile(ctx, logicalPath, "", parentID.Dev, parentID.Ino, fileID.Dev, fileID.Ino, 0, emptyDigest); err != nil {
			return MarkerIdentity{}, false, fmt.Errorf("clear created marker temp name %s: %w", logicalPath, err)
		}
	}
	return MarkerIdentity{
		Path:      logicalPath,
		ParentDev: parentID.Dev,
		ParentIno: parentID.Ino,
		FileDev:   fileID.Dev,
		FileIno:   fileID.Ino,
		Size:      0,
		SHA256:    emptyDigest,
	}, true, nil
}

type verifiedMarkerHandle struct {
	id        MarkerIdentity
	parentDir *os.File
	file      *os.File
	present   bool
}

func (h *verifiedMarkerHandle) close() {
	if h.file != nil {
		_ = h.file.Close()
		h.file = nil
	}
	if h.parentDir != nil {
		_ = h.parentDir.Close()
		h.parentDir = nil
	}
}

func verifyTrustedParentAndFileStat(pst, fst unix.Stat_t, id MarkerIdentity) error {
	euid := os.Geteuid()
	puid := int(pst.Uid)
	if (euid == 0 && puid != 0) || (euid != 0 && puid != 0 && puid != euid) {
		return fmt.Errorf("%w: parent dir of %s has untrusted owner uid %d", ErrUntrustedState, id.Path, puid)
	}
	if pst.Mode&0o022 != 0 {
		return fmt.Errorf("%w: parent dir of %s is group/world writable (%04o)", ErrUntrustedState, id.Path, pst.Mode&0o7777)
	}
	pid := platform.FileIDFromStat(pst)
	if pid.Dev != id.ParentDev || pid.Ino != id.ParentIno {
		return fmt.Errorf("%w: parent dir changed identity for %s", ErrCorruptReceipt, id.Path)
	}
	fuid := int(fst.Uid)
	if (euid == 0 && fuid != 0) || (euid != 0 && fuid != 0 && fuid != euid) {
		return fmt.Errorf("%w: marker %s has untrusted owner uid %d", ErrUntrustedState, id.Path, fuid)
	}
	if fst.Mode&0o022 != 0 {
		return fmt.Errorf("%w: marker %s is group/world writable (%04o)", ErrUntrustedState, id.Path, fst.Mode&0o7777)
	}
	fid := platform.FileIDFromStat(fst)
	if fst.Mode&unix.S_IFMT != unix.S_IFREG || fst.Nlink != 1 || fid.Dev != id.FileDev || fid.Ino != id.FileIno || fst.Size != id.Size || fst.Size > maxMarkerBytes {
		return fmt.Errorf("%w: %s identity or size changed before removal", ErrCorruptReceipt, id.Path)
	}
	return nil
}

func (h *verifiedMarkerHandle) unlinkVerified() error {
	if !h.present || h.parentDir == nil {
		return nil
	}
	var pst unix.Stat_t
	if err := unix.Fstat(int(h.parentDir.Fd()), &pst); err != nil {
		return fmt.Errorf("re-stat parent of %s before unlink: %w", h.id.Path, err)
	}
	var st unix.Stat_t
	if err := unix.Fstatat(int(h.parentDir.Fd()), noIndexFileName, &st, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		return nil
	} else if err != nil {
		return fmt.Errorf("re-stat %s before unlink: %w", h.id.Path, err)
	}
	if err := verifyTrustedParentAndFileStat(pst, st, h.id); err != nil {
		return err
	}

	// Keep an open descriptor pinning the verified inode through content re-check
	// and Unlinkat so late edits or name replacements are rejected (H18).
	f := h.file
	openedLocally := false
	if f == nil {
		fd, err := unix.Openat(int(h.parentDir.Fd()), noIndexFileName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("open %s before unlink: %w", h.id.Path, err)
		}
		f = os.NewFile(uintptr(fd), filepath.Join(h.parentDir.Name(), noIndexFileName))
		openedLocally = true
		defer func() {
			if openedLocally {
				_ = f.Close()
			}
		}()
	}
	var openSt unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &openSt); err != nil {
		return fmt.Errorf("fstat opened %s before unlink: %w", h.id.Path, err)
	}
	if err := verifyTrustedParentAndFileStat(pst, openSt, h.id); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("seek %s before unlink: %w", h.id.Path, err)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxMarkerBytes+1))
	if err != nil {
		return fmt.Errorf("re-read %s before unlink: %w", h.id.Path, err)
	}
	if int64(len(data)) != h.id.Size || strDigest(string(data)) != h.id.SHA256 {
		return fmt.Errorf("%w: %s content changed before removal", ErrCorruptReceipt, h.id.Path)
	}
	// Final directory-entry identity check while f keeps the inode pinned.
	var stFinal unix.Stat_t
	if err := unix.Fstatat(int(h.parentDir.Fd()), noIndexFileName, &stFinal, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		return nil
	} else if err != nil {
		return fmt.Errorf("final stat %s before unlink: %w", h.id.Path, err)
	}
	if err := verifyTrustedParentAndFileStat(pst, stFinal, h.id); err != nil {
		return err
	}
	if err := unix.Unlinkat(int(h.parentDir.Fd()), noIndexFileName, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("unlink %s: %w", h.id.Path, err)
	}
	if err := h.parentDir.Sync(); err != nil {
		return fmt.Errorf("fsync parent dir after unlinking %s: %w", h.id.Path, err)
	}
	return nil
}

func (u *Unit) unlinkSingleVerifiedMarker(id MarkerIdentity) error {
	dirFile, err := u.openTrustedCacheDir(filepath.Dir(id.Path))
	if err != nil {
		return fmt.Errorf("open parent dir for %s: %w", id.Path, err)
	}
	defer func() { _ = dirFile.Close() }()
	var pst unix.Stat_t
	if err := unix.Fstat(int(dirFile.Fd()), &pst); err != nil {
		return fmt.Errorf("fstat parent dir for %s: %w", id.Path, err)
	}
	pid := platform.FileIDFromStat(pst)
	if pid.Dev != id.ParentDev || pid.Ino != id.ParentIno {
		return fmt.Errorf("%w: parent dir changed for %s", ErrCorruptReceipt, id.Path)
	}
	h := verifiedMarkerHandle{id: id, parentDir: dirFile, present: true}
	return h.unlinkVerified()
}

func (u *Unit) validateAndOpenMarkersForRevert(rec *FirstApplyReceipt, ms *ManagedState) ([]*verifiedMarkerHandle, error) {
	idByPath := map[string]MarkerIdentity{}
	registerSlice := func(markers []MarkerIdentity, allowSupersede bool) error {
		seenLocal := map[string]MarkerIdentity{}
		for _, m := range markers {
			clean := filepath.Clean(m.Path)
			if !filepath.IsAbs(clean) || clean != m.Path {
				return fmt.Errorf("%w: non-canonical marker path %q", ErrCorruptReceipt, m.Path)
			}
			if prevLocal, dup := seenLocal[clean]; dup {
				if prevLocal != m {
					return fmt.Errorf("%w: conflicting marker identity recorded for %q", ErrCorruptReceipt, clean)
				}
				continue
			}
			seenLocal[clean] = m
			if prev, exists := idByPath[clean]; exists && !allowSupersede && prev != m {
				return fmt.Errorf("%w: conflicting marker identity recorded for %q", ErrCorruptReceipt, clean)
			}
			idByPath[clean] = m
		}
		return nil
	}
	if err := registerSlice(rec.CreatedMarkers, false); err != nil {
		return nil, err
	}
	if ms != nil {
		// ManagedState holds the current proven kit-created generation per path,
		// superseding an older moved-aside generation in the immutable first
		// receipt without modifying the first receipt (M7).
		if err := registerSlice(ms.CreatedMarkers, true); err != nil {
			return nil, err
		}
	}

	var allPaths []string
	allPaths = append(allPaths, rec.CreatedNoIndex...)
	if ms != nil {
		allPaths = append(allPaths, ms.CreatedNoIndex...)
	}
	for p := range idByPath {
		allPaths = append(allPaths, p)
	}
	slices.Sort(allPaths)
	allPaths = slices.Compact(allPaths)

	handles := make([]*verifiedMarkerHandle, 0, len(allPaths))
	closeAll := func() {
		for _, h := range handles {
			h.close()
		}
	}

	for _, rawPath := range allPaths {
		clean := filepath.Clean(rawPath)
		if !filepath.IsAbs(clean) || clean != rawPath {
			closeAll()
			return nil, fmt.Errorf("%w: refusing non-canonical marker path %q", ErrCorruptReceipt, rawPath)
		}
		if filepath.Base(clean) != noIndexFileName {
			closeAll()
			return nil, fmt.Errorf("%w: refusing recorded path %q whose basename is not %s", ErrCorruptReceipt, clean, noIndexFileName)
		}
		parentLogical := filepath.Dir(clean)
		if err := u.validateKitCacheDir(parentLogical, rec.DevFolders, rec.WorkspaceDir); err != nil {
			closeAll()
			return nil, fmt.Errorf("%w: recorded marker %q failed cache-root validation: %w", ErrCorruptReceipt, clean, err)
		}
		id, hasID := idByPath[clean]
		if !hasID {
			closeAll()
			return nil, fmt.Errorf("%w: recorded marker %q lacks verified file identity", ErrCorruptReceipt, clean)
		}
		parentDir, err := u.openTrustedCacheDir(parentLogical)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOENT) {
			handles = append(handles, &verifiedMarkerHandle{id: id, present: false})
			continue
		}
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("%w: open trusted marker parent %q: %w", ErrCorruptReceipt, parentLogical, err)
		}
		var pst unix.Stat_t
		if err := unix.Fstat(int(parentDir.Fd()), &pst); err != nil {
			_ = parentDir.Close()
			closeAll()
			return nil, fmt.Errorf("fstat marker parent %q: %w", parentLogical, err)
		}
		pid := platform.FileIDFromStat(pst)
		if pid.Dev != id.ParentDev || pid.Ino != id.ParentIno {
			_ = parentDir.Close()
			closeAll()
			return nil, fmt.Errorf("%w: parent directory %q changed identity since marker creation", ErrCorruptReceipt, parentLogical)
		}

		var fst unix.Stat_t
		if err := unix.Fstatat(int(parentDir.Fd()), noIndexFileName, &fst, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
			_ = parentDir.Close()
			handles = append(handles, &verifiedMarkerHandle{id: id, present: false})
			continue
		} else if err != nil {
			_ = parentDir.Close()
			closeAll()
			return nil, fmt.Errorf("stat marker %q: %w", clean, err)
		}
		if err := verifyTrustedParentAndFileStat(pst, fst, id); err != nil {
			_ = parentDir.Close()
			closeAll()
			return nil, fmt.Errorf("%w: marker %q was replaced or is not the kit-created regular file: %w", ErrCorruptReceipt, clean, err)
		}
		fd, err := unix.Openat(int(parentDir.Fd()), noIndexFileName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
		if err != nil {
			_ = parentDir.Close()
			closeAll()
			return nil, fmt.Errorf("open marker %q for verification: %w", clean, err)
		}
		f := os.NewFile(uintptr(fd), filepath.Join(parentDir.Name(), noIndexFileName))
		var openSt unix.Stat_t
		if err := unix.Fstat(int(f.Fd()), &openSt); err != nil {
			_ = f.Close()
			_ = parentDir.Close()
			closeAll()
			return nil, fmt.Errorf("fstat opened marker %q: %w", clean, err)
		}
		if err := verifyTrustedParentAndFileStat(pst, openSt, id); err != nil {
			_ = f.Close()
			_ = parentDir.Close()
			closeAll()
			return nil, fmt.Errorf("%w: marker %q changed identity or size: %w", ErrCorruptReceipt, clean, err)
		}
		data, err := io.ReadAll(io.LimitReader(f, maxMarkerBytes+1))
		if err != nil {
			_ = f.Close()
			_ = parentDir.Close()
			closeAll()
			return nil, fmt.Errorf("read marker %q for verification: %w", clean, err)
		}
		if int64(len(data)) != id.Size || strDigest(string(data)) != id.SHA256 {
			_ = f.Close()
			_ = parentDir.Close()
			closeAll()
			return nil, fmt.Errorf("%w: marker %q content was modified since creation", ErrCorruptReceipt, clean)
		}
		// Keep f open in the verified handle until unlinkVerified finishes (H18).
		handles = append(handles, &verifiedMarkerHandle{id: id, parentDir: parentDir, file: f, present: true})
	}
	return handles, nil
}

// mergeMarkerIdentities preserves the latest proven MarkerIdentity for each
// path so recreated kit-owned markers supersede moved-aside inodes in
// ManagedState while the first-apply receipt stays immutable (M7).
func mergeMarkerIdentities(in []MarkerIdentity) []MarkerIdentity {
	byPath := make(map[string]MarkerIdentity, len(in))
	paths := make([]string, 0, len(in))
	for _, m := range in {
		if _, exists := byPath[m.Path]; !exists {
			paths = append(paths, m.Path)
		}
		byPath[m.Path] = m
	}
	slices.Sort(paths)
	out := make([]MarkerIdentity, 0, len(paths))
	for _, p := range paths {
		out = append(out, byPath[p])
	}
	return out
}

func isWithinRoot(path, root string) bool {
	cleanRoot := filepath.Clean(root)
	return path == cleanRoot || strings.HasPrefix(path, cleanRoot+"/")
}

func isKnownKitCacheRoot(dir string, extraRoots []string) bool {
	// Only root-owned kit cache/build roots are permitted for root-scope
	// `.noindex` marker management; user-writable per-user home cache
	// directories are refused because name replacement cannot be excluded (H18).
	knownSystemRoots := []string{
		"/private/var/cache/agent-workstation-kit",
		"/private/var/db/agent-workstation-kit/cache",
		"/private/var/db/agent-workstation-kit/build",
		"/opt/agent-workstation-kit/cache",
		"/opt/agent-workstation-kit/build",
	}
	for _, root := range knownSystemRoots {
		if isWithinRoot(dir, root) {
			return true
		}
	}
	for _, root := range extraRoots {
		if root != "" && filepath.IsAbs(root) && isWithinRoot(dir, root) {
			return true
		}
	}
	return false
}

// validateKitCacheDir enforces EPC-033 AC-6 (H5): `.noindex` may only be placed
// inside known kit-owned cache or build-output roots, never on system paths,
// unrelated directories, or overlapping user development folders in either
// direction (neither parent nor child).
func validateKitCacheDir(dir string, devFolders []string, workspaceDir string, extraRoots []string) error {
	if dir == "/System" || strings.HasPrefix(dir, "/System/") || dir == "/Volumes" || strings.HasPrefix(dir, "/Volumes/") {
		return fmt.Errorf("%w: kit cache dir %q cannot target system or /Volumes paths", ErrInvalidConfig, dir)
	}
	if workspaceDir != "" && pathsOverlap(dir, workspaceDir) {
		return fmt.Errorf("%w: kit cache dir %q cannot overlap user workspace %q", ErrInvalidConfig, dir, workspaceDir)
	}
	for _, dev := range devFolders {
		if pathsOverlap(dir, dev) {
			return fmt.Errorf("%w: kit cache dir %q cannot overlap user development folder %q", ErrInvalidConfig, dir, dev)
		}
	}
	if !isKnownKitCacheRoot(dir, extraRoots) {
		return fmt.Errorf("%w: kit cache dir %q must live under a known kit-owned cache or build-output root", ErrInvalidConfig, dir)
	}
	return nil
}

func isMacOS(osName string) bool {
	return strings.EqualFold(osName, osMacOS) || strings.EqualFold(osName, osDarwin)
}

func formatCloudSyncRoots(roots []darwin.CloudSyncRoot) string {
	parts := make([]string, 0, len(roots))
	for _, r := range roots {
		parts = append(parts, r.String())
	}
	return strings.Join(parts, "; ")
}

func strDigest(s string) contract.Digest {
	sum := sha256.Sum256([]byte(s))
	return contract.Digest(hex.EncodeToString(sum[:]))
}
