package indexing

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/darwin"
)

const (
	firstReceiptVersion    = 1
	firstReceiptFileName   = "indexing-first-receipt.json"
	managedStateFileName   = "indexing-managed-state.json"
	revertProgressFileName = "indexing-revert-progress.json"
	createdVolumeFileName  = "indexing-created-volume.json"
	createIntentFileName   = "indexing-create-intent.json"
	firstReceiptMode       = fs.FileMode(0o600)
	maxStateFileBytes      = 1 << 20 // 1 MiB safety bound for trusted state JSON files
	// defaultStateDir uses the canonical macOS /private/var/db location so the
	// engine's no-follow directory walk never traverses the /var symlink (B2).
	defaultStateDir = "/private/var/db/agent-workstation-kit/indexing"
)

// MarkerIdentity binds a kit-created `.noindex` marker to its exact parent
// directory and file identity so Revert never deletes unrelated, moved, or
// user-replaced files (B5, H12).
type MarkerIdentity struct {
	Path      string          `json:"path"`
	ParentDev uint64          `json:"parent_dev"`
	ParentIno uint64          `json:"parent_ino"`
	FileDev   uint64          `json:"file_dev"`
	FileIno   uint64          `json:"file_ino"`
	Size      int64           `json:"size"`
	SHA256    contract.Digest `json:"sha256"`
}

// FirstApplyReceipt records the pre-first-apply state of the target macOS
// development volume (or kit-owned `.noindex` markers in no-volume mode).
// It is written once on the first apply and never overwritten by subsequent
// re-applies, so Revert always restores the state before the first apply
// (TSK-033 AC-2, EPC-033 AC-3).
type FirstApplyReceipt struct {
	Version        int                   `json:"version"`
	Unit           contract.UnitID       `json:"unit"`
	Mode           PlanMode              `json:"mode"`
	PlanID         contract.PlanID       `json:"plan_id"`
	PlanDigest     contract.Digest       `json:"plan_digest,omitempty"`
	RecordedAt     time.Time             `json:"recorded_at"`
	VolumeIdentity darwin.VolumeIdentity `json:"volume_identity,omitempty"`
	ManagedKeys    []contract.StateKey   `json:"managed_keys,omitempty"`
	StateSnapshot  *contract.Snapshot    `json:"state_snapshot,omitempty"`
	CreatedNoIndex []string              `json:"created_noindex,omitempty"`
	CreatedMarkers []MarkerIdentity      `json:"created_markers,omitempty"`
	WorkspaceDir   string                `json:"workspace_dir,omitempty"`
	DevFolders     []string              `json:"dev_folders,omitempty"`
	CannotUndo     []string              `json:"cannot_undo,omitempty"`
}

// ManagedState tracks the settings and kit-owned `.noindex` markers actually
// managed across applies separately from the immutable FirstApplyReceipt (M3, H6, H9).
type ManagedState struct {
	Version        int                                     `json:"version"`
	Unit           contract.UnitID                         `json:"unit"`
	Mode           PlanMode                                `json:"mode"`
	VolumeIdentity darwin.VolumeIdentity                   `json:"volume_identity,omitempty"`
	ManagedKeys    []contract.StateKey                     `json:"managed_keys,omitempty"`
	AddedBaseline  *contract.Snapshot                      `json:"added_baseline,omitempty"`
	AddedBaselines map[contract.StateKey]contract.Snapshot `json:"added_baselines,omitempty"`
	CreatedNoIndex []string                                `json:"created_noindex,omitempty"`
	CreatedMarkers []MarkerIdentity                        `json:"created_markers,omitempty"`
	UpdatedAt      time.Time                               `json:"updated_at"`
}

// RevertProgress durably records an in-flight FSEvents daemon restart across
// process crashes during Revert (H4).
type RevertProgress struct {
	Version                int                   `json:"version"`
	Unit                   contract.UnitID       `json:"unit"`
	VolumeIdentity         darwin.VolumeIdentity `json:"volume_identity"`
	PendingFSEventsRestart bool                  `json:"pending_fsevents_restart"`
	UpdatedAt              time.Time             `json:"updated_at"`
}

// CreatedVolumeProvenance durably records an APFS development volume created by
// this unit so retries after an interruption post-addVolume can adopt the still
// empty volume by its exact VolumeUUID without re-creating it (H6, H13).
type CreatedVolumeProvenance struct {
	Version        int                   `json:"version"`
	Unit           contract.UnitID       `json:"unit"`
	PlanID         contract.PlanID       `json:"plan_id,omitempty"`
	PlanDigest     contract.Digest       `json:"plan_digest,omitempty"`
	VolumeIdentity darwin.VolumeIdentity `json:"volume_identity"`
	CreatedAt      time.Time             `json:"created_at"`
}

// CreateVolumeIntent durably records APFS container volume UUIDs immediately
// BEFORE `diskutil apfs addVolume` runs so crashes right across the irreversible
// creation boundary can reconcile only a proven new UUID or fail closed with a
// safe recovery hand-over (H13).
type CreateVolumeIntent struct {
	Version          int             `json:"version"`
	Unit             contract.UnitID `json:"unit"`
	PlanID           contract.PlanID `json:"plan_id"`
	PlanDigest       contract.Digest `json:"plan_digest,omitempty"`
	Container        string          `json:"container"`
	VolumeName       string          `json:"volume_name"`
	TargetMountPoint string          `json:"target_mount_point"`
	BeforeUUIDs      []string        `json:"before_uuids"`
	CreatedAt        time.Time       `json:"created_at"`
}

func (u *Unit) stateDir() string {
	dir := u.opts.StateDir
	if dir == "" {
		dir = defaultStateDir
	}
	return filepath.Clean(dir)
}

// FirstReceiptPath returns the logical path where the durable pre-first-apply
// receipt is stored.
func (u *Unit) FirstReceiptPath() string {
	return filepath.Join(u.stateDir(), firstReceiptFileName)
}

// ManagedStatePath returns the logical path where the mutable managed-settings
// ledger is stored alongside the immutable first-apply receipt.
func (u *Unit) ManagedStatePath() string {
	return filepath.Join(u.stateDir(), managedStateFileName)
}

func (u *Unit) revertProgressPath() string {
	return filepath.Join(u.stateDir(), revertProgressFileName)
}

func (u *Unit) createdVolumePath() string {
	return filepath.Join(u.stateDir(), createdVolumeFileName)
}

func (u *Unit) createIntentPath() string {
	return filepath.Join(u.stateDir(), createIntentFileName)
}

// openTrustedStateDir walks the state directory with O_NOFOLLOW|O_DIRECTORY
// while verifying trusted ownership and non-group/world-writable modes on every
// ancestor and on the state directory itself (B5).
func (u *Unit) openTrustedStateDir(logicalDir string) (*os.File, error) {
	hostDir := filepath.Clean(u.hostPath(logicalDir))
	euid := os.Geteuid()
	dirFile, err := platform.OpenDirNoFollowFunc(hostDir, func(fd int, soFar string) error {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return fmt.Errorf("%w: stat %q: %w", ErrUntrustedState, soFar, err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return fmt.Errorf("%w: %q is not a directory", ErrUntrustedState, soFar)
		}
		uid := int(st.Uid)
		if euid == 0 {
			if uid != 0 {
				return fmt.Errorf("%w: %q is owned by uid %d, want root", ErrUntrustedState, soFar, uid)
			}
		} else if uid != 0 && uid != euid {
			return fmt.Errorf("%w: %q is owned by uid %d", ErrUntrustedState, soFar, uid)
		}
		if soFar == hostDir {
			if uid != euid && (euid != 0 || uid != 0) {
				return fmt.Errorf("%w: state dir %q is owned by uid %d, want %d", ErrUntrustedState, soFar, uid, euid)
			}
			if st.Mode&0o022 != 0 {
				return fmt.Errorf("%w: state dir %q has mode %04o (group/world writable)", ErrUntrustedState, soFar, st.Mode&0o7777)
			}
			return nil
		}
		if st.Mode&0o022 != 0 && (uid != 0 || st.Mode&unix.S_ISVTX == 0) {
			return fmt.Errorf("%w: ancestor %q has mode %04o; others could replace what is below it", ErrUntrustedState, soFar, st.Mode&0o7777)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk trusted state dir %q: %w", logicalDir, err)
	}
	return dirFile, nil
}

// openTrustedCacheDir walks a kit-owned cache directory with
// O_NOFOLLOW|O_DIRECTORY and refuses any symlink, untrusted owner, or
// group/world-writable directory or non-sticky writable ancestor where another
// user could replace or edit a `.noindex` marker between verification and
// deletion (H18).
func (u *Unit) openTrustedCacheDir(logicalDir string) (*os.File, error) {
	hostDir := filepath.Clean(u.hostPath(logicalDir))
	euid := os.Geteuid()
	dirFile, err := platform.OpenDirNoFollowFunc(hostDir, func(fd int, soFar string) error {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return fmt.Errorf("%w: stat %q: %w", ErrUntrustedState, soFar, err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return fmt.Errorf("%w: %q is not a directory", ErrUntrustedState, soFar)
		}
		uid := int(st.Uid)
		if euid == 0 {
			if uid != 0 {
				return fmt.Errorf("%w: cache dir component %q is owned by uid %d, want root", ErrUntrustedState, soFar, uid)
			}
		} else if uid != 0 && uid != euid {
			return fmt.Errorf("%w: cache dir component %q is owned by uid %d", ErrUntrustedState, soFar, uid)
		}
		if soFar == hostDir {
			if uid != euid && (euid != 0 || uid != 0) {
				return fmt.Errorf("%w: cache dir %q is owned by uid %d, want %d", ErrUntrustedState, soFar, uid, euid)
			}
			if st.Mode&0o022 != 0 {
				return fmt.Errorf("%w: cache dir %q has mode %04o (group/world writable; replacement cannot be excluded)", ErrUntrustedState, soFar, st.Mode&0o7777)
			}
			return nil
		}
		if st.Mode&0o022 != 0 && (uid != 0 || st.Mode&unix.S_ISVTX == 0) {
			return fmt.Errorf("%w: cache ancestor %q has mode %04o; others could replace what is below it", ErrUntrustedState, soFar, st.Mode&0o7777)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk trusted cache dir %q: %w", logicalDir, err)
	}
	return dirFile, nil
}

// checkTrustedCacheDirOrAncestor verifies cache-dir trust at plan time even if
// the leaf cache directory does not exist yet: if the directory exists, it is
// verified in full; otherwise its deepest existing ancestor is verified.
func (u *Unit) checkTrustedCacheDirOrAncestor(logicalDir string) error {
	f, err := u.openTrustedCacheDir(logicalDir)
	if err == nil {
		_ = f.Close()
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, unix.ENOENT) {
		return err
	}
	cur := filepath.Clean(logicalDir)
	for cur != "/" && cur != "." {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
		af, aerr := u.openTrustedCacheDir(cur)
		if aerr == nil {
			_ = af.Close()
			return nil
		}
		if !errors.Is(aerr, fs.ErrNotExist) && !errors.Is(aerr, unix.ENOENT) {
			return aerr
		}
	}
	return nil
}

func (u *Unit) readRawStateFile(logicalPath string) ([]byte, bool, error) {
	dirFile, err := u.openTrustedStateDir(filepath.Dir(logicalPath))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOENT) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open trusted state dir for %s: %w", logicalPath, err)
	}
	defer func() { _ = dirFile.Close() }()

	base := filepath.Base(logicalPath)
	fd, err := unix.Openat(int(dirFile.Fd()), base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, false, nil
	}
	if errors.Is(err, unix.ELOOP) {
		return nil, false, fmt.Errorf("%w: %s is a symlink", ErrCorruptReceipt, logicalPath)
	}
	if err != nil {
		return nil, false, fmt.Errorf("open %s: %w", logicalPath, err)
	}
	f := os.NewFile(uintptr(fd), filepath.Join(dirFile.Name(), base))
	defer func() { _ = f.Close() }()

	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return nil, false, fmt.Errorf("fstat %s: %w", logicalPath, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, false, fmt.Errorf("%w: %s is not a regular file", ErrCorruptReceipt, logicalPath)
	}
	if st.Nlink > 1 {
		return nil, false, fmt.Errorf("%w: %s has %d hard links", ErrUntrustedState, logicalPath, st.Nlink)
	}
	euid := os.Geteuid()
	uid := int(st.Uid)
	if (euid == 0 && uid != 0) || (euid != 0 && uid != 0 && uid != euid) {
		return nil, false, fmt.Errorf("%w: %s is owned by untrusted uid %d", ErrUntrustedState, logicalPath, uid)
	}
	if st.Mode&0o022 != 0 {
		return nil, false, fmt.Errorf("%w: %s has mode %04o (group/world writable)", ErrUntrustedState, logicalPath, st.Mode&0o7777)
	}
	if st.Size > maxStateFileBytes {
		return nil, false, fmt.Errorf("%w: %s exceeds %d-byte limit", ErrCorruptReceipt, logicalPath, maxStateFileBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxStateFileBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", logicalPath, err)
	}
	if len(data) > maxStateFileBytes {
		return nil, false, fmt.Errorf("%w: %s exceeded %d-byte read limit", ErrCorruptReceipt, logicalPath, maxStateFileBytes)
	}
	return data, true, nil
}

func (u *Unit) readJSONStateFile(logicalPath string, dst any) (bool, error) {
	data, exists, err := u.readRawStateFile(logicalPath)
	if err != nil || !exists {
		return exists, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return false, fmt.Errorf("%w: decode %s: %w", ErrCorruptReceipt, logicalPath, err)
	}
	return true, nil
}

func (u *Unit) writeAtomicStateFile(logicalPath string, data []byte) error {
	if err := u.ensureStateDir(); err != nil {
		return err
	}
	dirFile, err := u.openTrustedStateDir(filepath.Dir(logicalPath))
	if err != nil {
		return fmt.Errorf("open state dir %s: %w", filepath.Dir(logicalPath), err)
	}
	defer func() { _ = dirFile.Close() }()

	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("temp name for %s: %w", logicalPath, err)
	}
	base := filepath.Base(logicalPath)
	tmpName := "." + base + ".tmp-" + hex.EncodeToString(rnd[:])
	tmpFD, err := unix.Openat(int(dirFile.Fd()), tmpName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(firstReceiptMode))
	if err != nil {
		return fmt.Errorf("create temp state file %s: %w", tmpName, err)
	}
	tmpFile := os.NewFile(uintptr(tmpFD), filepath.Join(dirFile.Name(), tmpName))
	cleanup := func() { _ = unix.Unlinkat(int(dirFile.Fd()), tmpName, 0) }
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return fmt.Errorf("write %s: %w", logicalPath, err)
	}
	if err := tmpFile.Chmod(firstReceiptMode); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return fmt.Errorf("chmod %s: %w", logicalPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return fmt.Errorf("fsync %s: %w", logicalPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close %s: %w", logicalPath, err)
	}
	if err := unix.Renameat(int(dirFile.Fd()), tmpName, int(dirFile.Fd()), base); err != nil {
		cleanup()
		return fmt.Errorf("rename %s: %w", logicalPath, err)
	}
	if err := dirFile.Sync(); err != nil {
		return fmt.Errorf("fsync state dir %s: %w", filepath.Dir(logicalPath), err)
	}
	return nil
}

func (u *Unit) removeStateFile(logicalPath string) error {
	dirFile, err := u.openTrustedStateDir(filepath.Dir(logicalPath))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open state dir %s: %w", filepath.Dir(logicalPath), err)
	}
	defer func() { _ = dirFile.Close() }()
	if err := unix.Unlinkat(int(dirFile.Fd()), filepath.Base(logicalPath), 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("remove %s: %w", logicalPath, err)
	}
	if err := dirFile.Sync(); err != nil {
		return fmt.Errorf("fsync state dir %s: %w", filepath.Dir(logicalPath), err)
	}
	return nil
}

func (u *Unit) readFirstReceipt() (*FirstApplyReceipt, bool, error) {
	var rec FirstApplyReceipt
	exists, err := u.readJSONStateFile(u.FirstReceiptPath(), &rec)
	if err != nil || !exists {
		return nil, exists, err
	}
	if rec.Version != firstReceiptVersion || rec.Unit != contract.UnitIndexing {
		return nil, false, fmt.Errorf("%w: invalid version %d or unit %q in %s", ErrCorruptReceipt, rec.Version, rec.Unit, u.FirstReceiptPath())
	}
	return &rec, true, nil
}

// ReadFirstReceipt returns the persisted pre-first-apply receipt if one exists.
func (u *Unit) ReadFirstReceipt() (*FirstApplyReceipt, bool, error) {
	return u.readFirstReceipt()
}

func (u *Unit) readManagedState() (*ManagedState, bool, error) {
	var st ManagedState
	exists, err := u.readJSONStateFile(u.ManagedStatePath(), &st)
	if err != nil || !exists {
		return nil, exists, err
	}
	if st.Version != firstReceiptVersion || st.Unit != contract.UnitIndexing {
		return nil, false, fmt.Errorf("%w: invalid version %d or unit %q in %s", ErrCorruptReceipt, st.Version, st.Unit, u.ManagedStatePath())
	}
	return &st, true, nil
}

func (u *Unit) readRevertProgress() (*RevertProgress, bool, error) {
	var prog RevertProgress
	exists, err := u.readJSONStateFile(u.revertProgressPath(), &prog)
	if err != nil || !exists {
		return nil, exists, err
	}
	if prog.Version != firstReceiptVersion || prog.Unit != contract.UnitIndexing {
		return nil, false, fmt.Errorf("%w: invalid version %d or unit %q in %s", ErrCorruptReceipt, prog.Version, prog.Unit, u.revertProgressPath())
	}
	return &prog, true, nil
}

func (u *Unit) writeRevertProgress(id darwin.VolumeIdentity, pendingRestart bool) error {
	prog := RevertProgress{
		Version:                firstReceiptVersion,
		Unit:                   contract.UnitIndexing,
		VolumeIdentity:         id,
		PendingFSEventsRestart: pendingRestart,
		UpdatedAt:              u.opts.Now().UTC(),
	}
	data, err := json.MarshalIndent(prog, "", "  ")
	if err != nil {
		return fmt.Errorf("encode revert progress: %w", err)
	}
	return u.writeAtomicStateFile(u.revertProgressPath(), append(data, '\n'))
}

func (u *Unit) readCreatedVolume() (*CreatedVolumeProvenance, bool, error) {
	var prov CreatedVolumeProvenance
	exists, err := u.readJSONStateFile(u.createdVolumePath(), &prov)
	if err != nil || !exists {
		return nil, exists, err
	}
	if prov.Version != firstReceiptVersion || prov.Unit != contract.UnitIndexing {
		return nil, false, fmt.Errorf("%w: invalid version %d or unit %q in %s", ErrCorruptReceipt, prov.Version, prov.Unit, u.createdVolumePath())
	}
	return &prov, true, nil
}

func (u *Unit) writeCreatedVolume(id darwin.VolumeIdentity, planID contract.PlanID, planDigest contract.Digest) error {
	prov := CreatedVolumeProvenance{
		Version:        firstReceiptVersion,
		Unit:           contract.UnitIndexing,
		PlanID:         planID,
		PlanDigest:     planDigest,
		VolumeIdentity: id,
		CreatedAt:      u.opts.Now().UTC(),
	}
	data, err := json.MarshalIndent(prov, "", "  ")
	if err != nil {
		return fmt.Errorf("encode created volume provenance: %w", err)
	}
	return u.writeAtomicStateFile(u.createdVolumePath(), append(data, '\n'))
}

func (u *Unit) readCreateIntent() (*CreateVolumeIntent, bool, error) {
	var intent CreateVolumeIntent
	exists, err := u.readJSONStateFile(u.createIntentPath(), &intent)
	if err != nil || !exists {
		return nil, exists, err
	}
	if intent.Version != firstReceiptVersion || intent.Unit != contract.UnitIndexing {
		return nil, false, fmt.Errorf("%w: invalid version %d or unit %q in %s", ErrCorruptReceipt, intent.Version, intent.Unit, u.createIntentPath())
	}
	return &intent, true, nil
}

func (u *Unit) writeCreateIntent(intent CreateVolumeIntent) error {
	intent.Version = firstReceiptVersion
	intent.Unit = contract.UnitIndexing
	data, err := json.MarshalIndent(intent, "", "  ")
	if err != nil {
		return fmt.Errorf("encode create volume intent: %w", err)
	}
	return u.writeAtomicStateFile(u.createIntentPath(), append(data, '\n'))
}

func encodeFirstReceipt(rec FirstApplyReceipt) ([]byte, error) {
	rec.Version = firstReceiptVersion
	rec.Unit = contract.UnitIndexing
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode first-apply receipt: %w", err)
	}
	return append(data, '\n'), nil
}

func encodeManagedState(st ManagedState) ([]byte, error) {
	st.Version = firstReceiptVersion
	st.Unit = contract.UnitIndexing
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode managed state: %w", err)
	}
	return append(data, '\n'), nil
}
