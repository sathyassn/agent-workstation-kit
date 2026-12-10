// Package accounts implements the "accounts" system-scope unit (EPC-014):
// supports both separate (working + admin) and single-account topologies,
// creates macOS accounts with disabled passwords, emits Linux `su -P` admin
// hand-overs and login keyring/keychain password warnings, ships a home-directory
// archiver, and refuses account removal on revert until the archive exists or
// if the target is the sign-in account.
package accounts
