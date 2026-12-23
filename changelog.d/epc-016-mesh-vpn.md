### Added

- `mesh-vpn` unit (`internal/units/meshvpn/`, `docs/mesh-vpn.md`, EPC-016): adds the root-scope Go mesh VPN unit for `contract.UnitMeshVPN` on Linux and macOS, verifying root-owned binaries/ancestors, rejecting unknown keys/`tskey-`/`ask` hostnames, managing `tailscaled` via `StateProvider` and `tx.SetState` (with macOS `launchctl enable`/`bootstrap`/`disable`/`bootout`), emitting structured interactive sign-in hand-overs, verifying tailnet, hostname, tags, and mesh IP, and covering rollback, replace-revert, and interrupted revert.
  ([#77](https://github.com/sathyassn/agent-workstation-kit/pull/77))
