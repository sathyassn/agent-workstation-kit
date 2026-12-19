# Workloads unit: rootless containers and agent workload baseline

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The `workloads` unit (`EPC-019`, `ScopeRoot` depending on `agentctl` on Linux;
`ScopeUser` depending on `accounts` on macOS) validates security invariants,
resolves the rootless container runtime binary, records the workload baseline
in `workloads.toml`, and verifies runtime readiness.

## Security invariants

- **Never add the agent account to `docker`:** On Linux, `Plan`, `Apply`, and
  `Verify` check group membership via trusted `id -nG` and fail closed with
  `ErrDockerGroupForbidden` if the agent account belongs to the root-equivalent
  `docker` group.
- **Subordinate UID/GID ranges required:** When rootless `podman` is enabled on
  Linux, `Plan`, `Apply`, and `Verify` require entries for the agent account in
  both `/etc/subuid` and `/etc/subgid` (`ErrSubordinateIDsMissing`).
- **Trusted runtime binary and ancestors:** `VerifyTrustedExecutable` resolves
  `workloads.binary_path` (or the default runtime path) once in `Plan`, stores
  the resolved path in the plan and `workloads.toml`, and checks that the
  binary and every parent directory are not group/world-writable. On Linux
  (`ScopeRoot`), the binary and every parent directory must be strictly
  root-owned (`uid == 0`). On macOS (`ScopeUser`), binaries and parent
  directories owned by either `root` or the executing user are accepted. When
  using Homebrew under `/opt/homebrew/bin`, the Homebrew owner must match the
  executing user (or the binary and its parent directories must be root-owned),
  and the Homebrew prefix and every parent directory must not be group- or
  world-writable (`0755`, not `0775`); binaries owned by another unprivileged
  account or under a group-writable directory are refused.

## Scope and current limits

- **Linux root-scope readiness is deferred:** `Plan`, `Apply`, and `Verify`
  never execute `<binary> info` as root on Linux. Until `agentctl` can run
  probes as the agent account, Linux `Apply` emits an operator hand-over and
  Linux `Verify` checks binary trust while reporting runtime readiness as not
  checked from root scope.
- **macOS user-scope readiness probe:** On macOS (`ScopeUser`), `Apply` and
  `Verify` probe `<binary> status` (for `colima`) or `<binary> info` (for
  `podman`) with the executing user's `HOME` and a minimal `PATH` containing
  the trusted directory of the resolved binary, any verified pre-symlink
  candidate directory (such as `/opt/homebrew/bin` for Cellar keg symlinks),
  and `/usr/bin:/bin`. If the runtime is not ready, `Apply` emits an operator
  hand-over and `Verify` fails `workloads.runtime`.
- **Verify-only runtime control:** `Plan` is side-effect-free on every OS.
  Until `agentctl` runtime execution lands, `workloads` does not start or stop
  container runtimes.
- **Recorded-only `headless_display`:** `workloads.headless_display` is
  recorded in `workloads.toml` for downstream tooling and does not start Xvfb.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit workloads verify` to check security invariants, runtime binary trust
  and readiness, and `workloads.toml`.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit workloads revert`. Revert pre-validates backups and drift before
  mutating anything and restores or removes `workloads.toml` with recorded mode
  and owner; it is retry-safe if interrupted mid-way.
