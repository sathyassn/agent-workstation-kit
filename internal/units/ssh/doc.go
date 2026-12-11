// Package ssh implements the "ssh" system-scope unit (EPC-015):
// manages the hardened sshd_config.d drop-in, enforces the dead-man timer gate
// (and explicit remote-access=off console path), validates sshd -t before
// unmasking/reloading SSH in S5, emits the disarm hand-over, and provides
// retry-safe backup-digest-verified revert.
package ssh
