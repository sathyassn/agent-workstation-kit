// Package remotedesktop implements the remote-desktop unit's session mode and
// privacy controls (EPC-017, TSK-048).
//
// On Linux it configures NoMachine server.cfg and node.cfg so workstations
// with local logins share the real physical desktop (CreateDisplay 0, no
// duplicate audio stack or keyring daemon) while headless machines may opt
// into virtual mode with explicit keyring/login warnings, and enforces plain
// screen blanking and lock-on-disconnect when privacy is enabled. On macOS it
// refuses virtual mode, checks Screen Sharing curtain mode and lock on
// disconnect, and states platform gaps.
package remotedesktop
