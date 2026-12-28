package platform

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

const (
	hostToolTimeout = 2 * time.Minute
	// maxHostFiles stops a reader that was pointed at a huge folder.
	maxHostFiles = 5000
	maxHostText  = 4 << 20
	// maxSystemLinks is the limit of macOS for links one after the other.
	maxSystemLinks = 32
)

var (
	// ErrTooManyFiles reports a folder with more files than a reader accepts.
	ErrTooManyFiles = errors.New("too many files")
	// ErrUnsafeLink reports a link of the system that somebody else than root could
	// lead to another file.
	ErrUnsafeLink = errors.New("wskit does not follow the link")
)

// HostReader reads facts about the machine for the baseline. It changes
// nothing. The zero value reads the real machine.
type HostReader struct {
	// Root is a test root: every file is read below it.
	Root string
	// Runner starts the system tools; nil is OSCommandRunner.
	Runner CommandRunner
	// CheckTool refuses a tool that somebody could have replaced; nil is
	// CheckTrustedBinary.
	CheckTool func(path string) error
	// Owner returns the number of the account that owns path; nil asks the file
	// system. Only an administrator can give a file to somebody else, so a test says
	// here whose it is.
	Owner func(path string) int
	// Device returns the number of the disk that path is on; nil asks the file system. A
	// test cannot connect a disk, so it says here where one is.
	Device func(path string) uint64
}

// DeviceOf returns the number of the disk that path is on. info describes path.
func (r HostReader) DeviceOf(path string, info fs.FileInfo) (uint64, error) {
	if r.Device != nil {
		return r.Device(path), nil
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("the system names no disk of %s", path)
	}
	return uint64(st.Dev), nil //nolint:gosec,unconvert // the type is not the same on each system
}

// OwnerOf returns the number of the account that owns path. info describes it.
func (r HostReader) OwnerOf(path string, info fs.FileInfo) (int, error) {
	if r.Owner != nil {
		return r.Owner(path), nil
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("the system names no owner of %s", path)
	}
	return int(st.Uid), nil
}

// Path returns where the file that the machine calls path is read.
func (r HostReader) Path(path string) string { return filepath.Join(r.Root, path) }

// CommandRunner returns the runner for the system tools.
func (r HostReader) CommandRunner() CommandRunner {
	if r.Runner == nil {
		return OSCommandRunner{}
	}
	return r.Runner
}

// RunTool runs a system tool with a fixed environment and returns how it
// ended. Any exit code is a result.
func (r HostReader) RunTool(ctx context.Context, argv ...string) (ExecResult, error) {
	if len(argv) == 0 {
		return ExecResult{}, ErrCommandEmpty
	}
	check := r.CheckTool
	if check == nil {
		check = CheckTrustedBinary
	}
	if err := check(argv[0]); err != nil {
		return ExecResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, hostToolTimeout)
	defer cancel()
	res, err := r.CommandRunner().Run(ctx, ExecSpec{
		Argv: argv,
		Env:  []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LANG=C", "LC_ALL=C"},
	})
	if err != nil {
		return res, fmt.Errorf("run %s: %w", argv[0], err)
	}
	return res, nil
}

// Tool runs a system tool that must succeed and returns its output.
func (r HostReader) Tool(ctx context.Context, argv ...string) (string, error) {
	res, err := r.RunTool(ctx, argv...)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		detail, _, _ := strings.Cut(strings.TrimSpace(res.Stderr), "\n")
		return "", fmt.Errorf("%w: %s ended with %d: %s", ErrProviderCommandFailed, argv[0], res.ExitCode, detail)
	}
	return res.Stdout, nil
}

// File describes one file: its content as a digest, its mode and its owner. A
// link is described and not followed. ok is false for a missing name and for
// anything that is neither a file nor a link.
func (r HostReader) File(path string) (entry contract.FileEntry, ok bool, err error) {
	full := r.Path(path)
	info, err := os.Lstat(full)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return contract.FileEntry{}, false, nil
	}
	if err != nil {
		return contract.FileEntry{}, false, fmt.Errorf("look at %s: %w", path, err)
	}
	entry = contract.FileEntry{Path: path}
	if st, isStat := info.Sys().(*syscall.Stat_t); isStat {
		entry.UID, entry.GID = int(st.Uid), int(st.Gid)
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		entry.Kind = contract.StateFileSymlink
		if entry.Link, err = os.Readlink(full); err != nil {
			return contract.FileEntry{}, false, fmt.Errorf("read link %s: %w", path, err)
		}
		return entry, true, nil
	case info.Mode().IsRegular():
		entry.Kind = contract.StateFileRegular
		entry.Mode = info.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
		if entry.Digest, err = digestRegular(full, info); err != nil {
			return contract.FileEntry{}, false, fmt.Errorf("read %s: %w", path, err)
		}
		return entry, true, nil
	default:
		return contract.FileEntry{}, false, nil
	}
}

// openRegular opens a regular file without following a link. O_NONBLOCK keeps
// a file that was swapped for a pipe from stopping the reader.
func openRegular(full string) (*os.File, fs.FileInfo, error) {
	f, err := os.OpenFile(full, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // a fixed system path or a name found next to one
	if err != nil {
		return nil, nil, fmt.Errorf("open: %w", err)
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("open: %w", err)
	}
	return f, info, nil
}

func digestRegular(full string, seen fs.FileInfo) (contract.Digest, error) {
	f, now, err := openRegular(full)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	if !os.SameFile(seen, now) {
		return "", errors.New("the file was replaced while it was read")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("read: %w", err)
	}
	return contract.Digest(hex.EncodeToString(h.Sum(nil))), nil
}

// Text returns the content of a small text file. A missing file is empty.
func (r HostReader) Text(path string) (string, error) {
	f, info, err := openRegular(r.Path(path))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	if info.Size() > maxHostText {
		return "", fmt.Errorf("read %s: larger than %d bytes", path, maxHostText)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxHostText))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return string(data), nil
}

// TextOfSystem is Text for a file that can also be a link, such as /etc/ssh/crypto.conf
// on a Mac. It follows a link only when nobody but root can change where it leads: the
// link, what it leads to and every folder on the way belong to root, and no other account
// can write there. A link to nothing is empty, like a missing file.
func (r HostReader) TextOfSystem(path string) (string, error) {
	info, err := os.Lstat(r.Path(path))
	if err != nil || info.Mode()&fs.ModeSymlink == 0 {
		return r.Text(path)
	}
	target, err := r.followSystemLink(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return r.Text(target)
}

// followSystemLink goes to path name by name, as the system does, and checks each one. It
// returns the path without a link in it.
func (r HostReader) followSystemLink(path string) (string, error) {
	at, rest, links := "/", strings.Split(path, "/"), 0
	if _, err := r.onlyRootChanges(at); err != nil {
		return "", err
	}
	for len(rest) > 0 {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			at = filepath.Dir(at)
			continue
		}
		next := filepath.Join(at, name)
		info, err := r.onlyRootChanges(next)
		if err != nil {
			return "", err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			at = next
			continue
		}
		if links++; links > maxSystemLinks {
			return "", fmt.Errorf("%w: it leads through more than %d links", ErrUnsafeLink, maxSystemLinks)
		}
		target, err := os.Readlink(r.Path(next))
		if err != nil {
			return "", fmt.Errorf("read link %s: %w", next, err)
		}
		if filepath.IsAbs(target) {
			at = "/"
		}
		rest = slices.Concat(strings.Split(target, "/"), rest)
	}
	return at, nil
}

// onlyRootChanges describes path and refuses it when another account than root can change
// it. The rights of a link itself mean nothing, so for a link only the owner counts.
func (r HostReader) onlyRootChanges(path string) (fs.FileInfo, error) {
	info, err := os.Lstat(r.Path(path))
	if err != nil {
		return nil, fmt.Errorf("look at %s: %w", path, err)
	}
	uid, err := r.OwnerOf(path, info)
	if err != nil {
		return nil, err
	}
	if uid != 0 {
		return nil, fmt.Errorf("%w: %s does not belong to root", ErrUnsafeLink, path)
	}
	if info.Mode()&fs.ModeSymlink == 0 && info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%w: other accounts than root can change %s", ErrUnsafeLink, path)
	}
	return info, nil
}

// CheckTrustedFile checks that path is absolute and that every component along
// the full symlink path, up to and including the resolved regular file, belongs
// to root and cannot be written by group or others. It returns the resolved path.
func (r HostReader) CheckTrustedFile(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: %q is not absolute", ErrUntrustedBinary, path)
	}
	real, err := r.followSystemLink(path)
	if err != nil {
		return "", fmt.Errorf("%w: %q: %w", ErrUntrustedBinary, path, err)
	}
	info, err := os.Lstat(r.Path(real))
	if err != nil {
		return "", fmt.Errorf("%w: %q: %w", ErrUntrustedBinary, real, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %q is not a regular file", ErrUntrustedBinary, real)
	}
	return real, nil
}

// CheckTrustedBinary checks that path is absolute and that every component
// along the full symlink path, up to and including the resolved executable
// regular file, belongs to root and cannot be written by group or others.
func (r HostReader) CheckTrustedBinary(path string) error {
	real, err := r.CheckTrustedFile(path)
	if err != nil {
		return err
	}
	info, err := os.Lstat(r.Path(real))
	if err != nil {
		return fmt.Errorf("%w: %q: %w", ErrUntrustedBinary, real, err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%w: %q is not an executable file", ErrUntrustedBinary, real)
	}
	return nil
}

// Names returns the sorted names in the folder path. A missing folder is empty.
func (r HostReader) Names(path string) ([]string, error) {
	entries, err := os.ReadDir(r.Path(path))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", path, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, nil
}

// Files describes every named file and every file below the folders dirs,
// sorted by path. It does not enter a folder through a link.
func (r HostReader) Files(ctx context.Context, files, dirs []string) ([]contract.FileEntry, error) {
	paths := slices.Clone(files)
	for _, dir := range dirs {
		below, err := r.below(ctx, dir)
		if err != nil {
			return nil, err
		}
		paths = append(paths, below...)
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	out := make([]contract.FileEntry, 0, len(paths))
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("read files: %w", err)
		}
		entry, ok, err := r.File(path)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, entry)
		}
	}
	slices.SortFunc(out, func(a, b contract.FileEntry) int { return cmp.Compare(a.Path, b.Path) })
	return out, nil
}

func (r HostReader) below(ctx context.Context, dir string) ([]string, error) {
	var out []string
	queue := []string{dir}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("list %s: %w", dir, err)
		}
		next := queue[0]
		queue = queue[1:]
		entries, err := os.ReadDir(r.Path(next))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", next, err)
		}
		for _, e := range entries {
			path := filepath.Join(next, e.Name())
			if e.IsDir() {
				queue = append(queue, path)
				continue
			}
			out = append(out, path)
		}
		if len(out)+len(queue) > maxHostFiles {
			return nil, fmt.Errorf("%w: below %s", ErrTooManyFiles, dir)
		}
	}
	return out, nil
}
