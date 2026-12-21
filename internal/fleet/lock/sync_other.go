//go:build !darwin

package lock

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// syncDirFD flushes directory entries to durable storage using fsync.
// Interrupted syscalls are retried.
func syncDirFD(fd int) error {
	if fd < 0 {
		return fmt.Errorf("sync dir fd: %w", unix.EBADF)
	}
	for {
		err := unix.Fsync(fd)
		if !errors.Is(err, unix.EINTR) {
			if err != nil {
				return fmt.Errorf("fsync: %w", err)
			}
			return nil
		}
	}
}
