// Package orcaseat holds the rules behind orca-seat-cli, the narrow wrapper
// that lets a sandboxed agent seat run six Orca CLI calls outside Claude
// Code's sandbox.
//
// Claude Code's sandbox blocks the Orca CLI's local socket, so the Orca CLI
// must run outside it. Excluding `orca *` from the sandbox lets a session run
// every Orca command unsandboxed. The managed Claude settings exclude
// `orca-seat-cli *` instead, and the wrapper passes on only these calls, each
// with its own flag allowlist:
//
//	orchestration check | reply | send
//	terminal create | send | read
//
// The package decides; it never prints, exits or runs anything. The commands
// in cmd/orca-seat-cli and cmd/orca-seat-cli-install print and exec.
//
// Limit: `terminal send` types text into an Orca terminal, which runs outside
// the sandbox. The wrapper narrows which Orca operations a seat can drive; it
// is not a boundary against running commands in a terminal the seat may write
// to. See docs/runbooks/orca-seat-cli.md.
package orcaseat
