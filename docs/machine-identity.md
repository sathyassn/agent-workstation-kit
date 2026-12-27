# Machine identity: the names of a machine

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The part `machine-identity` (`EPC-014`) gives a machine its names. An administrator
runs it. It needs the [baseline](units/baseline.md).

## What it changes

| Name | On Ubuntu | On a Mac |
|---|---|---|
| Host name | `hostnamectl`, static name | `scutil`, `HostName` |
| Name for people | `hostnamectl`, pretty name | `scutil`, `ComputerName` |
| Name in the local network | Not set by this part | `scutil`, `LocalHostName` |

On Ubuntu it also adds one block to `/etc/hosts`, so that the machine finds its own
name without a network:

```text
# BEGIN wskit-machine-identity
127.0.1.1 lab-ws-01
# END wskit-machine-identity
```

Every other line of the file stays as it is.

## Options

They stand in the table `[machine]` of the file for `--config`:

```toml
[machine]
hostname = "lab-ws-01"
pretty_name = "Lab Workstation"
bonjour_name = "lab-ws-01"
```

| Option | Meaning | Without it |
|---|---|---|
| `hostname` | Host name: letters, digits, hyphens and dots. Ubuntu takes at most 64 characters. | The command ends with status 2 |
| `pretty_name` | Name for people. It can have spaces. | The host name |
| `bonjour_name` | Name in the local network, only on a Mac. No dots. | The first part of the host name |

The part remembers the options of the last apply. The next commands need no file.

## Apply

The first command shows the change and an approval value. The second one makes the
change. Replace `VALUE` with the approval value:

```bash
sudo /opt/agent-workstation-kit/bin/wskit machine-identity apply --config FILE
sudo /opt/agent-workstation-kit/bin/wskit machine-identity apply --apply --approve-plan VALUE
```

`wskit machine-identity verify` compares every name and the block with what the part
set. `wskit machine-identity status` says whether the part is applied. Both need an
administrator too.

A second apply changes nothing. The preview stops with a reason in these cases:

- `/etc/hosts` gives the host name to the address of another machine.
- The present name has characters that an undo could not write back, such as an
  underscore.
- The block in `/etc/hosts` was changed by hand.

## What a person should know

- Programs that run already show the old name until they start again, such as an open
  terminal.
- Other machines must use the new name. An entry for the old name in `known_hosts`,
  in the configuration of SSH or in a VPN does not change.
- A Mac changes its own name in the local network when another device has the same
  one, for example to `lab-ws-01-2`. `verify` then shows the difference.
- On some Ubuntu machines cloud-init writes `/etc/hosts` again at each start, and the
  block is then gone. The preview says so. To keep the block, set `manage_etc_hosts`
  to `false` in the settings of cloud-init.

## Undo

```bash
sudo /opt/agent-workstation-kit/bin/wskit machine-identity revert
sudo /opt/agent-workstation-kit/bin/wskit machine-identity revert --apply --approve-plan VALUE
```

The undo brings back the names and the `/etc/hosts` from before the first apply. A
name that had no value has none again. If somebody added other lines to `/etc/hosts`
since then, only the block goes and those lines stay. If somebody changed a name
since then, the undo changes nothing and names it.

Only the empty folder of the record stays:
`/var/lib/agent-workstation-kit/parts/machine-identity` on Ubuntu and
`/private/var/db/agent-workstation-kit/parts/machine-identity` on a Mac.

After an interruption, run the same command again. It says what to do and puts back
what the interrupted run changed.

## Sources

- [hostnamectl](https://www.freedesktop.org/software/systemd/man/latest/hostnamectl.html)
- [cloud-init, update of /etc/hosts](https://cloudinit.readthedocs.io/en/latest/reference/modules.html#update-etc-hosts)
- `man scutil` on a Mac
