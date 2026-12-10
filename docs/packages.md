# Packages unit: exact-pinned OS packages and S5 service masks

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The `packages` unit (`EPC-013`, root scope) installs exact-pinned OS packages
via APT on Linux (depends on `baseline`). On macOS, Homebrew packages MUST run
under the named Homebrew owner account in `packages-user` (never as root, and
never unpinned `brew install <name>`); the root `packages` unit refuses to
invoke `brew` as root.

## Fail-closed pin policy

Every package must carry an exact non-wildcard version pin. Wildcards (`*`),
moving tags (`latest`, `stable`, `lts`), empty versions, and shell
metacharacters are rejected before any host change.

Before both `Plan` and `Apply`, the unit verifies that the configured package
source still serves each exact pinned version. If a mirror drops a pin, the
unit stops immediately with `ErrPinUnavailable` without modifying pin files or
invoking `apt-get`. `Apply` also re-checks installed package versions against
the approved plan and stops with `ErrPlanDrifted` if host state changed.

## Linux S5 service mask guards (SSH and NoMachine)

On Linux, before installing `openssh-server` or `nomachine`, the unit masks
their systemd units to `/dev/null` and confirms effective masked and inactive
state (checking `/dev/null` symlink plus `systemctl is-enabled` / `is-active`
when running against `/etc/systemd/system`) before running `apt-get install`:

- `openssh-server` -> `ssh.service`, `ssh.socket` (released by `firewall`+`ssh` in S5)
- `nomachine` -> `nxserver.service` (released by `remote-desktop` after `s5-disarm`)

After installation, `Apply` ALWAYS re-checks effective masked and inactive
state for every guarded unit — even if `apt-get install` fails — and `Verify`
checks the same guard so no remote-access daemon listens before S5.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit verify packages` to check the pin manifest,
  `/etc/apt/preferences.d/90-agent-workstation-kit-pins` (Linux), installed
  package versions, and Linux S5 masks.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit revert packages` to restore managed pin/manifest files byte-for-byte
  from verified durable backups (checking each backup's SHA-256 against the
  receipt's `Before` digest). Revert is retry-safe if interrupted mid-way.
  Lasting effects listed in `Plan.CannotUndo` (installed APT packages and Linux
  S5 service masks) remain in place after file revert until removed via
  `apt-get` or released in S5.
