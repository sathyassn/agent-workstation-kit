//go:build linux || darwin

package ui

import "golang.org/x/sys/unix"

// isTerminalFd reports whether fd is a terminal: the terminal attributes
// ioctl succeeds only on one, unlike a character-device check, which
// /dev/null also passes.
func isTerminalFd(fd uintptr) bool {
	_, err := unix.IoctlGetTermios(int(fd), ioctlReadTermios) //nolint:gosec // a file descriptor fits in int
	return err == nil
}

// terminalWidthFd returns the column count reported by the terminal window
// size ioctl, or 0 when unavailable.
func terminalWidthFd(fd uintptr) int {
	ws, err := unix.IoctlGetWinsize(int(fd), unix.TIOCGWINSZ) //nolint:gosec // a file descriptor fits in int
	if err != nil {
		return 0
	}
	return int(ws.Col)
}
