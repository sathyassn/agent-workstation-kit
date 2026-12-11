# Mesh VPN unit: Tailscale daemon, hand-over sign-in, and verification

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The `mesh-vpn` unit (`EPC-016`, root scope, depends on `packages`) configures
and verifies the workstation's mesh VPN (Tailscale) on Linux and macOS, with
interactive tailnet sign-in kept as an explicit human hand-over.

## What `mesh-vpn` manages

- **Daemon lifecycle:** Enables and starts `tailscaled` (`systemctl` on Linux,
  `launchctl` on macOS) via a `StateProvider` (`mesh-vpn:daemon`) so failed
  applies roll back daemon state automatically.
- **Kit-owned configuration record:** Writes `/etc/wskit/mesh-vpn.toml` on
  Linux or `/Library/Application Support/wskit/mesh-vpn.toml` on macOS with the
  configured tailnet, `tag:*` list, optional hostname, `accept_dns` (default
  `off`), `enable_ssh` (default `off`), and prior daemon state.
- **Interactive sign-in hand-over:** Never stores, accepts, or prints auth keys
  or pairing links. When the host is not yet signed in to the configured
  tailnet with the required tags, apply emits an operator hand-over event with
  the exact `sudo tailscale up --advertise-tags=...` command.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit mesh-vpn verify` after completing the sign-in hand-over. Verify checks
  the managed config record, active daemon state, `BackendState == "Running"`,
  matching tailnet name, assigned mesh IP, and every configured `tag:*`.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit mesh-vpn revert`. Revert pre-validates config backups and drift before
  mutating anything, stops the daemon only if it was inactive before apply, and
  restores or removes the config file last so an interrupted revert resumes
  cleanly.
