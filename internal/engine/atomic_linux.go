package engine

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

func chmodUnreadableDir(p parent) error {
	err := unix.Fchmodat(p.fd(), p.name, privateMode, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		return nil
	}
	if !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.ENOSYS) {
		return fmt.Errorf("fchmodat %q: %w", p.path(), err)
	}
	// On Linux kernels without fchmodat2, pin the newly created directory
	// inode with O_PATH|O_DIRECTORY|O_NOFOLLOW and chmod through procfs so a
	// swapped symlink can never be followed.
	pfd, openErr := unix.Openat(p.fd(), p.name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if openErr != nil {
		return fmt.Errorf("open O_PATH %q: %w", p.path(), openErr)
	}
	defer func() { _ = unix.Close(pfd) }()
	var st unix.Stat_t
	if statErr := unix.Fstat(pfd, &st); statErr != nil {
		return fmt.Errorf("fstat %q: %w", p.path(), statErr)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("%w: %q is not a folder", ErrPathLink, p.path())
	}
	if chmodErr := unix.Fchmodat(unix.AT_FDCWD, fmt.Sprintf("/proc/self/fd/%d", pfd), privateMode, 0); chmodErr != nil {
		return fmt.Errorf("fchmodat proc fd %q: %w", p.path(), chmodErr)
	}
	return nil
}
