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
  directories owned by either `root` or the current user (for example Homebrew
  installs under `/opt/homebrew/bin`) are accepted.

## Scope and current limits

- **Verify-only runtime readiness:** `Plan` is side-effect-free and never runs
  `podman info` as root. Until `agentctl` runtime execution lands, `workloads`
  does not start or stop container runtimes; if the runtime is not ready,
  `Apply` emits an operator hand-over event and `Verify` reports the check as
  unready.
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
