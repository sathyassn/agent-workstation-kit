package engine

import (
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/platform"
)

// CheckStagedBinary checks the executable and each ancestor on descriptors
// opened without following symlinks. Every component must be root-owned and
// protected against writes by other accounts.
func CheckStagedBinary(path string) error {
	return checkStagedBinary(path, func(fd int, name string, fileType uint32) error {
		return checkStagedMode(fd, name, fileType, 0)
	})
}

func checkStagedBinary(path string, check func(fd int, name string, fileType uint32) error) error {
	dir, err := platform.OpenDirNoFollowFunc(filepath.Dir(path), func(fd int, name string) error {
		return check(fd, name, unix.S_IFDIR)
	})
	if err != nil {
		return fmt.Errorf("open staged binary directory: %w", err)
	}
	p := parent{dir: dir, name: filepath.Base(path)}
	defer p.close()
	file, err := p.open()
	if err != nil {
		return fmt.Errorf("open staged binary: %w", err)
	}
	defer func() { _ = file.Close() }()
	return check(int(file.Fd()), path, unix.S_IFREG)
}

func checkStagedMode(fd int, name string, fileType, ownerUID uint32) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat staged path %q: %w", name, err)
	}
	mode := uint32(st.Mode)
	if mode&unix.S_IFMT != fileType || st.Uid != ownerUID || mode&0o022 != 0 ||
		(fileType == unix.S_IFREG && mode&0o111 == 0) {
		return fmt.Errorf("%w: unsafe staged path %q", platform.ErrUntrustedBinary, name)
	}
	return checkStagedACL(fd, name)
}
