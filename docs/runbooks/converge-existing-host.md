# Converge an existing host onto wskit

[Documentation home](../README.md) · [Fleet migration guide](../fleet-migration.md) · [Resumable setup](resumable-setup.md)

> **Applies from `wskit` 1.0.0:** This runbook covers hosts managed by the Go
> `wskit` 1.0.0 release. Until `wskit` 1.0.0 is installed on the host, keep
> using [automated and resumable setup](resumable-setup.md) with the frozen
> scripts. Preview every command before passing `--apply`. In `1.0.0-alpha.1`,
> `wskit resume` and `wskit revert --to` change nothing and exit with status 2.
> Newer versions have `wskit revert --to baseline` ("How to undo"). They do not
> put files back after an interrupted run of an account: `wskit resume` names the
> saved copies with their folder, and you put them back by hand (step 3.4).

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
  (`sudo /opt/agent-workstation-kit/bin/wskit ...`), disk-encryption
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
   stages: `/opt/agent-workstation-kit/bin/wskit`
   ([how to put it there](bootstrap-wskit.md#install-it-for-administrator-steps)).
   Never run `sudo` against a binary inside a user checkout.

   `migrate` and `wskit status` are not available yet: they change nothing and
   exit with status 2.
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
  Command:  sudo /opt/agent-workstation-kit/bin/wskit setup --stage baseline --config /path/to/machines/acme-ws-001.toml
            sudo /opt/agent-workstation-kit/bin/wskit setup --stage baseline --config /path/to/machines/acme-ws-001.toml --apply --approve-plan SHORT-DIGEST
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
     `sudo /opt/agent-workstation-kit/bin/wskit setup --stage STAGE --config /path/to/machines/acme-ws-001.toml --apply --approve-plan SHORT-DIGEST`.
   - Non-root stages (`packages-user` on macOS, `agent`, `audit-agent`) run
     under the owning non-root account without `sudo`.
3. **Remote-access stage (`remote`) mesh-VPN proof, disarm, and re-run:**
   Applying firewall or SSH changes arms the dead-man timer. Open a fresh SSH
   session over the mesh VPN (from another terminal/session) to prove remote
   access still works, then disarm the run as root from that new session before
   the timer expires:

   ```sh
   sudo /opt/agent-workstation-kit/bin/wskit disarm --run RUN-ID --apply
   ```

   After disarm succeeds, preview and re-run the `remote` stage
   (`sudo /opt/agent-workstation-kit/bin/wskit setup --stage remote --config /path/to/machines/acme-ws-001.toml --apply --approve-plan SHORT-DIGEST`)
   so units gated on the remote-access disarm barrier (`vpn` and
   `remote-desktop`) apply. If `vpn` was applied, confirm VPN routing works
   locally (with `wskit vpn verify`) and disarm the VPN run if armed:

   ```sh
   sudo /opt/agent-workstation-kit/bin/wskit disarm --run RUN-ID --apply
   ```
4. **If a run of an account is interrupted:** Do not delete lock files or the
   journal. `wskit` does not put files back after such a run; it
   names the saved copies with their folder, and you put them back by hand. Until
   then, a new apply or undo of this part stops with exit status 4, and so does
   every other part that writes files: it could change a file that the saved
   copies bring back. No file is half written: each one is the old or the new
   version.

   Close programs that write the files in question. Then run this under the
   account that ran the interrupted command, without `sudo`:

   ```sh
   wskit resume --restore-only
   ```

   It changes nothing and exits with status 2. The message names the run, the
   folder of its saved copies, and each file and setting that is not as it was
   before the run, with one command for each. For example, with `HOME-FOLDER` for
   the home folder of the account:

   ```text
   test -f 'SAVED-COPY' && rm -f 'HOME-FOLDER/.zshrc' && install -o 1000 -g 1000 -m 0600 'SAVED-COPY' 'HOME-FOLDER/.zshrc'
   rm 'HOME-FOLDER/.local/bin/agent-work-shell'
   gsettings set org.gnome.desktop.notifications show-in-lock-screen true
   ```

   Then do these steps:

   1. Copy the state folder that the message names to a safe place. A later run of
      `wskit` deletes the saved copies of the interrupted run.
   2. Look at each file that the message names. `wskit` cannot tell whether the
      kit or you changed it. Compare it with its saved copy, and keep what you
      still need from it in another place. Then run its command.
   3. Open the file `record.json` that the message names, and change the value of
      `status` to `idle`, as the message says. Change nothing else, and do not
      move or delete the file: without it, an undo no longer works.
   4. Start the interrupted command again. Add what you kept in step 2 to your
      file afterwards.

   Do step 2 before step 3. If you only change the status, the next apply takes
   the changed files for your originals, and an undo returns to those.

   The command for a file puts back the content, permissions, owner and group
   from before the run. It replaces what is there now. If a link is there, it
   removes the link and leaves the file behind it. If a folder is there, it stops;
   move the folder away first. It does not bring back extended attributes or
   access control lists.

   | Exit | Meaning | What to do |
   |---|---|---|
   | 2 | A run was interrupted, or the message says that none was. Nothing was changed. | Follow the steps above, or continue. |
   | 4 | The run is still working, or its journal is damaged. Nothing was changed. | Wait, or follow the message. |

   `resume` as root also exits with status 2 and changes nothing. An interrupted
   root run stays recorded and blocks new root changes.
   `sudo /opt/agent-workstation-kit/bin/wskit baseline revert` changes nothing and
   names the command that goes on. See
   [after an interruption](../units/power.md#after-an-interruption).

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

Close programs that write the files in question. Then run this under each
account whose changes you want to undo, without `sudo`. `VALUE` is what the
preview shows:

```sh
wskit revert --to baseline
wskit revert --to baseline --apply --approve-plan VALUE
```

It puts back every file and setting that `wskit` changed under this account.

- **Only without later edits:** Content, permissions, owner, ACL and extended
  attributes must all be as `wskit` left them. If anything differs, it changes
  nothing, names what differs and exits with status 6. To remove only the
  kit's own lines and files from an edited startup file, use
  `wskit agent-placement revert`.
- **Exception, the block of `shell`:** If you edited `~/.zshrc` around the block
  of `shell`, the undo takes only that block out and keeps every other line. If
  the block itself changed, it changes nothing and names the lines.
- **If a file changes while it runs:** It stops at that file and leaves it. The
  output lists what is back and what is not. Run it again for the rest.
- **If it cannot record its end,** for example on a full disk, it exits with
  status 4 and the run stays open. Free space, follow step 3.4 above, then start
  the undo again.
- **If you edited a file while an apply ran a command,** for example while
  `runtimes` installed Node.js: `wskit` cannot tell your edit from a change by
  that command, so an undo, or the restore after a failed apply, replaces or
  removes the file. `wskit` first saves what the file held when the command
  ended. The message, the preview of the undo and the `status` of the part name
  the copy after `your edit is in`. Take what you need from it, and then delete
  the copy; `status` stops naming it. If the copy cannot be saved, `wskit`
  leaves the file as it is and names it. What the command itself overwrote is
  not saved, so do not edit these files while an apply runs.
- **What was there before the undo:** The result names the folder in which the
  undo saved each file as it was directly before.
- **One moment remains:** A file that a program saves between the last
  comparison and its replacement can be lost.
- **Known limit, an equal file:** `wskit` knows its own files by their content,
  permissions, owner, group and attributes. If you delete a file of the kit and
  make one that is equal in all of these, an undo or the restore after a failed
  apply takes it for the kit's own and replaces or removes it. The file holds
  nothing but the kit's text, so none of your own text is lost.
- **One journal for each part:** If more than one part has changes, the command
  names a command for each and changes nothing. Run them one after the other.
- **Two parts in one file:** `shell` and `agent-placement` both write into
  `~/.zshrc`. The one that wrote last has to be undone first. The command lists
  them in this order. If you start with the other one, it changes nothing, names
  the part to undo first and exits with status 6. Do not use the command that
  puts the saved copy back in this case: it takes the lines of both parts out.
- **Two parts and your own lines in one file:** The whole file cannot go back
  then. Take the lines of each part out with `wskit shell revert` and
  `wskit agent-placement revert`, in any order. Your lines stay.

Settings that `wskit agent-settings` of `1.0.0-alpha.1` changed cannot be undone
this way, because that version does not record them. The command exits with
status 2 and changes nothing. Use `wskit agent-settings revert`.

An account that `wskit agent-settings` set up before it asked who uses the login
does not change by itself. `wskit agent-settings status` says that the question is
open. [Agent settings](../agent-settings.md#a-machine-that-was-set-up-before)
explains what each answer does there.

Not available yet: other restore points than `baseline`, `--drift keep` and
`--drift overwrite`, and `revert --to` as root. They exit with status 2 and
change nothing. Each administrator part has its own undo, with the staged binary.
Undo `power` first, then `baseline`; `indexing` works the same way:

```sh
sudo /opt/agent-workstation-kit/bin/wskit power revert
sudo /opt/agent-workstation-kit/bin/wskit power revert --apply --approve-plan VALUE
```

When the revert covers a whole host, these rules apply too:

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
