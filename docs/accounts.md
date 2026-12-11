# Accounts unit: topologies, disabled macOS passwords, and safe home archives

[Documentation home](README.md) · [Accounts and access](04-accounts-and-access.md)

The `accounts` unit (`EPC-014`, root scope, depends on `machine-identity`)
manages local workstation account topologies, group membership, and safe
home-directory archiving before account removal.

## Supported topologies

- **`separate` (default):** A dedicated working account (`accounts.working`)
  plus a distinct admin account (`accounts.admin`). Privileged/root-equivalent
  groups (`root`, `sudo`, `wheel`, `admin`, `docker`, `lxd`, `libvirt`, `kvm`,
  `disk`, `shadow`, `adm`, `podman`, `incus`) are refused for the working
  account in `separate` topology.
- **`single`:** One account used for both working and admin steps
  (`accounts.working == accounts.admin`).

On macOS, newly created working accounts are created with a disabled password
(`AuthenticationAuthority ;DisabledUser;` and `Password *` set before
`UniqueID`, `PrimaryGroupID`, and home creation, with automatic cleanup if an
intermediate `dscl` step fails). `Apply` emits a note instead of a password
hand-over for disabled-password macOS accounts. On Linux, admin hand-overs use
`su -P` so the elevated shell runs in its own PTY. Native account and group
commands run through `tx.Run`.

## Password-change keyring and keychain warning

When an admin sets or resets a person's password:

- **Linux:** The existing login keyring keeps its old password until updated in
  Passwords and Keys (`seahorse`) or by resetting
  `~/.local/share/keyrings/login.keyring`.
- **macOS:** The existing login keychain keeps its old password until updated
  in Keychain Access or via
  `security set-keychain-password ~/Library/Keychains/login.keychain-db`.

## Safe revert and home-archive guard

- **Sign-in account protection:** Account removal is always refused in `single`
  topology, for admin/configured sign-in accounts, and for any live sign-in or
  `SUDO_USER` session account (`ErrSignInAccountProtected`).
- **Home archive required:** Before removing any eligible created account,
  `ArchiveWorkingHome` / `ArchiveHomeForManifest` creates a `.tar.gz` archive
  via `unix.Open(O_DIRECTORY|O_NOFOLLOW)` + `openat(O_NOFOLLOW)` + `fstat`
  (refusing hardlinks `Nlink > 1`) with a SHA-256 digest, creation timestamp,
  and manifest digest binding; removal is refused (`ErrArchiveRequired`) until
  the archive exists inside the trusted archive directory, binds to the
  account's non-empty live home and applied manifest, and passes SHA-256
  verification.
- **Verify and undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit accounts verify` and `wskit accounts revert`.
