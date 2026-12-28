package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// EntryKind is what a declared path was before the apply.
type EntryKind string

// Entry kinds.
const (
	KindAbsent  EntryKind = "absent"
	KindFile    EntryKind = "file"
	KindSymlink EntryKind = "symlink"
	// KindCreated marks a file proven created by this run via a no-replace
	// operation; rollback unlinks it ONLY when live parent and file identity,
	// size, and content digest still match.
	KindCreated EntryKind = "created"
)

const (
	stateBackupPrefix     = "state-"
	manifestVersionLegacy = 1
	manifestVersion       = 2
)

// ManifestEntry is the full backup of one declared path, including owner,
// mode, extended attributes, ACLs and content digest.
type ManifestEntry struct {
	Path          string          `json:"path"`
	Kind          EntryKind       `json:"kind"`
	Mode          fs.FileMode     `json:"mode,omitempty"`
	UID           int             `json:"uid,omitempty"`
	GID           int             `json:"gid,omitempty"`
	Digest        contract.Digest `json:"digest,omitempty"`
	Data          string          `json:"data,omitempty"`
	Link          string          `json:"link,omitempty"`
	XattrsStatus  MetadataSupport `json:"xattrs_status,omitempty"`
	Xattrs        []XattrEntry    `json:"xattrs,omitempty"`
	DroppedXattrs []string        `json:"dropped_xattrs,omitempty"`
	ACLStatus     MetadataSupport `json:"acl_status,omitempty"`
	ACL           *FileACL        `json:"acl,omitempty"`
	ParentDev     uint64          `json:"parent_dev,omitempty"`
	ParentIno     uint64          `json:"parent_ino,omitempty"`
	FileDev       uint64          `json:"file_dev,omitempty"`
	FileIno       uint64          `json:"file_ino,omitempty"`
	Size          int64           `json:"size,omitempty"`
	TempName      string          `json:"temp_name,omitempty"`

	// id names the live file that this entry describes. It is not stored here.
	id fileID
	// noFolder is set for a live path below a link: see RecoveryTarget.NoFolder.
	noFolder string
}

func (en ManifestEntry) fileMetadata() FileMetadata {
	return FileMetadata{
		XattrsStatus:  en.XattrsStatus,
		Xattrs:        en.Xattrs,
		DroppedXattrs: en.DroppedXattrs,
		ACLStatus:     en.ACLStatus,
		ACL:           en.ACL,
	}
}

// ManifestState is the backup of one StateProvider taken before any mutation
// to that provider during the run.
type ManifestState struct {
	Provider contract.StateProviderName `json:"provider"`
	Digest   contract.Digest            `json:"digest"`
	Data     string                     `json:"data"`
}

// Manifest lists the backups of a run. It is written and fsynced last, so it
// exists only for a complete backup. Version 2 encodes XattrEntry.Name as
// base64 bytes for lossless non-UTF-8 support; UnmarshalJSON also decodes
// legacy (version 0/1) manifests whose xattr names were plain JSON strings.
type Manifest struct {
	Version int             `json:"version,omitempty"`
	RunID   contract.RunID  `json:"run_id"`
	Unit    contract.UnitID `json:"unit"`
	Entries []ManifestEntry `json:"entries"`
	States  []ManifestState `json:"states,omitempty"`
}

// MarshalJSON always writes the current versioned manifest format (version 2,
// with lossless base64-encoded xattr names).
func (m Manifest) MarshalJSON() ([]byte, error) {
	type manifestWire struct {
		Version int             `json:"version"`
		RunID   contract.RunID  `json:"run_id"`
		Unit    contract.UnitID `json:"unit"`
		Entries []ManifestEntry `json:"entries"`
		States  []ManifestState `json:"states,omitempty"`
	}
	w := manifestWire{
		Version: manifestVersion,
		RunID:   m.RunID,
		Unit:    m.Unit,
		Entries: m.Entries,
		States:  m.States,
	}
	data, err := json.Marshal(w)
	if err != nil {
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	return data, nil
}

// UnmarshalJSON decodes both version 2 manifests (base64 []byte xattr names)
// and legacy version 0/1 manifests (plain string xattr names) strictly,
// rejecting unknown fields and unsupported versions.
func (m *Manifest) UnmarshalJSON(data []byte) error {
	type rawEntry struct {
		Path          string            `json:"path"`
		Kind          EntryKind         `json:"kind"`
		Mode          fs.FileMode       `json:"mode,omitempty"`
		UID           int               `json:"uid,omitempty"`
		GID           int               `json:"gid,omitempty"`
		Digest        contract.Digest   `json:"digest,omitempty"`
		Data          string            `json:"data,omitempty"`
		Link          string            `json:"link,omitempty"`
		XattrsStatus  MetadataSupport   `json:"xattrs_status,omitempty"`
		Xattrs        []json.RawMessage `json:"xattrs,omitempty"`
		DroppedXattrs []string          `json:"dropped_xattrs,omitempty"`
		ACLStatus     MetadataSupport   `json:"acl_status,omitempty"`
		ACL           *FileACL          `json:"acl,omitempty"`
		ParentDev     uint64            `json:"parent_dev,omitempty"`
		ParentIno     uint64            `json:"parent_ino,omitempty"`
		FileDev       uint64            `json:"file_dev,omitempty"`
		FileIno       uint64            `json:"file_ino,omitempty"`
		Size          int64             `json:"size,omitempty"`
		TempName      string            `json:"temp_name,omitempty"`
	}
	type rawManifest struct {
		Version int             `json:"version,omitempty"`
		RunID   contract.RunID  `json:"run_id"`
		Unit    contract.UnitID `json:"unit"`
		Entries []rawEntry      `json:"entries"`
		States  []ManifestState `json:"states,omitempty"`
	}
	var raw rawManifest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("decode manifest: %w", err)
	}
	ver := raw.Version
	if ver != 0 && ver != manifestVersionLegacy && ver != manifestVersion {
		return fmt.Errorf("%w: unsupported manifest version %d", ErrCorruptRecord, raw.Version)
	}
	// Track whether an unversioned manifest (version == 0) is consistently
	// legacy string-encoded or unversioned base64-encoded (from 2a6b1d5).
	unversionedMode := 0 // 0 = undecided, 1 = legacy string, 2 = base64
	entries := make([]ManifestEntry, len(raw.Entries))
	for i, re := range raw.Entries {
		xattrs, err := decodeManifestXattrs(ver, re.Xattrs, &unversionedMode)
		if err != nil {
			return err
		}
		entries[i] = ManifestEntry{
			Path:          re.Path,
			Kind:          re.Kind,
			Mode:          re.Mode,
			UID:           re.UID,
			GID:           re.GID,
			Digest:        re.Digest,
			Data:          re.Data,
			Link:          re.Link,
			XattrsStatus:  re.XattrsStatus,
			Xattrs:        xattrs,
			DroppedXattrs: re.DroppedXattrs,
			ACLStatus:     re.ACLStatus,
			ACL:           re.ACL,
			ParentDev:     re.ParentDev,
			ParentIno:     re.ParentIno,
			FileDev:       re.FileDev,
			FileIno:       re.FileIno,
			Size:          re.Size,
			TempName:      re.TempName,
		}
	}
	if ver == 0 {
		if unversionedMode == manifestVersion {
			ver = manifestVersion
		} else {
			ver = manifestVersionLegacy
		}
	}
	*m = Manifest{
		Version: ver,
		RunID:   raw.RunID,
		Unit:    raw.Unit,
		Entries: entries,
		States:  raw.States,
	}
	return nil
}

func decodeManifestXattrs(ver int, raw []json.RawMessage, unversionedMode *int) ([]XattrEntry, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]XattrEntry, len(raw))
	for i, item := range raw {
		dec := json.NewDecoder(bytes.NewReader(item))
		dec.DisallowUnknownFields()
		switch ver {
		case manifestVersion:
			var cur XattrEntry
			if err := dec.Decode(&cur); err != nil {
				return nil, fmt.Errorf("decode xattr entry: %w", err)
			}
			out[i] = cur
		case manifestVersionLegacy:
			var legacy struct {
				Name  string `json:"name"`
				Value []byte `json:"value"`
			}
			if err := dec.Decode(&legacy); err != nil {
				return nil, fmt.Errorf("decode legacy xattr entry: %w", err)
			}
			out[i] = XattrEntry{Name: []byte(legacy.Name), Value: legacy.Value}
		case 0:
			var unv struct {
				Name  string `json:"name"`
				Value []byte `json:"value"`
			}
			if err := dec.Decode(&unv); err != nil {
				return nil, fmt.Errorf("decode unversioned xattr entry: %w", err)
			}
			decoded, mode, err := disambiguateUnversionedXattrName(unv.Name)
			if err != nil {
				return nil, err
			}
			if *unversionedMode != 0 && *unversionedMode != mode {
				return nil, fmt.Errorf("%w: unversioned manifest mixes literal and base64 xattr names", ErrCorruptRecord)
			}
			*unversionedMode = mode
			out[i] = XattrEntry{Name: decoded, Value: unv.Value}
		default:
			return nil, fmt.Errorf("%w: unsupported manifest version %d", ErrCorruptRecord, ver)
		}
	}
	return out, nil
}

// disambiguateUnversionedXattrName distinguishes pre-versioning literal xattr
// strings (such as "user.k" or "com.example.foo", which contain non-base64
// characters like '.') from unversioned base64-encoded xattr names written
// before Manifest.Version was added (such as "dXNlci5r" -> "user.k"). Anything
// that could plausibly be either format (such as "aaaa") is refused with
// ErrCorruptRecord rather than guessed.
func disambiguateUnversionedXattrName(rawName string) (name []byte, mode int, err error) {
	if rawName == "" {
		return nil, 0, fmt.Errorf("%w: empty xattr name in unversioned manifest", ErrCorruptRecord)
	}
	decoded, isB64 := tryStrictBase64Xattr(rawName)
	if !isB64 {
		return []byte(rawName), manifestVersionLegacy, nil
	}
	if hasKnownXattrNamespace(decoded) {
		return decoded, manifestVersion, nil
	}
	return nil, 0, fmt.Errorf("%w: ambiguous unversioned xattr name %q (cannot distinguish literal string from base64 without manifest version)", ErrCorruptRecord, rawName)
}

func tryStrictBase64Xattr(s string) ([]byte, bool) {
	if len(s) == 0 || len(s)%4 != 0 {
		return nil, false
	}
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || len(b) == 0 || bytes.IndexByte(b, 0) >= 0 {
		return nil, false
	}
	return b, true
}

func hasKnownXattrNamespace(b []byte) bool {
	for _, pref := range []string{
		"user.", "system.", "security.", "trusted.",
		"com.", "org.", "net.", "io.", "dev.", "apple.",
	} {
		if len(b) > len(pref) && bytes.HasPrefix(b, []byte(pref)) {
			return true
		}
	}
	return false
}

func (m *Manifest) entry(path string) (ManifestEntry, bool) {
	for _, en := range m.Entries {
		if en.Path == path {
			return en, true
		}
	}
	return ManifestEntry{}, false
}

func (m *Manifest) hasState(name contract.StateProviderName) bool {
	for _, st := range m.States {
		if st.Provider == name {
			return true
		}
	}
	return false
}

func digest(data []byte) contract.Digest {
	sum := sha256.Sum256(data)
	return contract.Digest(hex.EncodeToString(sum[:]))
}

// deferredSnapshotProvider lets a state provider defer its initial pre-apply
// snapshot until its target resource (such as a newly created APFS volume) is
// created during Apply; Tx.SetState then captures the first snapshot before
// mutating state.
type deferredSnapshotProvider interface {
	DeferInitialSnapshot() bool
}

// backup copies every declared path (with owner, mode, xattrs, ACLs and
// digest) and snapshots every matching registered state provider into the
// run's backup folder, then writes and fsyncs manifest.json last.
func (e *Engine) backup(ctx context.Context, runID contract.RunID, desc contract.Description) (*Manifest, error) {
	paths, err := declaredPaths(desc)
	if err != nil {
		return nil, err
	}
	dir := e.backupDir(runID)
	if err := e.mkdirDurable(dir); err != nil {
		return nil, err
	}
	m := &Manifest{Version: manifestVersion, RunID: runID, Unit: desc.Unit}
	for i, p := range paths {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("backup: %w", err)
		}
		en, err := e.backupOne(dir, strconv.Itoa(i), p)
		if err != nil {
			return nil, err
		}
		m.Entries = append(m.Entries, en)
		e.fault(PointBackupEntry)
	}
	if e.opts.Scope == contract.ScopeUser {
		if err := e.syncFolders(paths); err != nil {
			return nil, err
		}
	}
	for i, name := range e.matchedProviders(desc.OwnedStateKeys) {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("backup state %s: %w", name, err)
		}
		p := e.opts.Providers[name]
		if dp, ok := p.(deferredSnapshotProvider); ok && dp.DeferInitialSnapshot() {
			continue
		}
		snap, err := p.Snapshot(ctx)
		if err != nil {
			return nil, fmt.Errorf("snapshot state %s: %w", name, err)
		}
		if snap.Provider != name {
			return nil, fmt.Errorf("%w: provider %q returned snapshot for %q", platform.ErrSnapshotProviderMismatch, name, snap.Provider)
		}
		fileName := stateBackupPrefix + strconv.Itoa(i)
		if err := e.atomicWrite(filepath.Join(dir, fileName), fileSpec{data: snap.Data, perm: 0o600}); err != nil {
			return nil, err
		}
		m.States = append(m.States, ManifestState{
			Provider: name,
			Digest:   digest(snap.Data),
			Data:     fileName,
		})
		e.fault(PointBackupEntry)
	}
	// Before the manifest, which says that the backup is complete: whoever finds a
	// manifest needs the record of changes too.
	after := e.newAfter(m)
	// The timer can take a run back that ended before its first change.
	after.rec.DependsOn, after.rec.Guarded = desc.DependsOn, e.opts.BeforeChange != nil
	if err := after.write(after.rec); err != nil {
		return nil, err
	}
	if err := e.writeJSON(filepath.Join(dir, manifestFile), m); err != nil {
		return nil, err
	}
	e.fault(PointManifest)
	return m, nil
}

// syncFolders makes what is at paths now survive a power cut. A run that finds a
// target as it should be does not write it, although an earlier run can have
// changed it and then failed to sync its folder. So a run calls this before its
// first change, and a failure ends it with nothing changed.
func (e *Engine) syncFolders(paths []string) error {
	synced := map[string]bool{}
	for _, path := range paths {
		folder := filepath.Dir(path)
		if synced[folder] {
			continue
		}
		synced[folder] = true
		p, err := e.openParent(e.real(path))
		if errors.Is(err, fs.ErrNotExist) {
			continue // no folder, so nothing in it
		}
		if err != nil {
			return err
		}
		err = e.syncDir(p)
		p.close()
		if err != nil {
			return fmt.Errorf("make the present state of %s durable: %w", folder, err)
		}
	}
	return nil
}

// matchedProviders returns the sorted names of registered providers that own
// at least one key in keys.
func (e *Engine) matchedProviders(keys []contract.StateKey) []contract.StateProviderName {
	if len(e.opts.Providers) == 0 || len(keys) == 0 {
		return nil
	}
	seen := map[contract.StateProviderName]bool{}
	var out []contract.StateProviderName
	for _, k := range keys {
		name := e.providerNameForKey(k)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func (e *Engine) providerNameForKey(key contract.StateKey) contract.StateProviderName {
	s := string(key)
	if strings.HasPrefix(s, keyPackage) {
		if _, ok := e.lookupProvider(contract.ProviderPackages); ok {
			return contract.ProviderPackages
		}
		return ""
	}
	e.provMu.RLock()
	defer e.provMu.RUnlock()
	for name := range e.opts.Providers {
		ns := string(name)
		if s == ns || strings.HasPrefix(s, ns+".") || strings.HasPrefix(s, ns+":") {
			return name
		}
	}
	return ""
}

func (e *Engine) backupOne(dir, name, path string) (ManifestEntry, error) {
	p, err := e.openParent(e.real(path))
	if errors.Is(err, fs.ErrNotExist) {
		return ManifestEntry{Path: path, Kind: KindAbsent}, nil
	}
	if err != nil {
		return ManifestEntry{}, err
	}
	defer p.close()
	st, err := p.lstat()
	if errors.Is(err, fs.ErrNotExist) {
		return ManifestEntry{Path: path, Kind: KindAbsent}, nil
	}
	if err != nil {
		return ManifestEntry{}, err
	}
	if err := e.checkPackageDBStat(st, path); err != nil {
		return ManifestEntry{}, err
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		if e.opts.afterLstat != nil {
			e.opts.afterLstat(path)
		}
		f, fst, err := p.openChecked(st)
		if err != nil {
			return ManifestEntry{}, err
		}
		if err := e.checkPackageDBStat(fst, path); err != nil {
			_ = f.Close()
			return ManifestEntry{}, err
		}
		if fst.Nlink > 1 {
			_ = f.Close()
			return ManifestEntry{}, fmt.Errorf("%w: %q has %d links", ErrHardLinkTarget, path, fst.Nlink)
		}
		// Take every attribute (mode, owner, size, xattrs, ACLs and content)
		// from the opened descriptor so a concurrent swap cannot split them.
		en := ManifestEntry{
			Path: path,
			Kind: KindFile,
			Mode: unixMode(fst),
			UID:  int(fst.Uid),
			GID:  int(fst.Gid),
			Data: name,
		}
		meta, metaErr := e.meta().Read(f)
		if metaErr != nil {
			_ = f.Close()
			return ManifestEntry{}, fmt.Errorf("read metadata of %q: %w", path, metaErr)
		}
		data, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil {
			return ManifestEntry{}, fmt.Errorf("read %q: %w", path, err)
		}
		if int64(len(data)) != fst.Size {
			return ManifestEntry{}, fmt.Errorf("%w: %q size changed during read (%d vs %d)", ErrTargetChanged, path, len(data), fst.Size)
		}
		en.Digest = digest(data)
		en.XattrsStatus, en.Xattrs, en.DroppedXattrs = meta.XattrsStatus, meta.Xattrs, meta.DroppedXattrs
		en.ACLStatus, en.ACL = meta.ACLStatus, meta.ACL
		if err := e.atomicWrite(filepath.Join(dir, name), fileSpec{data: data, perm: 0o600}); err != nil {
			return ManifestEntry{}, err
		}
		return en, nil
	case unix.S_IFLNK:
		return ManifestEntry{}, fmt.Errorf("%w: %q %s", ErrUnsupportedTarget, path, errLinkTarget)
	default:
		return ManifestEntry{}, fmt.Errorf("%w: %q has file type %o", ErrUnsupportedTarget, path, st.Mode&unix.S_IFMT)
	}
}

// unixMode converts a raw stat mode to the bits a backup keeps.
func unixMode(st unix.Stat_t) fs.FileMode {
	m := fs.FileMode(st.Mode) & fs.ModePerm
	if st.Mode&unix.S_ISUID != 0 {
		m |= fs.ModeSetuid
	}
	if st.Mode&unix.S_ISGID != 0 {
		m |= fs.ModeSetgid
	}
	if st.Mode&unix.S_ISVTX != 0 {
		m |= fs.ModeSticky
	}
	return m
}

func (e *Engine) readManifest(runID contract.RunID) (*Manifest, error) {
	var m Manifest
	path := filepath.Join(e.backupDir(runID), manifestFile)
	found, err := readJSON(path, &m)
	if err != nil {
		return nil, err
	}
	if !found || m.RunID != runID {
		return nil, fmt.Errorf("%w: no manifest for run %q", ErrCorruptRecord, runID)
	}
	return &m, nil
}

// restore validates the whole manifest, replays every state snapshot and file
// entry in m in reverse order, verifies content and metadata against the
// manifest, and runs every configured RestoreValidator. It is idempotent: a
// restore a kill interrupted is finished by running it again. Every error is
// wrapped in ErrRestoreFailed so it fails closed with exit 4 and leaves the
// intent unfinished.
//
// A target that is neither as before the run nor proven by the run's record to
// be its own finished work is not an error: restore leaves it, restores the
// others and names it in left. after is the open record of the run. It is nil
// after a crash and is then read; without a usable record nothing is changed.
func (e *Engine) restore(ctx context.Context, l *locks, rec *Record, m *Manifest, after *afterLog, log io.Writer) (left *FilesLeftError, err error) {
	left, err = e.restoreInner(ctx, l, rec, m, after, log)
	if err != nil {
		// Their text says that the run is closed. The next start names them again.
		left.Kept = nil
		return left, fmt.Errorf("%w: %w", ErrRestoreFailed, errors.Join(err, left.orNil()))
	}
	return left, nil
}

func (e *Engine) restoreInner(ctx context.Context, l *locks, rec *Record, m *Manifest, after *afterLog, log io.Writer) (*FilesLeftError, error) {
	dir := e.backupDir(m.RunID)
	left := &FilesLeftError{}
	if err := e.validateManifestForRestore(dir, m); err != nil {
		return left, err
	}
	if after == nil {
		var err error
		if after, err = e.readAfter(m); err != nil {
			return left, err
		}
	}
	// Before the first change, so that a full disk stops the restore while
	// everything is still as it was.
	if err := e.markForeign(ctx, m, after); err != nil {
		return left, err
	}
	guarded := after.rec.Guarded
	if guarded || e.opts.Scope == contract.ScopeUser {
		stay, err := e.restoreSettings(ctx, l, rec, after, log)
		if left.Files = append(left.Files, stay...); err != nil {
			return left, err
		}
		if err := e.removeUnfinished(m.RunID, guarded); err != nil {
			return left, err
		}
	}
	// A root run without a safety timer and a selfRestorer record no value per key,
	// so their snapshots are replayed.
	watch := func() func() error { return after.watch(m) }
	for _, st := range slices.Backward(m.States) {
		if p, ok := e.lookupProvider(st.Provider); ok && e.byKey(p, guarded) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return left, fmt.Errorf("restore state %s: %w", st.Provider, err)
		}
		kept, err := e.restoreState(ctx, l, rec, dir, st, log, watch)
		if err != nil {
			return left, err
		}
		left.Kept = append(left.Kept, kept...)
		e.fault(PointRestoreEntry)
	}
	for _, en := range slices.Backward(after.rec.inWriteOrder(m.Entries)) {
		if err := ctx.Err(); err != nil {
			return left, fmt.Errorf("restore: %w", err)
		}
		var stays *LeftFile
		var err error
		if why := e.heldBack(m, en, left.paths()); why != "" {
			stays = &LeftFile{Path: en.Path, Why: why}
		} else if stays, err = e.restoreOne(dir, en, after); err != nil {
			return left, err
		}
		if stays != nil {
			left.Files = append(left.Files, *stays)
			// Durable before anything else happens: an undo must name it.
			if err := after.markLeft(en.Path); err != nil {
				return left, err
			}
		} else if err := e.verifyRestoredEntry(en); err != nil {
			return left, err
		}
		e.fault(PointRestoreEntry)
	}
	for _, v := range e.opts.Validators {
		if err := ctx.Err(); err != nil {
			return left, fmt.Errorf("validate restore: %w", err)
		}
		if err := v.Validate(ctx); err != nil {
			if len(left.Files) > 0 {
				// The left files can be the reason, and each later start would
				// meet them again. Report it with them and close the run.
				left.Checks = append(left.Checks, fmt.Sprintf("validator %q: %s", v.Name(), err.Error()))
				continue
			}
			return left, fmt.Errorf("%w: validator %q: %w", ErrRestoreValidation, v.Name(), err)
		}
	}
	return left, nil
}

// markForeign notes every target that the restore will leave alone, and every
// one that is already as before. A target it cannot look at is not its concern:
// the restore meets the same error.
func (e *Engine) markForeign(ctx context.Context, m *Manifest, after *afterLog) error {
	var foreign, before []string
	for _, s := range after.settings() {
		t, step, err := e.settingTarget(ctx, s, s.Values[0])
		switch {
		case err != nil:
		case t.Effect == EffectKeep:
			before = append(before, t.Target)
		case !s.owns(step.now):
			foreign = append(foreign, t.Target)
		}
	}
	for _, en := range m.Entries {
		if en.Kind == KindCreated {
			continue
		}
		p, err := e.openParent(e.real(en.Path))
		if err != nil {
			continue
		}
		_, err = e.checkRestorable(p, en, after)
		p.close()
		switch {
		case errors.Is(err, errTargetForeign):
			foreign = append(foreign, en.Path)
		case errors.Is(err, errTargetBefore):
			before = append(before, en.Path)
		}
	}
	if err := after.settle(foreign, before); err != nil {
		return notesNotSaved(foreign, err)
	}
	return nil
}

// notesNotSaved reports that settle failed, so that nothing was put back.
func notesNotSaved(stay []string, err error) error {
	if len(stay) == 0 {
		return fmt.Errorf("nothing was put back, because the notes about this could not be saved: %w", err)
	}
	return fmt.Errorf("nothing was put back, because the note that %s stays as it is could not be saved: %w", strings.Join(stay, ", "), err)
}

// validateManifestForRestore checks the whole manifest and every live target's
// restorability (parent accessibility/writability, absence of symlinks or
// package-database aliases, incompatible live file types such as an absent
// target that became a directory, metadata validity, backup digests and state
// provider registration) before replaying any state snapshot or file entry, so
// pre-validation failure exits 4 with zero state or file mutations.
func (e *Engine) validateManifestForRestore(dir string, m *Manifest) error {
	for _, en := range m.Entries {
		if e.isClient() && en.Kind != KindAbsent && (en.Kind != KindFile || en.UID != os.Geteuid()) {
			return fmt.Errorf("%w: cannot restore %q as an account file", ErrClientScope, en.Path)
		}
		if isPackageDBPath(en.Path) {
			return fmt.Errorf("%w: %w: %q", ErrRestoreMismatch, ErrPackageDBPath, en.Path)
		}
		for _, xa := range en.Xattrs {
			if len(xa.Name) == 0 || bytes.IndexByte(xa.Name, 0) >= 0 {
				return fmt.Errorf("%w: %q has invalid extended attribute name", ErrCorruptRecord, en.Path)
			}
			if err := validateXattrForOS(en.Path, xa.Name); err != nil {
				return err
			}
		}
		if en.ACLStatus == MetadataCaptured {
			if err := validateACLForOS(en.ACL); err != nil {
				return err
			}
		}
		switch en.Kind {
		case KindAbsent, KindSymlink:
		case KindCreated:
			if en.ParentIno == 0 || en.FileIno == 0 || en.Size < 0 || en.Digest == "" {
				return fmt.Errorf("%w: created entry %q lacks file identity", ErrCorruptRecord, en.Path)
			}
			if !validCreatedTempName(en.TempName, filepath.Base(en.Path)) {
				return fmt.Errorf("%w: created entry %q has invalid temp name %q", ErrCorruptRecord, en.Path, en.TempName)
			}
		case KindFile:
			data, err := readFileAt(filepath.Join(dir, en.Data))
			if err != nil {
				return fmt.Errorf("read backup of %q: %w", en.Path, err)
			}
			if digest(data) != en.Digest {
				return fmt.Errorf("%w: %q", ErrBackupMismatch, en.Path)
			}
		default:
			return fmt.Errorf("%w: entry kind %q", ErrCorruptRecord, en.Kind)
		}
		if err := e.validateTargetRestorable(en, m.RunID); err != nil {
			return err
		}
	}
	for _, st := range m.States {
		data, err := readFileAt(filepath.Join(dir, st.Data))
		if err != nil {
			return fmt.Errorf("%w: read state backup %q: %w", ErrRestoreMismatch, st.Provider, err)
		}
		if digest(data) != st.Digest {
			return fmt.Errorf("%w: state %q", ErrBackupMismatch, st.Provider)
		}
		if _, ok := e.lookupProvider(st.Provider); !ok {
			return fmt.Errorf("%w: no state provider registered for %q", ErrRestoreMismatch, st.Provider)
		}
	}
	return nil
}

// validateTargetRestorable checks live filesystem preconditions for en without
// modifying anything on disk.
func (e *Engine) validateTargetRestorable(en ManifestEntry, run contract.RunID) error {
	p, err := e.openParent(e.real(en.Path))
	if (en.Kind == KindAbsent || en.Kind == KindCreated) && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer p.close()
	if en.Kind == KindCreated {
		var pst unix.Stat_t
		if err := unix.Fstat(p.fd(), &pst); err != nil {
			return fmt.Errorf("fstat parent of %q: %w", en.Path, err)
		}
		pid := platform.FileIDFromStat(pst)
		if pid.Dev != en.ParentDev || pid.Ino != en.ParentIno || pst.Mode&0o022 != 0 {
			return nil
		}
		targetSt, tmpSt, targetMatches, tmpMatches, expectedNlink, statErr := inspectCreatedPair(p, en)
		if statErr != nil {
			return statErr
		}
		if targetMatches {
			if err := e.checkPackageDBStat(targetSt, en.Path); err != nil {
				return err
			}
		}
		if tmpMatches {
			if err := e.checkPackageDBStat(tmpSt, filepath.Join(filepath.Dir(en.Path), en.TempName)); err != nil {
				return err
			}
		}
		if expectedNlink > 0 &&
			(!targetMatches || uint64(targetSt.Nlink) == expectedNlink) &&
			(!tmpMatches || uint64(tmpSt.Nlink) == expectedNlink) {
			return p.checkWritable()
		}
		return nil
	}
	st, statErr := p.lstat()
	exists := false
	switch {
	case statErr == nil:
		exists = true
		if err := e.checkPackageDBStat(st, en.Path); err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink > 1 {
			return fmt.Errorf("%w: %q has %d links", ErrHardLinkTarget, en.Path, st.Nlink)
		}
	case errors.Is(statErr, fs.ErrNotExist):
	default:
		return statErr
	}
	stale, err := validateStaleTemps(p, run)
	if err != nil {
		return err
	}
	switch en.Kind {
	case KindAbsent:
		if exists && st.Mode&unix.S_IFMT == unix.S_IFDIR {
			return fmt.Errorf("%w: %q became a folder", ErrUnsupportedTarget, en.Path)
		}
		if exists || stale {
			return p.checkWritable()
		}
		return nil
	case KindFile, KindSymlink:
		if exists && st.Mode&unix.S_IFMT == unix.S_IFDIR {
			return fmt.Errorf("%w: %q became a folder", ErrUnsupportedTarget, en.Path)
		}
		return p.checkWritable()
	default:
		return fmt.Errorf("%w: entry kind %q", ErrCorruptRecord, en.Kind)
	}
}

// restoreSettings puts each setting back whose live value is proven to be the
// run's own, and returns the others that are not as before.
func (e *Engine) restoreSettings(ctx context.Context, l *locks, rec *Record, after *afterLog, log io.Writer) (left []LeftFile, err error) {
	for _, s := range slices.Backward(after.settings()) {
		if err := ctx.Err(); err != nil {
			return left, fmt.Errorf("restore %s: %w", s.label(), err)
		}
		t, step, err := e.settingTarget(ctx, s, s.Values[0])
		if err != nil {
			return left, err
		}
		if t.Effect == EffectKeep {
			continue
		}
		err = errEditedMeanwhile
		if s.owns(step.now) {
			if err := after.release(t.Target); err != nil {
				return left, err
			}
			err = after.proveAgain(e.putSetting(ctx, l, rec, step, log), t.Target, func() bool {
				return e.settingHas(context.WithoutCancel(ctx), step, step.now)
			})
			e.fault(PointStateRestore)
		}
		if errors.Is(err, errEditedMeanwhile) {
			left = append(left, LeftFile{Path: t.Target, Command: t.Command, ByHand: t.ByHand})
			err = after.markLeft(t.Target)
		}
		if err != nil {
			return left, err
		}
		e.fault(PointRestoreEntry)
	}
	return left, nil
}

// restoreState replays one state snapshot. watch, when set, records what its
// commands change at declared paths, as it does during the run. kept names the new things
// that the provider lets stay although everything else is as in the snapshot.
func (e *Engine) restoreState(
	ctx context.Context, l *locks, rec *Record, dir string, st ManifestState, log io.Writer, watch func() func() error,
) (kept []string, err error) {
	p, data, err := e.savedState(dir, st)
	if err != nil {
		return nil, err
	}
	pkgTxn := st.Provider == contract.ProviderPackages
	var failed error
	runner := e.containedStateRunner(l, rec, pkgTxn, log, func(err error) {
		if failed == nil {
			failed = err
		}
	}, func() error { return failed }, nil)
	runner.watch = watch
	restoreCtx := platform.WithCommandRunner(ctx, runner)
	err = p.Restore(restoreCtx, contract.Snapshot{Provider: st.Provider, Data: data})
	if stays, ok := err.(*platform.KeptError); ok && failed == nil { //nolint:errorlint // joined with another error, the run stays open
		e.fault(PointStateRestore)
		return stays.Kept, nil // the provider has compared the rest
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("%w: restore state %q: %w", ErrRestoreMismatch, st.Provider, err), failed)
	}
	if failed != nil {
		return nil, failed
	}
	e.fault(PointStateRestore)
	after, err := p.Snapshot(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: verify restored state %q: %w", ErrRestoreMismatch, st.Provider, err)
	}
	if after.Provider != st.Provider || !bytes.Equal(after.Data, data) {
		return nil, fmt.Errorf("%w: state %q does not match manifest after restore", ErrRestoreMismatch, st.Provider)
	}
	return nil, nil
}

// savedState returns the provider of st and its snapshot from the backup in dir.
func (e *Engine) savedState(dir string, st ManifestState) (contract.StateProvider, []byte, error) {
	data, err := readFileAt(filepath.Join(dir, st.Data))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: read state backup %q: %w", ErrRestoreMismatch, st.Provider, err)
	}
	if digest(data) != st.Digest {
		return nil, nil, fmt.Errorf("%w: state %q", ErrBackupMismatch, st.Provider)
	}
	p, ok := e.lookupProvider(st.Provider)
	if !ok {
		return nil, nil, fmt.Errorf("%w: no state provider registered for %q", ErrRestoreMismatch, st.Provider)
	}
	return p, data, nil
}

// keepTeller is a provider that says before a restore what new things would stay.
type keepTeller interface {
	WouldKeep(ctx context.Context, from contract.Snapshot) ([]platform.Kept, error)
}

// InterruptedKeeps says what stays when the interrupted apply of an administrator part is
// put back now. It only reads. It is empty when no apply is open, or when it had finished.
func (e *Engine) InterruptedKeeps(ctx context.Context) ([]platform.Kept, error) {
	rec, err := e.readRecord()
	if err != nil || !rec.unfinished() || rec.Op == OpRevert {
		return nil, err
	}
	receipt, err := e.readRunReceipt(rec.RunID, rec.Unit)
	if err != nil || receipt != nil && receipt.Outcome != contract.OutcomeFailed {
		return nil, err
	}
	m, err := e.readManifest(rec.RunID)
	if err != nil {
		return nil, err
	}
	var out []platform.Kept
	for _, st := range slices.Backward(m.States) {
		p, data, err := e.savedState(e.backupDir(m.RunID), st)
		if err != nil {
			return nil, err
		}
		teller, ok := p.(keepTeller)
		if !ok {
			continue
		}
		kept, err := teller.WouldKeep(ctx, contract.Snapshot{Provider: st.Provider, Data: data})
		if err != nil {
			return nil, fmt.Errorf("ask %s what stays: %w", st.Provider, err)
		}
		out = append(out, kept...)
	}
	return out, nil
}

// restoreOne puts one target back into its state before the run, which is en
// with its backup in dir. It does so only if after proves that the live target is
// the run's own finished work. A target that is already as before stays. Any
// other stays too and is returned.
//
// The live target is compared once more directly before the rename or removal.
// The file system has no replace that depends on content, so an edit saved
// between that comparison and the rename or removal is still lost.
func (e *Engine) restoreOne(dir string, en ManifestEntry, after *afterLog) (*LeftFile, error) {
	stays := &LeftFile{Path: en.Path}
	if en.Kind == KindFile {
		stays.Saved = filepath.Join(dir, en.Data)
	}
	stays.ByHand = byHandBack(en, ManifestEntry{}, stays.Saved)
	if en.Kind == KindCreated {
		// Its manifest entry identifies the run's own file, and restoreCreated
		// leaves any other file at that path without reporting it.
		return nil, e.putBack(dir, en, nil, nil)
	}
	real := e.real(en.Path)
	p, err := e.openParent(real)
	if en.Kind == KindAbsent && errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer p.close()
	if err := e.removeTemps(p, after.rec.RunID); err != nil {
		return nil, err
	}
	seen, err := e.checkRestorable(p, en, after)
	if err == nil {
		err = after.release(en.Path)
	}
	if err == nil {
		err = after.proveAgain(e.putBack(dir, en, func(p parent) error {
			switch cur, err := e.lookAt(p, en.Path); {
			case err != nil:
				return err
			case cur.id != seen.id || !matchesTarget(seen, cur):
				return errTargetForeign
			default:
				return nil
			}
		}, nil), en.Path, func() bool { return e.stillThere(seen) })
	}
	switch {
	case err == nil:
		return nil, nil
	case errors.Is(err, errTargetForeign):
		stays.ByHand = byHandBack(en, seen, stays.Saved) // no step through a link
		return stays, nil
	case errors.Is(err, errTargetBefore):
		// A kill can have come between an earlier restore's rename and its
		// folder sync.
		return nil, e.syncDir(p)
	default:
		return nil, err
	}
}

// putBack replaces or removes the target of en. check, when set, runs directly
// before each change of the target and stops it with its error. An undo is a run
// of its own and passes record, so that its restore knows what it wrote.
func (e *Engine) putBack(dir string, en ManifestEntry, check func(parent) error, record *afterLog) error {
	if check == nil {
		check = func(parent) error { return nil }
	}
	run := contract.RunID(filepath.Base(dir)) // dir is the backup folder of the run
	if record != nil {
		run = record.rec.RunID
	}
	p, err := e.openParent(e.real(en.Path))
	if (en.Kind == KindAbsent || en.Kind == KindCreated) && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer p.close()
	switch en.Kind {
	case KindCreated:
		return e.restoreCreated(p, en)
	case KindAbsent:
		st, err := p.lstat()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			return fmt.Errorf("%w: %q became a folder", ErrUnsupportedTarget, en.Path)
		}
		if record != nil {
			if err := record.add(ManifestEntry{Path: en.Path, Kind: KindAbsent}); err != nil {
				return err
			}
		}
		if err := check(p); err != nil {
			return err
		}
		if err := unix.Unlinkat(p.fd(), p.name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("remove %q: %w", en.Path, err)
		}
		if err := e.syncDir(p); err != nil || record == nil {
			return err
		}
		return record.place(en.Path)
	case KindFile:
		data, err := readFileAt(filepath.Join(dir, en.Data))
		if err != nil {
			return fmt.Errorf("read backup of %q: %w", en.Path, err)
		}
		if digest(data) != en.Digest {
			return fmt.Errorf("%w: %q", ErrBackupMismatch, en.Path)
		}
		meta := en.fileMetadata()
		spec := fileSpec{
			run:          run,
			data:         data,
			perm:         en.Mode,
			owner:        &contract.Owner{UID: en.UID, GID: en.GID},
			meta:         &meta,
			beforeRename: func() error { return check(p) },
		}
		if record != nil {
			record.track(&spec, en.Path)
		}
		return e.atomicWriteAt(p, spec)
	case KindSymlink:
		if cur, err := p.readlink(); err == nil && cur == en.Link {
			return nil
		}
		if err := check(p); err != nil {
			return err
		}
		if err := unix.Unlinkat(p.fd(), p.name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("remove %q: %w", en.Path, err)
		}
		if err := unix.Symlinkat(en.Link, p.fd(), p.name); err != nil {
			return fmt.Errorf("restore link %q: %w", en.Path, err)
		}
		e.trace(traceEntry, p.dir.Name(), p.name)
		return e.syncDir(p)
	default:
		return fmt.Errorf("%w: entry kind %q", ErrCorruptRecord, en.Kind)
	}
}

func validCreatedTempName(tempName, targetBase string) bool {
	if tempName == "" {
		return true
	}
	return tempName != "." && tempName != ".." && tempName != targetBase &&
		!strings.ContainsAny(tempName, "/\\") && filepath.Base(tempName) == tempName
}

func createdMatchesStat(st unix.Stat_t, en ManifestEntry) bool {
	fid := platform.FileIDFromStat(st)
	return st.Mode&unix.S_IFMT == unix.S_IFREG && fid.Dev == en.FileDev && fid.Ino == en.FileIno && st.Size == en.Size
}

func inspectCreatedPair(p parent, en ManifestEntry) (targetSt, tmpSt unix.Stat_t, targetMatches, tmpMatches bool, expectedNlink uint64, err error) {
	st, statErr := p.lstat()
	if statErr == nil {
		if createdMatchesStat(st, en) {
			targetSt = st
			targetMatches = true
			expectedNlink++
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return unix.Stat_t{}, unix.Stat_t{}, false, false, 0, statErr
	}
	if en.TempName != "" {
		tp := parent{dir: p.dir, name: en.TempName}
		tst, tErr := tp.lstat()
		if tErr == nil {
			if createdMatchesStat(tst, en) {
				tmpSt = tst
				tmpMatches = true
				expectedNlink++
			}
		} else if !errors.Is(tErr, fs.ErrNotExist) {
			return unix.Stat_t{}, unix.Stat_t{}, false, false, 0, tErr
		}
	}
	return targetSt, tmpSt, targetMatches, tmpMatches, expectedNlink, nil
}

// restoreCreated removes a file proven created by this run ONLY if the live
// parent directory is unchanged and non-group/world-writable, and the live file
// still has the exact recorded device, inode, regular-file type, expected link
// count (1 for target/temp alone, or 2 when both target and its recorded temp
// staging name point to the same inode after an interrupted link), size and
// content digest. Unowned, concurrently created, foreign-linked, or modified
// files are left untouched (B6, M9).
func (e *Engine) restoreCreated(p parent, en ManifestEntry) error {
	var pst unix.Stat_t
	if err := unix.Fstat(p.fd(), &pst); err != nil {
		return fmt.Errorf("fstat parent of %q: %w", en.Path, err)
	}
	pid := platform.FileIDFromStat(pst)
	if pid.Dev != en.ParentDev || pid.Ino != en.ParentIno || pst.Mode&0o022 != 0 {
		return nil
	}
	targetSt, tmpSt, targetMatches, tmpMatches, expectedNlink, err := inspectCreatedPair(p, en)
	if err != nil {
		return err
	}
	if expectedNlink == 0 {
		return nil
	}
	if (targetMatches && uint64(targetSt.Nlink) != expectedNlink) ||
		(tmpMatches && uint64(tmpSt.Nlink) != expectedNlink) {
		return nil
	}
	openP, openSt := p, targetSt
	if tmpMatches {
		openP, openSt = parent{dir: p.dir, name: en.TempName}, tmpSt
	}
	f, fst, err := openP.openChecked(openSt)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrTargetChanged) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if !createdMatchesStat(fst, en) || uint64(fst.Nlink) != expectedNlink {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, en.Size+1))
	if err != nil {
		return fmt.Errorf("read %q before rollback unlink: %w", en.Path, err)
	}
	if int64(len(data)) != en.Size || digest(data) != en.Digest {
		return nil
	}
	// Re-check directory entries while f keeps the inode pinned.
	targetSt, tmpSt, targetMatches, tmpMatches, expectedNlink, err = inspectCreatedPair(p, en)
	if err != nil {
		return err
	}
	if expectedNlink == 0 ||
		(targetMatches && uint64(targetSt.Nlink) != expectedNlink) ||
		(tmpMatches && uint64(tmpSt.Nlink) != expectedNlink) {
		return nil
	}
	if tmpMatches {
		if err := unix.Unlinkat(p.fd(), en.TempName, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("remove temp link %q: %w", filepath.Join(filepath.Dir(en.Path), en.TempName), err)
		}
		if targetMatches {
			// Verify Nlink dropped to strictly 1 before unlinking the published name
			// so a concurrent foreign hard link can never be bypassed (M9).
			var afterFst unix.Stat_t
			if err := unix.Fstat(int(f.Fd()), &afterFst); err != nil {
				return fmt.Errorf("re-fstat %q after temp unlink: %w", en.Path, err)
			}
			stNow, statErr := p.lstat()
			if errors.Is(statErr, fs.ErrNotExist) {
				return e.syncDir(p)
			}
			if statErr != nil {
				return statErr
			}
			if !createdMatchesStat(afterFst, en) || afterFst.Nlink != 1 ||
				!createdMatchesStat(stNow, en) || stNow.Nlink != 1 {
				return e.syncDir(p)
			}
			if err := unix.Unlinkat(p.fd(), p.name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
				return fmt.Errorf("remove %q: %w", en.Path, err)
			}
		}
		return e.syncDir(p)
	}
	if err := unix.Unlinkat(p.fd(), p.name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("remove %q: %w", en.Path, err)
	}
	return e.syncDir(p)
}

// verifyRestoredEntry re-reads the restored target from disk without
// following links and verifies its type, content digest, owner, mode,
// extended attributes and ACLs against en.
func (e *Engine) verifyRestoredEntry(en ManifestEntry) error {
	p, err := e.openParent(e.real(en.Path))
	if (en.Kind == KindAbsent || en.Kind == KindCreated) && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %q: %w", ErrRestoreMismatch, en.Path, err)
	}
	defer p.close()
	switch en.Kind {
	case KindCreated:
		var pst unix.Stat_t
		if err := unix.Fstat(p.fd(), &pst); err != nil {
			return fmt.Errorf("%w: fstat parent of %q: %w", ErrRestoreMismatch, en.Path, err)
		}
		pid := platform.FileIDFromStat(pst)
		if pid.Dev != en.ParentDev || pid.Ino != en.ParentIno || pst.Mode&0o022 != 0 {
			return nil
		}
		targetSt, tmpSt, targetMatches, tmpMatches, expectedNlink, err := inspectCreatedPair(p, en)
		if err != nil {
			return fmt.Errorf("%w: stat %q: %w", ErrRestoreMismatch, en.Path, err)
		}
		if expectedNlink == 0 {
			return nil
		}
		if (targetMatches && uint64(targetSt.Nlink) != expectedNlink) ||
			(tmpMatches && uint64(tmpSt.Nlink) != expectedNlink) {
			return nil
		}
		openP, openSt := p, targetSt
		if tmpMatches {
			openP, openSt = parent{dir: p.dir, name: en.TempName}, tmpSt
		}
		f, fst, err := openP.openChecked(openSt)
		if err != nil {
			return nil
		}
		data, readErr := io.ReadAll(io.LimitReader(f, en.Size+1))
		_ = f.Close()
		if readErr == nil && int64(len(data)) == en.Size && fst.Size == en.Size && digest(data) == en.Digest {
			return fmt.Errorf("%w: kit-created %q still exists after restore", ErrRestoreMismatch, en.Path)
		}
		return nil
	case KindAbsent:
		if _, err := p.lstat(); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %q still exists after restore", ErrRestoreMismatch, en.Path)
		}
		return nil
	case KindFile:
		st, err := p.lstat()
		if err != nil {
			return fmt.Errorf("%w: stat %q: %w", ErrRestoreMismatch, en.Path, err)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG {
			return fmt.Errorf("%w: %q is not a regular file after restore", ErrRestoreMismatch, en.Path)
		}
		f, fst, err := p.openChecked(st)
		if err != nil {
			return fmt.Errorf("%w: open %q: %w", ErrRestoreMismatch, en.Path, err)
		}
		defer func() { _ = f.Close() }()
		if unixMode(fst) != en.Mode {
			return fmt.Errorf("%w: %q mode = %v, want %v", ErrRestoreMismatch, en.Path, unixMode(fst), en.Mode)
		}
		if int(fst.Uid) != en.UID || int(fst.Gid) != en.GID {
			return fmt.Errorf("%w: %q owner = %d:%d, want %d:%d", ErrRestoreMismatch, en.Path, fst.Uid, fst.Gid, en.UID, en.GID)
		}
		data, err := io.ReadAll(f)
		if err != nil {
			return fmt.Errorf("%w: read %q: %w", ErrRestoreMismatch, en.Path, err)
		}
		if int64(len(data)) != fst.Size {
			return fmt.Errorf("%w: %q size changed during verify (%d vs %d)", ErrRestoreMismatch, en.Path, len(data), fst.Size)
		}
		if digest(data) != en.Digest {
			return fmt.Errorf("%w: %q content digest mismatch after restore", ErrRestoreMismatch, en.Path)
		}
		liveMeta, err := e.meta().Read(f)
		if err != nil {
			return fmt.Errorf("%w: read metadata of %q: %w", ErrRestoreMismatch, en.Path, err)
		}
		if en.XattrsStatus == MetadataCaptured {
			if liveMeta.XattrsStatus != MetadataCaptured || !equalXattrs(liveMeta.Xattrs, en.Xattrs) {
				return fmt.Errorf("%w: %q extended attributes mismatch after restore", ErrRestoreMismatch, en.Path)
			}
		}
		if en.ACLStatus == MetadataCaptured {
			if liveMeta.ACLStatus != MetadataCaptured || !equalACL(liveMeta.ACL, en.ACL) {
				return fmt.Errorf("%w: %q ACL mismatch after restore", ErrRestoreMismatch, en.Path)
			}
		}
		return nil
	case KindSymlink:
		cur, err := p.readlink()
		if err != nil || cur != en.Link {
			return fmt.Errorf("%w: link %q = %q, want %q", ErrRestoreMismatch, en.Path, cur, en.Link)
		}
		return nil
	default:
		return fmt.Errorf("%w: entry kind %q", ErrCorruptRecord, en.Kind)
	}
}

// declaredPaths returns the description's paths, cleaned, sorted and
// without repeats. Every path must be absolute and outside package-manager
// databases.
func declaredPaths(desc contract.Description) ([]string, error) {
	out := make([]string, 0, len(desc.OwnedPaths))
	for _, p := range desc.OwnedPaths {
		c, err := cleanPath(p)
		if err != nil {
			return nil, err
		}
		if isPackageDBPath(c) {
			return nil, fmt.Errorf("%w: %q (packages are changed and reverted only through the package manager)", ErrPackageDBPath, c)
		}
		out = append(out, c)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func cleanPath(p string) (string, error) {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" {
		return "", &contract.UndeclaredTargetError{Kind: contract.TargetPath, Target: p}
	}
	return p, nil
}

// removeOrphanBackups removes backup folders that no run refers to: a kill
// during the backup, before the intent record, leaves one behind. A folder
// is kept when it belongs to the record's run (or any step of a revert
// record), is referenced by any advertised restore point or applied unit, or
// has a receipt or undo receipt. Call it under the host lock and the journal
// lock, with an idle record.
func (e *Engine) removeOrphanBackups(rec *Record) error {
	retainedRuns, _, _, err := e.retentionSetsLocked(rec, "")
	if err != nil {
		return err
	}
	dir, err := openDir(filepath.Join(e.opts.JournalDir, backupsDir))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	names, err := listDir(dir)
	if err != nil {
		return err
	}
	removed := false
	for _, n := range names {
		id := contract.RunID(n)
		if platform.ValidateRunID(id) != nil || (rec != nil && (id == rec.RunID || rec.revertRun(id))) || retainedRuns[id] {
			continue
		}
		receipt, err := e.readReceipt(id)
		if err != nil {
			return err
		}
		if receipt != nil {
			continue
		}
		undoRcpt, err := e.readUndoReceipt(id)
		if err != nil {
			return err
		}
		if undoRcpt != nil {
			continue
		}
		if err := removeFlatDir(dir, n); err != nil {
			return err
		}
		removed = true
	}
	if !removed {
		return nil
	}
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("fsync folder %q: %w", dir.Name(), err)
	}
	return nil
}

// readVerifiedBackup reads the backed-up bytes for path from a verified run
// of unit. Nil bytes represent absence before that run.
func (e *Engine) readVerifiedBackup(unit contract.UnitID, id contract.RunID, path string) ([]byte, error) {
	if e.opts.JournalDir == "" {
		return nil, fmt.Errorf("%w: journal directory is unset", ErrCorruptRecord)
	}
	if err := platform.ValidateRunID(id); err != nil {
		return nil, fmt.Errorf("backup run: %w", err)
	}
	r, err := e.readReceipt(id)
	if err != nil {
		return nil, err
	}
	if r == nil || r.RunID != id || r.Unit != unit || r.Outcome != contract.OutcomeVerified {
		return nil, fmt.Errorf("%w: no verified receipt for run %q", ErrCorruptRecord, id)
	}
	m, err := e.readManifest(id)
	if err != nil {
		return nil, err
	}
	en, ok := m.entry(path)
	if !ok || m.Unit != r.Unit {
		return nil, fmt.Errorf("%w: no backup for %q in run %q", ErrCorruptRecord, path, id)
	}
	switch en.Kind {
	case KindAbsent:
		return nil, nil
	case KindFile:
		index, err := strconv.Atoi(en.Data)
		if err != nil || index < 0 || strconv.Itoa(index) != en.Data || index >= len(m.Entries) || m.Entries[index].Path != path {
			return nil, fmt.Errorf("%w: invalid file backup for %q", ErrCorruptRecord, path)
		}
		data, err := readFileAt(filepath.Join(e.backupDir(id), en.Data))
		if err != nil {
			return nil, err
		}
		if digest(data) != en.Digest {
			return nil, fmt.Errorf("%w: %q", ErrBackupMismatch, path)
		}
		return data, nil
	default:
		return nil, fmt.Errorf("%w: %q is not a file backup", ErrUnsupportedTarget, path)
	}
}

// removeFlatDir removes the folder name inside parent and the files in it,
// without following links. A backup folder holds only files.
func removeFlatDir(parent *os.File, name string) error {
	fd, err := unix.Openat(int(parent.Fd()), name, dirFlags, 0)
	if err != nil {
		return fmt.Errorf("open backup folder %q: %w", name, err)
	}
	d := os.NewFile(uintptr(fd), filepath.Join(parent.Name(), name))
	defer func() { _ = d.Close() }()
	files, err := listDir(d)
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := unix.Unlinkat(fd, f, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("remove %q in orphan backup %q: %w", f, name, err)
		}
	}
	if err := unix.Unlinkat(int(parent.Fd()), name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("remove orphan backup %q: %w", name, err)
	}
	return nil
}
