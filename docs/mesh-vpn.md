# Mesh VPN unit: Tailscale daemon, hand-over sign-in, and verification

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The `mesh-vpn` unit (`EPC-016`, root scope, depends on `packages`) configures
and verifies the workstation's mesh VPN (Tailscale) on Linux and macOS, with
interactive tailnet sign-in kept as an explicit human hand-over.

## What `mesh-vpn` manages

- **Daemon lifecycle:** Enables and starts `tailscaled` (`systemctl` on Linux,
  `launchctl enable`/`kickstart` with `bootstrap` fallback on macOS) via a
  `StateProvider` (`mesh-vpn:daemon`) so failed applies roll back daemon state
  automatically. Every resolved binary (`tailscale`, `systemctl`, `launchctl`)
  and every parent directory from `/` down must be root-owned and not
  group/world-writable.
- **Kit-owned configuration record:** Writes `/etc/wskit/mesh-vpn.toml` on
  Linux or `/Library/Application Support/wskit/mesh-vpn.toml` on macOS with the
  configured tailnet, `tag:*` list, optional hostname (rejecting `"ask"`),
  `accept_dns` (default `off`), `enable_ssh` (default `off`), and prior daemon
  state. Unknown `mesh_vpn.*` keys and `tskey-*` auth keys are refused.
- **Interactive sign-in hand-over:** Never stores, accepts, or prints auth keys
  or pairing links. When the host is not yet signed in to the configured
  tailnet with the required tags, apply emits an operator hand-over event with
  `Account`, exact `sudo tailscale up --advertise-tags=...` command, and
  `Verify` command.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit mesh-vpn verify` after completing the sign-in hand-over. During
  `Apply`, `Verify` confirms the config record and active daemon (allowing
  `NeedsLogin` so the hand-over commits cleanly); post-handover
  `VerifyConnected` requires `BackendState == "Running"`, matching tailnet
  name, matching configured hostname, assigned mesh IP, and every configured
  `tag:*`.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit mesh-vpn revert`. Revert pre-validates config backups and drift before
  mutating anything, stops the daemon via `tx.SetState` only if it was inactive
  before apply (on macOS, `launchctl disable` + `launchctl bootout` stops
  `KeepAlive` services cleanly and `StartDaemon` re-enables + `bootstrap`s from
  `/Library/LaunchDaemons/com.tailscale.tailscaled.plist` + `kickstart`s), and
  restores or removes the config file last so an interrupted revert resumes
  cleanly. When the daemon was already signed in and apply ran `tailscale set`,
  those preference changes are declared in `Plan.CannotUndo` and are not
  automatically reset by revert (reset manually with `sudo tailscale set`).
