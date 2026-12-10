// Package remotedesktop implements the remote-desktop setup unit (EPC-017,
// TSK-048). It configures remote desktop session sharing mode and privacy
// settings for NoMachine on Linux and macOS, inspects macOS Screen Sharing
// privacy capabilities and gaps, prevents duplicate keyring daemons where the
// platform allows it, and supports exact file revert through engine.Tx.
package remotedesktop
