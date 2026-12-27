# Baseline: a record of the machine before the first change

[Documentation home](../README.md) · [Capabilities](../capabilities.md) · [Converge an existing host](../runbooks/converge-existing-host.md)

`wskit baseline` records how a machine is before the kit changes it as
administrator. Every other administrator part needs this record. The record is
for comparison: it does not hold the content of your files and cannot put a
machine back by itself.

It runs on macOS and Ubuntu, in the releases that `wskit plan` accepts.

## Commands

An administrator first puts the program at the path below; see
[Install it for administrator steps](../runbooks/bootstrap-wskit.md#install-it-for-administrator-steps).
Run it from there. Replace `VALUE` with the approval value that the preview shows.

| Step | Command | Changes the machine |
|---|---|---|
| Preview | `sudo /opt/agent-workstation-kit/bin/wskit baseline apply` | No; it saves the plan and shows the approval value |
| Apply | `sudo /opt/agent-workstation-kit/bin/wskit baseline apply --apply --approve-plan VALUE` | Writes the two files below |
| Preview the undo | `sudo /opt/agent-workstation-kit/bin/wskit baseline revert` | No; it saves the plan of the undo and shows its approval value |
| Undo | `sudo /opt/agent-workstation-kit/bin/wskit baseline revert --apply --approve-plan VALUE` | Removes the two files |

The first command also creates the folders of the kit if they are missing. The
undo leaves them in place, because the journal is in one of them.

Three more commands change nothing:

| Command | What it shows | Administrator |
|---|---|---|
| `wskit baseline plan` | The preview, without saving the plan and without an approval value | Yes |
| `wskit baseline verify` | Whether both files are there and exactly as `wskit` wrote them | Yes |
| `wskit baseline status` | Whether this machine has a baseline, its date and its label | Yes, as soon as the folders of the kit exist |

Only an administrator can read the record. Without `sudo`, `wskit baseline status`
names the date in the public receipt if there is one, says that it cannot tell
whether the baseline is whole, and exits with status 3.

`wskit setup --unit baseline` does the same as `wskit baseline apply`. Every
command accepts `--json`. Apply checks both files itself before it reports
success.

## What an approval value allows

A value fits one saved preview. `wskit` refuses it and changes nothing when:

| Reason | Exit status |
|---|---|
| The value is missing or wrong | 3 |
| There is a newer preview | 3 |
| The baseline was applied or undone after the preview | 3 |
| The machine changed after the preview, for example by an update | 2 |

Make a new preview then. A value does not expire by time. After an apply that
failed and was put back, the same value works again.

## The files

| File | macOS | Ubuntu | Who can read it |
|---|---|---|---|
| Record | `/Library/Application Support/agent-workstation-kit/backups/baseline.json` | `/var/backups/agent-workstation-kit/baseline.json` | Administrator |
| Public receipt | `/Library/Application Support/agent-workstation-kit/public/baseline-receipt.json` | `/var/lib/agent-workstation-kit/public/baseline-receipt.json` | Everybody |

The public receipt holds the date, the label and a checksum of the recorded state.
It has no account name and no file name.

## What the record holds

| Area | macOS | Ubuntu |
|---|---|---|
| Names of the machine | Computer name, host name and local name | Static and pretty host name |
| Accounts and groups | From the local directory | From `/etc/passwd` and `/etc/group` |
| Services | Jobs in `/Library/LaunchDaemons` and `/Library/LaunchAgents`, and system jobs that were turned on or off | Installed services, sockets and timers, and whether each is enabled or masked |
| Packages | Installer packages, Homebrew formulae and casks | Packages of `apt`, each marked as manual or automatic |
| Firewall | Application firewall, stealth mode and block-all mode | `ufw`, if it is installed |
| Remote login | On or off | On or off |
| Files | Checksum, mode and owner of the main files in `/private/etc`, and of the `authorized_keys` file of each person | The same for `/etc` |

It leaves out what changes by itself: running services, installation times and
modification times.

The record gets the label `pre-kit`, or `as-found` when `wskit` finds files of an
earlier setup by this kit. The preview names these files.

## Rules

- `wskit` never overwrites a record.
- The undo removes the two files only if both are exactly as `wskit` wrote them.
- The undo is refused while another administrator part is applied. Undo that part
  first. `wskit` does not see parts that a package owner applied under their own
  account, such as `packages-user` on macOS.
- If somebody deletes or edits one of the two files after a finished apply, preview,
  apply and undo stop and name the file. Put the file back from a backup. Do not
  delete the other one: without both files `wskit` can neither record nor undo a
  baseline.
- If an apply or an undo is interrupted, no other change starts until it is
  closed. [Power](power.md#after-an-interruption) shows how, and `baseline` works
  the same way.
- While such a run is open, `baseline status` and `baseline verify` as administrator
  name it and the command that goes on. The files alone can look as if nothing had
  been started.
- `baseline` and `power` write each file first under a temporary name with
  `.wskit-tmp-` in it. After a kill or a power cut such a file can stay below
  `/var/lib/agent-workstation-kit`. The next change deletes the ones in its
  journal. The others stay, and `wskit` does not use them again.
- An apply that ends at one of two short moments can leave one of the two files
  without the other. `wskit` cannot prove then that it made the file, so it stays.
  `plan`, `apply`, `verify`, `status` and `revert` name it and the `sudo rm` command
  that deletes it. After that, `baseline apply` works again.

## Other administrator parts

`wskit` offers a part for apply only if it can also undo it.
[Parts that `wskit` can apply](../parts.md) lists them for Ubuntu and for a Mac. Apply
the baseline first and undo it last. A part that can lock you out, such as the firewall,
runs under the [safety timer](../safety-timer.md), which gives you access again.

## Not proven yet

The automated tests use a made-up machine and stand-ins for the system tools. A
run as administrator on a real Mac and on a real Ubuntu machine is still needed
before a final release.
