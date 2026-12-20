package resourcelimits

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

const (
	dirWalkFlags           = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	systemBaselineDirPerm  = fs.FileMode(0o755)
	systemBaselineFilePerm = fs.FileMode(0o644)
	groupWorldWriteMask    = fs.FileMode(0o022)
)

// ensureDirNoFollowFromRoot walks baseAbs -> relDir component-by-component
// strictly through open directory descriptors (O_DIRECTORY|O_NOFOLLOW),
// creating any missing directories relative to the parent descriptor via
// mkdirat and setting their exact mode via fchmod on the opened descriptor.
// Any symlink or non-directory anywhere in baseAbs or relDir causes an
// immediate error before any mutation occurs.
func ensureDirNoFollowFromRoot(baseAbs, relDir string, perm fs.FileMode) (*os.File, error) {
	if !filepath.IsAbs(baseAbs) {
		return nil, fmt.Errorf("%w: base %q must be absolute", ErrInvalidConfig, baseAbs)
	}
	cleanBase := filepath.Clean(baseAbs)
	// First walk every component of cleanBase itself strictly without following
	// symlinks. If an intermediate component of cleanBase does not exist yet
	// (e.g. a brand-new parent under a private state root), walk from "/" so
	// every ancestor above it is still checked by descriptor before mkdirat.
	var curFD int
	var components []string
	var startDir string

	cleanRel := strings.TrimPrefix(filepath.Clean("/"+relDir), "/")
	if cleanBase == "/" {
		fd, err := unix.Open("/", dirWalkFlags, 0)
		if err != nil {
			return nil, fmt.Errorf("open /: %w", err)
		}
		curFD = fd
		startDir = "/"
		if cleanRel != "" && cleanRel != "." {
			components = strings.Split(cleanRel, "/")
		}
	} else {
		baseFile, err := platform.OpenDirNoFollow(cleanBase)
		if err != nil {
			if errors.Is(err, platform.ErrPathLink) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
				return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
			}
			if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, unix.ENOENT) {
				return nil, fmt.Errorf("open base %q: %w", cleanBase, err)
			}
			// Base does not exist yet; walk full path from "/" so every existing
			// ancestor is verified by descriptor before creating anything.
			fullAbs := cleanBase
			if cleanRel != "" && cleanRel != "." {
				fullAbs = filepath.Join(cleanBase, cleanRel)
			}
			fd, openErr := unix.Open("/", dirWalkFlags, 0)
			if openErr != nil {
				return nil, fmt.Errorf("open /: %w", openErr)
			}
			curFD = fd
			startDir = "/"
			components = strings.Split(strings.TrimPrefix(fullAbs, "/"), "/")
		} else {
			dupFD, dupErr := unix.Openat(int(baseFile.Fd()), ".", dirWalkFlags, 0)
			_ = baseFile.Close()
			if dupErr != nil {
				return nil, fmt.Errorf("dup base %q: %w", cleanBase, dupErr)
			}
			curFD = dupFD
			startDir = cleanBase
			if cleanRel != "" && cleanRel != "." {
				components = strings.Split(cleanRel, "/")
			}
		}
	}

	curPath := startDir
	for _, comp := range components {
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			_ = unix.Close(curFD)
			return nil, fmt.Errorf("%w: invalid path component %q", ErrInvalidConfig, comp)
		}
		nextFD, err := unix.Openat(curFD, comp, dirWalkFlags, 0)
		if err == nil {
			_ = unix.Close(curFD)
			curFD = nextFD
			curPath = filepath.Join(curPath, comp)
			continue
		}
		if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			_ = unix.Close(curFD)
			return nil, fmt.Errorf("%w: %q at %q is a symlink or not a directory", ErrInvalidConfig, filepath.Join(curPath, comp), comp)
		}
		if !errors.Is(err, unix.ENOENT) {
			_ = unix.Close(curFD)
			return nil, fmt.Errorf("open %q: %w", filepath.Join(curPath, comp), err)
		}
		if err := unix.Mkdirat(curFD, comp, uint32(perm)); err != nil && !errors.Is(err, unix.EEXIST) {
			_ = unix.Close(curFD)
			return nil, fmt.Errorf("mkdirat %q: %w", filepath.Join(curPath, comp), err)
		}
		nextFD, err = unix.Openat(curFD, comp, dirWalkFlags, 0)
		_ = unix.Close(curFD)
		if err != nil {
			if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
				return nil, fmt.Errorf("%w: %q is a symlink or not a directory", ErrInvalidConfig, filepath.Join(curPath, comp))
			}
			return nil, fmt.Errorf("open created %q: %w", filepath.Join(curPath, comp), err)
		}
		if err := unix.Fchmod(nextFD, uint32(perm)); err != nil {
			_ = unix.Close(nextFD)
			return nil, fmt.Errorf("fchmod %q: %w", filepath.Join(curPath, comp), err)
		}
		curFD = nextFD
		curPath = filepath.Join(curPath, comp)
	}
	return os.NewFile(uintptr(curFD), curPath), nil
}

// openPrivateAppendFile opens path for append-only writing without following
// symlinks in any directory component or at the leaf, verifies the opened file
// is a regular file owned by the current effective UID, and enforces mode 0600
// even when the file already existed with broader permissions.
func openPrivateAppendFile(path string) (*os.File, error) {
	if path == "" {
		return nil, fmt.Errorf("%w: file path is empty", ErrInvalidConfig)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", path, err)
	}
	dirPath := filepath.Dir(absPath)
	baseName := filepath.Base(absPath)

	dirFile, err := ensureDirNoFollowFromRoot("/", dirPath, killLogDirPerm)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dirFile.Close() }()

	flags := unix.O_WRONLY | unix.O_CREAT | unix.O_APPEND | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(int(dirFile.Fd()), baseName, flags, uint32(killLogPerm))
	if err != nil {
		return nil, fmt.Errorf("open %q: %w", absPath, err)
	}
	f := os.NewFile(uintptr(fd), absPath)
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("fstat %q: %w", absPath, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %q is not a regular file", ErrInvalidConfig, absPath)
	}
	// #nosec G115 -- os.Geteuid returns a non-negative Unix UID.
	if st.Uid != uint32(os.Geteuid()) {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %q is not owned by the current user", ErrInvalidConfig, absPath)
	}
	if fs.FileMode(st.Mode)&0o777 != killLogPerm {
		if err := f.Chmod(killLogPerm); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("chmod 0600 %q: %w", absPath, err)
		}
	}
	return f, nil
}

// openPrivateReadFile opens path for read-only access without following any
// symlinks and verifies the opened target is a regular file. Returns (nil, nil)
// if the file or its parent directory does not exist.
func openPrivateReadFile(path string) (*os.File, error) {
	if path == "" {
		return nil, fmt.Errorf("%w: file path is empty", ErrInvalidConfig)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", path, err)
	}
	dirPath := filepath.Dir(absPath)
	baseName := filepath.Base(absPath)
	dirFile, err := platform.OpenDirNoFollow(dirPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOENT) {
			return nil, nil
		}
		return nil, fmt.Errorf("open parent %q: %w", dirPath, err)
	}
	defer func() { _ = dirFile.Close() }()

	flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	fd, err := unix.Openat(int(dirFile.Fd()), baseName, flags, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOENT) {
			return nil, nil
		}
		return nil, fmt.Errorf("open %q: %w", absPath, err)
	}
	f := os.NewFile(uintptr(fd), absPath)
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("fstat %q: %w", absPath, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %q is not a regular file", ErrInvalidConfig, absPath)
	}
	return f, nil
}

// openSystemBaselineAppendFile opens the root-owned shared baseline store for
// append-only writing (mode 0644 in a 0755 root-owned dir) without following
// symlinks so non-root planning can read trusted measurements while only root
// can mutate them.
func openSystemBaselineAppendFile(path string) (*os.File, error) {
	if path == "" {
		return nil, fmt.Errorf("%w: file path is empty", ErrInvalidConfig)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", path, err)
	}
	dirPath := filepath.Dir(absPath)
	baseName := filepath.Base(absPath)

	dirFile, err := ensureDirNoFollowFromRoot("/", dirPath, systemBaselineDirPerm)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dirFile.Close() }()

	flags := unix.O_WRONLY | unix.O_CREAT | unix.O_APPEND | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(int(dirFile.Fd()), baseName, flags, uint32(systemBaselineFilePerm))
	if err != nil {
		return nil, fmt.Errorf("open %q: %w", absPath, err)
	}
	f := os.NewFile(uintptr(fd), absPath)
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("fstat %q: %w", absPath, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %q is not a regular file", ErrInvalidConfig, absPath)
	}
	// #nosec G115 -- os.Geteuid returns a non-negative Unix UID.
	if st.Uid != uint32(os.Geteuid()) {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %q is not owned by the current user", ErrInvalidConfig, absPath)
	}
	if fs.FileMode(st.Mode)&0o777 != systemBaselineFilePerm {
		if err := f.Chmod(systemBaselineFilePerm); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("chmod 0644 %q: %w", absPath, err)
		}
	}
	return f, nil
}

// openTrustedBaselineReadFile opens path without following symlinks and
// verifies it is a regular file that is not group- or world-writable. When
// requireOwnerUID is non-nil, both the parent directory and the file must be
// owned by *requireOwnerUID (and the parent must not be group/world-writable).
func openTrustedBaselineReadFile(path string, requireOwnerUID *int) (*os.File, error) {
	if path == "" {
		return nil, fmt.Errorf("%w: file path is empty", ErrInvalidConfig)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", path, err)
	}
	dirPath := filepath.Dir(absPath)
	baseName := filepath.Base(absPath)
	dirFile, err := platform.OpenDirNoFollow(dirPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOENT) {
			return nil, nil
		}
		return nil, fmt.Errorf("open parent %q: %w", dirPath, err)
	}
	defer func() { _ = dirFile.Close() }()

	if requireOwnerUID != nil {
		var dirSt unix.Stat_t
		if err := unix.Fstat(int(dirFile.Fd()), &dirSt); err != nil {
			return nil, fmt.Errorf("fstat parent %q: %w", dirPath, err)
		}
		if *requireOwnerUID < 0 {
			return nil, fmt.Errorf("%w: negative required owner uid %d", ErrInvalidConfig, *requireOwnerUID)
		}
		// #nosec G115 -- checked non-negative above.
		if dirSt.Uid != uint32(*requireOwnerUID) || fs.FileMode(dirSt.Mode)&groupWorldWriteMask != 0 {
			return nil, fmt.Errorf("%w: baseline store dir %q failed ownership/permission trust check", ErrInvalidConfig, dirPath)
		}
	}

	flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	fd, err := unix.Openat(int(dirFile.Fd()), baseName, flags, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOENT) {
			return nil, nil
		}
		return nil, fmt.Errorf("open %q: %w", absPath, err)
	}
	f := os.NewFile(uintptr(fd), absPath)
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("fstat %q: %w", absPath, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %q is not a regular file", ErrInvalidConfig, absPath)
	}
	if fs.FileMode(st.Mode)&groupWorldWriteMask != 0 {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %q is group- or world-writable", ErrInvalidConfig, absPath)
	}
	if requireOwnerUID != nil {
		// #nosec G115 -- checked non-negative above.
		if st.Uid != uint32(*requireOwnerUID) {
			_ = f.Close()
			return nil, fmt.Errorf("%w: %q owner uid %d does not match trusted uid %d", ErrInvalidConfig, absPath, st.Uid, *requireOwnerUID)
		}
	}
	return f, nil
}
