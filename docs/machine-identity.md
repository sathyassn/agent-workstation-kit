# Machine identity unit: hostnames and Linux `/etc/hosts`

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The `machine-identity` unit (`EPC-014`, root scope, depends on `packages`)
sets the workstation's hostname through the OS-native `hostname` state provider
and manages the Linux `/etc/hosts` loopback block.

## What `machine-identity` manages

- **Linux (`hostnamectl` + `/etc/hosts`):** Sets `hostname.static` and
  `hostname.pretty` via `tx.SetState`, and manages a marked loopback block
  (`# BEGIN wskit-machine-identity` .. `# END wskit-machine-identity` with
  `127.0.1.1 <hostname>`) in `/etc/hosts`. Any non-loopback entry mapping the
  target hostname to another IP causes `Plan` and `Verify` to fail closed with
  `ErrHostsConflict`.
- **macOS (`scutil`):** Sets `HostName` (`hostname.static`), `ComputerName`
  (`hostname.pretty`), and `LocalHostName` (`hostname.localname`) via
  `tx.SetState`.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit machine-identity verify` to check live hostname values and (on Linux)
  the `/etc/hosts` loopback block and conflict check.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit machine-identity revert`. Revert verifies file backup `Before` digests
  and state snapshots before mutating anything, restores `/etc/hosts`
  byte-for-byte, and restores the pre-apply hostname snapshot via the
  `hostname` state provider. Revert is retry-safe if interrupted mid-way.
