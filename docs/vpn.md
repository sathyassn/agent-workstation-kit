# VPN: the traffic to the hosts that you name goes through your office

[Documentation home](README.md) · [Network and remote access](08-network-remote-access-and-files.md) · [Safety timer](safety-timer.md)

`wskit vpn` sends the traffic to the hosts that you name through the VPN of your
office. All other traffic goes out as before, with one exception on Ubuntu: a host that
you did not name goes through the VPN too if it has the same address as one that you
named. A route knows only addresses. Many websites share addresses in this way.

| | Ubuntu | macOS |
|---|---|---|
| Who makes the connection | The kit, with strongSwan | You, in System Settings |
| Who decides which traffic goes through it | The kit, with one route for each address of your hosts | The gateway of your office |
| What the kit does | Connects, sets the routes and checks them | Checks for each host whether its route goes through a tunnel |
| Safety timer | Yes. You confirm at the machine itself | No, because nothing on the network changes |

The kit never reads, shows or keeps your sign-in, and no message of it shows an
address.

## Options

Put them into the file for `--config`. A later command without the file uses those
of the last apply.

```toml
[vpn]
profile = "ipsec-ikev2"
hosts = ["db.example.org", "git.example.org"]
srv = ["_db._tcp.example.org"]
```

| Option | Meaning |
|---|---|
| `profile` | Ubuntu only. `ipsec-ikev2`: IKEv2, where you sign in with a name and a password and the gateway shows a certificate. `ipsec-ikev1-xauth-psk`: IKEv1 with a shared key, a name and a password |
| `hosts` | The names of the hosts behind the VPN. Addresses are not accepted |
| `srv` | DNS names whose SRV records list such hosts |

Name at least one host, in `hosts` or in `srv`.

## Ubuntu

### Before you start

- The plan of the machine has the part `vpn`, for example with `add = ["vpn"]`, and
  the part `packages` was applied with that plan. It then installs strongSwan. That
  `add` stands in the first lines of the file, before `[vpn]` and any other table.
- You can log in at the machine itself, at its screen or its console. You confirm the
  change there, because the VPN can change the way of a login over the network.
- strongSwan has no other connection on this machine. The kit changes a setting that
  counts for all of them, and it restarts strongSwan. So the preview stops when
  `/etc/swanctl/conf.d` has another file, or when `/etc/swanctl/swanctl.conf` has
  anything else than comments and the line `include conf.d/*.conf`.
- No network interface has the name `wskit-vpn` yet. The kit does not touch one that it
  did not make.

### Write your sign-in

You do this once, yourself. If the file is not there yet, make one that only `root` can
read, and open it. The first command empties a file that is already there:

```bash
sudo install -m 600 /dev/null /etc/swanctl/conf.d/wskit-vpn.site.conf
sudoedit /etc/swanctl/conf.d/wskit-vpn.site.conf
```

If the file is there and does not belong to `root`, or others can read it, the preview
stops. These commands keep what you wrote:

```bash
sudo chown root:root /etc/swanctl/conf.d/wskit-vpn.site.conf
sudo chmod 600 /etc/swanctl/conf.d/wskit-vpn.site.conf
```

For `ipsec-ikev2` it needs these lines, with your values for the words in capitals:

```text
connections {
  wskit-vpn {
    remote_addrs = GATEWAY
    local {
      eap_id = USER
    }
  }
}
secrets {
  eap-wskit {
    id = USER
    secret = "PASSWORD"
  }
}
```

While there is no file, the preview shows the lines for your profile. The kit looks only
whether the file is there and who can read or change it.

### Apply

```bash
sudo /opt/agent-workstation-kit/bin/wskit vpn apply --config FILE
sudo /opt/agent-workstation-kit/bin/wskit vpn apply --apply --approve-plan VALUE
```

The first command shows the change and the approval value. The second one makes the
change, connects and shows a code. Confirm it at the machine as the
[safety timer](safety-timer.md#make-the-change-and-keep-it) describes. If the gateway
does not take your sign-in, the change goes back at once.

### What it changes

| File | What it is for |
|---|---|
| `/etc/agent-workstation-kit/vpn.json` | The names of your hosts |
| `/etc/swanctl/conf.d/wskit-vpn.conf` | The connection, without the gateway and the sign-in |
| `/etc/strongswan.d/wskit-vpn.conf` | Puts the address that the gateway gives you on the interface of the kit |
| `/etc/systemd/system/wskit-vpn.service` | The network interface `wskit-vpn` |
| `/etc/systemd/system/wskit-vpn-refresh.service` and `.timer` | Every 10 minutes: connect if needed, look the names up again and set the routes |

It also turns on `strongswan.service`, `wskit-vpn.service` and
`wskit-vpn-refresh.timer`, now and at each start.

### Which addresses get a route

- Only public addresses. A private, local or reserved address gets none, so an answer
  from a wrong DNS server cannot take over your own network.
- Not the address of the gateway: neither the one that its name has now, nor the one
  that the VPN is connected to. Without one of them, the kit changes no route.
- None that another route of the machine already covers.

`verify` names each host without a route and the reason.

### When an address changes

The job looks the names up every 10 minutes. It adds the new routes first. An old route
goes only when all of this is true:

- All new routes stand.
- DNS has not named the address for a day.
- No open TCP connection uses it.

Until then it stays, because without it the traffic to that address would go out
unprotected. When you take a host out of the options, its routes go without
this wait once all new routes stand, unless another host of the list has the same address.

If a name has no answer, its routes stay.

### When the VPN is down

This machine then does not reach the hosts that you named, because their routes still
lead to the interface of the kit. Nothing goes out unprotected over these routes. The
job tries once every 10 minutes to connect again. To try at once:

```bash
sudo systemctl start wskit-vpn-refresh.service
```

### When traffic can still go out without the VPN

A host is behind the VPN only while its address has a route. It has none:

- after the machine starts, until the first run of the job that can set the routes. That is
  normally within a minute. When that run fails, for example without DNS, it takes 10
  minutes or longer;
- for up to 10 minutes after DNS names a new address;
- when the address is one that gets no route, see above.

If a service must never be reached without the VPN, let it refuse other connections.

## macOS

1. Open System Settings, VPN, Add VPN Configuration, and add the connection of your
   office. Connect it.
2. Preview and apply:

   ```bash
   sudo /opt/agent-workstation-kit/bin/wskit vpn apply --config FILE
   sudo /opt/agent-workstation-kit/bin/wskit vpn apply --apply --approve-plan VALUE
   ```

The kit keeps only the names of your hosts, in
`/private/etc/agent-workstation-kit/vpn.json`. The preview stops while the route to
one of them does not go through a tunnel. If the VPN is connected and one host still
does not go through it, ask the people who run the gateway.

The kit sees that a route goes through a tunnel, but not whose tunnel it is. With a
second VPN on the Mac, look yourself.

## Check it

```bash
sudo /opt/agent-workstation-kit/bin/wskit vpn verify
```

This says whether the VPN is connected (Ubuntu). For each host, it asks the system which
way each of its addresses goes. It does not open a connection to a host. When the last
run of the job did not find the VPN connected, `verify` reports no host as reached.
Whether the VPN is connected comes from that run, normally up to about 10 minutes old, and
`verify` shows its time.

On Ubuntu, the addresses are in `/run/wskit-vpn/routes.json`, which only `root` can read.
The file goes with the interface.

`wskit vpn status` says whether the part is applied and what somebody changed since.

## Undo

```bash
sudo /opt/agent-workstation-kit/bin/wskit vpn revert
sudo /opt/agent-workstation-kit/bin/wskit vpn revert --apply --approve-plan VALUE
```

The undo ends the connection, removes the interface with its routes and the files of
the kit, and puts the services back as they were. On Ubuntu it runs under the safety
timer too.

If the interface or the connection is still there after that, the undo says so and does
not end as finished. The safety timer then puts the VPN back. It cannot do that while
the interface is there, because the service has to make it anew. Until then, `wskit`
makes no other administrator change, and a second undo ends with status 4.

If `ip link show wskit-vpn` still shows the interface:

1. Make sure that nobody uses it any more, and remove it. A second undo does not do
   this. The traffic to your hosts then goes out without the VPN until step 2 is done:

   ```bash
   sudo ip link delete wskit-vpn
   ```

2. Wait about a minute. The timer puts the VPN back, and this command then says that the
   part is applied, without a line that begins with `DRIFT`:

   ```bash
   sudo /opt/agent-workstation-kit/bin/wskit vpn status
   ```

3. Start the undo again, with a new preview.

These stay:

- Ubuntu: your sign-in in `/etc/swanctl/conf.d/wskit-vpn.site.conf`. When you no longer
  need it, remove it with `sudo rm /etc/swanctl/conf.d/wskit-vpn.site.conf`.
- Ubuntu: strongSwan itself, which the part `packages` installed.
- macOS: the connection in System Settings. Remove it there.
