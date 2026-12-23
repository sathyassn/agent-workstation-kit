// Package remotedesktop implements the "remote-desktop" root-scope unit
// (EPC-017, TSK-048): configures Linux NoMachine for physical-session sharing
// and privacy (screen blanking without fade plus lock on disconnect), keeps
// the service masked until the firewall is active and the S5 dead-man barrier
// is disarmed, provides macOS Screen Sharing guidance-and-check-only support
// (registry/units.toml runs this unit on Linux; macOS Screen Sharing is
// configured manually per docs/remote-desktop.md), and supports byte-for-byte
// backup-verified revert.
package remotedesktop
