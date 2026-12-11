// Package browsertunnel implements the "browser-tunnel" user-scope unit
// (EPC-006, SPC-002): provides the workstation BROWSER hook and single-use
// handle store, the client loopback-only SSH forward supervisor with
// spoof-proof readiness verification and deadline watchdog, and unit
// Plan/Apply/Verify/Revert for host entries and the workstation hook block.
package browsertunnel
