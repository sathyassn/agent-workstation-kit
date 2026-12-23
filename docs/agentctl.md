# Agentctl unit: narrow Linux sudoers rule and helper config

[Documentation home](README.md) · [Linux setup](02-linux-setup.md)

The `agentctl` unit (`EPC-019`, root scope on Linux, depends on `accounts`)
verifies the root-owned `agentctl` helper binary and atomically installs its
narrow `/etc/sudoers.d/agentctl` rule.

## Security invariants (EPC-019 AC-1)

- **Only `agentctl` with exact subcommands, never `wskit`:** Every non-comment
  rule line in `/etc/sudoers.d/agentctl` names the exact `agentctl` binary path
  with one exact allowlisted subcommand (`observe`, `restart`, `session`,
  `status`, `version`). Wildcards (`*`), shell metacharacters, `root` or `ask`
  accounts, unknown keys, and any reference to `wskit` are refused.
- **Root-owned binary and ancestors:** Before planning or applying,
  `VerifyTrustedExecutable` verifies that the candidate parent directories, the
  symlink-resolved `agentctl` binary, and every parent directory of the
  resolved path are root-owned and not group/world-writable.
- **Pre-write `visudo` validation:** Before writing `/etc/sudoers.d/agentctl`
  (mode `0440`), `Apply` validates the rendered rule with trusted root-owned
  `visudo -c -f` on a temporary file.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit agentctl verify` to check binary trust, `/etc/agentctl/config.toml`,
  and `/etc/sudoers.d/agentctl` (mode `0440`, AC-1 invariants, and `visudo`).
- **Undo:** Once live CLI wiring lands under `EPC-003`, run
  `wskit agentctl revert`. Revert pre-validates backups and drift (running
  `visudo` on any restored sudoers backup), removes or restores
  `/etc/sudoers.d/agentctl` first to drop privilege immediately, and restores
  or removes `/etc/agentctl/config.toml` last so an interrupted revert resumes
  cleanly.
