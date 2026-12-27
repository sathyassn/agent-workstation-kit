package platform

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// privateDirPrefix starts the name of a folder CreateDir has not finished.
const privateDirPrefix = ".wskit-dir-"

// CreateDir makes sure that parent holds a real folder called name. If it is
// missing, CreateDir creates it with exactly the permission bits of perm,
// whatever the umask; it ignores the other bits of perm. A folder that is
// already there keeps its mode. A file or a link there is refused with
// ErrPathLink and stays as it is.
//
// The new folder gets its mode under a private name and then moves into place
// without replacing anything. An interruption can therefore leave an empty
// privateDirPrefix folder in parent, but never a folder called name with the
// wrong mode, which a later run would keep. The file system must support a
// rename that does not replace; on one that does not, CreateDir fails.
//
// parent must be a folder that no untrusted account can write to.
func CreateDir(parent *os.File, name string, perm fs.FileMode) error {
	return createDir(parent, name, perm, nil)
}

// createDir is CreateDir with a test hook that runs while the new folder
// exists only under its private name.
func createDir(parent *os.File, name string, perm fs.FileMode, afterMkdir func()) error {
	exists, err := dirInPlace(parent, name)
	if err != nil || exists {
		return err
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fmt.Errorf("private name for folder %q: %w", name, err)
	}
	private := privateDirPrefix + hex.EncodeToString(nonce[:])
	parentFD := int(parent.Fd())
	if err := unix.Mkdirat(parentFD, private, 0o700); err != nil {
		return fmt.Errorf("mkdir %q in %q: %w", private, parent.Name(), err)
	}
	if afterMkdir != nil {
		afterMkdir()
	}
	err = setDirMode(parentFD, private, perm)
	if err == nil {
		err = RenameNoReplace(parentFD, private, parentFD, name)
	}
	if err == nil {
		if err := parent.Sync(); err != nil {
			return fmt.Errorf("sync folder %q: %w", parent.Name(), err)
		}
		return nil
	}
	// This removes only the private folder, which is still empty.
	_ = unix.Unlinkat(parentFD, private, unix.AT_REMOVEDIR)
	if !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("create folder %q in %q: %w", name, parent.Name(), err)
	}
	// Something took the place after the first check.
	exists, checkErr := dirInPlace(parent, name)
	if checkErr != nil {
		return checkErr
	}
	if !exists {
		return fmt.Errorf("create folder %q in %q: another entry appeared and went away: %w", name, parent.Name(), err)
	}
	return nil
}

// dirInPlace reports whether parent holds a real folder called name. It does
// not follow a link.
func dirInPlace(parent *os.File, name string) (bool, error) {
	var st unix.Stat_t
	err := unix.Fstatat(int(parent.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat %q in %q: %w", name, parent.Name(), err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return false, fmt.Errorf("%w: %q in %q", ErrPathLink, name, parent.Name())
	}
	return true, nil
}

// setDirMode sets the permission bits of a new folder and syncs it, so the
// mode is on disk before the folder moves into place.
func setDirMode(parentFD int, name string, perm fs.FileMode) error {
	fd, err := unix.Openat(parentFD, name, walkDirFlags, 0)
	if err != nil {
		return fmt.Errorf("open %q: %w", name, err)
	}
	dir := os.NewFile(uintptr(fd), name)
	defer func() { _ = dir.Close() }()
	if err := dir.Chmod(perm & fs.ModePerm); err != nil {
		return fmt.Errorf("set mode: %w", err)
	}
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync: %w", err)
	}
	return nil
}
