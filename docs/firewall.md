# Firewall: what can reach the machine over the network

[Documentation home](README.md) · [Security and resources](07-security-and-resources.md) · [Private network](mesh-vpn.md) · [Safety timer](safety-timer.md) · [All parts](parts.md)

The part `firewall` turns on the firewall of the system. An administrator runs it. It
needs the [baseline](units/baseline.md) and the part `packages`.

- **On Ubuntu** it closes the machine to every network except the private one.
- **On a Mac** the firewall decides for each program and knows no networks. SSH stays
  reachable from every network that reaches the Mac.

**The connection that you use now stays open.** The preview names its port and the way
that it takes, and the rule for it is the first change. If `wskit` cannot tell how you
are connected, it closes nothing.

This change can shut you out, so it runs under the [safety timer](safety-timer.md): if you
do not confirm it over a new connection within 10 minutes, everything goes back.

## Before you start

- On a machine that takes incoming access, the [private network](mesh-vpn.md) is up.
  Ubuntu only: the preview stops until then.
- Run the command in an SSH connection or at the machine itself. In `tmux`, in `screen`
  or in an agent, `wskit` cannot tell how you are connected.

## What it changes on Ubuntu

It changes the firewall UFW and the service Avahi, in this order:

1. A rule for the connection that you use now, if it comes over a network.
2. A rule for SSH on the private network, on a machine that takes incoming access.
3. Rules for devices that look for others in the local network, only if you ask for them
   with `mdns`.
4. What has no rule stays out, also what would only pass through the machine. If you
   chose `reject`, that stays.
5. UFW starts with the machine, and it is on now.
6. Avahi stops, or answers only where you want it to.

It does not change what leaves the machine.

**Your own rules stay.** The preview lists them and says which one lets in something from
every network. The kit marks each rule of its own with the comment
`agent-workstation-kit`.

- **A rule that keeps something out:** the rules of the kit come before yours. If one of
  yours keeps out some or all of what the kit would let in, the preview stops and names
  it. That can also be a wider rule, such as `deny 22` or one against a single address.
  Take your rule away, or let the port in yourself with the command that the preview shows.
- **A rule that already lets it in:** if you have the same rule as the kit would write, the
  kit adds none and counts on yours. It remembers such rules in
  `/var/lib/agent-workstation-kit/firewall/rules-of-yours`.

**IPv6 has to be on in UFW.** With `IPV6=no` in `/etc/default/ufw`, `wskit` cannot say what
comes in over IPv6. If the machine has an address for IPv6, the preview stops until you set
`IPV6=yes`.

**If you come over a local network,** that network gets a rule for your port. It then
stays open for every device there. Connect over the private network later and run the same
change again: the rule goes away.

### What UFW may not limit

Do not count on UFW to limit what devices of the private network reach on this machine.
Tailscale adds a rule of its own that lets in everything on its interface, and it can
stand before the rules of UFW. Set these limits in the
[access rules of the private network](mesh-vpn.md).

The source of Tailscale has that rule. Nobody has looked up the order on a real machine
yet. These commands show it:

```bash
sudo iptables -S INPUT
sudo iptables -S ts-input
```

If `ts-input` comes before the lines with `ufw`, the rule of Tailscale decides.

## What it changes on a Mac

It turns on the application firewall and its stealth mode. In stealth mode the Mac does
not answer somebody who looks for open ports.

- **This firewall decides for each program and knows no networks.** SSH stays reachable
  from every network that reaches this Mac.
- It lets the SSH server in without a rule. The preview stops if a setting or a rule of
  this Mac would keep SSH out, and it shows the command that changes that.
- If you come over Screen Sharing, the kit asks whether a rule keeps Screen Sharing out, and
  stops if one does. If it cannot tell, or if you use another remote desktop, somebody has
  to confirm the change at the Mac itself.
- The kit does not touch the packet filter `pf`.

## Options

They stand in the file for `--config`. A later command without the file uses those of the
last apply.

```toml
[firewall]
mdns = "on-interfaces"
mdns_interfaces = ["enp1s0"]

[ssh]
port = 22
```

| Option | Meaning | Without it |
|---|---|---|
| `firewall.mdns` | Whether Ubuntu answers when others look for devices, such as printers and screens: `off`, `on` for every network card, or `on-interfaces` | `off` |
| `firewall.mdns_interfaces` | The network cards for `on-interfaces`. The private network cannot be one | None |
| `ssh.port` | The port of the SSH server on Ubuntu. The part `ssh` has the same option | 22 |

With `off`, Ubuntu no longer finds printers and screens by itself. A printer that you
added by its address goes on working.

With `on` or `on-interfaces`, the kit also changes `/etc/avahi/avahi-daemon.conf`: Avahi
answers only on these network cards, never on the private network, and does not announce
the machine as a workstation. Your other lines and the end of the file stay. If the file
names one of these values twice, the preview stops and names the lines.

macOS goes on answering when others look for devices. The kit cannot turn that off. On a
Mac, `on` and `on-interfaces` only leave stealth mode as it is.

## Apply

The first command shows the change and an approval value. The second one makes the change.
Replace `VALUE` with that value:

```bash
sudo /opt/agent-workstation-kit/bin/wskit firewall apply --config FILE
sudo /opt/agent-workstation-kit/bin/wskit firewall apply --apply --approve-plan VALUE
```

The second command shows a code and waits for you. Confirm it as the
[safety timer](safety-timer.md#make-the-change-and-keep-it) describes. A second apply
changes nothing and says so.

After an interruption, run the same command again. It says what to do and puts back what
the interrupted run changed.

## Check it

```bash
sudo /opt/agent-workstation-kit/bin/wskit firewall verify
```

This compares the settings with the last apply. It also checks what they do not show:

- On Ubuntu: whether UFW works now, and whether SSH gets in over the private network. If the
  private network is not up, that is a fault too.
- On Ubuntu: whether each rule of the kit is there for IPv4 and IPv6, whether each rule of
  yours that the kit counts on is still there, and with `mdns = "on"` whether a network
  card came later.
- On Ubuntu with `IPV6=no`: this is a fault if the machine has an address for IPv6.
  Without one, the answer says that IPv6 is not proven.
- On a Mac: whether the firewall lets the SSH server in.

`wskit firewall status` says whether the part is applied and what somebody changed since.

## Undo

```bash
sudo /opt/agent-workstation-kit/bin/wskit firewall revert
sudo /opt/agent-workstation-kit/bin/wskit firewall revert --apply --approve-plan VALUE
```

The undo puts the firewall back as it was before the first apply, on or off, and runs
under the safety timer too. It takes away only the rules of the kit. Avahi and its file
are as before. If somebody changed one of these settings since then, the undo changes
nothing and names it.

If UFW was on before the kit and no rule let SSH in, SSH is closed again after the undo.
Confirm the undo at the machine itself then.

Only empty folders stay: `/var/lib/agent-workstation-kit/parts/firewall` on Ubuntu, with
`/var/lib/agent-workstation-kit/firewall` if the kit counted on a rule of yours, and
`/private/var/db/agent-workstation-kit/parts/firewall` on a Mac.

## Sources

- `man ufw` and `man avahi-daemon.conf` on Ubuntu, and the source of UFW 0.36.2
- [Change Firewall settings on Mac](https://support.apple.com/guide/mac-help/mh11783/mac)
- `/usr/libexec/ApplicationFirewall/socketfilterfw -h` on a Mac
