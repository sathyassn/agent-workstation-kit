### Added

- `workloads` unit (`internal/units/workloads/`, `docs/workloads.md`, EPC-019): adds the Go `workloads` unit for `contract.UnitWorkloads` (`ScopeRoot` on Linux depending on `agentctl`; `ScopeUser` on macOS depending on `accounts`), forbidding `docker` group membership and requiring `/etc/subuid`+`/etc/subgid` on Linux, resolving trusted runtime binaries once (strict root-owned on Linux; executing-user or root-owned Homebrew binaries on macOS), recording `workloads.toml` with deferred root-scope readiness hand-over on Linux and `HOME`+trusted-`PATH` readiness probing on macOS, and covering interrupted revert.
  ([#142](https://github.com/sathyassn/agent-workstation-kit/pull/142))
