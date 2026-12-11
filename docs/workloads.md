# Workloads unit: rootless containers and agent workload baseline

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The `workloads` unit (`EPC-019`, `ScopeRoot` depending on `agentctl` on Linux;
`ScopeUser` depending on `accounts` on macOS) configures and verifies the
agent's rootless container runtime and workload baseline.

## Security invariants

- **Never add the agent account to `docker`:** On Linux, `Plan` and `Verify`
  check group membership via trusted `id -nG` and fail closed with
  `ErrDockerGroupForbidden` if the agent account belongs to the root-equivalent
  `docker` group.
- **Subordinate UID/GID ranges required:** When rootless `podman` is enabled on
  Linux, `Plan` and `Verify` require entries for the agent account in both
  `/etc/subuid` and `/etc/subgid` (`ErrSubordinateIDsMissing`).
- **Root-owned binary and ancestors:** `VerifyTrustedExecutable` checks that
  candidate parent directories, the symlink-resolved runtime binary, and every
  parent directory of the resolved path are root-owned and not
  group/world-writable.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit workloads verify` to check security invariants, runtime binary trust
  and readiness, and `workloads.toml`.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit workloads revert`. Revert pre-validates backups and drift before
  mutating anything, disables the runtime via `tx.SetState` only if it was not
  ready before apply, and restores or removes `workloads.toml` last so an
  interrupted revert resumes cleanly.
