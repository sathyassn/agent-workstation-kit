package darwin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	defaultMdutilBin             = "/usr/bin/mdutil"
	defaultMdfindBin             = "/usr/bin/mdfind"
	mdfindOnlyInFlag             = "-onlyin"
	defaultMdlsBin               = "/usr/bin/mdls"
	defaultTmutilBin             = "/usr/bin/tmutil"
	fseventsdService             = "system/com.apple.fseventsd"
	fseventsDirName              = ".fseventsd"
	fseventsNoLogName            = "no_log"
	fseventsRestartStateFile     = "indexing-fsevents-restart.json"
	fseventsRestartStateMode     = fs.FileMode(0o600)
	maxRestartStateBytes         = 16 * 1024
	spotlightStoreName           = ".Spotlight-V100"
	fseventsDirMode              = fs.FileMode(0o755)
	fseventsNoLogDefMode         = fs.FileMode(0o644)
	fseventsTmpWriteMode         = fs.FileMode(0o600)
	maxNoLogBytes                = 64 * 1024
	probeFileMode                = fs.FileMode(0o600)
	indexingSnapshotVer          = 1
	tmNoDestinationsMark         = "no destinations configured"
	tmExcludedMarker             = "[excluded]"
	tmIncludedMarker             = "[included]"
	spotlightEnabledMark         = "indexing enabled"
	spotlightDisabledMark        = "indexing disabled"
	spotlightAndSearchOff        = "indexing and searching disabled"
	mdlsNullValue                = "(null)"
	defaultProbePollAttempts     = 5
	defaultProbePollInterval     = 500 * time.Millisecond
	defaultWorkspacePollAttempts = 3
)

// Sentinel errors for indexing state operations.
var (
	// ErrIncompleteRevert reports that a revert cannot safely complete (for
	// example a previously configured Time Machine destination disappeared or a
	// post-revert verification check did not match the pre-first-apply state).
	ErrIncompleteRevert = errors.New("indexing revert could not restore or verify all managed settings")
	// ErrMarkerChanged reports that .fseventsd/no_log changed identity between
	// stat and open or exceeded the marker size limit.
	ErrMarkerChanged = errors.New("fsevents no_log marker changed or exceeded safety bounds")
)

// State keys owned by IndexingStateProvider (contract.ProviderIndexing).
const (
	// IndexingKeySpotlight controls Spotlight indexing on the target APFS volume ("on" or "off").
	IndexingKeySpotlight contract.StateKey = "indexing.spotlight"
	// IndexingKeyFSEventsNoLog controls the volume's .fseventsd/no_log marker ("present" or "absent").
	IndexingKeyFSEventsNoLog contract.StateKey = "indexing.fsevents_no_log"
	// IndexingKeyTimeMachineExclusion controls the volume's Time Machine exclusion ("excluded" or "included").
	IndexingKeyTimeMachineExclusion contract.StateKey = "indexing.timemachine_exclusion"
)

// Canonical values for IndexingStateProvider state keys.
const (
	SpotlightOn          = "on"
	SpotlightOff         = "off"
	FSEventsNoLogPresent = "present"
	FSEventsNoLogAbsent  = "absent"
	TimeMachineExcluded  = "excluded"
	TimeMachineIncluded  = "included"
)

// AllIndexingStateKeys returns all state keys managed by IndexingStateProvider.
func AllIndexingStateKeys() []contract.StateKey {
	return []contract.StateKey{
		IndexingKeyFSEventsNoLog,
		IndexingKeySpotlight,
		IndexingKeyTimeMachineExclusion,
	}
}

// VolumeIdentity identifies one dedicated APFS development volume across
// process restarts so revert and status bind directly to the recorded APFS
// volume instead of re-discovering by directory markers.
type VolumeIdentity struct {
	Volume     string `json:"volume"`
	Container  string `json:"container"`
	VolumeUUID string `json:"volume_uuid"`
}

// IndexingStateProvider manages Spotlight, FSEvents on-disk logging and Time
// Machine exclusion for one dedicated macOS APFS development volume.
// It implements contract.StateProvider for contract.ProviderIndexing.
type IndexingStateProvider struct {
	mu sync.RWMutex
	// Volume is the dedicated APFS development volume mount point (/Volumes/<Name>).
	Volume string
	// Container is the expected APFS system container reference (for example "disk3").
	Container string
	// VolumeUUID is the expected APFS VolumeUUID of Volume.
	VolumeUUID string
	// Root prefixes filesystem operations in tests; empty uses the real root.
	Root string
	// StateDir is the optional private state directory used to durably persist
	// a pending fseventsd restart obligation across process crashes and engine
	// rollback recovery (H11).
	StateDir string
	// AllowNotYetCreated permits the engine to defer the initial state snapshot
	// until after `diskutil apfs addVolume` creates Volume and binds VolumeUUID.
	AllowNotYetCreated bool
	// ManagedKeys scopes Snapshot/Restore when non-empty. Empty defaults to all keys.
	ManagedKeys  []contract.StateKey
	Runner       platform.CommandRunner
	DiskutilBin  string
	MdutilBin    string
	TmutilBin    string
	LaunchctlBin string

	// pendingRestart tracks volumes with an uncompleted fseventsd restart
	// within the current process. Cross-process retries persist this durably
	// in Unit.Revert via RestoreOptions.
	pendingRestart map[string]bool

	// Test-only deterministic race hooks (nil in production).
	afterNoLogStat  func()
	beforeNoLogLink func()
}

var _ contract.StateProvider = (*IndexingStateProvider)(nil)

// Name returns contract.ProviderIndexing.
func (p *IndexingStateProvider) Name() contract.StateProviderName {
	return contract.ProviderIndexing
}

// Bind updates the provider's bound volume identity and managed keys under lock.
func (p *IndexingStateProvider) Bind(volume, container, volumeUUID string, allowNotYetCreated bool, managedKeys []contract.StateKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Volume = volume
	p.Container = container
	p.VolumeUUID = volumeUUID
	p.AllowNotYetCreated = allowNotYetCreated
	p.ManagedKeys = slices.Clone(managedKeys)
}

// Identity returns a snapshot of the provider's bound volume fields under lock.
func (p *IndexingStateProvider) Identity() (volume, container, volumeUUID string, allowNotYetCreated bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.Volume, p.Container, p.VolumeUUID, p.AllowNotYetCreated
}

func (p *IndexingStateProvider) effectiveManagedKeys() []contract.StateKey {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.ManagedKeys) == 0 {
		return AllIndexingStateKeys()
	}
	return slices.Clone(p.ManagedKeys)
}

// DeferInitialSnapshot reports whether the engine should skip eager pre-apply
// snapshotting because the APFS volume is scheduled to be created during Apply
// or no volume is bound (for example no-volume handover mode).
func (p *IndexingStateProvider) DeferInitialSnapshot() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.AllowNotYetCreated || p.Volume == ""
}

func (p *IndexingStateProvider) runner(ctx context.Context) platform.CommandRunner {
	if r := platform.CommandRunnerFromContext(ctx); r != nil {
		return r
	}
	if p.Runner != nil {
		return p.Runner
	}
	return platform.OSCommandRunner{}
}

func (p *IndexingStateProvider) mdutil() string {
	if p.MdutilBin != "" {
		return p.MdutilBin
	}
	return defaultMdutilBin
}

func (p *IndexingStateProvider) tmutil() string {
	if p.TmutilBin != "" {
		return p.TmutilBin
	}
	return defaultTmutilBin
}

func (p *IndexingStateProvider) launchctl() string {
	if p.LaunchctlBin != "" {
		return p.LaunchctlBin
	}
	return launchctlBin
}

func (p *IndexingStateProvider) apfsOptions(ctx context.Context) APFSOptions {
	return APFSOptions{
		Runner:      p.runner(ctx),
		DiskutilBin: p.DiskutilBin,
		Root:        p.Root,
	}
}

func (p *IndexingStateProvider) hostPath(abs string) string {
	if p.Root == "" {
		return abs
	}
	return filepath.Join(p.Root, abs)
}

func (p *IndexingStateProvider) validateVolume(ctx context.Context) (APFSVolume, error) {
	vol, cont, uuid, _ := p.Identity()
	return VerifyVolumeIdentity(ctx, vol, cont, uuid, p.apfsOptions(ctx))
}

// Read reads the current live state for key on the bound volume after
// verifying the live APFS volume identity.
func (p *IndexingStateProvider) Read(ctx context.Context, key contract.StateKey) (contract.State, error) {
	if err := ctx.Err(); err != nil {
		return contract.State{}, fmt.Errorf("read %s: %w", key, err)
	}
	vol, err := p.validateVolume(ctx)
	if err != nil {
		return contract.State{}, err
	}
	return p.readKeyForVolume(ctx, vol.MountPoint, key)
}

func (p *IndexingStateProvider) readKeyForVolume(ctx context.Context, volume string, key contract.StateKey) (contract.State, error) {
	switch key {
	case IndexingKeySpotlight:
		enabled, err := p.readSpotlightEnabled(ctx, volume)
		if err != nil {
			return contract.State{}, err
		}
		if enabled {
			return contract.State{Value: SpotlightOn}, nil
		}
		return contract.State{Value: SpotlightOff}, nil
	case IndexingKeyFSEventsNoLog:
		st, err := p.readFSEventsState(volume)
		if err != nil {
			return contract.State{}, err
		}
		if st.noLogPresent {
			return contract.State{Value: FSEventsNoLogPresent}, nil
		}
		return contract.State{Value: FSEventsNoLogAbsent}, nil
	case IndexingKeyTimeMachineExclusion:
		excluded, err := p.readTimeMachineExcluded(ctx, volume)
		if err != nil {
			return contract.State{}, err
		}
		if excluded {
			return contract.State{Value: TimeMachineExcluded}, nil
		}
		return contract.State{Value: TimeMachineIncluded}, nil
	default:
		return contract.State{}, fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
}

// Write applies one indexing state key on the bound volume after verifying the
// live APFS volume identity.
func (p *IndexingStateProvider) Write(ctx context.Context, key contract.StateKey, want contract.State) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("write %s: %w", key, err)
	}
	vol, err := p.validateVolume(ctx)
	if err != nil {
		return err
	}
	switch key {
	case IndexingKeySpotlight:
		switch want.Value {
		case SpotlightOn:
			return p.setSpotlightEnabled(ctx, vol.MountPoint, true)
		case SpotlightOff:
			return p.setSpotlightEnabled(ctx, vol.MountPoint, false)
		default:
			return fmt.Errorf("%w: %s must be %q or %q, got %q",
				platform.ErrInvalidStateValue, key, SpotlightOn, SpotlightOff, want.Value)
		}
	case IndexingKeyFSEventsNoLog:
		switch want.Value {
		case FSEventsNoLogPresent:
			cur, err := p.readFSEventsState(vol.MountPoint)
			if err != nil {
				return err
			}
			if !cur.noLogPresent {
				if err := p.writeDurablePendingRestart(vol.MountPoint, vol.Container, vol.UUID); err != nil {
					return err
				}
			}
			changed, err := p.ensureFSEventsNoLog(vol.MountPoint, nil, fseventsNoLogDefMode, false)
			if err != nil {
				return err
			}
			if changed {
				if err := p.restartFSEventsd(ctx); err != nil {
					return err
				}
				return p.clearDurablePendingRestart(vol.MountPoint, vol.UUID)
			}
			if !cur.noLogPresent {
				return p.clearDurablePendingRestart(vol.MountPoint, vol.UUID)
			}
			return nil
		case FSEventsNoLogAbsent:
			cur, err := p.readFSEventsState(vol.MountPoint)
			if err != nil {
				return err
			}
			if cur.noLogPresent {
				if err := p.writeDurablePendingRestart(vol.MountPoint, vol.Container, vol.UUID); err != nil {
					return err
				}
			}
			changed, err := p.removeFSEventsNoLog(vol.MountPoint, false)
			if err != nil {
				return err
			}
			if changed {
				if err := p.restartFSEventsd(ctx); err != nil {
					return err
				}
				return p.clearDurablePendingRestart(vol.MountPoint, vol.UUID)
			}
			if cur.noLogPresent {
				return p.clearDurablePendingRestart(vol.MountPoint, vol.UUID)
			}
			return nil
		default:
			return fmt.Errorf("%w: %s must be %q or %q, got %q",
				platform.ErrInvalidStateValue, key, FSEventsNoLogPresent, FSEventsNoLogAbsent, want.Value)
		}
	case IndexingKeyTimeMachineExclusion:
		switch want.Value {
		case TimeMachineExcluded:
			return p.setTimeMachineExcluded(ctx, vol.MountPoint, true)
		case TimeMachineIncluded:
			return p.setTimeMachineExcluded(ctx, vol.MountPoint, false)
		default:
			return fmt.Errorf("%w: %s must be %q or %q, got %q",
				platform.ErrInvalidStateValue, key, TimeMachineExcluded, TimeMachineIncluded, want.Value)
		}
	default:
		return fmt.Errorf("%w: %q", platform.ErrStateKeyNotFound, key)
	}
}

type indexingSnapshot struct {
	Version              int                 `json:"version"`
	Volume               string              `json:"volume"`
	Container            string              `json:"container"`
	VolumeUUID           string              `json:"volume_uuid"`
	ManagedKeys          []contract.StateKey `json:"managed_keys,omitempty"`
	SpotlightEnabled     bool                `json:"spotlight_enabled"`
	FSEventsDirExisted   bool                `json:"fsevents_dir_existed"`
	FSEventsNoLogPresent bool                `json:"fsevents_no_log_present"`
	FSEventsNoLogMode    fs.FileMode         `json:"fsevents_no_log_mode,omitempty"`
	FSEventsNoLogModeSet bool                `json:"fsevents_no_log_mode_set,omitempty"`
	FSEventsNoLogData    []byte              `json:"fsevents_no_log_data,omitempty"`
	TimeMachineHasDest   bool                `json:"time_machine_has_dest"`
	TimeMachineExcluded  bool                `json:"time_machine_excluded"`
}

func decodeIndexingSnapshot(s contract.Snapshot) (indexingSnapshot, error) {
	if s.Provider != contract.ProviderIndexing {
		return indexingSnapshot{}, fmt.Errorf("%w: snapshot for %q is not %q",
			platform.ErrSnapshotProviderMismatch, s.Provider, contract.ProviderIndexing)
	}
	var snap indexingSnapshot
	dec := json.NewDecoder(bytes.NewReader(s.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return indexingSnapshot{}, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if snap.Version != indexingSnapshotVer {
		return indexingSnapshot{}, fmt.Errorf("%w: unsupported snapshot version %d", platform.ErrCorruptSnapshot, snap.Version)
	}
	if err := ValidateMountPointPath(snap.Volume); err != nil {
		return indexingSnapshot{}, fmt.Errorf("%w: %w", platform.ErrCorruptSnapshot, err)
	}
	if !validContainerRef.MatchString(snap.Container) || strings.TrimSpace(snap.VolumeUUID) == "" {
		return indexingSnapshot{}, fmt.Errorf("%w: snapshot missing APFS container or volume UUID", platform.ErrCorruptSnapshot)
	}
	return snap, nil
}

// SnapshotMeta exposes non-opaque metadata captured in an indexing snapshot.
type SnapshotMeta struct {
	VolumeIdentity     VolumeIdentity
	ManagedKeys        []contract.StateKey
	TimeMachineHasDest bool
}

// InspectSnapshot decodes metadata from an indexing provider snapshot.
func InspectSnapshot(s contract.Snapshot) (SnapshotMeta, error) {
	snap, err := decodeIndexingSnapshot(s)
	if err != nil {
		return SnapshotMeta{}, err
	}
	keys := slices.Clone(snap.ManagedKeys)
	if len(keys) == 0 {
		keys = AllIndexingStateKeys()
	}
	return SnapshotMeta{
		VolumeIdentity: VolumeIdentity{
			Volume:     snap.Volume,
			Container:  snap.Container,
			VolumeUUID: snap.VolumeUUID,
		},
		ManagedKeys:        keys,
		TimeMachineHasDest: snap.TimeMachineHasDest,
	}, nil
}

// SnapshotVolumeIdentity extracts the recorded VolumeIdentity from an indexing
// provider snapshot.
func SnapshotVolumeIdentity(s contract.Snapshot) (VolumeIdentity, error) {
	meta, err := InspectSnapshot(s)
	if err != nil {
		return VolumeIdentity{}, err
	}
	return meta.VolumeIdentity, nil
}

// SameTarget reports whether first and current snapshots refer to the same
// APFS volume identity and compatible Time Machine baseline capture.
func (*IndexingStateProvider) SameTarget(first, current contract.Snapshot) (bool, error) {
	a, err := decodeIndexingSnapshot(first)
	if err != nil {
		return false, err
	}
	b, err := decodeIndexingSnapshot(current)
	if err != nil {
		return false, err
	}
	if a.Volume != b.Volume || a.Container != b.Container || !strings.EqualFold(a.VolumeUUID, b.VolumeUUID) {
		return false, nil
	}
	if !a.TimeMachineHasDest && b.TimeMachineHasDest {
		return false, nil
	}
	return true, nil
}

// Snapshot captures the pre-apply indexing state for the provider's managed
// keys and live APFS volume identity into deterministic JSON for durable backup
// and exact Restore.
func (p *IndexingStateProvider) Snapshot(ctx context.Context) (contract.Snapshot, error) {
	return p.SnapshotKeys(ctx, p.effectiveManagedKeys())
}

// SnapshotKeys captures the pre-apply indexing state for the exact specified
// keys on the bound volume.
func (p *IndexingStateProvider) SnapshotKeys(ctx context.Context, keys []contract.StateKey) (contract.Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return contract.Snapshot{}, fmt.Errorf("snapshot %s: %w", p.Name(), err)
	}
	vol, err := p.validateVolume(ctx)
	if err != nil {
		return contract.Snapshot{}, err
	}
	if len(keys) == 0 {
		keys = AllIndexingStateKeys()
	}
	sortedKeys := slices.Clone(keys)
	slices.Sort(sortedKeys)
	sortedKeys = slices.Compact(sortedKeys)

	snap := indexingSnapshot{
		Version:     indexingSnapshotVer,
		Volume:      vol.MountPoint,
		Container:   vol.Container,
		VolumeUUID:  vol.UUID,
		ManagedKeys: sortedKeys,
	}

	if slices.Contains(sortedKeys, IndexingKeySpotlight) {
		spotEnabled, err := p.readSpotlightEnabled(ctx, vol.MountPoint)
		if err != nil {
			return contract.Snapshot{}, err
		}
		snap.SpotlightEnabled = spotEnabled
	}
	if slices.Contains(sortedKeys, IndexingKeyFSEventsNoLog) {
		fsState, err := p.readFSEventsState(vol.MountPoint)
		if err != nil {
			return contract.Snapshot{}, err
		}
		snap.FSEventsDirExisted = fsState.dirExisted
		snap.FSEventsNoLogPresent = fsState.noLogPresent
		snap.FSEventsNoLogMode = fsState.noLogMode
		snap.FSEventsNoLogModeSet = fsState.noLogModeSet
		snap.FSEventsNoLogData = fsState.noLogData
	}
	if slices.Contains(sortedKeys, IndexingKeyTimeMachineExclusion) {
		tmHasDest, err := HasTimeMachineDestination(ctx, p.runner(ctx), p.tmutil())
		if err != nil {
			return contract.Snapshot{}, err
		}
		snap.TimeMachineHasDest = tmHasDest
		if tmHasDest {
			tmExcluded, err := p.readTimeMachineExcluded(ctx, vol.MountPoint)
			if err != nil {
				return contract.Snapshot{}, err
			}
			snap.TimeMachineExcluded = tmExcluded
		}
	}

	data, err := json.Marshal(snap)
	if err != nil {
		return contract.Snapshot{}, fmt.Errorf("marshal %s snapshot: %w", p.Name(), err)
	}
	return contract.Snapshot{Provider: p.Name(), Data: data}, nil
}

// RestoreOptions controls scoped restoration and durable pending-restart replay.
type RestoreOptions struct {
	// ManagedKeys restricts restoration to the listed keys when non-empty.
	ManagedKeys []contract.StateKey
	// ForceFSEventsRestart forces launchctl kickstart even when .fseventsd/no_log
	// already matches the snapshot (replaying an interrupted revert restart).
	ForceFSEventsRestart bool
	// BeforeFSEventsMutation is called before creating, replacing or removing
	// .fseventsd/no_log so callers can durably record a pending fseventsd restart.
	BeforeFSEventsMutation func() error
}

// Restore restores the volume's managed indexing settings to the exact pre-apply
// state recorded in s, restarting fseventsd once when .fseventsd/no_log changed
// or a prior restart attempt remained pending.
func (p *IndexingStateProvider) Restore(ctx context.Context, s contract.Snapshot) error {
	return p.RestoreWithOptions(ctx, s, RestoreOptions{})
}

// RestoreWithOptions restores the volume's indexing settings according to opts.
// Before mutating anything, it revalidates that the live mounted APFS volume
// matches the snapshot's Container and VolumeUUID. It never mutates the
// provider's bound identity fields.
func (p *IndexingStateProvider) RestoreWithOptions(ctx context.Context, s contract.Snapshot, opts RestoreOptions) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("restore %s: %w", p.Name(), err)
	}
	snap, err := decodeIndexingSnapshot(s)
	if err != nil {
		return err
	}
	boundVol, boundCont, boundUUID, _ := p.Identity()
	if boundVol != "" && snap.Volume != boundVol {
		return fmt.Errorf("%w: snapshot volume %q does not match provider volume %q",
			ErrVolumeIdentityMismatch, snap.Volume, boundVol)
	}
	if boundCont != "" && snap.Container != boundCont {
		return fmt.Errorf("%w: snapshot container %q does not match provider container %q",
			ErrVolumeIdentityMismatch, snap.Container, boundCont)
	}
	if boundUUID != "" && !strings.EqualFold(snap.VolumeUUID, boundUUID) {
		return fmt.Errorf("%w: snapshot volume UUID %q does not match provider volume UUID %q",
			ErrVolumeIdentityMismatch, snap.VolumeUUID, boundUUID)
	}
	if _, err := VerifyVolumeIdentity(ctx, snap.Volume, snap.Container, snap.VolumeUUID, p.apfsOptions(ctx)); err != nil {
		return err
	}
	if boundVol == "" {
		// In a fresh-process recovery (engine.Resume), the provider starts unbound;
		// bind it under lock to the verified snapshot identity and keys so the
		// engine's post-restore Snapshot verification reads the same target.
		p.Bind(snap.Volume, snap.Container, snap.VolumeUUID, false, snap.ManagedKeys)
	}

	keys := opts.ManagedKeys
	if len(keys) == 0 {
		keys = snap.ManagedKeys
	}
	if len(keys) == 0 {
		keys = AllIndexingStateKeys()
	}
	if len(snap.ManagedKeys) > 0 {
		for _, k := range keys {
			if !slices.Contains(snap.ManagedKeys, k) {
				return fmt.Errorf("%w: snapshot for %s does not capture baseline for key %q", ErrIncompleteRevert, snap.Volume, k)
			}
		}
	}

	// 1. Restore Time Machine exclusion only when managed and captured in the
	// snapshot. If the backup destination disappeared before restore, refuse
	// incomplete undo so the caller preserves the receipt for retry.
	if slices.Contains(keys, IndexingKeyTimeMachineExclusion) && snap.TimeMachineHasDest {
		tmHasDest, err := HasTimeMachineDestination(ctx, p.runner(ctx), p.tmutil())
		if err != nil {
			return err
		}
		if !tmHasDest {
			return fmt.Errorf("%w: Time Machine destination is no longer configured; cannot verify or restore Time Machine exclusion on %s",
				ErrIncompleteRevert, snap.Volume)
		}
		curExcluded, err := p.readTimeMachineExcluded(ctx, snap.Volume)
		if err != nil {
			return err
		}
		if curExcluded != snap.TimeMachineExcluded {
			if err := p.setTimeMachineExcluded(ctx, snap.Volume, snap.TimeMachineExcluded); err != nil {
				return err
			}
		}
	}

	// 2. Restore .fseventsd/no_log and restart fseventsd if it changed or a
	// previous restart attempt remained pending (in-memory or durable).
	if slices.Contains(keys, IndexingKeyFSEventsNoLog) {
		needsMutation, err := p.fseventsNeedsRestore(snap)
		if err != nil {
			return err
		}
		if needsMutation {
			if opts.BeforeFSEventsMutation != nil {
				if err := opts.BeforeFSEventsMutation(); err != nil {
					return fmt.Errorf("record pending fseventsd restart before restore: %w", err)
				}
			}
			if err := p.writeDurablePendingRestart(snap.Volume, snap.Container, snap.VolumeUUID); err != nil {
				return fmt.Errorf("persist pending fseventsd restart before restore: %w", err)
			}
		}
		fsChanged := false
		if snap.FSEventsNoLogPresent {
			mode := snap.FSEventsNoLogMode
			if !snap.FSEventsNoLogModeSet && mode == 0 {
				mode = fseventsNoLogDefMode
			}
			fsChanged, err = p.ensureFSEventsNoLog(snap.Volume, snap.FSEventsNoLogData, mode, true)
			if err != nil {
				return err
			}
		} else {
			fsChanged, err = p.removeFSEventsNoLog(snap.Volume, !snap.FSEventsDirExisted)
			if err != nil {
				return err
			}
		}
		restartKey := snap.Volume + "|" + strings.ToUpper(snap.VolumeUUID)
		if fsChanged {
			p.setPendingRestart(restartKey, true)
		}
		durablePending, err := p.readDurablePendingRestart(snap.Volume, snap.VolumeUUID)
		if err != nil {
			return fmt.Errorf("read pending fseventsd restart state: %w", err)
		}
		if fsChanged || opts.ForceFSEventsRestart || p.hasPendingRestart(restartKey) || durablePending {
			if err := p.restartFSEventsd(ctx); err != nil {
				return err
			}
			p.setPendingRestart(restartKey, false)
			if err := p.clearDurablePendingRestart(snap.Volume, snap.VolumeUUID); err != nil {
				return fmt.Errorf("clear pending fseventsd restart state: %w", err)
			}
		}
	}

	// 3. Restore Spotlight enabled/disabled state only when managed.
	if slices.Contains(keys, IndexingKeySpotlight) {
		curSpotlight, err := p.readSpotlightEnabled(ctx, snap.Volume)
		if err != nil {
			return err
		}
		if curSpotlight != snap.SpotlightEnabled {
			if err := p.setSpotlightEnabled(ctx, snap.Volume, snap.SpotlightEnabled); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *IndexingStateProvider) setPendingRestart(key string, pending bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pendingRestart == nil {
		p.pendingRestart = map[string]bool{}
	}
	if pending {
		p.pendingRestart[key] = true
	} else {
		delete(p.pendingRestart, key)
	}
}

func (p *IndexingStateProvider) hasPendingRestart(key string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.pendingRestart[key]
}

type durablePendingRestart struct {
	Version    int    `json:"version"`
	Volume     string `json:"volume"`
	Container  string `json:"container"`
	VolumeUUID string `json:"volume_uuid"`
	Pending    bool   `json:"pending"`
}

func (p *IndexingStateProvider) stateDirHost() string {
	p.mu.RLock()
	dir := p.StateDir
	p.mu.RUnlock()
	if dir == "" {
		return ""
	}
	return p.hostPath(filepath.Clean(dir))
}

func (p *IndexingStateProvider) readDurablePendingRestart(volume, volumeUUID string) (bool, error) {
	hostDir := p.stateDirHost()
	if hostDir == "" {
		return false, nil
	}
	dirFile, err := platform.OpenDirNoFollow(hostDir)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open pending restart state dir: %w", err)
	}
	defer func() { _ = dirFile.Close() }()

	fd, err := unix.Openat(int(dirFile.Fd()), fseventsRestartStateFile, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open pending restart state file: %w", err)
	}
	f := os.NewFile(uintptr(fd), filepath.Join(hostDir, fseventsRestartStateFile))
	defer func() { _ = f.Close() }()

	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return false, fmt.Errorf("fstat pending restart state file: %w", err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return false, fmt.Errorf("%w: pending restart file is not a regular file", ErrIncompleteRevert)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxRestartStateBytes+1))
	if err != nil {
		return false, fmt.Errorf("read pending restart state file: %w", err)
	}
	if len(data) > maxRestartStateBytes {
		return false, fmt.Errorf("%w: pending restart file exceeds size bound", ErrIncompleteRevert)
	}
	var rec durablePendingRestart
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil {
		return false, fmt.Errorf("%w: decode pending restart state: %w", ErrIncompleteRevert, err)
	}
	return rec.Pending && rec.Volume == volume && strings.EqualFold(rec.VolumeUUID, volumeUUID), nil
}

func (p *IndexingStateProvider) writeDurablePendingRestart(volume, container, volumeUUID string) error {
	hostDir := p.stateDirHost()
	if hostDir == "" {
		return nil
	}
	if err := os.MkdirAll(hostDir, 0o700); err != nil {
		return fmt.Errorf("prepare pending restart state dir: %w", err)
	}
	dirFile, err := platform.OpenDirNoFollow(hostDir)
	if err != nil {
		return fmt.Errorf("open pending restart state dir: %w", err)
	}
	defer func() { _ = dirFile.Close() }()

	data, err := json.Marshal(durablePendingRestart{
		Version:    indexingSnapshotVer,
		Volume:     volume,
		Container:  container,
		VolumeUUID: volumeUUID,
		Pending:    true,
	})
	if err != nil {
		return fmt.Errorf("encode pending restart state: %w", err)
	}
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("temp name for pending restart state: %w", err)
	}
	tmpName := "." + fseventsRestartStateFile + ".tmp-" + hex.EncodeToString(rnd[:])
	tmpFD, err := unix.Openat(int(dirFile.Fd()), tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(fseventsRestartStateMode))
	if err != nil {
		return fmt.Errorf("create temp pending restart state: %w", err)
	}
	tmpFile := os.NewFile(uintptr(tmpFD), filepath.Join(hostDir, tmpName))
	cleanup := func() { _ = unix.Unlinkat(int(dirFile.Fd()), tmpName, 0) }
	if _, err := tmpFile.Write(append(data, '\n')); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return fmt.Errorf("write pending restart state: %w", err)
	}
	if err := tmpFile.Chmod(fseventsRestartStateMode); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return fmt.Errorf("chmod pending restart state: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return fmt.Errorf("fsync pending restart state: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close pending restart state: %w", err)
	}
	if err := unix.Renameat(int(dirFile.Fd()), tmpName, int(dirFile.Fd()), fseventsRestartStateFile); err != nil {
		cleanup()
		return fmt.Errorf("rename pending restart state: %w", err)
	}
	if err := dirFile.Sync(); err != nil {
		return fmt.Errorf("fsync pending restart state dir: %w", err)
	}
	return nil
}

func (p *IndexingStateProvider) clearDurablePendingRestart(volume, volumeUUID string) error {
	hostDir := p.stateDirHost()
	if hostDir == "" {
		return nil
	}
	pending, err := p.readDurablePendingRestart(volume, volumeUUID)
	if err != nil || !pending {
		return err
	}
	dirFile, err := platform.OpenDirNoFollow(hostDir)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open pending restart state dir for clear: %w", err)
	}
	defer func() { _ = dirFile.Close() }()
	if err := unix.Unlinkat(int(dirFile.Fd()), fseventsRestartStateFile, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("unlink pending restart state: %w", err)
	}
	if err := dirFile.Sync(); err != nil {
		return fmt.Errorf("fsync pending restart state dir after clear: %w", err)
	}
	return nil
}

func (p *IndexingStateProvider) fseventsNeedsRestore(snap indexingSnapshot) (bool, error) {
	cur, err := p.readFSEventsState(snap.Volume)
	if err != nil {
		return false, err
	}
	if snap.FSEventsNoLogPresent {
		mode := snap.FSEventsNoLogMode
		if !snap.FSEventsNoLogModeSet && mode == 0 {
			mode = fseventsNoLogDefMode
		}
		return !cur.noLogPresent || cur.noLogMode != mode || !bytes.Equal(cur.noLogData, snap.FSEventsNoLogData), nil
	}
	return cur.noLogPresent, nil
}

// VerifyRestored confirms that every managed key in keys currently matches the
// baseline recorded in s.
func (p *IndexingStateProvider) VerifyRestored(ctx context.Context, s contract.Snapshot, keys []contract.StateKey) error {
	snap, err := decodeIndexingSnapshot(s)
	if err != nil {
		return err
	}
	if _, err := VerifyVolumeIdentity(ctx, snap.Volume, snap.Container, snap.VolumeUUID, p.apfsOptions(ctx)); err != nil {
		return err
	}
	if len(keys) == 0 {
		keys = snap.ManagedKeys
	}
	if len(keys) == 0 {
		keys = AllIndexingStateKeys()
	}
	if len(snap.ManagedKeys) > 0 {
		for _, k := range keys {
			if !slices.Contains(snap.ManagedKeys, k) {
				return fmt.Errorf("%w: snapshot for %s does not capture baseline for key %q", ErrIncompleteRevert, snap.Volume, k)
			}
		}
	}
	if slices.Contains(keys, IndexingKeyFSEventsNoLog) {
		if snap.FSEventsNoLogPresent {
			mode := snap.FSEventsNoLogMode
			if !snap.FSEventsNoLogModeSet && mode == 0 {
				mode = fseventsNoLogDefMode
			}
			// When restoring mode 0000 as non-root, check lstat permission directly
			// if readFSEventsState hits EACCES; on root macOS hosts readFSEventsState succeeds.
			cur, readErr := p.readFSEventsState(snap.Volume)
			if readErr != nil {
				if mode == 0 && errors.Is(readErr, unix.EACCES) {
					info, statErr := os.Lstat(p.hostPath(filepath.Join(snap.Volume, fseventsDirName, fseventsNoLogName)))
					if statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0 {
						return fmt.Errorf("%w: .fseventsd/no_log mode 0000 verification failed on %s", ErrIncompleteRevert, snap.Volume)
					}
				} else {
					return readErr
				}
			} else if !cur.noLogPresent || cur.noLogMode != mode || !bytes.Equal(cur.noLogData, snap.FSEventsNoLogData) {
				return fmt.Errorf("%w: .fseventsd/no_log does not match pre-first-apply state on %s", ErrIncompleteRevert, snap.Volume)
			}
		} else {
			cur, err := p.readFSEventsState(snap.Volume)
			if err != nil {
				return err
			}
			if cur.noLogPresent {
				return fmt.Errorf("%w: .fseventsd/no_log is still present on %s", ErrIncompleteRevert, snap.Volume)
			}
		}
	}
	if slices.Contains(keys, IndexingKeySpotlight) {
		curSpotlight, err := p.readSpotlightEnabled(ctx, snap.Volume)
		if err != nil {
			return err
		}
		if curSpotlight != snap.SpotlightEnabled {
			return fmt.Errorf("%w: Spotlight enabled=%v on %s, want %v", ErrIncompleteRevert, curSpotlight, snap.Volume, snap.SpotlightEnabled)
		}
	}
	if slices.Contains(keys, IndexingKeyTimeMachineExclusion) && snap.TimeMachineHasDest {
		tmHasDest, err := HasTimeMachineDestination(ctx, p.runner(ctx), p.tmutil())
		if err != nil {
			return err
		}
		if !tmHasDest {
			return fmt.Errorf("%w: Time Machine destination missing while verifying %s", ErrIncompleteRevert, snap.Volume)
		}
		curExcluded, err := p.readTimeMachineExcluded(ctx, snap.Volume)
		if err != nil {
			return err
		}
		if curExcluded != snap.TimeMachineExcluded {
			return fmt.Errorf("%w: Time Machine excluded=%v on %s, want %v", ErrIncompleteRevert, curExcluded, snap.Volume, snap.TimeMachineExcluded)
		}
	}
	return nil
}

// EraseSpotlightIndex runs `mdutil -X <mountPoint>` to remove the volume's
// Spotlight index directory (.Spotlight-V100) without triggering a rebuild.
// This action cannot be undone; macOS rebuilds the store if Spotlight is later
// re-enabled.
func EraseSpotlightIndex(ctx context.Context, runner platform.CommandRunner, mdutilBin, mountPoint string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("remove spotlight index: %w", err)
	}
	if err := ValidateMountPointPath(mountPoint); err != nil {
		return err
	}
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	if mdutilBin == "" {
		mdutilBin = defaultMdutilBin
	}
	res, err := runner.Run(ctx, platform.ExecSpec{
		Argv: []string{mdutilBin, "-X", mountPoint},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return fmt.Errorf("mdutil -X %s: %w", mountPoint, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: mdutil -X %s exited %d: %s",
			platform.ErrProviderCommandFailed, mountPoint, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// HasTimeMachineDestination reports whether macOS has at least one configured
// Time Machine backup destination (`tmutil destinationinfo`). Unknown or empty
// output fails closed.
func HasTimeMachineDestination(ctx context.Context, runner platform.CommandRunner, tmutilBin string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("check time machine destinations: %w", err)
	}
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	if tmutilBin == "" {
		tmutilBin = defaultTmutilBin
	}
	res, err := runner.Run(ctx, platform.ExecSpec{
		Argv: []string{tmutilBin, "destinationinfo"},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return false, fmt.Errorf("tmutil destinationinfo: %w", err)
	}
	combined := strings.ToLower(res.Stdout + "\n" + res.Stderr)
	if strings.Contains(combined, tmNoDestinationsMark) {
		return false, nil
	}
	if res.ExitCode != 0 {
		return false, fmt.Errorf("%w: tmutil destinationinfo exited %d: %s",
			platform.ErrProviderCommandFailed, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Name") || strings.HasPrefix(trimmed, "ID") || strings.HasPrefix(trimmed, "Kind") {
			if strings.Contains(trimmed, ":") {
				return true, nil
			}
		}
	}
	return false, fmt.Errorf("%w: unrecognised tmutil destinationinfo output: %q",
		platform.ErrProviderCommandFailed, strings.TrimSpace(res.Stdout))
}

// CheckSpotlightStore inspects <mountPoint>/.Spotlight-V100 without following
// symlinks. It reports exists=false when the directory is absent or empty
// (matching store erasure that leaves an empty directory), and exists=true
// when index store contents remain.
func CheckSpotlightStore(mountPoint, root string) (exists bool, err error) {
	if err := ValidateMountPointPath(mountPoint); err != nil {
		return false, err
	}
	host := filepath.Join(mountPoint, spotlightStoreName)
	if root != "" {
		host = filepath.Join(root, host)
	}
	info, statErr := os.Lstat(host)
	if errors.Is(statErr, fs.ErrNotExist) {
		return false, nil
	}
	if statErr != nil {
		return false, fmt.Errorf("stat %s/%s: %w", mountPoint, spotlightStoreName, statErr)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: %s/%s is a symbolic link", ErrInvalidVolumeTarget, mountPoint, spotlightStoreName)
	}
	if !info.IsDir() {
		return true, nil
	}
	dirFile, err := platform.OpenDirNoFollow(host)
	if err != nil {
		return false, fmt.Errorf("open %s/%s: %w", mountPoint, spotlightStoreName, err)
	}
	defer func() { _ = dirFile.Close() }()
	entries, err := dirFile.ReadDir(1)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read %s/%s: %w", mountPoint, spotlightStoreName, err)
	}
	return len(entries) > 0, nil
}

// HasSpotlightStore reports whether <mountPoint>/.Spotlight-V100 holds active
// index store contents on disk.
func HasSpotlightStore(mountPoint, root string) bool {
	exists, err := CheckSpotlightStore(mountPoint, root)
	return err == nil && exists
}

// ProbeOptions configures the AC-6 Spotlight folder-exclusion probe.
type ProbeOptions struct {
	Runner    platform.CommandRunner
	MdfindBin string
	MdlsBin   string
	// Root prefixes workspaceDir and ControlDir in tests; empty uses the real root.
	Root string
	// ControlDir is an indexed directory outside workspaceDir used for a
	// non-hidden control probe to confirm Spotlight is live and caught up.
	ControlDir string
	// PollAttempts bounds how many times the control probe is polled before
	// failing closed with ErrSpotlightProbeInconclusive (default 5).
	PollAttempts int
	// PollInterval is the wait between control-probe polls (default 500ms).
	PollInterval time.Duration
	// WorkspacePollAttempts controls how many polling rounds check the
	// workspace probe via mdfind and mdls after the control probe is indexed
	// (default 3).
	WorkspacePollAttempts int
	// WorkspacePollInterval is the wait between workspace-probe rounds.
	WorkspacePollInterval time.Duration
}

// VerifySpotlightExcludedProbe creates a unique non-hidden temporary probe file
// in workspaceDir and a matching non-hidden control probe file in an indexed
// ControlDir outside workspaceDir. It polls until Spotlight indexes the control
// probe (failing closed with ErrSpotlightProbeInconclusive if Spotlight never
// catches up), then polls `mdfind -onlyin <workspaceDir> <token>` and
// `mdls -raw -name kMDItemFSName <probeFile>` across a confirmation window
// before returning excluded=true (EPC-033 AC-6). Both temporary files are
// always removed before returning.
func VerifySpotlightExcludedProbe(ctx context.Context, workspaceDir string, opts ProbeOptions) (bool, string, error) {
	if err := ctx.Err(); err != nil {
		return false, "", fmt.Errorf("spotlight probe: %w", err)
	}
	clean := filepath.Clean(workspaceDir)
	if !filepath.IsAbs(clean) || clean == "/" {
		return false, "", fmt.Errorf("%w: workspace directory %q must be an absolute non-root path", ErrInvalidVolumeTarget, workspaceDir)
	}
	controlDir := filepath.Clean(opts.ControlDir)
	if opts.ControlDir == "" {
		if opts.Root != "" {
			controlDir = "/private/tmp"
		} else {
			tmp := filepath.Clean(os.TempDir())
			if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
				tmp = resolved
			}
			controlDir = tmp
		}
	}
	if !filepath.IsAbs(controlDir) || controlDir == clean || strings.HasPrefix(controlDir, clean+"/") {
		return false, "", fmt.Errorf("%w: control directory %q cannot be inside workspace %q", ErrSpotlightProbeInconclusive, controlDir, clean)
	}
	hostWorkspace := clean
	hostControl := controlDir
	if opts.Root != "" {
		hostWorkspace = filepath.Join(opts.Root, clean)
		hostControl = filepath.Join(opts.Root, controlDir)
		if err := os.MkdirAll(hostControl, 0o750); err != nil {
			return false, "", fmt.Errorf("prepare probe control dir %s: %w", controlDir, err)
		}
	}

	wsToken, wsName, wsCleanup, err := writeNonHiddenProbeFile(hostWorkspace, clean, "wskit-spotlight-probe-")
	if err != nil {
		return false, "", err
	}
	defer wsCleanup()

	ctrlToken, _, ctrlCleanup, err := writeNonHiddenProbeFile(hostControl, controlDir, "wskit-spotlight-control-")
	if err != nil {
		return false, "", err
	}
	defer ctrlCleanup()

	runner := opts.Runner
	if runner == nil {
		runner = platform.OSCommandRunner{}
	}
	mdfindBin := opts.MdfindBin
	if mdfindBin == "" {
		mdfindBin = defaultMdfindBin
	}
	mdlsBin := opts.MdlsBin
	if mdlsBin == "" {
		mdlsBin = defaultMdlsBin
	}
	attempts := opts.PollAttempts
	if attempts <= 0 {
		attempts = defaultProbePollAttempts
	}
	interval := opts.PollInterval
	if interval <= 0 {
		interval = defaultProbePollInterval
	}
	wsAttempts := opts.WorkspacePollAttempts
	if wsAttempts <= 0 {
		wsAttempts = defaultWorkspacePollAttempts
	}
	wsInterval := opts.WorkspacePollInterval
	if wsInterval <= 0 {
		wsInterval = interval
	}

	controlIndexed := false
	for i := 0; i < attempts; i++ {
		if i > 0 {
			if err := waitProbeInterval(ctx, interval); err != nil {
				return false, "", err
			}
		}
		res, err := runner.Run(ctx, platform.ExecSpec{
			Argv: []string{mdfindBin, mdfindOnlyInFlag, controlDir, ctrlToken},
			Env:  launchctlEnv(),
		})
		if err != nil {
			return false, "", fmt.Errorf("mdfind control probe: %w", err)
		}
		if res.ExitCode != 0 {
			return false, "", fmt.Errorf("%w: mdfind control probe exited %d: %s",
				platform.ErrProviderCommandFailed, res.ExitCode, strings.TrimSpace(res.Stderr))
		}
		if firstNonEmptyLine(res.Stdout) != "" {
			controlIndexed = true
			break
		}
	}
	if !controlIndexed {
		return false, "", fmt.Errorf("%w: control probe in %s was not indexed after %d attempts",
			ErrSpotlightProbeInconclusive, controlDir, attempts)
	}

	wsLogicalFile := filepath.Join(clean, wsName)
	for i := 0; i < wsAttempts; i++ {
		if i > 0 {
			if err := waitProbeInterval(ctx, wsInterval); err != nil {
				return false, "", err
			}
		}
		res, err := runner.Run(ctx, platform.ExecSpec{
			Argv: []string{mdfindBin, mdfindOnlyInFlag, clean, wsToken},
			Env:  launchctlEnv(),
		})
		if err != nil {
			return false, "", fmt.Errorf("mdfind workspace probe: %w", err)
		}
		if res.ExitCode != 0 {
			return false, "", fmt.Errorf("%w: mdfind workspace probe exited %d: %s",
				platform.ErrProviderCommandFailed, res.ExitCode, strings.TrimSpace(res.Stderr))
		}
		if hit := firstNonEmptyLine(res.Stdout); hit != "" {
			return false, fmt.Sprintf("Spotlight returned workspace probe file in %s: %s", clean, hit), nil
		}

		mdlsRes, err := runner.Run(ctx, platform.ExecSpec{
			Argv: []string{mdlsBin, "-raw", "-name", "kMDItemFSName", wsLogicalFile},
			Env:  launchctlEnv(),
		})
		if err != nil {
			return false, "", fmt.Errorf("mdls workspace probe: %w", err)
		}
		if mdlsRes.ExitCode != 0 {
			return false, "", fmt.Errorf("%w: mdls workspace probe exited %d: %s",
				platform.ErrProviderCommandFailed, mdlsRes.ExitCode, strings.TrimSpace(mdlsRes.Stderr))
		}
		if metaVal := strings.TrimSpace(mdlsRes.Stdout); metaVal != "" && metaVal != mdlsNullValue {
			return false, fmt.Sprintf("Spotlight metadata (mdls) indexed probe file in %s: %s", clean, metaVal), nil
		}
	}
	return true, fmt.Sprintf("Spotlight indexed control probe in %s and excluded %s across %d checks", controlDir, clean, wsAttempts), nil
}

func waitProbeInterval(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("spotlight probe wait: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

func writeNonHiddenProbeFile(hostDir, logicalDir, prefix string) (token, fileName string, cleanup func(), err error) {
	dirFile, err := platform.OpenDirNoFollow(hostDir)
	if err != nil {
		return "", "", nil, fmt.Errorf("open probe dir %s: %w", logicalDir, err)
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		_ = dirFile.Close()
		return "", "", nil, fmt.Errorf("generate probe token: %w", err)
	}
	token = prefix + hex.EncodeToString(raw[:])
	fileName = token + ".txt"
	fd, err := unix.Openat(int(dirFile.Fd()), fileName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(probeFileMode))
	if err != nil {
		_ = dirFile.Close()
		return "", "", nil, fmt.Errorf("create probe file in %s: %w", logicalDir, err)
	}
	f := os.NewFile(uintptr(fd), filepath.Join(hostDir, fileName))
	cleanup = func() {
		_ = unix.Unlinkat(int(dirFile.Fd()), fileName, 0)
		_ = dirFile.Close()
	}
	if _, err := f.WriteString(token + "\n"); err != nil {
		_ = f.Close()
		cleanup()
		return "", "", nil, fmt.Errorf("write probe file: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", "", nil, fmt.Errorf("close probe file: %w", err)
	}
	return token, fileName, cleanup, nil
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (p *IndexingStateProvider) readSpotlightEnabled(ctx context.Context, volume string) (bool, error) {
	res, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{p.mdutil(), "-s", volume},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return false, fmt.Errorf("mdutil -s %s: %w", volume, err)
	}
	if res.ExitCode != 0 {
		return false, fmt.Errorf("%w: mdutil -s %s exited %d: %s",
			platform.ErrProviderCommandFailed, volume, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	lower := strings.ToLower(res.Stdout)
	switch {
	case strings.Contains(lower, spotlightAndSearchOff), strings.Contains(lower, spotlightDisabledMark):
		return false, nil
	case strings.Contains(lower, spotlightEnabledMark):
		return true, nil
	default:
		return false, fmt.Errorf("%w: unrecognised mdutil -s output for %s: %q",
			platform.ErrProviderCommandFailed, volume, strings.TrimSpace(res.Stdout))
	}
}

func (p *IndexingStateProvider) setSpotlightEnabled(ctx context.Context, volume string, enabled bool) error {
	mode := SpotlightOff
	if enabled {
		mode = SpotlightOn
	}
	res, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{p.mdutil(), "-i", mode, volume},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return fmt.Errorf("mdutil -i %s %s: %w", mode, volume, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: mdutil -i %s %s exited %d: %s",
			platform.ErrProviderCommandFailed, mode, volume, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (p *IndexingStateProvider) readTimeMachineExcluded(ctx context.Context, volume string) (bool, error) {
	res, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{p.tmutil(), "isexcluded", volume},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return false, fmt.Errorf("tmutil isexcluded %s: %w", volume, err)
	}
	if res.ExitCode != 0 {
		return false, fmt.Errorf("%w: tmutil isexcluded %s exited %d: %s",
			platform.ErrProviderCommandFailed, volume, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	lower := strings.ToLower(res.Stdout)
	switch {
	case strings.Contains(lower, tmExcludedMarker):
		return true, nil
	case strings.Contains(lower, tmIncludedMarker):
		return false, nil
	default:
		return false, fmt.Errorf("%w: unrecognised tmutil isexcluded output for %s: %q",
			platform.ErrProviderCommandFailed, volume, strings.TrimSpace(res.Stdout))
	}
}

func (p *IndexingStateProvider) setTimeMachineExcluded(ctx context.Context, volume string, excluded bool) error {
	sub := "removeexclusion"
	if excluded {
		sub = "addexclusion"
	}
	res, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{p.tmutil(), sub, "-v", volume},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return fmt.Errorf("tmutil %s -v %s: %w", sub, volume, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: tmutil %s -v %s exited %d: %s",
			platform.ErrProviderCommandFailed, sub, volume, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (p *IndexingStateProvider) restartFSEventsd(ctx context.Context) error {
	res, err := p.runner(ctx).Run(ctx, platform.ExecSpec{
		Argv: []string{p.launchctl(), "kickstart", "-k", fseventsdService},
		Env:  launchctlEnv(),
	})
	if err != nil {
		return fmt.Errorf("launchctl kickstart %s: %w", fseventsdService, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w: launchctl kickstart -k %s exited %d: %s",
			platform.ErrProviderCommandFailed, fseventsdService, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

type fseventsFileState struct {
	dirExisted   bool
	noLogPresent bool
	noLogMode    fs.FileMode
	noLogModeSet bool
	noLogData    []byte
}

func (p *IndexingStateProvider) readFSEventsState(volume string) (fseventsFileState, error) {
	volDir, err := platform.OpenDirNoFollow(p.hostPath(volume))
	if err != nil {
		return fseventsFileState{}, fmt.Errorf("open volume %s: %w", volume, err)
	}
	defer func() { _ = volDir.Close() }()

	fsDirFD, err := unix.Openat(int(volDir.Fd()), fseventsDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return fseventsFileState{}, nil
	}
	if err != nil {
		return fseventsFileState{}, fmt.Errorf("open %s/%s: %w", volume, fseventsDirName, err)
	}
	fsDir := os.NewFile(uintptr(fsDirFD), filepath.Join(volDir.Name(), fseventsDirName))
	defer func() { _ = fsDir.Close() }()

	st := fseventsFileState{dirExisted: true}
	var stat unix.Stat_t
	if err := unix.Fstatat(int(fsDir.Fd()), fseventsNoLogName, &stat, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		return st, nil
	} else if err != nil {
		return fseventsFileState{}, fmt.Errorf("stat %s/%s/%s: %w", volume, fseventsDirName, fseventsNoLogName, err)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return fseventsFileState{}, fmt.Errorf("%w: %s/%s/%s is not a regular file",
			ErrInvalidVolumeTarget, volume, fseventsDirName, fseventsNoLogName)
	}
	if p.afterNoLogStat != nil {
		p.afterNoLogStat()
	}
	fd, err := unix.Openat(int(fsDir.Fd()), fseventsNoLogName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fseventsFileState{}, fmt.Errorf("open %s/%s/%s: %w", volume, fseventsDirName, fseventsNoLogName, err)
	}
	f := os.NewFile(uintptr(fd), filepath.Join(fsDir.Name(), fseventsNoLogName))
	defer func() { _ = f.Close() }()

	var fst unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &fst); err != nil {
		return fseventsFileState{}, fmt.Errorf("fstat %s/%s/%s: %w", volume, fseventsDirName, fseventsNoLogName, err)
	}
	if fst.Dev != stat.Dev || fst.Ino != stat.Ino || (fst.Mode&unix.S_IFMT) != unix.S_IFREG {
		return fseventsFileState{}, fmt.Errorf("%w: %s/%s/%s dev/ino/type changed between stat and open",
			ErrMarkerChanged, volume, fseventsDirName, fseventsNoLogName)
	}
	if fst.Size > maxNoLogBytes {
		return fseventsFileState{}, fmt.Errorf("%w: %s/%s/%s size %d exceeds %d-byte bound",
			ErrMarkerChanged, volume, fseventsDirName, fseventsNoLogName, fst.Size, maxNoLogBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxNoLogBytes+1))
	if err != nil {
		return fseventsFileState{}, fmt.Errorf("read %s/%s/%s: %w", volume, fseventsDirName, fseventsNoLogName, err)
	}
	if len(data) > maxNoLogBytes {
		return fseventsFileState{}, fmt.Errorf("%w: %s/%s/%s exceeded %d-byte read bound",
			ErrMarkerChanged, volume, fseventsDirName, fseventsNoLogName, maxNoLogBytes)
	}
	st.noLogPresent = true
	st.noLogMode = fs.FileMode(fst.Mode) & fs.ModePerm
	st.noLogModeSet = true
	if len(data) > 0 {
		st.noLogData = data
	}
	return st, nil
}

// ensureFSEventsNoLog ensures <vol>/.fseventsd/no_log exists. When replace is
// false (normal apply), initial creation uses a no-replace hard-link so a
// concurrently created marker is never overwritten. When replace is true
// (restore), exact data and mode (including 0000) are written atomically.
func (p *IndexingStateProvider) ensureFSEventsNoLog(volume string, data []byte, mode fs.FileMode, replace bool) (bool, error) {
	cur, err := p.readFSEventsState(volume)
	if err != nil {
		return false, err
	}
	if cur.noLogPresent && !replace {
		return false, nil
	}
	if cur.noLogPresent && replace && cur.noLogMode == mode && bytes.Equal(cur.noLogData, data) {
		return false, nil
	}

	volDir, err := platform.OpenDirNoFollow(p.hostPath(volume))
	if err != nil {
		return false, fmt.Errorf("open volume %s: %w", volume, err)
	}
	defer func() { _ = volDir.Close() }()

	if err := unix.Mkdirat(int(volDir.Fd()), fseventsDirName, uint32(fseventsDirMode)); err != nil && !errors.Is(err, unix.EEXIST) {
		return false, fmt.Errorf("create %s/%s: %w", volume, fseventsDirName, err)
	}
	if err := volDir.Sync(); err != nil {
		return false, fmt.Errorf("fsync %s: %w", volume, err)
	}
	fsDirFD, err := unix.Openat(int(volDir.Fd()), fseventsDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, fmt.Errorf("open %s/%s: %w", volume, fseventsDirName, err)
	}
	fsDir := os.NewFile(uintptr(fsDirFD), filepath.Join(volDir.Name(), fseventsDirName))
	defer func() { _ = fsDir.Close() }()

	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return false, fmt.Errorf("temp name for no_log: %w", err)
	}
	tmpName := ".no_log.wskit-" + hex.EncodeToString(rnd[:])
	tmpFD, err := unix.Openat(int(fsDir.Fd()), tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(fseventsTmpWriteMode))
	if err != nil {
		return false, fmt.Errorf("create temp %s: %w", tmpName, err)
	}
	tmpFile := os.NewFile(uintptr(tmpFD), filepath.Join(fsDir.Name(), tmpName))
	cleanup := func() { _ = unix.Unlinkat(int(fsDir.Fd()), tmpName, 0) }
	if len(data) > 0 {
		if _, err := tmpFile.Write(data); err != nil {
			_ = tmpFile.Close()
			cleanup()
			return false, fmt.Errorf("write %s: %w", tmpName, err)
		}
	}
	if err := tmpFile.Chmod(mode); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return false, fmt.Errorf("chmod %s: %w", tmpName, err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return false, fmt.Errorf("fsync %s: %w", tmpName, err)
	}
	if err := tmpFile.Close(); err != nil {
		cleanup()
		return false, fmt.Errorf("close %s: %w", tmpName, err)
	}

	if !replace {
		if p.beforeNoLogLink != nil {
			p.beforeNoLogLink()
		}
		linkErr := unix.Linkat(int(fsDir.Fd()), tmpName, int(fsDir.Fd()), fseventsNoLogName, 0)
		cleanup()
		if errors.Is(linkErr, unix.EEXIST) {
			// A concurrent creator won; verify the existing entry is a safe regular file and preserve it untouched.
			if _, checkErr := p.readFSEventsState(volume); checkErr != nil {
				return false, checkErr
			}
			return false, nil
		}
		if linkErr != nil {
			return false, fmt.Errorf("link %s to %s: %w", tmpName, fseventsNoLogName, linkErr)
		}
	} else {
		if err := unix.Renameat(int(fsDir.Fd()), tmpName, int(fsDir.Fd()), fseventsNoLogName); err != nil {
			cleanup()
			return false, fmt.Errorf("rename %s to %s: %w", tmpName, fseventsNoLogName, err)
		}
	}
	if err := fsDir.Sync(); err != nil {
		return false, fmt.Errorf("fsync %s/%s: %w", volume, fseventsDirName, err)
	}
	return true, nil
}

func (p *IndexingStateProvider) removeFSEventsNoLog(volume string, removeEmptyDir bool) (bool, error) {
	cur, err := p.readFSEventsState(volume)
	if err != nil {
		return false, err
	}
	if !cur.dirExisted {
		return false, nil
	}
	volDir, err := platform.OpenDirNoFollow(p.hostPath(volume))
	if err != nil {
		return false, fmt.Errorf("open volume %s: %w", volume, err)
	}
	defer func() { _ = volDir.Close() }()

	fsDirFD, err := unix.Openat(int(volDir.Fd()), fseventsDirName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open %s/%s: %w", volume, fseventsDirName, err)
	}
	fsDir := os.NewFile(uintptr(fsDirFD), filepath.Join(volDir.Name(), fseventsDirName))
	changed := false
	if cur.noLogPresent {
		if err := unix.Unlinkat(int(fsDir.Fd()), fseventsNoLogName, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			_ = fsDir.Close()
			return false, fmt.Errorf("remove %s/%s/%s: %w", volume, fseventsDirName, fseventsNoLogName, err)
		}
		if err := fsDir.Sync(); err != nil {
			_ = fsDir.Close()
			return false, fmt.Errorf("fsync %s/%s: %w", volume, fseventsDirName, err)
		}
		changed = true
	}
	_ = fsDir.Close()

	if removeEmptyDir {
		if err := unix.Unlinkat(int(volDir.Fd()), fseventsDirName, unix.AT_REMOVEDIR); err != nil {
			if !errors.Is(err, unix.ENOTEMPTY) && !errors.Is(err, unix.EEXIST) && !errors.Is(err, unix.ENOENT) {
				return changed, fmt.Errorf("remove %s/%s: %w", volume, fseventsDirName, err)
			}
		} else if err := volDir.Sync(); err != nil {
			return changed, fmt.Errorf("fsync %s after removing %s: %w", volume, fseventsDirName, err)
		}
	}
	return changed, nil
}
