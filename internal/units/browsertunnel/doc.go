// Package browsertunnel implements the "browser-tunnel" user-scope unit
// (EPC-006, SPC-002): provides the workstation BROWSER hook and single-use
// handle store, the client loopback-only SSH forward coordinator with
// spoof-proof readiness verification and deadline watchdog, and unit
// Plan/Apply/Verify/Revert for host entries and the workstation hook block.
//
// Unit (New) manages SSH client host entries and the workstation browser hook
// block on contract.FileTx; TunnelUnit (NewTunnelUnit) provides the Host-backed
// alias, hook, and topology unit alongside HandleStore and Client.
//
// Live systemd --user / launchd Supervisor adapters and /proc / lsof
// ListenerProbe implementations for AC-3 and AC-8 come from the CLI/wiring
// epic (EPC-003) and are verified against fakes in this unit package.
package browsertunnel
