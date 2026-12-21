//go:build darwin

package lock

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// syncDirFD flushes directory entries to durable storage on macOS using
// F_FULLFSYNC, matching os.File.Sync on darwin. When the filesystem does not
// support F_FULLFSYNC (ENOTSUP or EINVAL), it falls back to fsync.
// Interrupted syscalls are retried.
func syncDirFD(fd int) error {
	return syncDirFDWith(
		fd,
		func(fd int) error {
			_, err := unix.FcntlInt(uintptr(fd), unix.F_FULLFSYNC, 0) // #nosec G115 -- fd is checked non-negative by syncDirFDWith
			if err != nil {
				return fmt.Errorf("fcntl F_FULLFSYNC: %w", err)
			}
			return nil
		},
		func(fd int) error {
			if err := unix.Fsync(fd); err != nil {
				return fmt.Errorf("fsync: %w", err)
			}
			return nil
		},
	)
}

func syncDirFDWith(fd int, fullSync, fallback func(int) error) error {
	if fd < 0 {
		return fmt.Errorf("sync dir fd: %w", unix.EBADF)
	}
	for {
		err := fullSync(fd)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EINVAL) {
			return err
		}
		for {
			err = fallback(fd)
			if !errors.Is(err, unix.EINTR) {
				return err
			}
		}
	}
}
