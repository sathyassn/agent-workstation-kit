# Packages: the Ubuntu programs of the kit

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [All parts](parts.md)

The part `packages` installs the Ubuntu programs that the other parts and the
coding agents need, such as `git`, `curl`, `jq`, `tmux` and `zsh`. The list is under
`[linux]` in [`config/packages.toml`](../config/packages.toml), and nowhere else. It
runs as administrator and needs the [baseline](units/baseline.md).

On a Mac it does nothing. There the programs come from Homebrew, and the account
that owns Homebrew installs them with the part `packages-user`.

## Commands

An administrator runs these. The first line shows the change and an approval value.
The second makes it. Replace `VALUE` with that value:

```bash
sudo /opt/agent-workstation-kit/bin/wskit packages apply
sudo /opt/agent-workstation-kit/bin/wskit packages apply --apply --approve-plan VALUE
```

`packages verify` checks that every program is installed. `packages status` says
whether the part is applied. Both name what is not finished, with the command that goes
on: an apply that was interrupted, a program that is gone, and packages that Ubuntu has
not finished installing. Then `verify` ends with exit 1 and `status` with exit 6.

Without the baseline the first command ends with exit 2, shows no approval value, and
names the command for the baseline.

## What it changes

- **Only what is missing is installed.** The preview names the programs that are
  there already. They are not changed and not updated.
- **All in one run of `apt`.** If one program is not offered, `apt` installs none.
  The preview looks up each name first. It names one that Ubuntu does not offer, and
  shows no approval value. On a new machine `apt` has no package lists yet, so the
  preview cannot look, and it says so. The apply loads the lists before it installs. To
  check the names earlier, run `sudo apt-get update` and the preview again. If the apply
  ends with status 100, its message names the same two steps: the preview then names the
  program.
  If `apt` stops in the middle, run the same two commands again. They go on with the
  rest.
- **Nothing is removed.** `apt` refuses an installation that would remove a program.
  A file under `/etc` that somebody edited stays as it is.
- **An interrupted installation from earlier is finished first**, also when no program is
  missing. The preview names the packages. If that fails, run `sudo apt-get --fix-broken install`, and read what
  it wants to remove before you agree.
  There is one exception. Ubuntu starts the services of `openssh-server` and
  `charon-systemd` as soon as their installation is finished. If one of them is half
  installed and the plan of the machine leaves it out, the preview stops and names it.
  Remove it, or choose it in the plan: then its services are blocked first. The part
  `workloads` always stops for such a package.
- **The programs have no fixed version. They follow Ubuntu's own updates.** The part
  installs the version that Ubuntu offers on that day, and later Ubuntu updates it as
  every other package. Ubuntu keeps no older versions in its sources, and a program
  held at one version gets no security updates. The preview says so too. Tools with an exact version come through mise, in the parts
  [`runtimes`](runtimes.md) and `tools`.

## Remote login stays off

With `remote_access = true` in the plan of the machine, the part also installs
`openssh-server` and `fail2ban`. With `remote_access = false`, both are left out. If the
part cannot read which of the two counts, the preview stops. The parts `ssh`, `firewall`
and `remote-desktop` read the answer in the same way.

Ubuntu starts the login service as soon as `openssh-server` is installed, before a
firewall is there. So when the part installs `openssh-server` new, it first blocks
`ssh.service` and `ssh.socket` with a mask, a link to `/dev/null` in
`/etc/systemd/system`, and for strongSwan `strongswan.service`. Before each mask takes its
place, the part writes a file in `/var/lib/agent-workstation-kit/masks` with the inode
number of the link and brings it to the disk; after the mask is in place, the file gets
the change time of the link to the nanosecond, on a second line. The part `ssh` takes
away only a mask that is that very link, when it turns the server on after the firewall.
A record without both lines, such as one that a cut left or that an earlier version wrote,
proves nothing: that mask counts as a person's. A unit that is masked already, also
only until the next start in `/run/systemd/system`, gets no mask of the part. A mask that
was there before, or that differs from the record, stops the part `ssh`: the Kit cannot
tell who placed it. If `openssh-server` was there
before, also when `apt` updates it or finishes an update that was cut off, the part
leaves it and its services alone.

**A program that brings the SSH server or strongSwan with it is refused.** Some programs
need another one, such as the package `ssh`, which needs `openssh-server`. If a program
under `add` would bring `openssh-server` or `charon-systemd` new, the preview stops and
names it. Name `openssh-server` (with `remote_access = true`) or `charon-systemd` yourself
under `add`, or leave the program out. If the preview could not ask, because the machine
has no package lists yet, the apply asks `apt` again after it loads them, and installs
nothing if such a program would come.

After the installation the apply looks once more, also when `apt` failed. If the SSH
server or strongSwan is installed now and was not directly before, the apply ends with an
error. It names the program and says whether its service runs now; the firewall may still
keep it out. A
service of the SSH server or of strongSwan that runs now and did not run directly before
ends it the same way, whatever state its package has. The part
changes nothing there, because it does not know who brought the program: check it and stop
it yourself if nobody needs it.

## Only for a VPN

If the plan of the machine has the part `vpn`, for example with `add = ["vpn"]`, the part
also installs strongSwan. That `add` stands in the first lines of the file, before any
table such as `[packages]`; the `add` under `[packages]` names Ubuntu packages instead.

| Program | What it is for |
|---|---|
| `charon-systemd` | strongSwan with its service |
| `strongswan-swanctl` | The command `swanctl` |
| `libcharon-extauth-plugins` | Sign-in with a name and a password (`eap-mschapv2`, `xauth-generic`) |
| `libcharon-extra-plugins` | The name that you send at the sign-in (`eap-identity`), and other plugins |

The list is under `[linux_vpn]` in [`config/packages.toml`](../config/packages.toml). Every
other machine goes without them. `libcharon-extra-plugins` is in the section `universe` of
Ubuntu, which a usual installation has turned on.

Ubuntu starts this service at the installation too. So the part first blocks
`strongswan.service`, and the part `vpn` turns it on. If `charon-systemd` was there before,
the part leaves it and its service alone.

If you choose `vpn` later, run the two commands above again, the first one with
`--config FILE`.

## NoMachine is not part of it

The part does not install NoMachine and does not touch its service `nxserver.service`.
NoMachine has its own licence, so a person chooses the edition, accepts the licence and
installs it. The part `remote-desktop` then works with that server.

No released version of `wskit` has installed NoMachine: in `1.0.0-alpha.1`,
`wskit packages apply` changes nothing. So there is no earlier installation to undo.

## Options

| Option | Meaning | Without it |
|---|---|---|
| `add` in `[packages]` | More Ubuntu packages, by name and without a version | None |

```toml
remote_access = false

[packages]
add = ["ripgrep"]
```

Give the file with `--config FILE` in the first command. The part remembers the
options, so later commands need no file.

## Undo

```bash
sudo /opt/agent-workstation-kit/bin/wskit packages revert
sudo /opt/agent-workstation-kit/bin/wskit packages revert --apply --approve-plan VALUE
```

The undo removes only the record of the kit. **It removes no program,** because
others may use it by now. The preview of the undo names every program that the kit
installed, and an administrator can remove one with `sudo apt-get remove NAME`.

These stay too:

- The block on `ssh.service` and `ssh.socket`, if the kit set it. Otherwise the undo
  would open remote login. By hand: `sudo systemctl unmask ssh.service ssh.socket`.
- The block on `strongswan.service`, if the kit set it. By hand:
  `sudo systemctl unmask strongswan.service`.
- The package lists that `apt` downloaded.

If an installation was cut off, the programs that it had installed until then stay
as well. The kit then counts them as there already, and the preview of the undo does
not name them.
