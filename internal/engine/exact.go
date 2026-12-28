package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// errEditedMeanwhile reports a target that somebody changed after the kit
// last looked at it. The kit leaves it as it is.
var errEditedMeanwhile = fmt.Errorf("%w: it changed while the kit was working, and the kit left it as it is", ErrTargetChanged)

// look describes what is at a declared path now. A missing folder means a
// missing file.
func (e *Engine) look(path string) (ManifestEntry, error) {
	p, err := e.openParent(e.real(path))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ManifestEntry{Path: path, Kind: KindAbsent}, nil
	case errors.Is(err, ErrPathLink):
		return ManifestEntry{Path: path, Kind: kindOther, noFolder: noFolder(e.real(path))}, nil
	case err != nil:
		return ManifestEntry{}, err
	}
	defer p.close()
	return e.lookAt(p, path)
}

// noFolder returns the first part of the folder of path that is a link or not a
// folder.
func noFolder(path string) string {
	dir := filepath.Dir(path)
	for i, c := range dir {
		if c != filepath.Separator || i == 0 {
			continue
		}
		if info, err := os.Lstat(dir[:i]); err != nil || !info.IsDir() {
			return dir[:i]
		}
	}
	return dir
}

// lookAt is liveTargetAt for a target that the kit wants to replace. A target
// that is not a plain file of its own, such as one with a second name, or that
// somebody writes at this moment, is of kind other: it matches no state.
// Another error says nothing about the target.
func (e *Engine) lookAt(p parent, path string) (ManifestEntry, error) {
	other := ManifestEntry{Path: path, Kind: kindOther}
	var cur ManifestEntry
	err := p.refuseUnsafeTarget()
	if err == nil {
		// Last, because it ends with a check that the name still holds the file
		// that was read. A second name since the check above changes the file.
		cur, err = e.liveTargetAt(p, path)
	}
	switch {
	case err == nil:
		return cur, nil
	case errors.Is(err, ErrUnsupportedTarget), errors.Is(err, ErrHardLinkTarget), errors.Is(err, ErrTargetChanged),
		errors.Is(err, ErrPathLink), errors.Is(err, ErrProtectedMetadata), errors.Is(err, fs.ErrNotExist):
		return other, nil
	default:
		return ManifestEntry{}, err
	}
}

// stillThere reports whether the path of was holds the same file, unwritten.
func (e *Engine) stillThere(was ManifestEntry) bool {
	p, err := e.openParent(e.real(was.Path))
	if err != nil {
		return false
	}
	defer p.close()
	cur, err := e.lookAt(p, was.Path)
	return err == nil && cur.id == was.id && matchesTarget(was, cur)
}

// putExact replaces the target that must still be as live with the backed-up
// version en and its content data. An entry of kind absent removes the file.
// record, when set, makes the new state durable first, and notes after the
// folder sync that it is in place. run is the run that writes. took reports
// that the change is visible, which it can be with an error: only without one
// does it also survive a power cut.
//
// The target is compared once more directly before the rename or removal: it
// must still be the same file. A version that the file system cannot reproduce
// exactly is refused before that.
func (e *Engine) putExact(run contract.RunID, live, en ManifestEntry, data []byte, record *afterLog) (took bool, err error) {
	real := e.real(en.Path)
	p, err := e.openParent(real)
	if errors.Is(err, fs.ErrNotExist) && en.Kind == KindFile && live.Kind == KindAbsent {
		if err := e.createTargetParents(filepath.Dir(real)); err != nil {
			return false, err
		}
		p, err = e.openParent(real)
	}
	if err != nil {
		return false, err
	}
	defer p.close()
	stillThere := func() error {
		cur, err := e.lookAt(p, en.Path)
		if err != nil {
			return err
		}
		if !matchesTarget(live, cur) || live.id != cur.id {
			return fmt.Errorf("%w: %q", errEditedMeanwhile, en.Path)
		}
		return nil
	}
	note := func(next ManifestEntry) error {
		if record == nil {
			return nil
		}
		return record.add(next)
	}
	synced := func() error {
		if record == nil {
			return nil
		}
		return record.place(en.Path)
	}
	if en.Kind == KindAbsent {
		if err := note(ManifestEntry{Path: en.Path, Kind: KindAbsent}); err != nil {
			return false, err
		}
		if err := stillThere(); err != nil {
			return false, err
		}
		if err := unix.Unlinkat(p.fd(), p.name, 0); err != nil {
			return false, fmt.Errorf("remove %q: %w", en.Path, err)
		}
		if err := e.syncDir(p); err != nil {
			return true, err
		}
		return true, synced()
	}
	meta, free := en.fileMetadata(), live.Kind == KindAbsent
	err = e.atomicWriteAt(p, fileSpec{
		run: run, data: data, perm: en.Mode, owner: &contract.Owner{UID: en.UID, GID: en.GID}, meta: &meta,
		staged: func(f *os.File) error {
			placed, err := e.describeFile(f, en.Path, data)
			if err != nil {
				return err
			}
			if !matchesTarget(en, placed) {
				return fmt.Errorf("%w: %q cannot be put back exactly", ErrRestoreMismatch, en.Path)
			}
			return note(placed)
		},
		beforeRename: stillThere, create: &free, renamed: func() { took = true }, synced: synced,
	})
	return took, err
}

// readBackup reads the saved content of en and compares it with its digest.
// An entry of a path that did not exist has none.
func (e *Engine) readBackup(id contract.RunID, en ManifestEntry) ([]byte, error) {
	if en.Kind == KindAbsent {
		return nil, nil
	}
	if en.Kind != KindFile || en.Data == "" || filepath.Base(en.Data) != en.Data {
		return nil, fmt.Errorf("%w: backup of %q in run %s", ErrCorruptRecord, en.Path, id)
	}
	data, err := readFileAt(filepath.Join(e.backupDir(id), en.Data))
	if err != nil {
		return nil, fmt.Errorf("read backup of %q: %w", en.Path, err)
	}
	if digest(data) != en.Digest {
		return nil, fmt.Errorf("%w: %q", ErrBackupMismatch, en.Path)
	}
	return data, nil
}
