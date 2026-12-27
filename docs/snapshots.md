# Snapshots unit: keep the files of a disk as they are now

[Documentation home](README.md) · [Parts of the kit](parts.md) · [Linux setup](02-linux-setup.md)

The `snapshots` unit (root scope, depends on `baseline`) takes a read-only snapshot of
a file system on Ubuntu. You can look up a file in it and copy it back.

It works with btrfs and ZFS. Ubuntu usually installs itself on ext4, which has no
snapshots. The part then changes nothing, says so, and ends with status 0. It does not
use LVM.

A snapshot is no backup: it is on the same disk and goes with it.

## What it does

| File system | Snapshot | What is in it |
|---|---|---|
| btrfs | `/.snapshots/wskit/baseline` | The subvolume of `/`. Other subvolumes are not in it, such as a separate `/home`. |
| ZFS | `POOL/DATASET@wskit-baseline` | The dataset of `/` and every dataset below it, all from the same moment. |

- Only an administrator can enter `/.snapshots/wskit`. A snapshot keeps programs with
  errors that an update has repaired since, and nobody else needs to start them.
- The kit never goes back to a snapshot and never deletes one. No undo of the kit needs
  a snapshot.
- If the snapshot fails, the apply fails too, and the part is not applied. You then do
  not trust a snapshot that does not exist.

## Options

They stand under `[snapshots]` in the file for `--config`. The part remembers them.

| Option | Meaning |
|---|---|
| `target` | The folder where the file system is mounted, `/` without the option |
| `label` | The name of the snapshot, `baseline` without the option |

A snapshot with the same name is never taken twice. For a new one, choose another label:

```toml
[snapshots]
label = "before-upgrade"
```

## Apply

```bash
sudo /opt/agent-workstation-kit/bin/wskit snapshots apply --config FILE
sudo /opt/agent-workstation-kit/bin/wskit snapshots apply --apply --approve-plan VALUE
```

The first command shows the name of the snapshot, each command that runs, and the
approval value.

The preview names what a person settles first, and then nothing can be approved:

- `target` is not where a file system is mounted. The preview names the right folder.
- The program for btrfs or ZFS is missing.
- Something else has the name of the snapshot.
- Others than the administrator can change a folder on the way to `.snapshots/wskit`.

## Copy a file back

```bash
sudo cp -a /.snapshots/wskit/baseline/etc/fstab /etc/fstab
```

With ZFS the files are in `/.zfs/snapshot/wskit-baseline/`. A dataset with its own
folder, such as `/var/lib`, has them in `/var/lib/.zfs/snapshot/wskit-baseline/`.

## Check

`wskit snapshots verify` says whether the snapshot of the last apply is still there. If
somebody deleted it, take a new one with `apply`, or undo the part.

## Undo and space

```bash
sudo /opt/agent-workstation-kit/bin/wskit snapshots revert
sudo /opt/agent-workstation-kit/bin/wskit snapshots revert --apply --approve-plan VALUE
```

The undo removes only the record of the kit. The snapshots stay, and the preview names
each one with the command that deletes it. A snapshot keeps every file that changes or
goes, so it needs more space with time.

If the computer stops during the apply, a snapshot can exist that the undo does not
name. These commands show all of them:

```bash
sudo ls /.snapshots/wskit
zfs list -t snapshot
```
