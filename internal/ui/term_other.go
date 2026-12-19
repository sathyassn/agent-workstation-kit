//go:build !linux && !darwin

package ui

// isTerminalFd reports false on platforms the kit does not support, so they
// get plain output.
func isTerminalFd(uintptr) bool { return false }

// terminalWidthFd reports 0 on unsupported platforms.
func terminalWidthFd(uintptr) int { return 0 }
