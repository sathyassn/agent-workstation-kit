# Workloads: containers and a browser for the agents

[Documentation home](README.md) · [Accounts](accounts.md) · [All parts](parts.md)

The part `workloads` (`EPC-019`) prepares a machine so that coding agents can run
containers and test in a browser. The two systems differ:

| | Ubuntu | Mac |
|---|---|---|
| Who runs the part | An administrator | The account that the agents run in |
| Containers | Podman, without a virtual machine | Colima, in a virtual machine |
| Command for the agents | `docker` or `podman` | `docker` |
| Comes after | [accounts](accounts.md) and [agentctl](agentctl.md) | [accounts](accounts.md) and [packages-user](packages-user.md) |

On both systems no container gets administrator rights on the machine. The agents never
join the group `docker` of Ubuntu, because it leads to administrator rights. If the agent
account is in it, also as its main group, the preview stops with a reason.

## On Ubuntu

### What it changes

- **Programs with `apt`:** `podman`, `podman-docker`, `podman-compose`, `uidmap`,
  `fuse-overlayfs`, `slirp4netns`, `chromium-browser` and `xvfb`. Only what is missing is
  installed. `xvfb` is a screen for browser tests on a machine without one.
- **Numbers for the containers:** a container needs a range of 65536 user and group
  numbers of its account in `/etc/subuid` and `/etc/subgid`. `wskit` gives no account
  numbers; it only checks them. An account that `adduser` makes usually has a range in
  both files. If the agent account has none, the preview stops and names the files. An
  administrator then adds one line for the account to each file: the name of the account,
  the first number and the count 65536, separated by colons. The first number is 100000 or
  higher, and the range holds no number that another line or an account of the machine has.
- **Numbers of the machine:** the range must not hold the number of an account or a group
  of the machine, or any number below 100000. A container could otherwise work as that
  account, also as root. The preview then stops and names the file and the line. An
  administrator takes the line out and gives the account a range of its own, as above.
  `wskit workloads verify` checks this too.
- **A range of its own:** `wskit` compares the range of the agent account, found by its name
  or its number, with every other line of the same file. When another line holds one of its
  numbers, the containers of both accounts could reach each other's files, and the preview
  stops and names both lines. A second line of the agent account itself counts too, also
  one that names the account by its number: the preview stops when the two lines share a
  number. A line in either file whose numbers go above 4294967294, of any account, and a
  line that `wskit` cannot read, stop the preview too.

If another Docker is installed, `podman-docker` is left out and the agents use the command
`podman`.

### Options

The part takes the name of the agent account from the same file as
[accounts](accounts.md#options) and has no options of its own. It remembers the name.

### Commands

The first command shows the change and an approval value. The second one makes the
change. Replace `VALUE` with the approval value:

```bash
sudo /opt/agent-workstation-kit/bin/wskit workloads apply --config FILE
sudo /opt/agent-workstation-kit/bin/wskit workloads apply --apply --approve-plan VALUE
```

Then try it as the agent account:

```bash
podman run --rm quay.io/podman/hello
```

### Undo

```bash
sudo /opt/agent-workstation-kit/bin/wskit workloads revert
sudo /opt/agent-workstation-kit/bin/wskit workloads revert --apply --approve-plan VALUE
```

The undo removes only the record of `wskit`. **Programs, containers and the range of
numbers stay.** The preview names the programs, and `sudo apt-get remove NAME` removes one.

## On a Mac

### What it changes

One file, `~/Library/LaunchAgents/wskit.workloads.colima.plist`. With it, macOS starts
Colima when this account signs in at the screen, and stops it at the sign-out. The part
starts no container and has no options.

The preview stops with a reason when Colima or `docker` is missing, or when Homebrew
starts Colima already (`brew services`).

### Commands

Run them as the agent account, not with `sudo`:

```bash
wskit workloads apply
wskit workloads apply --apply
```

Then start Colima for the first time. This downloads a virtual machine and takes some
minutes. The second command tells `docker` once to use Colima. `wskit` never changes that
choice:

```bash
colima start --activate=false
docker context use colima
docker run --rm hello-world
```

### Good to know

- **The home folder is open to containers.** Colima lets containers read and change files
  in the home folder of the agent account.
- **Size:** the kit does not set the size of the virtual machine. Without a choice of yours,
  Colima gives it 2 processors and 2 GiB of memory. Change it with `colima stop` and
  `colima start --activate=false --cpu 4 --memory 8`. Colima remembers it.
- **Messages of Colima** are in `~/Library/Logs/wskit.workloads.colima.log`.

### Undo

```bash
wskit workloads revert
wskit workloads revert --apply --approve-plan VALUE
```

The undo removes the file, so Colima no longer starts at the sign-in. **The virtual machine
with its containers stays,** and it goes on running until `colima stop` or the sign-out.
`colima delete --data` removes it with everything in it.

## Sources

- [Podman without administrator rights](https://github.com/containers/podman/blob/main/docs/tutorials/rootless_tutorial.md)
- [Colima](https://github.com/abiosoft/colima)
- `man launchd.plist` on a Mac
