package engine

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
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
	return (&Engine{}).replaceFilePreservingMetadata(path, data, defaultPerm)
}

func (e *Engine) replaceFilePreservingMetadata(path string, data []byte, defaultPerm fs.FileMode) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve %q: %w", path, err)
	}
	dir, base := filepath.Split(abs)
	if base == "" || base == "." || base == ".." {
		return fmt.Errorf("%w: %q has no final name", ErrPathLink, path)
	}
	canonDir, err := canonical(filepath.Clean(dir))
	if err != nil {
		return err
	}
	p, err := openParent(filepath.Join(canonDir, base))
	if err != nil {
		return err
	}
	defer p.close()
	return e.replaceFileAt(p, data, defaultPerm)
}

func (e *Engine) replaceFileAt(p parent, data []byte, defaultPerm fs.FileMode) error {
	st, err := p.lstat()
	if errors.Is(err, fs.ErrNotExist) {
		return e.atomicWriteAt(p, fileSpec{
			data: data,
			perm: defaultPerm & modeBits,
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
	owner := contract.Owner{UID: int(fst.Uid), GID: int(fst.Gid)}
	return e.atomicWriteAt(p, fileSpec{
		data:  data,
		perm:  unixMode(fst),
		owner: &owner,
		meta:  &meta,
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
