// Package packages implements the "packages" system-scope unit (EPC-013):
// exact-pinned OS package installation (APT on Linux, Homebrew on macOS),
// fail-closed pin-availability checks (AC-1), pre-install Linux systemd mask
// guards for SSH and NoMachine until S5 (AC-2), verification, and retry-safe
// revert (AC-3).
package packages
