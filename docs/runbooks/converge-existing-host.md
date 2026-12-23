# Converge an existing host onto wskit

[Documentation home](../README.md) · [Fleet migration guide](../fleet-migration.md) · [Resumable setup](resumable-setup.md)

> **Applies from `wskit` 1.0.0:** This runbook covers hosts managed by the Go
> `wskit` 1.0.0 release. Until `wskit` 1.0.0 is installed on the host, keep
> using [automated and resumable setup](resumable-setup.md) with the frozen
> scripts. Preview every command before passing `--apply`. In the preview
> `1.0.0-alpha.1`, `wskit resume` and `wskit revert --to` are not built yet:
> they change nothing and exit with status 2.

Use this runbook to bring an already configured Linux or macOS workstation under
`wskit` management (`EPC-032`). On the first convergence run, `wskit` captures
an **as-found baseline** so earlier hand changes are recorded and preserved
rather than reverted.

## What convergence does and does not do

- **Records the as-found baseline:** Before changing any managed file or system
  state, the `baseline` unit captures the host's current state and its match
  digest. This as-found baseline represents the host as it stood at first
  convergence (not a clean pre-kit OS install).
- **Records earlier hand changes instead of reverting them:** Earlier hand
  changes on the host (both outside kit-managed paths and recorded local
  overrides) are preserved and documented in the machine record
  (`records/HOST.toml`, via `wskit propose-change` with kind `machine` or
  `wskit fleet host record`) rather than overwritten.
- **Previews before changing anything:** Every `wskit` command previews by
  default. Nothing is modified until an operator approves the preview and runs
  with `--apply`.
- **Stops at human gates:** Root steps
  (`sudo /opt/agent-workstation-kit/current/bin/wskit ...`), disk-encryption
  checks, vendor sign-ins, firewall or SSH changes, remote-access disarm, and
  recovery ceremonies always stop for a person.

## Before you start

1. Confirm you have an approved schema v4 machine profile, or migrate an
   existing schema v3 profile first (preview, then apply):

   ```sh
   wskit migrate /path/to/machines/acme-ws-001.toml
   wskit migrate /path/to/machines/acme-ws-001.toml --apply
   wskit config validate --config /path/to/machines/acme-ws-001.toml
   ```

2. Confirm `wskit` 1.0.0 is staged at the trusted root path for privileged
   stages: `/opt/agent-workstation-kit/current/bin/wskit`. Never run `sudo`
   against a binary inside a user checkout.
3. Confirm you have a tested recovery path (console access on Linux, or local
   admin and FileVault recovery key on macOS) before touching remote-access
   units.

## Step 1: Preview the convergence plan

Run a read-only plan on the host as the setup user:

```sh
wskit plan --config /path/to/machines/acme-ws-001.toml
```

Check the plan output carefully:

- Confirm every unit that will capture or touch an existing file shows its
  current state and intended change.
- Identify any earlier hand changes you intend to keep and record them in
  `records/HOST.toml` (`wskit propose-change` with kind `machine`, or
  `wskit fleet host record`) so future checks distinguish approved hand changes
  from unplanned drift.
- Stop if the plan reports a conflict, an unexpected replacement, or an
  unexplained drift finding.

## Step 2: Capture the as-found baseline (human root step)

The operator runs the `baseline` stage from the staged binary to record the
as-found baseline without altering other units:

```text
HAND-OVER
  Machine:  the target workstation
  Account:  the admin account (root via sudo)
  Step:     Preview, then apply the baseline stage to record the as-found state
  Command:  sudo /opt/agent-workstation-kit/current/bin/wskit setup --stage baseline --config /path/to/machines/acme-ws-001.toml
            sudo /opt/agent-workstation-kit/current/bin/wskit setup --stage baseline --config /path/to/machines/acme-ws-001.toml --apply --approve-plan SHORT-DIGEST
  Verify:   wskit restore-points
```

Confirm `baseline` appears in `wskit restore-points` with its recorded match
digest before moving to any further stage.

## Step 3: Converge one stage at a time

Work through the remaining stages in order:

- **Linux:** `packages`, `identity`, `services`, `remote`, `agent`,
  `resources`, `audit`, `audit-agent`
- **macOS:** `packages-user` (as the Homebrew package owner, never root),
  `packages`, `identity`, `remote`, `agent`, `resources`, `audit`,
  `audit-agent`

For each stage:

1. **Preview the stage:**

   ```sh
   wskit plan --config /path/to/machines/acme-ws-001.toml --stage STAGE
   ```

2. **Apply only after approving the exact preview:**
   - Root stages run via the staged binary with the previewed plan's short
     digest:
     `sudo /opt/agent-workstation-kit/current/bin/wskit setup --stage STAGE --config /path/to/machines/acme-ws-001.toml --apply --approve-plan SHORT-DIGEST`.
   - Non-root stages (`packages-user` on macOS, `agent`, `audit-agent`) run
     under the owning non-root account without `sudo`.
3. **Remote-access stage (`remote`) mesh-VPN proof, disarm, and re-run:**
   Applying firewall or SSH changes arms the dead-man timer. Open a fresh SSH
   session over the mesh VPN (from another terminal/session) to prove remote
   access still works, then disarm the run as root from that new session before
   the timer expires:

   ```sh
   sudo /opt/agent-workstation-kit/current/bin/wskit disarm --run RUN-ID --apply
   ```

   After disarm succeeds, preview and re-run the `remote` stage
   (`sudo /opt/agent-workstation-kit/current/bin/wskit setup --stage remote --config /path/to/machines/acme-ws-001.toml --apply --approve-plan SHORT-DIGEST`)
   so units gated on the remote-access disarm barrier (`vpn` and
   `remote-desktop`) apply. If `vpn` was applied, confirm VPN routing works
   locally (with `wskit vpn verify`) and disarm the VPN run if armed:

   ```sh
   sudo /opt/agent-workstation-kit/current/bin/wskit disarm --run RUN-ID --apply
   ```
4. **If a run is interrupted:** Do not force-reapply or manually delete lock
   files. Inspect state, preview resume, and apply cleanly (for root stages,
   run `resume` with `sudo /opt/agent-workstation-kit/current/bin/wskit`; for
   non-root stages, run `wskit` under the owning account):

   ```sh
   wskit status
   sudo /opt/agent-workstation-kit/current/bin/wskit resume --config /path/to/machines/acme-ws-001.toml
   sudo /opt/agent-workstation-kit/current/bin/wskit resume --config /path/to/machines/acme-ws-001.toml --apply
   ```

   Use `--restore-only` to roll back an interrupted stage without reapplying
   it.

## Step 4: Verify convergence and record evidence

1. Check unit status and host health:

   ```sh
   wskit status
   wskit doctor
   ```

2. Confirm `wskit doctor` reports no failures and no unexpected drift against
   the approved profile.
3. Record the convergence run ID, baseline match digest, earlier hand changes,
   and doctor outcome in the private fleet host record (`records/HOST.toml`,
   via `wskit fleet host record` or `wskit propose-change` with kind `machine`).

## How to undo

To roll back `wskit`-applied changes to a recorded restore point or to the
as-found baseline:

```sh
wskit restore-points
wskit revert --to baseline --config /path/to/machines/acme-ws-001.toml
```

Review the revert preview first. To apply the revert for root-owned units, run
the staged binary with `sudo`:

```sh
sudo /opt/agent-workstation-kit/current/bin/wskit revert --to baseline --config /path/to/machines/acme-ws-001.toml --apply
```

For user- or agent-owned units, run `wskit revert --to baseline --apply` under
the owning account without `sudo`. Remember:

- **As-found baseline is not a pre-kit OS install:** Reverting to `baseline`
  returns kit-managed targets to the state captured on the first convergence
  run, preserving earlier hand changes.
- **Match digest and unlisted diffs:** The revert report checks the baseline
  match digest and lists any unlisted diffs discovered on disk so an operator
  can inspect them before accepting the result.
- **Protected remote-access closure:** Revert preserves the proven remote-access
  closure (such as an active mesh-VPN SSH listener and sign-in account) rather
  than severing access to the host.
- After revert completes, rerun `wskit status` and `wskit doctor` to confirm
  the host state.
