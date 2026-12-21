package lock

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// moveLock is an exclusive flock on a fleet root folder, held by one Apply
// from before its input recheck until after its folder sync.
//
// It locks the folder, not kit.lock: the rename replaces kit.lock's inode, so
// a lock on the file would not keep the next mover out. All fleet-side file
// checks, writes, renames, cleanups and directory syncs operate through fd
// rather than re-resolving the pathname, and verifyPath checks that the path
// still names the locked folder identity. The kernel releases the lock when
// the process ends, and the descriptor is close-on-exec, so a tool started
// meanwhile never inherits it. flock keeps moves apart on this machine only;
// a network filesystem may not honour it.
type moveLock struct {
	fd   int
	root string
	dir  string
	stat unix.Stat_t
}

// takeMoveLock opens root, which must be a folder and not a link, and takes
// the move lock without waiting. When another holder has it, it fails with
// ErrMoveInProgress. root is cleaned first, as the plan's paths under it are,
// so a trailing slash cannot make the open follow a link. After taking the
// lock, it records the descriptor's identity and checks that the cleaned path
// still names that same folder. Interrupted syscalls are retried.
func takeMoveLock(root string) (*moveLock, error) {
	dir := filepath.Clean(root)
	var fd int
	var err error
	for {
		fd, err = unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return nil, fmt.Errorf("%w: fleet root %s is a link or not a folder: %w", ErrInvalidRequest, root, err)
		}
		return nil, fmt.Errorf("open fleet root %s: %w", root, err)
	}
	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		_ = unix.Close(fd)
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w on fleet root %s; rerun after it ends", ErrMoveInProgress, root)
		}
		return nil, fmt.Errorf("lock fleet root %s: %w", root, err)
	}
	var st unix.Stat_t
	for {
		err = unix.Fstat(fd, &st)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		_ = unix.Flock(fd, unix.LOCK_UN)
		_ = unix.Close(fd)
		return nil, fmt.Errorf("inspect fleet root %s: %w", root, err)
	}
	ml := &moveLock{fd: fd, root: root, dir: dir, stat: st}
	if err := ml.verifyPath(); err != nil {
		ml.release()
		return nil, err
	}
	return ml, nil
}

// verifyPath checks that the fleet root path still resolves, without following
// a final link, to the exact directory descriptor that holds the move lock.
func (l *moveLock) verifyPath() error {
	var cur unix.Stat_t
	var err error
	for {
		err = unix.Lstat(l.dir, &cur)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("%w: fleet root %s: %w", ErrChangedSincePlan, l.root, err)
	}
	if cur.Mode&unix.S_IFMT != unix.S_IFDIR || cur.Dev != l.stat.Dev || cur.Ino != l.stat.Ino {
		return fmt.Errorf("%w: fleet root %s was replaced", ErrChangedSincePlan, l.root)
	}
	return nil
}

// openRegular opens a slash-separated relative path under the locked fleet
// root without following links at any component, verifies it is a regular
// file, and returns its permission bits.
func (l *moveLock) openRegular(rel string) (*os.File, fs.FileMode, error) {
	parts := strings.Split(rel, "/")
	dirfd := l.fd
	closeDir := func() {}
	defer func() { closeDir() }()

	display := filepath.Join(l.root, filepath.FromSlash(rel))
	for _, part := range parts[:len(parts)-1] {
		var next int
		var err error
		for {
			next, err = unix.Openat(dirfd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if !errors.Is(err, unix.EINTR) {
				break
			}
		}
		if err != nil {
			if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
				return nil, 0, fmt.Errorf("%w: %s: %w", ErrNotRegular, display, err)
			}
			return nil, 0, fmt.Errorf("open %s: %w", display, err)
		}
		closeDir()
		dirfd = next
		fdToClose := next
		closeDir = func() { _ = unix.Close(fdToClose) }
	}

	leaf := parts[len(parts)-1]
	var fd int
	var err error
	for {
		fd, err = unix.Openat(dirfd, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, 0, fmt.Errorf("%w: %s is a link", ErrNotRegular, display)
		}
		return nil, 0, fmt.Errorf("open %s: %w", display, err)
	}
	var st unix.Stat_t
	for {
		err = unix.Fstat(fd, &st)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		_ = unix.Close(fd)
		return nil, 0, fmt.Errorf("inspect %s: %w", display, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, 0, fmt.Errorf("%w: %s", ErrNotRegular, display)
	}
	perm := fs.FileMode(st.Mode) & fs.ModePerm
	return os.NewFile(uintptr(fd), display), perm, nil // #nosec G115 -- fd is a non-negative descriptor from openat
}

// hashRegular returns the sha256 and permission bits of a regular, unlinked
// file resolved relative to the locked fleet root descriptor.
func (l *moveLock) hashRegular(rel string) ([sha256.Size]byte, fs.FileMode, error) {
	var sum [sha256.Size]byte
	f, perm, err := l.openRegular(rel)
	if err != nil {
		return sum, 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, 0, fmt.Errorf("read %s: %w", f.Name(), err)
	}
	copy(sum[:], h.Sum(nil))
	return sum, perm, nil
}

// createTemp creates a new temporary file directly inside the locked fleet
// root descriptor and returns the open file and its base name.
func (l *moveLock) createTemp(prefix string) (*os.File, string, error) {
	var buf [8]byte
	for range 100 {
		if _, err := rand.Read(buf[:]); err != nil {
			return nil, "", fmt.Errorf("create temp file in %s: %w", l.root, err)
		}
		name := prefix + hex.EncodeToString(buf[:])
		var fd int
		var err error
		for {
			fd, err = unix.Openat(l.fd, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
			if !errors.Is(err, unix.EINTR) {
				break
			}
		}
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return nil, "", fmt.Errorf("create temp file in %s: %w", l.root, err)
		}
		return os.NewFile(uintptr(fd), filepath.Join(l.dir, name)), name, nil // #nosec G115 -- fd is a non-negative descriptor from openat
	}
	return nil, "", fmt.Errorf("create temp file in %s: %w", l.root, unix.EEXIST)
}

// rename atomically replaces newName with oldName inside the locked fleet root.
func (l *moveLock) rename(oldName, newName string) error {
	for {
		err := unix.Renameat(l.fd, oldName, l.fd, newName)
		if !errors.Is(err, unix.EINTR) {
			if err != nil {
				return fmt.Errorf("rename %s to %s in %s: %w", oldName, newName, l.root, err)
			}
			return nil
		}
	}
}

// unlink removes name from inside the locked fleet root.
func (l *moveLock) unlink(name string) error {
	for {
		err := unix.Unlinkat(l.fd, name, 0)
		if !errors.Is(err, unix.EINTR) {
			if err != nil {
				return fmt.Errorf("remove %s in %s: %w", name, l.root, err)
			}
			return nil
		}
	}
}

// sync makes directory entries in the locked fleet root durable.
func (l *moveLock) sync() error {
	for {
		err := unix.Fsync(l.fd)
		if !errors.Is(err, unix.EINTR) {
			if err != nil {
				return fmt.Errorf("sync %s: %w", l.root, err)
			}
			return nil
		}
	}
}

// release unlocks and closes the folder. Closing alone would release the
// lock; the explicit unlock makes the order plain.
func (l *moveLock) release() {
	_ = unix.Flock(l.fd, unix.LOCK_UN)
	_ = unix.Close(l.fd)
}
