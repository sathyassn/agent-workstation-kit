# Remote desktop: open your NoMachine server on the private network only

[Documentation home](README.md) · [Private network](mesh-vpn.md) · [Firewall](firewall.md) · [Safety timer](safety-timer.md) · [All parts](parts.md)

The part `remote-desktop` lets the other devices of your private network reach the desktop
of an Ubuntu machine. It uses a [NoMachine](https://www.nomachine.com) server that you
installed yourself. An administrator runs the part.

**The kit does not install NoMachine.** It buys, downloads and activates nothing. You
choose the server, accept its licence and install it. Without a server, the part changes
nothing and says that the remote desktop is not set up.

On a Mac the part does nothing. Use
[Screen Sharing](https://support.apple.com/guide/mac-help/mh11848/mac) in the System
Settings there.

## Choose a server and its licence

Choose the server on the
[page of the maker for all downloads](https://kb.nomachine.com/DT08U00300). These are the
facts for the free edition, the NoMachine Personal Edition, as we read them on
24 December 2026:

- **It needs a subscription for connections from other devices.** The maker says: "Once
  installed, the software needs to be activated with a subscription before it can accept
  remote connections." There is a "free 14-day trial".
  ([Personal Edition](https://download.nomachine.com/personal-edition/))
- **The price** was "From $24.50 per year".
  ([Comparison of the editions](https://nomachine.com/everybody/compare-features))
- **Ubuntu is not in the list of systems** in the
  [guide for the Personal Edition](https://kb.nomachine.com/DT06X00323).

May a company use the Personal Edition? We found no clear answer on these pages. The
[licence terms of the maker](https://www.nomachine.com/licensing/nomachine-subscription-and-support-agreement)
decide that. Read them before you use it at work.

The maker publishes only an MD5 checksum for its files, which does not protect against a
changed file. Download the server only from the page of the maker.

## Before you start

- The part [`firewall`](firewall.md) is applied, and the firewall is active. The preview
  stops without it, because the server would be open to every network.
- The [private network](mesh-vpn.md) is up.
- The plan of the machine takes incoming access: `remote_access = true`. With any other
  answer the preview stops, and the port stays closed.
- The NoMachine server is installed and runs.
- You are connected over SSH, or you are at the machine itself. The change ends every
  connection to the remote desktop, so the preview stops if you are using one.

The server is open to every network that reaches the machine from its installation until
the firewall is active. So apply `firewall` before you install the server.

## What it changes

| What | Where |
|---|---|
| A rule of UFW lets the private network in to the port of the server | UFW |
| The server no longer changes the firewall by itself | `EnableFirewallConfiguration 0` in `/usr/NX/etc/server.cfg` |
| The server no longer asks your router to open a port | `EnableUPnP none` in the same file |
| The server no longer announces this machine in the local network | `EnableLocalNetworkBroadcast 0` in the same file |
| The screen locks when the connection ends | `EnableLockScreen 1` in the same file |
| The screen at the machine is dark while somebody is connected | `EnableScreenBlanking 1` in `/usr/NX/etc/node.cfg` |

Then the server starts again and reads its settings. All other lines of the two files stay.

The port comes from the server: 4000, or the one that you set as `NXTCPPort`. If a rule of
yours opens this port on another network, the preview stops and shows the command that
takes the rule away.

The preview also stops at a rule that opens every port there, such as `allow in on eth0`
or `allow from` an address. You may be connected through that very rule. So first add a
rule for the port that you use, such as the one of SSH, and then take the wide rule away.

A rule of yours for the private network stays, and the kit then adds none. If a rule of
yours keeps out some or all of the remote desktop, the preview stops and names it. That
is also so for a wider rule such as `deny 4000`, and for one about a single address.

### What it does not do

- **It does not limit which device of the private network gets in.** Tailscale can let in
  everything on its interface before UFW is asked. Set the limits in the
  [access rules of the private network](mesh-vpn.md).
- **It does not check your licence.** This shows it:

  ```bash
  sudo /etc/NX/nxserver --subscriptioninfo
  ```

- **It does not decide who may log in.** Set that in NoMachine itself.
- **It opens no UDP port.** NoMachine can use the UDP ports 4011 to 4999 as well. Whether
  the picture is good enough without them, only a real connection shows.
- NoMachine cannot make the screen dark in a virtual machine.

## Option

It stands in the file for `--config`. A later command without the file uses that of the
last apply.

```toml
[remote_desktop]
privacy = true
```

| Option | Meaning | Without it |
|---|---|---|
| `remote_desktop.privacy` | Whether the screen at the machine is dark while somebody is connected, and locks after that | `true` |

## Apply

The first command shows the change and an approval value. The second one makes the change.
Replace `VALUE` with that value:

```bash
sudo /opt/agent-workstation-kit/bin/wskit remote-desktop apply --config FILE
sudo /opt/agent-workstation-kit/bin/wskit remote-desktop apply --apply --approve-plan VALUE
```

The change runs under the [safety timer](safety-timer.md#make-the-change-and-keep-it). You
have 10 minutes to confirm it over a new connection to the remote desktop. Otherwise
everything goes back. So have a device with the NoMachine client ready, and a trial or a
subscription that is active.

After an interruption, run the same command again. It says what to do and puts back what
the interrupted run changed.

## Check it

```bash
sudo /opt/agent-workstation-kit/bin/wskit remote-desktop verify
sudo /opt/agent-workstation-kit/bin/wskit remote-desktop status
```

`verify` compares the settings with the last apply. It also checks that the server runs,
that the firewall is active, that the private network is up and that no rule opens the
port, or every port, on another network. `status` shows the server, its port and whether
the part is applied.

Neither one opens a connection. Whether you see the desktop, only a real connection shows.

## Undo

```bash
sudo /opt/agent-workstation-kit/bin/wskit remote-desktop revert
sudo /opt/agent-workstation-kit/bin/wskit remote-desktop revert --apply --approve-plan VALUE
```

The undo takes the rule of the kit away and puts both files back as they were. The server
starts again and goes on running, with its earlier settings. The kit does not remove it.

The undo runs under the safety timer too. It closes the port for the private network, so
confirm it at the machine itself. If a rule of yours keeps the port open, confirm it over
the remote desktop.

Until the undo, a copy of the two files from before lies in
`/var/lib/agent-workstation-kit`, where only an administrator can read it. These files can
hold addresses. The kit prints none of them.

## Known limits

The tests use a stand-in for the server: its files, its package and its service, without a
connection. Nobody has tried this part with a real NoMachine server yet. That happens on
the first machine that has a licensed one.

- The guide of the maker does not name the service for systemd. The kit expects
  `nxserver.service` and stops if the machine does not have it.
- The [safety timer](safety-timer.md#what-counts-as-a-new-connection) knows the server by
  its account `nx` and its programs in `/usr/NX/bin`. If a real server uses other ones, a
  connection to it does not confirm a change, and the change goes back.
- The kit does not look into the application profiles of UFW, such as `allow OpenSSH`. If
  such a profile has the port of the remote desktop, the kit does not notice that it is
  open on another network.
- The server has a setting for changing the firewall by itself, and it is on until the
  kit turns it off. The kit sees the rules of UFW. A rule that the server wrote past UFW
  before that, it does not see.

## Sources

Read on 24 December 2026:

- [Installation and configuration guide of the Enterprise Terminal Server](https://kb.nomachine.com/DT07X00336),
  for the names of the files and settings
- [NoMachine Personal Edition](https://download.nomachine.com/personal-edition/) and its
  [guide](https://kb.nomachine.com/DT06X00323)
- [Comparison of the editions](https://nomachine.com/everybody/compare-features)
