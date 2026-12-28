package platform

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Errors ReadPlainFile returns. They are sentinels for errors.Is and are
// never reassigned.
var (
	// ErrNotPlainFile reports a path that is not a regular file with one link.
	ErrNotPlainFile = errors.New("not a regular file with one link")
	// ErrFileChanged reports a file whose size changed while it was read.
	ErrFileChanged = errors.New("file changed during the read")
)

// ReadPlainFile reads a regular file and its mode. It never follows a link
// and never waits on a FIFO. An absent file, or one in an absent folder, has
// nil bytes, which is distinct from an existing empty file.
func ReadPlainFile(path string) ([]byte, fs.FileMode, error) {
	dir, err := OpenDirNoFollow(filepath.Dir(path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read %q: %w", path, err)
	}
	defer func() { _ = dir.Close() }()
	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(path), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read %q: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, 0, fmt.Errorf("stat %q: %w", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		return nil, 0, fmt.Errorf("%w: %q", ErrNotPlainFile, path)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, 0, fmt.Errorf("read %q: %w", path, err)
	}
	if int64(len(data)) != st.Size {
		return nil, 0, fmt.Errorf("%w: %q", ErrFileChanged, path)
	}
	return data, fs.FileMode(st.Mode & 0o7777), nil
}
