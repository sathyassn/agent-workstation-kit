// Package ssh is the part "ssh" for administrators. It lets only named accounts
// in, only with a key, and it turns the SSH server of the system on.
//
// The kit writes one file of its own. sshd takes the first value that it reads for
// most settings, so the name of the file puts it before the others, and the preview
// reads all files in the order of sshd and stops at one that counts instead.
//
// The change can shut a person out. With incoming access it runs under the safety
// timer (package guard), and its undo too.
package ssh
