# Fleet migration guide: moving from frozen scripts to wskit

[Documentation home](README.md) · [Fleet rollout and change management](12-fleet-rollout-and-change-management.md) · [Converge an existing host](runbooks/converge-existing-host.md)

> **Applies from `wskit` 1.0.0:** This guide covers migrating private fleets
> onto the Go `wskit` 1.0.0 release. Until `wskit` 1.0.0 is installed across
> your operator and host environments, keep using the frozen `0.2.0-rc` scripts
> documented in [guided fleet setup](runbooks/guided-fleet-setup.md). Preview
> every step before passing `--apply`, and canary one host before rolling out
> to a cohort.

This guide explains how an organisation migrates its private fleet repository
and hosts from the frozen Python and shell tooling (`scripts/fleetctl.py`,
`scripts/validate-fleet.py`, `scripts/setup-workstation.sh`, and custom fleet
VPN scripts) to `wskit fleet` and `wskit vpn` (`EPC-032`, ADR 0005 section 2b).

## What changes in a private fleet

| Frozen tooling (`0.2.0-rc` line) | Go kit (`wskit` 1.0.0+) |
|---|---|
| `python3 scripts/fleetctl.py init` / `validate` | `wskit fleet host add` / `wskit fleet validate` |
| `python3 scripts/validate-fleet.py FLEET` | `wskit fleet check` and `wskit fleet privacy-lint` |
| `kit.lock` edited by hand | `wskit fleet lock show` / `wskit fleet lock bump` |
| Bespoke fleet VPN wrapper scripts | `wskit vpn` driven by layered fleet values (`wskit fleet values`) |
| `scripts/setup-workstation.sh plan` / `run` / `status` | `wskit plan` / `wskit setup` / `wskit status` / `wskit doctor` |
| Schema v3 machine profiles (`machines/HOST.toml`) | Schema v4 layered config (fleet defaults + host overrides) |

Private details (organisations, people, hostnames, tailnets, VPN endpoints, and
host records) stay exclusively in the private fleet repository. Never copy them
into the public kit.

## Step 1: Pin the wskit 1.0.0 release in the private fleet

1. Open a branch in the private fleet repository (`chore/migrate-to-wskit`).
2. Inspect and bump the pinned kit version in `kit.lock`:

   ```sh
   wskit fleet lock show
   wskit fleet lock bump --version 1.0.0
   ```

3. Verify the fleet repository structure and privacy scan before touching any
   machine profile:

   ```sh
   wskit fleet validate
   wskit fleet privacy-lint
   ```

## Step 2: Migrate machine profiles to Schema v4 and fleet values

1. Move shared fleet-wide defaults (organisation domain, timezone, preset tier)
   into fleet values with `wskit fleet values set` rather than repeating them in
   every host file, then inspect the resolved layers. Leave `vpn` values unset
   until Step 4 so the `vpn` unit is skipped while the canary converges through
   the remote-access disarm barrier:

   ```sh
   wskit fleet values set KEY VALUE
   wskit fleet values explain
   ```

2. Migrate each host profile from schema v3 to schema v4 (preview, then apply):

   ```sh
   wskit migrate machines/acme-ws-001.toml
   wskit migrate machines/acme-ws-001.toml --apply
   wskit fleet check --host acme-ws-001
   ```

3. Confirm `wskit config get --config machines/acme-ws-001.toml` shows every
   effective setting with its source layer and no unexpected defaults, and use
   `wskit config explain KEY --config machines/acme-ws-001.toml` to trace how
   an individual setting resolves across layers.

## Step 3: Converge canary hosts through remote access and disarm first

Before migrating any fleet VPN script, converge one Linux canary and one macOS
canary onto `wskit` by following
[converge an existing host](runbooks/converge-existing-host.md):

1. Capture the as-found baseline (`baseline` stage) and record any earlier hand
   changes in `records/HOST.toml` (`wskit propose-change` with kind `machine`
   or `wskit fleet host record`).
2. Converge through the `remote` stage (Linux: `packages`, `identity`,
   `services`, `remote`; macOS: `packages-user`, `packages`, `identity`,
   `remote`). With `vpn` values unset, `wskit` skips `vpn` during this pass.
   Open a fresh SSH session over the mesh VPN (from another session) to prove
   remote access still works, then disarm the run as root from that new
   session:

   ```sh
   sudo /opt/agent-workstation-kit/current/bin/wskit disarm --run RUN-ID --apply
   ```

3. Re-run the `remote` stage
   (`sudo /opt/agent-workstation-kit/current/bin/wskit setup --stage remote --config /path/to/machines/acme-ws-001.toml --apply --approve-plan SHORT-DIGEST`)
   so any other unit gated on the remote-access disarm barrier (such as
   `remote-desktop`) applies, and confirm `wskit status` shows `remote`
   verified before starting Step 4.

## Step 4: Stop the legacy VPN on the canary and migrate to wskit vpn

Previously, private fleets kept ad-hoc shell scripts to configure corporate or
site VPNs alongside the kit. Replace those scripts with the `vpn` unit driven
by fleet values (`EPC-032` AC-2):

1. **Stop and remove the old VPN on the host first:** Before applying
   `wskit vpn`, have the operator stop the legacy VPN service or tunnel on the
   canary host and remove its old routes, unit files, or launchd plists so the
   old tunnel does not conflict with `wskit vpn`. Keep a copy of the legacy
   configuration in your private change record until canary verification passes.
2. Record the non-secret VPN settings (endpoint type, interface policy, split
   or full tunnel options) in the fleet values (`wskit fleet values set`) or
   host config. Keep all VPN credentials, keys, and sign-in tokens out of Git;
   hand them over at sign-in time.
3. Preview the `vpn` unit on the canary host before applying:

   ```sh
   wskit vpn plan --config machines/acme-ws-001.toml
   ```

4. Confirm the plan passes the remote-access disarm barrier and does not
   disturb the proven mesh-VPN listener.
5. Have the operator apply and verify `wskit vpn` on the canary host using the
   staged binary (or re-run `setup --stage remote` after adding VPN values),
   and confirm the corporate/site VPN works locally while keeping a fresh
   mesh-VPN SSH check as the remote-access check:

   ```text
   HAND-OVER
     Machine:  the canary workstation (acme-ws-001)
     Account:  the admin account (root via sudo)
     Step:     Preview, then apply and verify the vpn unit with fleet values
     Command:  wskit vpn plan --config /path/to/machines/acme-ws-001.toml
               sudo /opt/agent-workstation-kit/current/bin/wskit vpn apply --config /path/to/machines/acme-ws-001.toml --apply --approve-plan SHORT-DIGEST
               sudo /opt/agent-workstation-kit/current/bin/wskit vpn verify --config /path/to/machines/acme-ws-001.toml
     Verify:   Confirm `wskit vpn verify` passes and VPN routing works locally, then run `sudo /opt/agent-workstation-kit/current/bin/wskit disarm --run RUN-ID --apply` if armed; open a fresh mesh-VPN SSH session as the remote-access check and run `wskit doctor`
   ```

6. Record the canary VPN verification in `records/acme-ws-001.toml` via
   `wskit fleet host record`.
7. **How revert behaves:** Running `wskit vpn revert` removes or restores only
   the configuration and service state managed by `wskit vpn`. It does not
   re-enable or recreate the retired bespoke fleet VPN script; if you must fall
   back to the legacy VPN, restore it manually from your private change record
   after reverting `wskit vpn`.

## Step 5: Roll out to cohorts and retire legacy fleet scripts

1. Complete the remaining convergence stages (`agent`, `resources`, `audit`,
   `audit-agent`) and verify reboot recovery, remote access, and `wskit doctor`
   on the canary hosts before advancing the remaining fleet cohorts (see
   [fleet rollout and change management](12-fleet-rollout-and-change-management.md)).
2. Once every active host in the fleet has a recorded `wskit` convergence run,
   a verified `wskit vpn` record (where VPN is used), and a green `wskit doctor`
   report:
   - Remove bespoke fleet VPN scripts and wrappers that invoked
     `scripts/fleetctl.py` or `scripts/setup-workstation.sh`.
   - Retire any decommissioned hosts with `wskit fleet host retire HOST`.
   - Re-run `wskit fleet check` and `wskit fleet privacy-lint` on the pull
     request that deletes the legacy scripts, and record the migration outcome
     in the fleet's change log.
