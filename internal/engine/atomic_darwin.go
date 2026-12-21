package engine

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func chmodUnreadableDir(p parent) error {
	if err := unix.Fchmodat(p.fd(), p.name, privateMode, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("fchmodat %q: %w", p.path(), err)
	}
	return nil
}
