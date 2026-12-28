# Mesh VPN: the private network with Tailscale

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md) · [All parts](parts.md)

The part `mesh-vpn` turns on the service of Tailscale and keeps it on after a restart.
It says whether this machine is connected to the private network. It runs as
administrator and needs the [baseline](units/baseline.md).

**A person does the rest:** installing the program, signing in, and the access rules of
the network. `wskit` never signs in or out. It changes no account, no device name and no
access rule. It prints no address, no name and no ID of the network, and writes none into
its files.

## 1. Install the program

An administrator does this, before the first apply.

- **On Ubuntu:** follow <https://tailscale.com/download/linux>. `wskit` does not install
  it. `apt` trusts the package source of the maker through a key. On 24 December 2026 we
  found no page on which the maker names the fingerprint of that key, so `wskit` cannot
  check the key.
- **On a Mac** there are two forms:

  | Form | What `wskit` does |
  |---|---|
  | The app from <https://tailscale.com/download/mac>, which the maker recommends | Nothing. The app runs the network itself, and `wskit` does not start it as administrator, so it cannot say whether the network is up. Look at the app. |
  | The service without the app, `tailscaled install-system-daemon`, for a Mac at which nobody sits | It turns the service on and says whether the network is up. |

  For the second form, `/usr/local/bin/tailscale` and `/usr/local/bin/tailscaled` must be
  files that only administrators can change. The service runs as administrator. If another
  account can change its program, as with an installation by Homebrew, `wskit` does not
  turn it on.

New versions come from the maker. On Ubuntu they come with the updates of `apt`. Ubuntu
installs only its own security updates by itself, so run
`sudo apt-get update && sudo apt-get install --only-upgrade tailscale` regularly.

## 2. Turn the service on

The first line shows the change and an approval value. The second makes it. Replace
`VALUE` with that value:

```bash
sudo /opt/agent-workstation-kit/bin/wskit mesh-vpn apply
sudo /opt/agent-workstation-kit/bin/wskit mesh-vpn apply --apply --approve-plan VALUE
```

The part changes two settings: Tailscale starts with the machine, and it runs now. A
connection that is up stays up. The part has no options.

## 3. Sign in

A person runs this at the machine:

```bash
sudo tailscale up
```

It prints `To authenticate, visit:` and a link. Open the link, sign in, and wait for
`Success.` Whoever has the link can add this machine to their own network, so give it to
nobody. If your network gives machines a tag instead of a person, an administrator of the
network says which one: `sudo tailscale up --advertise-tags=tag:NAME`.

Then check:

```bash
sudo /opt/agent-workstation-kit/bin/wskit mesh-vpn verify
```

It says `up on` and the name of the network interface. Until somebody signs in, it fails
with status 1 and says what is missing. `up` means that this machine is connected. It does
not mean that another device can reach it: try that from the other device.

`wskit doctor`, run as administrator, says the same without the name of the interface:
`waits-for-person` until somebody has signed in, an administrator of the network has
admitted the machine, or a person has turned the network on again, and `unknown` when
Tailscale gives no answer that `wskit` knows. `wskit setup` does not wait for the
sign-in, so that the firewall does not wait for it either.

## Tailscale and the firewall of Ubuntu

**A rule of UFW for one port on `tailscale0` limits nothing by itself.** Tailscale adds
its own rule to the system, which lets in everything that comes over its interface. By the
reports that we read, it stands before the rules of UFW. So UFW closes the other networks,
and the access rules of the private network decide which device reaches which port here. An
administrator of the network sets them:
[access rules](https://tailscale.com/docs/features/access-control).

The first sentence comes from the source of Tailscale, read on 24 December 2026. The order
of the rules was not looked up on a machine yet. These commands show it:

```bash
sudo iptables -S INPUT
sudo iptables -S ts-input
```

## Undo

```bash
sudo /opt/agent-workstation-kit/bin/wskit mesh-vpn revert
sudo /opt/agent-workstation-kit/bin/wskit mesh-vpn revert --apply --approve-plan VALUE
```

- **It brings the service back to how it was.** If the service ran before the kit, it goes
  on running, and nobody is cut off.
- **It never cuts a connection off.** If it would stop the service while the network is up,
  it changes nothing, ends with status 3 and names the step: when nobody needs the
  connection, run `sudo tailscale down` at the machine itself. Then start the undo again.
  `wskit` looks once more directly before it stops the service. If `tailscale status`
  fails, `wskit` counts the service as stopped only when systemd says `inactive` or
  `failed`. In any other state, such as `activating`, `deactivating` or `reloading`, it
  cannot tell who is connected, and asks the same way. If the command `tailscale` is gone
  while systemd still knows `tailscaled.service`, wherever its file lies, it cannot tell
  either.
- **An interrupted apply does not cut anybody off either.** If the apply started the
  service and was cut off, the way back leaves the service running while the network is
  up, or while `wskit` cannot tell, and says so. It then no longer starts with the
  machine, as before the apply.
- **After the undo, check `firewall` and `ssh`** if you applied them:
  `sudo /opt/agent-workstation-kit/bin/wskit firewall verify` and
  `sudo /opt/agent-workstation-kit/bin/wskit ssh verify`.
- **Tailscale stays installed,** and the machine stays in the list of the private network.
  The person who signed in removes it there.
