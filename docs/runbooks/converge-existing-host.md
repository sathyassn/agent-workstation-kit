# Converge an existing host onto wskit

[Documentation home](../README.md) · [Fleet migration guide](../fleet-migration.md) · [Resumable setup](resumable-setup.md)

Use this runbook to bring an already configured Linux or macOS workstation under
`wskit` management (`EPC-032`). On the first convergence run, `wskit` captures
an **as-found baseline** so earlier hand changes are recorded and preserved
rather than reverted.

> **Prerequisite:** Full live convergence and `wskit` fleet adoption require
> `EPC-018` (fleet commands), `EPC-029` (organisation units, where used), and
> `EPC-030` (1.0.0 acceptance) to be installed on the host. Preview every step
> before passing `--apply`.

## What convergence does and does not do

- **Records the as-found baseline:** Before changing any managed file or system
  state, the `baseline` unit records the host's current state and its match
  digest. Earlier hand edits that sit outside kit-managed blocks or units are
  recorded as-found, not deleted.
- **Previews before changing anything:** Every `wskit` command previews by
  default. Nothing is modified until an operator approves the preview and runs
  with `--apply`.
- **Preserves user ownership boundaries:** Files or settings that an operator
  keeps outside kit ownership stay unmanaged; `revert --to baseline` restores
  only kit-owned changes back to the as-found baseline, never earlier operator
  work.
- **Stops at human gates:** Root steps (`sudo /opt/agent-workstation-kit/current/bin/wskit ...`),
  disk-encryption checks, vendor sign-ins, firewall or SSH changes, and recovery
  ceremonies always stop for a person.

## Before you start

1. Confirm you have an approved machine profile (schema v4) or migrate an
   existing schema v3 profile first:

   ```sh
   wskit migrate-profile --config /path/to/machines/acme-ws-001.toml
   wskit validate --config /path/to/machines/acme-ws-001.toml
   ```

2. Confirm `wskit` is staged at the trusted root path for privileged stages:
   `/opt/agent-workstation-kit/current/bin/wskit`. Never run `sudo` against a
   binary inside a user checkout.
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
- Confirm any hand-edited configuration you intend to keep is either outside
  kit-owned paths or listed for adoption rather than replacement.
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
            sudo /opt/agent-workstation-kit/current/bin/wskit setup --stage baseline --config /path/to/machines/acme-ws-001.toml --apply
  Verify:   wskit restore-points
```

Confirm `baseline` appears in `wskit restore-points` with its recorded match
digest before moving to any further stage.

## Step 3: Converge one stage at a time

Work through the remaining stages in order (`packages`, `identity`, `services`,
`remote`, `agent`, `resources`, `audit`), previewing each stage before applying:

1. **Preview the stage:**

   ```sh
   wskit plan --config /path/to/machines/acme-ws-001.toml --stage STAGE
   ```

2. **Apply only after approving the exact preview:**
   - Root stages run via the staged binary (`sudo /opt/agent-workstation-kit/current/bin/wskit setup --stage STAGE --config ... --apply`).
   - User or agent stages (`agent`, `audit-agent`, and `packages-user` on macOS)
     run under the owning non-root account without `sudo`.
3. **If a run is interrupted:** Do not force-reapply or manually delete lock
   files. Inspect state and resume cleanly:

   ```sh
   wskit status
   wskit resume --config /path/to/machines/acme-ws-001.toml
   ```

   Use `wskit resume --restore-only` to roll back an interrupted stage without
   reapplying it.

## Step 4: Verify convergence and record evidence

1. Check unit status and host health:

   ```sh
   wskit status
   wskit doctor
   ```

2. Confirm `wskit doctor` reports no failures and no unexpected drift against
   the approved profile.
3. Record the convergence run ID, baseline match digest, and doctor outcome in
   the private fleet host record (`records/HOST.toml`).

## How to undo

To roll back kit-applied changes to a recorded restore point or to the as-found
baseline without losing earlier hand changes:

```sh
wskit restore-points
wskit revert --to baseline --config /path/to/machines/acme-ws-001.toml
```

Review the revert preview first, then add `--apply` (using the staged binary for
root-owned units). After revert completes, rerun `wskit status` and
`wskit doctor` to confirm the host matches the recorded as-found baseline
digest.
