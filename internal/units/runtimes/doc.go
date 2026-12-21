// Package runtimes implements the "runtimes" agent-scope unit (EPC-013):
// pinned mise runtime configuration (~/.config/mise/config.toml and
// ~/.config/mise/mise.lock), fail-closed pin-availability checks, locked
// install through the transaction engine, verification, and retry-safe revert.
// With runtimes.repos set, it also installs and activates the exact toolchain
// versions that managed repositories pin (TSK-1052).
package runtimes
