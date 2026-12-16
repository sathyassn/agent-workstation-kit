package lockout

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// rootFS reads host paths under a resolved root folder. Every read walks
// from "/" with O_NOFOLLOW (platform.OpenDirNoFollow) and opens the final
// name read-only, without following a link, blocking on a FIFO or taking a
// controlling terminal. Nothing here writes.
type rootFS struct {
	dir string
}

// maxRead bounds how much of one file the oracle reads.
const maxRead = 4 << 20

const fileFlags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_NOCTTY | unix.O_CLOEXEC

var (
	// errNotRegular reports a path that is not a regular file.
	errNotRegular = errors.New("not a regular file")
	// errTooLarge reports a file larger than maxRead.
	errTooLarge = errors.New("file too large to judge")
	// errTooMany reports a folder with more entries than the oracle reads.
	errTooMany = errors.New("folder holds too many entries to judge")
)

// abs returns hostPath joined to the root.
func (r rootFS) abs(hostPath string) string { return filepath.Join(r.dir, hostPath) }

// open opens the regular file at hostPath for reading.
func (r rootFS) open(hostPath string) (*os.File, error) {
	full := r.abs(hostPath)
	dir, err := platform.OpenDirNoFollow(filepath.Dir(full))
	if err != nil {
		return nil, fmt.Errorf("open folder of %q: %w", hostPath, err)
	}
	defer func() { _ = dir.Close() }()
	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(full), fileFlags, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%w: %q is a link: %w", platform.ErrPathLink, hostPath, err)
		}
		return nil, fmt.Errorf("open %q: %w", hostPath, err)
	}
	f := os.NewFile(uintptr(fd), full)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat %q: %w", hostPath, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %q", errNotRegular, hostPath)
	}
	return f, nil
}

// read returns the content of the regular file at hostPath.
func (r rootFS) read(hostPath string) ([]byte, error) {
	f, err := r.open(hostPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxRead+1))
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", hostPath, err)
	}
	if len(data) > maxRead {
		return nil, fmt.Errorf("%w: %q is over %d bytes", errTooLarge, hostPath, maxRead)
	}
	return data, nil
}

// files returns the sorted names of the entries in the folder at hostPath
// that are not folders. It reads at most limit entries of any kind; a
// folder with more is errTooMany.
func (r rootFS) files(hostPath string, limit int) ([]string, error) {
	dir, err := platform.OpenDirNoFollow(r.abs(hostPath))
	if err != nil {
		return nil, fmt.Errorf("open folder %q: %w", hostPath, err)
	}
	defer func() { _ = dir.Close() }()
	var entries []fs.DirEntry
	for {
		batch, err := dir.ReadDir(limit + 1 - len(entries))
		entries = append(entries, batch...)
		if len(entries) > limit {
			return nil, fmt.Errorf("%w: %q holds more than %d entries", errTooMany, hostPath, limit)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("list folder %q: %w", hostPath, err)
		}
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names, nil
}

// unreadable turns a read error into a finding. A permission error is
// needs-root; anything else is a fail, since root would not fix it.
func unreadable(check CheckID, unit Owner, hostPath string, err error) Finding {
	f := Finding{Check: check, Unit: unit, Path: hostPath, Status: StatusFail}
	switch {
	case errors.Is(err, fs.ErrPermission):
		f.Status = StatusNeedsRoot
		f.Detail = "this account cannot read it; run the check as root"
	case errors.Is(err, fs.ErrNotExist):
		f.Detail = "missing"
	case errors.Is(err, platform.ErrPathLink):
		f.Detail = "a link on the path; the check does not follow links: " + err.Error()
	default:
		f.Detail = "cannot be read: " + err.Error()
	}
	return f
}
