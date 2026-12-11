# Fleet migration guide: moving from frozen scripts to wskit

[Documentation home](README.md) · [Fleet rollout and change management](12-fleet-rollout-and-change-management.md) · [Converge an existing host](runbooks/converge-existing-host.md)

This guide explains how an organisation migrates its private fleet repository
and hosts from the frozen Python and shell tooling (`scripts/fleetctl.py`,
`scripts/validate-fleet.py`, `scripts/setup-workstation.sh`, and custom fleet
VPN scripts) to `wskit fleet` and `wskit vpn` (`EPC-032`, ADR 0005 section 2b).

> **Prerequisite:** Live execution of `wskit fleet`, `wskit vpn`, and
> declarative organisation units depends on `EPC-018`, `EPC-007`, `EPC-029`,
> and `EPC-030` landing in the installed `wskit` release. Preview every step
> before passing `--apply`, and canary one host before rolling out to a cohort.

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

## Step 1: Pin the wskit release in the private fleet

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

1. Move shared fleet-wide defaults (organisation domain, timezone, preset tier,
   shared VPN profile settings) into fleet values rather than repeating them in
   every host file:

   ```sh
   wskit fleet values explain
   ```

2. Migrate each host profile from schema v3 to schema v4 (preview first):

   ```sh
   wskit migrate-profile --config machines/acme-ws-001.toml
   wskit fleet check --host acme-ws-001
   ```

3. Confirm `wskit config explain --config machines/acme-ws-001.toml` shows every
   effective setting with its source layer (preset, fleet, host, or CLI) and no
   unexpected defaults.

## Step 3: Replace custom fleet VPN scripts with wskit vpn

Previously, private fleets kept ad-hoc shell scripts to configure corporate or
site VPNs alongside the kit. Replace those scripts with the `vpn` unit driven
by fleet values (`EPC-032` AC-2):

1. Record the non-secret VPN settings (endpoint type, interface policy, split
   or full tunnel options) in the fleet values or host config. Keep all VPN
   credentials, keys, and sign-in tokens out of Git; hand them over at sign-in
   time.
2. Preview the `vpn` unit on one canary host before applying:

   ```sh
   wskit vpn plan --config machines/acme-ws-001.toml
   ```

3. Confirm the plan respects the `s5-disarm` remote-access barrier and does not
   disturb the proven mesh-VPN listener.
4. Have the operator apply and verify `wskit vpn` on the canary host using the
   staged binary:

   ```text
   HAND-OVER
     Machine:  the canary workstation (acme-ws-001)
     Account:  the admin account (root via sudo)
     Step:     Preview, then apply and verify the vpn unit with fleet values
     Command:  sudo /opt/agent-workstation-kit/current/bin/wskit vpn plan --config /path/to/machines/acme-ws-001.toml
               sudo /opt/agent-workstation-kit/current/bin/wskit vpn apply --config /path/to/machines/acme-ws-001.toml --apply
               sudo /opt/agent-workstation-kit/current/bin/wskit vpn verify --config /path/to/machines/acme-ws-001.toml
     Verify:   wskit doctor
   ```

5. Record the canary VPN verification in `records/acme-ws-001.toml` via
   `wskit fleet host record`.

## Step 4: Converge canary hosts, then cohorts

1. Follow [converge an existing host](runbooks/converge-existing-host.md) on one
   Linux canary and one macOS canary so each captures an as-found baseline and
   passes `wskit doctor`.
2. Verify reboot recovery, remote access, and `wskit status` on the canary
   hosts before advancing the remaining fleet cohorts (see
   [fleet rollout and change management](12-fleet-rollout-and-change-management.md)).

## Step 5: Retire legacy fleet scripts

Once every active host in the fleet has a recorded `wskit` convergence run and
green `wskit doctor` report:

1. Remove bespoke fleet VPN scripts and wrappers that invoked
   `scripts/fleetctl.py` or `scripts/setup-workstation.sh`.
2. Retire any decommissioned hosts with `wskit fleet host retire HOST`.
3. Re-run `wskit fleet check` and `wskit fleet privacy-lint` on the pull request
   that deletes the legacy scripts, and record the migration outcome in the
   fleet's change log.
