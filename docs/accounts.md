# Accounts unit: topologies, disabled macOS passwords, and safe home archives

[Documentation home](README.md) · [Accounts and access](04-accounts-and-access.md)

The `accounts` unit (`EPC-014`, root scope, depends on `machine-identity`)
manages local workstation account topologies, group membership, and safe
home-directory archiving before account removal.

## Supported topologies

- **`separate` (default):** A dedicated working account (`accounts.working`)
  plus a distinct admin account (`accounts.admin`).
- **`single`:** One account used for both working and admin steps
  (`accounts.working == accounts.admin`).

On macOS, newly created working accounts are created with a disabled password
(`PasswordDisabled == true`). On Linux, admin hand-overs use `su -P` so the
elevated shell runs in its own PTY.

## Password-change keyring and keychain warning

When an admin sets or resets a person's password:

- **Linux:** The existing login keyring keeps its old password until updated in
  Passwords and Keys (`seahorse`) or by resetting
  `~/.local/share/keyrings/login.keyring`.
- **macOS:** The existing login keychain keeps its old password until updated
  in Keychain Access or via
  `security set-keychain-password ~/Library/Keychains/login.keychain-db`.

## Safe revert and home-archive guard

- **Sign-in account protection:** Account removal is always refused for the
  active sign-in account (`ErrSignInAccountProtected`).
- **Home archive required:** Before removing any other account,
  `ArchiveHome` creates a `.tar.gz` archive with a SHA-256 digest; removal is
  refused (`ErrArchiveRequired`) until the archive exists as a regular file and
  passes SHA-256 verification.
- **Verify and undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit accounts verify` and `wskit accounts revert`.
