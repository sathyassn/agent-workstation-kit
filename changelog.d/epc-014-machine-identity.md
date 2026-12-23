### Added

- `machine-identity` unit (`internal/units/machineidentity/`, `docs/machine-identity.md`, EPC-014 Unit 3): validates and applies hostnames through `linux.HostnameProvider` (`hostnamectl`) and `darwin.HostnameProvider` (`scutil`) via `tx.SetState`, manages the Linux `/etc/hosts` `# BEGIN wskit-machine-identity` loopback block while refusing non-loopback conflicts (`ErrHostsConflict`), and proves real-engine `Apply`, `Verify`, and retry-safe snapshot + file `Revert` (live `wskit` CLI wiring stays in `EPC-003`).
  ([#139](https://github.com/sathyassn/agent-workstation-kit/pull/139))
