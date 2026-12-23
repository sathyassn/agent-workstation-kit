### Added

- Fleet adoption runbook and migration guide (`docs/runbooks/converge-existing-host.md`, `docs/fleet-migration.md`, `docs/README.md`, EPC-032): documents `wskit` 1.0.0 host convergence with an as-found baseline, recording earlier hand changes in `records/HOST.toml`, mesh-VPN SSH proof and `wskit disarm`, stopping legacy VPN tunnels before migrating to `wskit vpn` and `wskit fleet` values, and retiring legacy fleet scripts after canary verification.
  ([#90](https://github.com/sathyassn/agent-workstation-kit/pull/90))
