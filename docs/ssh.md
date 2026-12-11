# SSH unit: hardened `sshd` drop-in, dead-man gate, and S5 release

[Documentation home](README.md) · [Security and resources](07-security-and-resources.md)

The `ssh` unit (`EPC-015`, root scope, depends on `accounts` and `firewall`)
writes the kit's hardened `sshd_config.d` drop-in, validates the resulting
configuration with `/usr/sbin/sshd -t`, and releases the SSH service in S5
under the dead-man timer.

## Hardened defaults

`/etc/ssh/sshd_config.d/00-agent-workstation-kit.conf` (or
`/private/etc/ssh/sshd_config.d/00-agent-workstation-kit.conf` on macOS,
ordered before vendor drop-ins such as Ubuntu's `50-cloud-init.conf`) enforces:

- `PermitRootLogin no`, `PasswordAuthentication no`,
  `KbdInteractiveAuthentication no`, `PermitEmptyPasswords no`,
  `PubkeyAuthentication yes`, `X11Forwarding no`.
- Explicit `AllowUsers` (non-root POSIX usernames only) and optional
  `Port` and `ListenAddress`.

## Dead-man timer and S5 release safety

- **Armed timer required (`EPC-015` AC-5):** When `network.remote_access` is
  `on` (default), both `Apply` and `Revert` refuse (`ErrDeadManRequired`)
  unless the dead-man timer is armed.
- **Console-only path (`EPC-015` AC-8):** Setting `network.remote_access = off`
  explicitly allows timer-free console execution.
- **macOS earlier-boot guard (`EPC-015` AC-6):** On macOS, if an armed step
  from an earlier boot is pending, `Plan` and `Apply` refuse until it is
  restored.
- **Validation before reload:** `Apply` runs `/usr/sbin/sshd -t` before
  unmasking or reloading SSH so an invalid configuration is automatically
  rolled back by the transaction engine without disrupting the running daemon.
- **Native post-revert lockout check (`EPC-015` AC-7):** Before `Revert`
  mutates the drop-in or service under a proven mesh-VPN session, it stages
  the post-revert `Include` tree with an ephemeral host key, runs native
  `/usr/sbin/sshd -T -C` for the proven user/source/listener tuple, verifies
  platform socket listeners (`ssh.socket` / macOS `launchd`), and checks
  `UseDNS`, `UsePAM`, access lists, key algorithm, `AuthorizedKeysFile`, and
  `AuthenticationMethods` before touching disk.
- **Disarm next (`EPC-015` AC-9):** After `Apply` under the dead-man timer,
  prove SSH connectivity over the mesh-VPN path and run `wskit disarm`.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit ssh verify` to check the drop-in, `sshd -t`, and active SSH service.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run `wskit ssh revert`
  (under the dead-man timer or explicit console mode) to restore or remove the
  drop-in byte-for-byte from its verified backup, re-validate `sshd -t`, and
  reload SSH.
