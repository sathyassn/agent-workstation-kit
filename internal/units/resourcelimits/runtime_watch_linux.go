//go:build linux

package resourcelimits

import (
	"context"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

func watchScopeMemoryEvents(ctx context.Context, scopeDir string, interval time.Duration, sample func()) {
	sample()
	ifd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		watchScopeMemoryEventsTicker(ctx, interval, sample)
		return
	}
	defer func() { _ = unix.Close(ifd) }()

	parentDir := filepath.Dir(scopeDir)
	_, _ = unix.InotifyAddWatch(ifd, parentDir, unix.IN_CREATE|unix.IN_MOVED_TO)
	scopeWD, scopeErr := unix.InotifyAddWatch(ifd, scopeDir, unix.IN_CREATE|unix.IN_MODIFY|unix.IN_CLOSE_WRITE|unix.IN_MOVED_TO)
	haveScopeWatch := scopeErr == nil && scopeWD >= 0

	pollMs := int(interval.Milliseconds())
	if pollMs <= 0 {
		pollMs = 10
	}
	if pollMs > 25 {
		pollMs = 25
	}
	buf := make([]byte, 4096)
	fds := []unix.PollFd{{Fd: int32(ifd), Events: unix.POLLIN}} //nolint:gosec // kernel fd fits in int32

	for {
		if ctx.Err() != nil {
			return
		}
		n, perr := unix.Poll(fds, pollMs)
		if perr != nil {
			if perr == unix.EINTR {
				continue
			}
			watchScopeMemoryEventsTicker(ctx, interval, sample)
			return
		}
		if n > 0 && fds[0].Revents&unix.POLLIN != 0 {
			for {
				rn, rerr := unix.Read(ifd, buf)
				if rn <= 0 || rerr != nil {
					break
				}
			}
			if !haveScopeWatch {
				if wd, werr := unix.InotifyAddWatch(ifd, scopeDir, unix.IN_CREATE|unix.IN_MODIFY|unix.IN_CLOSE_WRITE|unix.IN_MOVED_TO); werr == nil && wd >= 0 {
					haveScopeWatch = true
				}
			}
		}
		sample()
	}
}
