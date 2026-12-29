package engine

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// tempMarker is in the name of every temporary file the engine creates next
// to a target, so a restore can find and remove those a kill left behind.
const tempMarker = ".wskit-tmp-"

// modeBits are the mode bits a backup keeps and a write sets: permissions
// plus setuid, setgid and sticky.
const modeBits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

// fileSpec is what atomicWrite puts in place.
type fileSpec struct {
	// run is the run that writes a target. It is part of the name of the
	// temporary file, so that only this run's own files are removed later.
	run   contract.RunID
	data  []byte
	perm  fs.FileMode
	owner *contract.Owner // nil keeps the creating process's owner
	meta  *FileMetadata   // nil applies no xattrs or ACL
	// staged, when set, sees the finished and synced temporary file. The
	// target is unchanged if it returns an error.
	staged func(tmp *os.File) error
	// beforeRename, when set, runs directly before the rename. The target is
	// unchanged if it returns an error.
	beforeRename func() error
	// create, when set and true at the rename, publishes only while the name
	// is free. beforeRename can still decide it.
	create *bool
	// renamed, when set, runs directly after the rename took effect and before
	// the folder sync, which can still fail.
	renamed func()
	// synced, when set, runs last, after the folder sync.
	synced func() error
}

// atomicWrite replaces path with spec: it writes a temporary file in the same
// folder, fsyncs it, renames it over path and fsyncs the folder. A kill at
// any moment leaves either the old file or the new one at path. The folder
// is opened without following links (fsroot.go).
func (e *Engine) atomicWrite(path string, spec fileSpec) error {
	p, err := openParent(path)
	if err != nil {
		return err
	}
	defer p.close()
	return e.atomicWriteAt(p, spec)
}

// ReplaceFilePreservingMetadata atomically writes data to path via a synced
// temporary file in the same directory, renames it into place, and fsyncs the
// parent directory. When path already exists as a regular file, its owner,
// mode bits (including setuid/setgid/sticky), extended attributes and OS-native
// ACLs are captured from the open descriptor and applied to the replacement
// before rename. Symbolic links, directories and hard-linked targets are
// refused. When path does not exist, defaultPerm is used.
func ReplaceFilePreservingMetadata(path string, data []byte, defaultPerm fs.FileMode) error {
	return (&Engine{}).replaceFilePreservingMetadataChecked(path, data, defaultPerm, false, nil)
}

// ReplaceFileIfUnchanged atomically writes data to path like
// ReplaceFilePreservingMetadata, but verifies before and after an atomic swap
// that the live file still matched beforeDigest (or did not exist when
// beforeDigest is empty, using RenameNoReplace). If a concurrent save happened
// right before the swap, it puts the moved-away save back (or preserves it on
// disk if another save landed meanwhile) and returns ErrTargetChanged.
//
// When the digest fits, the old file is dropped and no copy of it stays. The
// caller must hold the way back itself before it calls: a copy of the file, or
// a journal that records every value that the new content changes.
func ReplaceFileIfUnchanged(path string, beforeDigest contract.Digest, data []byte, defaultPerm fs.FileMode) error {
	return (&Engine{}).replaceFileIfUnchanged(path, beforeDigest, data, defaultPerm, nil, nil)
}

// RemoveFileIfUnchanged removes path only if its live content still matches
// beforeDigest. It moves path aside before unlinking, verifies the moved-away
// copy, and restores it (or preserves it on disk) if a concurrent write
// modified it right before the move.
//
// When the digest fits, the file is unlinked and no copy of it stays. The
// caller must hold the way back itself before it calls: a copy of the file, or
// proof that the file holds nothing that a person could miss.
func RemoveFileIfUnchanged(path string, beforeDigest contract.Digest) error {
	return (&Engine{}).removeFileIfUnchanged(path, beforeDigest, nil, nil)
}

func openReplaceParent(path string) (parent, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return parent{}, fmt.Errorf("resolve %q: %w", path, err)
	}
	dir, base := filepath.Split(abs)
	if base == "" || base == "." || base == ".." {
		return parent{}, fmt.Errorf("%w: %q has no final name", ErrPathLink, path)
	}
	canonDir, err := canonical(filepath.Clean(dir))
	if err != nil {
		return parent{}, err
	}
	return openParent(filepath.Join(canonDir, base))
}

func (e *Engine) replaceFileIfUnchanged(path string, beforeDigest contract.Digest, data []byte, defaultPerm fs.FileMode, beforeCompare, beforeSwap func()) error {
	p, err := openReplaceParent(path)
	if err != nil {
		return err
	}
	defer p.close()
	return e.replaceFileAtChecked(p, beforeDigest, data, defaultPerm, beforeCompare, beforeSwap)
}

func (e *Engine) removeFileIfUnchanged(path string, beforeDigest contract.Digest, beforeCompare, beforeSwap func()) error {
	p, err := openReplaceParent(path)
	if err != nil {
		return err
	}
	defer p.close()
	if beforeCompare != nil {
		beforeCompare()
	}
	if err := checkTargetDigest(p, beforeDigest, "before removal"); err != nil {
		return err
	}
	if beforeSwap != nil {
		beforeSwap()
	}
	aside, err := tempNameFor(p.name, "")
	if err != nil {
		return err
	}
	if err := platform.RenameNoReplace(p.fd(), p.name, p.fd(), aside); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("%w: %q disappeared before removal", ErrTargetChanged, p.path())
		}
		return fmt.Errorf("move %q aside before removal: %w", p.path(), err)
	}
	moved, isReg, readErr := readRegularAt(p.fd(), aside)
	if readErr == nil && isReg && digest(moved) == beforeDigest {
		if err := unix.Unlinkat(p.fd(), aside, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("unlink %q: %w", p.path(), err)
		}
		return e.syncDir(p)
	}
	// A concurrent write modified the file right before it was moved aside.
	if backErr := platform.RenameNoReplace(p.fd(), aside, p.fd(), p.name); backErr == nil {
		_ = e.syncDir(p)
		return fmt.Errorf("%w: %q changed right before removal; restored the concurrent save", ErrTargetChanged, p.path())
	}
	kept := keepMovedSave(p, aside)
	_ = e.syncDir(p)
	return fmt.Errorf("%w: %q changed right before removal; kept the moved-away save at %s", ErrTargetChanged, p.path(), kept)
}

func checkTargetDigest(p parent, beforeDigest contract.Digest, when string) error {
	liveSt, err := p.lstat()
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %q disappeared %s", ErrTargetChanged, p.path(), when)
	}
	if err != nil {
		return err
	}
	if err := p.refuseUnsafeTarget(); err != nil {
		return err
	}
	lf, _, err := p.openChecked(liveSt)
	if err != nil {
		return err
	}
	liveData, readErr := io.ReadAll(lf)
	_ = lf.Close()
	if readErr != nil {
		return fmt.Errorf("read %q %s: %w", p.path(), when, readErr)
	}
	if digest(liveData) != beforeDigest {
		return fmt.Errorf("%w: %q changed %s", ErrTargetChanged, p.path(), when)
	}
	return nil
}

func readRegularAt(dirFD int, name string) (data []byte, regular bool, err error) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, false, fmt.Errorf("look at %q: %w", name, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, false, nil
	}
	fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, false, fmt.Errorf("open %q: %w", name, err)
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() { _ = f.Close() }()
	var fst unix.Stat_t
	if err := unix.Fstat(fd, &fst); err != nil {
		return nil, false, fmt.Errorf("look at the open %q: %w", name, err)
	}
	if fst.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, false, nil
	}
	data, err = io.ReadAll(f)
	if err != nil {
		return nil, false, fmt.Errorf("read %q: %w", name, err)
	}
	return data, true, nil
}

func keepMovedSave(p parent, tmpName string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		saved := "." + p.name + ".wskit-concurrent-save-" + hex.EncodeToString(b[:])
		if err := platform.RenameNoReplace(p.fd(), tmpName, p.fd(), saved); err == nil {
			return filepath.Join(p.dir.Name(), saved)
		}
	}
	return filepath.Join(p.dir.Name(), tmpName)
}

func tempNameFor(base string, run contract.RunID) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("random temp name: %w", err)
	}
	name := "." + base + tempMarker
	if run != "" {
		name += string(run) + "-"
	}
	return name + hex.EncodeToString(b[:]), nil
}

func (e *Engine) stageTemp(p parent, spec fileSpec) (string, error) {
	tmpName, tmp, err := createTemp(p, spec.run)
	if err != nil {
		return "", err
	}
	fail := func(err error) (string, error) {
		_ = tmp.Close()
		_ = unix.Unlinkat(p.fd(), tmpName, 0)
		return "", err
	}
	if _, err := tmp.Write(spec.data); err != nil {
		return fail(fmt.Errorf("write %q: %w", tmp.Name(), err))
	}
	if spec.owner != nil {
		if err := chownFile(tmp, *spec.owner); err != nil {
			return fail(err)
		}
	}
	if err := tmp.Chmod(spec.perm & modeBits); err != nil {
		return fail(fmt.Errorf("chmod %q: %w", tmp.Name(), err))
	}
	if spec.meta != nil {
		if err := e.meta().Apply(tmp, *spec.meta); err != nil {
			return fail(fmt.Errorf("apply metadata to %q: %w", tmp.Name(), err))
		}
		if spec.meta.ACLStatus == MetadataCaptured && spec.meta.ACL == nil {
			if err := tmp.Chmod(spec.perm & modeBits); err != nil {
				return fail(fmt.Errorf("chmod %q: %w", tmp.Name(), err))
			}
		}
	}
	if err := tmp.Sync(); err != nil {
		return fail(fmt.Errorf("fsync %q: %w", tmp.Name(), err))
	}
	if spec.staged != nil {
		if err := spec.staged(tmp); err != nil {
			return fail(err)
		}
	}
	if err := tmp.Close(); err != nil {
		_ = unix.Unlinkat(p.fd(), tmpName, 0)
		return "", fmt.Errorf("close %q: %w", tmp.Name(), err)
	}
	return tmpName, nil
}

func (e *Engine) replaceFileAtChecked(p parent, beforeDigest contract.Digest, data []byte, defaultPerm fs.FileMode, beforeCompare, beforeSwap func()) error {
	if beforeDigest == "" {
		_, err := p.lstat()
		if err == nil {
			return fmt.Errorf("%w: %q appeared before write", ErrTargetChanged, p.path())
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		create := true
		spec := fileSpec{
			data:   data,
			perm:   defaultPerm & modeBits,
			create: &create,
		}
		if beforeCompare != nil || beforeSwap != nil {
			spec.beforeRename = func() error {
				if beforeCompare != nil {
					beforeCompare()
				}
				if beforeSwap != nil {
					beforeSwap()
				}
				return nil
			}
		}
		if err := e.atomicWriteAt(p, spec); err != nil {
			if errors.Is(err, errEditedMeanwhile) {
				return fmt.Errorf("%w: %w", ErrTargetChanged, err)
			}
			return err
		}
		return nil
	}
	st, err := p.lstat()
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %q disappeared before write", ErrTargetChanged, p.path())
	}
	if err != nil {
		return err
	}
	if err := p.refuseUnsafeTarget(); err != nil {
		return err
	}
	f, fst, err := p.openChecked(st)
	if err != nil {
		return err
	}
	meta, metaErr := e.meta().Read(f)
	_ = f.Close()
	if metaErr != nil {
		return fmt.Errorf("read metadata of %q: %w", p.path(), metaErr)
	}
	owner := contract.Owner{UID: int(fst.Uid), GID: int(fst.Gid)}
	tmpName, err := e.stageTemp(p, fileSpec{
		data:  data,
		perm:  unixMode(fst),
		owner: &owner,
		meta:  &meta,
	})
	if err != nil {
		return err
	}
	if beforeCompare != nil {
		beforeCompare()
	}
	if err := checkTargetDigest(p, beforeDigest, "before swap"); err != nil {
		_ = unix.Unlinkat(p.fd(), tmpName, 0)
		return err
	}
	if beforeSwap != nil {
		beforeSwap()
	}
	if err := platform.RenameSwap(p.fd(), tmpName, p.fd(), p.name); err != nil {
		_ = unix.Unlinkat(p.fd(), tmpName, 0)
		if errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("%w: %q disappeared before swap", ErrTargetChanged, p.path())
		}
		return fmt.Errorf("swap %q: %w", p.path(), err)
	}
	moved, isReg, readErr := readRegularAt(p.fd(), tmpName)
	if readErr == nil && isReg && digest(moved) == beforeDigest {
		if err := unix.Unlinkat(p.fd(), tmpName, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("unlink moved-away %q: %w", p.path(), err)
		}
		return e.syncDir(p)
	}
	// The file changed in the instant between compare and swap; put the person's
	// moved-away save back if our staged bytes are still live at p.name.
	wantDigest := digest(data)
	liveNow, liveReg, liveErr := readRegularAt(p.fd(), p.name)
	if liveErr == nil && liveReg && digest(liveNow) == wantDigest {
		if backErr := platform.RenameSwap(p.fd(), tmpName, p.fd(), p.name); backErr == nil {
			swappedBack, backReg, backReadErr := readRegularAt(p.fd(), tmpName)
			if backReadErr == nil && backReg && digest(swappedBack) == wantDigest {
				_ = unix.Unlinkat(p.fd(), tmpName, 0)
				_ = e.syncDir(p)
				return fmt.Errorf("%w: %q changed right before swap; restored the concurrent save", ErrTargetChanged, p.path())
			}
			kept := keepMovedSave(p, tmpName)
			_ = e.syncDir(p)
			return fmt.Errorf("%w: %q changed twice during swap; restored one save and kept the other at %s", ErrTargetChanged, p.path(), kept)
		}
	}
	kept := keepMovedSave(p, tmpName)
	_ = e.syncDir(p)
	return fmt.Errorf("%w: %q changed right before swap; kept the moved-away save at %s", ErrTargetChanged, p.path(), kept)
}

func (e *Engine) replaceFilePreservingMetadata(path string, data []byte, defaultPerm fs.FileMode) error {
	return e.replaceFilePreservingMetadataChecked(path, data, defaultPerm, false, nil)
}

// ReplaceFilePreservingMetadataChecked publishes data to path like
// ReplaceFilePreservingMetadata while enforcing createOnly (atomic no-clobber
// rename when the target must be absent) and invoking beforeRename right before
// the final rename so the caller can recheck a previously captured snapshot.
func ReplaceFilePreservingMetadataChecked(
	path string,
	data []byte,
	defaultPerm fs.FileMode,
	createOnly bool,
	beforeRename func() error,
) error {
	return (&Engine{}).replaceFilePreservingMetadataChecked(path, data, defaultPerm, createOnly, beforeRename)
}

func (e *Engine) replaceFilePreservingMetadataChecked(
	path string,
	data []byte,
	defaultPerm fs.FileMode,
	createOnly bool,
	beforeRename func() error,
) error {
	p, err := openReplaceParent(path)
	if err != nil {
		return err
	}
	defer p.close()
	return e.replaceFileAtGuarded(p, data, defaultPerm, createOnly, beforeRename)
}

// StatCtime returns the status-change time (ctime) from st. When a system gives
// no ctime (both sec and nsec are zero), ok is false.
func StatCtime(st unix.Stat_t) (sec, nsec int64, ok bool) {
	sec, nsec = st.Ctim.Unix()
	return sec, nsec, sec != 0 || nsec != 0
}

func (e *Engine) ctime(st unix.Stat_t) (int64, int64, bool) {
	if e != nil && e.opts.statCtime != nil {
		return e.opts.statCtime(st)
	}
	return StatCtime(st)
}

// replaceFileAtGuarded writes data at p, keeping owner, mode and metadata of a
// live file. createOnly refuses a file that appears meanwhile; beforeRename
// runs right before the final rename, followed by a recheck of the live file's
// identity, ctime, and extended metadata (attributes and ACL) so any metadata
// change made while staging stops the rename.
func (e *Engine) replaceFileAtGuarded(
	p parent,
	data []byte,
	defaultPerm fs.FileMode,
	createOnly bool,
	beforeRename func() error,
) error {
	if createOnly {
		create := true
		return e.atomicWriteAt(p, fileSpec{
			data:         data,
			perm:         defaultPerm & modeBits,
			beforeRename: beforeRename,
			create:       &create,
		})
	}
	st, err := p.lstat()
	if errors.Is(err, fs.ErrNotExist) {
		if beforeRename != nil {
			if berr := beforeRename(); berr != nil {
				return berr
			}
		}
		return e.atomicWriteAt(p, fileSpec{
			data:         data,
			perm:         defaultPerm & modeBits,
			beforeRename: beforeRename,
		})
	}
	if err != nil {
		return err
	}
	if err := p.refuseUnsafeTarget(); err != nil {
		return err
	}
	f, fst, err := p.openChecked(st)
	if err != nil {
		return err
	}
	meta, metaErr := e.meta().Read(f)
	_ = f.Close()
	if metaErr != nil {
		return fmt.Errorf("read metadata of %q: %w", p.path(), metaErr)
	}
	ctimeSec, ctimeNsec, hasCtime := e.ctime(fst)
	owner := contract.Owner{UID: int(fst.Uid), GID: int(fst.Gid)}
	guardedBeforeRename := func() error {
		if beforeRename != nil {
			if berr := beforeRename(); berr != nil {
				return berr
			}
		}
		curSt, lerr := p.lstat()
		if lerr != nil {
			if errors.Is(lerr, fs.ErrNotExist) {
				return fmt.Errorf("%w: %q disappeared before rename", ErrTargetChanged, p.path())
			}
			return lerr
		}
		if rerr := p.refuseUnsafeTarget(); rerr != nil {
			return rerr
		}
		curF, curFst, oerr := p.openChecked(curSt)
		if oerr != nil {
			return oerr
		}
		curSec, curNsec, curHasCtime := e.ctime(curFst)
		if curFst.Dev != fst.Dev || curFst.Ino != fst.Ino ||
			curFst.Uid != fst.Uid || curFst.Gid != fst.Gid ||
			unixMode(curFst) != unixMode(fst) ||
			curHasCtime != hasCtime || (hasCtime && (curSec != ctimeSec || curNsec != ctimeNsec)) {
			_ = curF.Close()
			return fmt.Errorf("%w: %q changed before rename", ErrTargetChanged, p.path())
		}
		curMeta, merr := e.meta().Read(curF)
		_ = curF.Close()
		if merr != nil {
			return fmt.Errorf("recheck metadata of %q: %w", p.path(), merr)
		}
		if !EqualFileMetadata(curMeta, meta) {
			return fmt.Errorf("%w: %q metadata changed before rename", ErrTargetChanged, p.path())
		}
		return nil
	}
	return e.atomicWriteAt(p, fileSpec{
		data:         data,
		perm:         unixMode(fst),
		owner:        &owner,
		meta:         &meta,
		beforeRename: guardedBeforeRename,
	})
}

func (e *Engine) atomicWriteAt(p parent, spec fileSpec) error {
	tmpName, tmp, err := createTemp(p, spec.run)
	if err != nil {
		return err
	}
	fail := func(err error) error {
		_ = tmp.Close()
		_ = unix.Unlinkat(p.fd(), tmpName, 0)
		return err
	}
	if _, err := tmp.Write(spec.data); err != nil {
		return fail(fmt.Errorf("write %q: %w", tmp.Name(), err))
	}
	// chown before chmod: chown clears the setuid and setgid bits.
	if spec.owner != nil {
		if err := chownFile(tmp, *spec.owner); err != nil {
			return fail(err)
		}
	}
	if err := tmp.Chmod(spec.perm & modeBits); err != nil {
		return fail(fmt.Errorf("chmod %q: %w", tmp.Name(), err))
	}
	// Apply xattrs and ACLs after chmod on the temp file so the rename puts
	// content, owner, mode, xattrs and ACL into place atomically. If clearing
	// an inherited ACL was requested, re-apply chmod afterwards so the exact
	// mode bits hold even when a parent default ACL masked initial mode bits.
	if spec.meta != nil {
		if err := e.meta().Apply(tmp, *spec.meta); err != nil {
			return fail(fmt.Errorf("apply metadata to %q: %w", tmp.Name(), err))
		}
		if spec.meta.ACLStatus == MetadataCaptured && spec.meta.ACL == nil {
			if err := tmp.Chmod(spec.perm & modeBits); err != nil {
				return fail(fmt.Errorf("chmod %q: %w", tmp.Name(), err))
			}
		}
	}
	if err := tmp.Sync(); err != nil {
		return fail(fmt.Errorf("fsync %q: %w", tmp.Name(), err))
	}
	if spec.staged != nil {
		if err := spec.staged(tmp); err != nil {
			return fail(err)
		}
	}
	if err := tmp.Close(); err != nil {
		_ = unix.Unlinkat(p.fd(), tmpName, 0)
		return fmt.Errorf("close %q: %w", tmp.Name(), err)
	}
	e.fault(PointAtomicTemp)
	if spec.beforeRename != nil {
		if err := spec.beforeRename(); err != nil {
			_ = unix.Unlinkat(p.fd(), tmpName, 0)
			return err
		}
	}
	rename := unix.Renameat
	if spec.create != nil && *spec.create {
		rename = platform.RenameNoReplace
	}
	if err := rename(p.fd(), tmpName, p.fd(), p.name); err != nil {
		_ = unix.Unlinkat(p.fd(), tmpName, 0)
		if errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("%w: %q", errEditedMeanwhile, p.path())
		}
		return fmt.Errorf("rename %q: %w", p.path(), err)
	}
	if spec.renamed != nil {
		spec.renamed()
	}
	e.trace(traceEntry, p.dir.Name(), p.name)
	e.fault(PointAtomicRenamed)
	if err := e.syncDir(p); err != nil || spec.synced == nil {
		return err
	}
	return spec.synced()
}

// syncDir fsyncs p's folder and notes it for the durability model in tests.
func (e *Engine) syncDir(p parent) error {
	if e.opts.failSync != nil {
		if err := e.opts.failSync(p.dir.Name()); err != nil {
			return err
		}
	}
	if err := p.sync(); err != nil {
		return err
	}
	e.trace(traceSync, p.dir.Name(), "")
	return nil
}

// createTemp creates an exclusive temporary file next to p's name. O_EXCL,
// O_NOFOLLOW and a random name mean it never follows or reuses a file.
func createTemp(p parent, run contract.RunID) (string, *os.File, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", nil, fmt.Errorf("random temp name: %w", err)
	}
	name := "." + p.name + tempMarker
	if run != "" {
		name += string(run) + "-"
	}
	name += hex.EncodeToString(b[:])
	fd, err := unix.Openat(p.fd(), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return "", nil, fmt.Errorf("create temp for %q: %w", p.path(), err)
	}
	return name, os.NewFile(uintptr(fd), p.dir.Name()+"/"+name), nil
}

// isTempSuffix reports whether s is the random end that createTemp gives a name:
// exactly 16 lowercase hex digits.
func isTempSuffix(s string) bool {
	raw, err := hex.DecodeString(s)
	return err == nil && len(raw) == 8 && s == strings.ToLower(s)
}

// isTempName reports whether createTemp can have made name, for any target and
// with or without a run.
func isTempName(name string) bool {
	i := strings.LastIndex(name, tempMarker)
	if i < 2 || name[0] != '.' {
		return false // createTemp puts a dot and the name of a target before it
	}
	end := name[i+len(tempMarker):]
	if run, random, ok := cutLast(end, "-"); ok {
		return platform.ValidateRunID(contract.RunID(run)) == nil && isTempSuffix(random)
	}
	return isTempSuffix(end)
}

// cutLast is strings.Cut around the last sep.
func cutLast(s, sep string) (before, after string, found bool) {
	if i := strings.LastIndex(s, sep); i >= 0 {
		return s[:i], s[i+len(sep):], true
	}
	return s, "", false
}

// staleTemps lists the temporary files that a kill of run left next to p's
// name. Only names that hold the run ID count: nobody else makes them.
func staleTemps(p parent, run contract.RunID) ([]string, error) {
	names, err := listDir(p.dir)
	if err != nil {
		return nil, err
	}
	names = slices.DeleteFunc(names, func(n string) bool {
		random, ok := strings.CutPrefix(n, "."+p.name+tempMarker+string(run)+"-")
		return run == "" || !ok || !isTempSuffix(random)
	})
	slices.Sort(names)
	return names, nil
}

// removeTemps removes the temporary files that a kill of run left next to p's
// name.
func (e *Engine) removeTemps(p parent, run contract.RunID) error {
	names, err := staleTemps(p, run)
	if err != nil {
		return err
	}
	return removeTempFiles(p.dir, names)
}

// removeTempFiles removes the named entries of dir that are regular files. The
// kit makes nothing else under such a name, so a link, a folder or a socket
// belongs to somebody else and stays.
func removeTempFiles(dir *os.File, names []string) error {
	for _, n := range names {
		var st unix.Stat_t
		err := unix.Fstatat(int(dir.Fd()), n, &st, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil {
			if st.Mode&unix.S_IFMT != unix.S_IFREG {
				continue
			}
			err = unix.Unlinkat(int(dir.Fd()), n, 0)
		}
		if err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("remove stale temp %q: %w", filepath.Join(dir.Name(), n), err)
		}
	}
	return nil
}

// validateStaleTemps checks every temporary entry that the run left for p.name
// in p's folder. It returns true if at least one stale temp exists, and refuses any
// stale temp that is a directory (which unlinkat would fail to remove).
func validateStaleTemps(p parent, run contract.RunID) (bool, error) {
	names, err := staleTemps(p, run)
	if err != nil {
		return false, err
	}
	found := false
	for _, n := range names {
		var st unix.Stat_t
		if err := unix.Fstatat(p.fd(), n, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, unix.ENOENT) {
				continue
			}
			return false, fmt.Errorf("stat stale temp %q: %w", filepath.Join(p.dir.Name(), n), err)
		}
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			return false, fmt.Errorf("%w: stale temp %q is a folder", ErrUnsupportedTarget, filepath.Join(p.dir.Name(), n))
		}
		found = true
	}
	return found, nil
}

// listDir lists an open folder's names through a duplicate descriptor, so
// the caller's descriptor keeps its position and stays open.
func listDir(dir *os.File) ([]string, error) {
	fd, err := unix.Openat(int(dir.Fd()), ".", dirFlags, 0)
	if err != nil {
		return nil, fmt.Errorf("reopen folder %q: %w", dir.Name(), err)
	}
	d := os.NewFile(uintptr(fd), dir.Name())
	defer func() { _ = d.Close() }()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return nil, fmt.Errorf("list folder %q: %w", dir.Name(), err)
	}
	return names, nil
}

// mkdirDurable creates the folder path if it is missing and fsyncs its
// parent, so the new entry survives power loss. An existing entry must be a
// real folder, not a link.
func (e *Engine) mkdirDurable(path string) error {
	p, err := openParent(path)
	if err != nil {
		return err
	}
	defer p.close()
	return e.mkdirDurableAt(p)
}

func (e *Engine) mkdirDurableAt(p parent) error {
	err := unix.Mkdirat(p.fd(), p.name, privateMode)
	switch {
	case err == nil:
		if err := setNewDirMode(p); err != nil {
			return err
		}
		e.trace(traceEntry, p.dir.Name(), p.name)
	case errors.Is(err, unix.EEXIST):
		st, statErr := p.lstat()
		if statErr != nil {
			return statErr
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return fmt.Errorf("%w: %q is not a folder", ErrPathLink, p.path())
		}
	default:
		return fmt.Errorf("create folder %q: %w", p.path(), err)
	}
	return e.syncDir(p)
}

// setNewDirMode restores privateMode on a directory just created with Mkdirat
// even when a restrictive process umask cleared owner read or search bits.
func setNewDirMode(p parent) error {
	dfd, err := unix.Openat(p.fd(), p.name, dirFlags, 0)
	if err == nil {
		chmodErr := unix.Fchmod(dfd, privateMode)
		_ = unix.Close(dfd)
		if chmodErr != nil {
			return fmt.Errorf("chmod folder %q: %w", p.path(), chmodErr)
		}
		return nil
	}
	if !errors.Is(err, unix.EACCES) {
		return fmt.Errorf("open folder %q: %w", p.path(), err)
	}
	st, statErr := p.lstat()
	if statErr != nil {
		return statErr
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("%w: %q is not a folder", ErrPathLink, p.path())
	}
	if err := chmodUnreadableDir(p); err != nil {
		return fmt.Errorf("chmod folder %q: %w", p.path(), err)
	}
	dfd, err = unix.Openat(p.fd(), p.name, dirFlags, 0)
	if err != nil {
		return fmt.Errorf("open folder %q: %w", p.path(), err)
	}
	chmodErr := unix.Fchmod(dfd, privateMode)
	_ = unix.Close(dfd)
	if chmodErr != nil {
		return fmt.Errorf("chmod folder %q: %w", p.path(), chmodErr)
	}
	return nil
}

// createTargetParents creates only missing ancestors of a declared file.
// Empty directories can remain after undo so other files can safely use them.
func (e *Engine) createTargetParents(dir string) error {
	d, err := e.openTargetDir(dir)
	if err == nil {
		_ = d.Close()
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := e.createTargetParents(filepath.Dir(dir)); err != nil {
		return err
	}
	p, err := e.openParent(dir)
	if err != nil {
		return err
	}
	defer p.close()
	return e.mkdirDurableAt(p)
}

// checkExistingAncestors checks the deepest existing folder of path and
// everything above it (platform.CheckTrustedAncestors), before anything is
// created below it.
func checkExistingAncestors(path string) error {
	p := filepath.Clean(path)
	for {
		if _, err := os.Lstat(p); err == nil || p == "/" {
			break
		}
		p = filepath.Dir(p)
	}
	c, err := canonical(p)
	if err != nil {
		return err
	}
	if err := platform.CheckTrustedAncestors(c); err != nil {
		return fmt.Errorf("ancestors of %q: %w", path, err)
	}
	return nil
}

// mkdirAllDurable creates path and every missing ancestor, each with mkdir
// and an fsync of its parent, so no new folder entry is lost to power loss.
// The deepest existing ancestor is resolved once; each new folder is then
// created through the no-follow walk.
func (e *Engine) mkdirAllDurable(path string) error {
	var missing []string
	p := filepath.Clean(path)
	for {
		_, err := os.Lstat(p)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) || p == "/" {
			return fmt.Errorf("stat %q: %w", p, err)
		}
		missing = append(missing, filepath.Base(p))
		p = filepath.Dir(p)
	}
	base, err := canonical(p)
	if err != nil {
		return err
	}
	for _, name := range slices.Backward(missing) {
		base = filepath.Join(base, name)
		if err := e.mkdirDurable(base); err != nil {
			return err
		}
	}
	return nil
}

func chownFile(f *os.File, o contract.Owner) error {
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %q: %w", f.Name(), err)
	}
	if st, ok := info.Sys().(*unix.Stat_t); ok && int(st.Uid) == o.UID && int(st.Gid) == o.GID {
		return nil
	}
	if err := f.Chown(o.UID, o.GID); err != nil {
		return fmt.Errorf("%w: %d:%d on %q: %w", ErrOwnerChange, o.UID, o.GID, f.Name(), err)
	}
	return nil
}

// Trace events for the durability model in tests: a folder entry was added
// or replaced, or a folder was fsynced.
const (
	traceEntry = "entry"
	traceSync  = "sync"
)

func (e *Engine) trace(op, dir, name string) {
	if e.opts.traceFn != nil {
		e.opts.traceFn(op, dir, name)
	}
}
