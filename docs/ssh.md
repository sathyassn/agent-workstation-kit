# SSH: only the named people get in, and only with a key

[Documentation home](README.md) · [Security and resources](07-security-and-resources.md) · [Accounts](accounts.md) · [Safety timer](safety-timer.md)

`wskit ssh` lets only the administrator and the named people come in over SSH, and only
with a key. The account of the agents cannot come in. On a machine that takes incoming
access, the part also turns the SSH server on.

This change can shut you out, so it runs under the [safety timer](safety-timer.md):
if you do not confirm it over a new connection within 10 minutes, everything goes
back.

**No administrator loses the way in.** If an administrator comes in over SSH now and no
longer could after the change, the preview stops and says what to do.

## Before you start

- The parts `packages`, `accounts` and `firewall` are applied.
- Each administrator who comes in over SSH has the public key of the other device in
  `.ssh/authorized_keys` in the home folder. Passwords no longer work after the change.
  [Which keys count](#which-keys-count) says when the kit relies on a key.
- You can open a second connection over the private network.

## Options

Put them into the file for `--config`. A later command without the file uses those
of the last apply.

The names come from the table `[accounts]`, as for the part [`accounts`](accounts.md).
In this example, `admin` and `alice` get in:

```toml
topology = "separate"
remote_access = true

[accounts]
setup = "admin"
agent = "agent-01"
people = ["alice"]

[ssh]
port = 22
```

| Option in `[ssh]` | Meaning | Default |
|---|---|---|
| `allow_users` | The accounts that may come in, if they are not all of `[accounts]`. `root` and the account of the agents never can | The administrator and the `people` |
| `port` | The port of the SSH server. Ubuntu only: macOS always uses 22 | 22 |
| `listen_address` | Listen only on this address of the machine. Ubuntu only | All addresses, unless a file of yours names some |

If the port changes, the part `firewall` needs the new one before.

With `topology = "single"`, the agents run in your own account. That account gets in, so
the part cannot keep the agents apart from you there.

## Apply

```bash
sudo /opt/agent-workstation-kit/bin/wskit ssh apply --config FILE
sudo /opt/agent-workstation-kit/bin/wskit ssh apply --apply --approve-plan VALUE
```

The first command shows the change and the approval value. The second one makes the
change, shows a code and waits for you. Confirm it as the
[safety timer](safety-timer.md#make-the-change-and-keep-it) describes.

## What it changes

| | Ubuntu | macOS |
|---|---|---|
| The file of the kit | `/etc/ssh/sshd_config.d/00-agent-workstation-kit.conf` | `/private/etc/ssh/sshd_config.d/00-agent-workstation-kit.conf` |
| The SSH server | `ssh.socket` is on and listens; it starts `ssh.service` for a connection. A server that you run without the socket stays that way | Remote Login (`com.openssh.sshd`) is on |

The file turns off passwords, keyboard-interactive logins, logins as `root` and X11
forwarding. `AuthenticationMethods publickey` also rules out every other way to sign in,
such as GSSAPI, Kerberos and the sign-in of a whole host. The file names the accounts that
get in, and the account of the agents that does not.

**The kit changes none of your own files.** It writes only the one file in the table. If
a file with this name is there already and is not from the kit, the preview stops.

On a machine without incoming access, the kit writes the file and leaves the server
as it is. If the server is off, no safety timer runs. If it is on, the file still decides
who gets in, so the timer runs there too.

## Which keys count

After the change, a key is the only way in. So the kit counts a key only if it is sure to
work, and in doubt it does not count. The preview names the file, the line and the reason.

- **The line is a key.** Its kind, its text and the kind inside the text fit together. The
  kit knows `ssh-ed25519`, `ecdsa-sha2-*`, `ssh-rsa` with 1024 bits or more, and the
  two kinds of security keys (`sk-*`).
- **The SSH server may use the file.** The file, `.ssh` and the home folder belong to the
  account or to `root`, no other account can change them, and none of them is a link.
- **No option is in the way.** These do not count: `cert-authority`, `command`, `from`,
  `restrict` or `no-pty` without `pty`, `environment`, `permitopen`, `permitlisten`,
  `tunnel` and options that the kit does not know. A key with `expiry-time` counts until
  its end if that is more than a day away, and the preview names the day.
- **The settings of the server take it.** The kit looks at `PubkeyAcceptedAlgorithms` and
  `RequiredRSASize`. With a list in `RevokedKeys`, no key counts. A key from a program
  (`AuthorizedKeysCommand`) does not count either.

If your only key has such an option, add a second one without it.

## When the preview stops

| It says | What to do |
|---|---|
| An administrator has a key and could no longer come in | Add the name to `allow_users` or to `people`. If the account should not come in, take its keys away |
| An administrator has no key that is sure to work | Do what the message says about the line or the file, or put another public key into that file |
| Another file sets a value that counts instead of the kit's | Take that line out, or remove the file. The SSH server uses the first value that it reads, and lines below a `Match` count before all others, also below `Match all` |
| `DenyUsers`, `DenyGroups` or `AllowGroups` can keep a named person out | Take the line out, or take the person out of `allow_users` |
| The kit cannot judge a line below a `Match` | Take the line out, or limit the `Match` to accounts that are not named |
| Another file has `AllowUsers` with other names | Take the line out. The SSH server adds up the accounts of all files |
| Another file has `AuthenticationMethods`, such as for a second factor | Take the line out. If you want a second factor, do not apply this part |
| The server would listen on another port or address too | Take the `Port` or `ListenAddress` line out |
| The SSH server does not read the folder of its extra settings, or only below a `Match` | Add the `Include` line that the message shows at the top of `sshd_config` |
| An account is missing | An administrator makes it by hand, as [Set up the accounts by hand](accounts.md#set-up-the-accounts-by-hand) says |
| No account has a key | Add a key |

`wskit` knows an administrator by the group `sudo` or `admin`, also as the main group of
an account, and counts the person who runs it. It does not count an account of the system
in that group: on Ubuntu one with a number below 1000 and the shell `nologin` or `false`,
on a Mac one whose name begins with `_`. The preview names each such account and the
reason. Such an account can still use SSH with a key for SFTP or forwarding, and that
ends; to keep it, add its name to `allow_users`. It cannot know whether an administrator uses SSH with a
password: for one who has no key and is not named, the preview only says that the password
no longer works.

## What it does not cover

- **Tailscale has an SSH server of its own.** It does not read these settings. The part
  [`mesh-vpn`](mesh-vpn.md) leaves it off unless you turn it on. If you do, the access
  rules of the private network decide who gets in, also for the account of the agents.
- **People with the right to do so still work as the agents.** They come in with their own
  account and use [`agentctl`](agentctl.md).
- **On a Mac, Remote Login can have a list of its own.** Somebody who is not in it does not
  come in, also with a key. `wskit` asks macOS, which also looks into groups inside of the
  list, and counts such a key as no way in. The preview names the account and the setting.
  `wskit` does not change the list.
- **On Ubuntu, somebody can give `ssh.socket` a port of its own in systemd.** The kit
  looks at the settings of the SSH server and does not see that port. This command shows
  it: `systemctl show --property=Listen ssh.socket`.
- **On Ubuntu, a mask on `ssh.service` or `ssh.socket` whose origin the Kit cannot prove
  stops the preview.** The mask hides whether the unit starts with the machine, so an undo
  could not bring that back. The preview names only the masked unit, and an administrator
  who wants the server on runs `sudo systemctl unmask UNIT` first. The mask of the part
  [`packages`](packages.md) has a record in `/var/lib/agent-workstation-kit/masks` that
  names its link by inode and change time; the part takes that one away without a
  question, and notes whether the unit was on or off below it. Its undo puts the mask back
  over the same state. That mask is a new link, so the next apply says that the Kit cannot
  tell who placed it and asks for the `unmask`.
- **A socket that you stopped stays stopped.** The kit restarts `ssh.socket` to read new
  settings only while it runs, and notes in `/run/agent-workstation-kit` that it was
  active. The note stays until the socket is seen active again. A socket whose restart
  failed, for example after the safety timer took new settings back, or that a cut left
  stopped, is started again by the next run while the note is there and no `ssh.service`
  runs alone. A socket that was not active before stays as it is.

## Check it

```bash
sudo /opt/agent-workstation-kit/bin/wskit ssh verify
```

This compares the file and the server with the last apply. It also reads your other
settings of the SSH server again and asks the server about each person and the account of
the agents: for a connection from the private network, from another network and from the
machine itself. A second port or address is a fault. If the private network is not up,
the answer says that `wskit` did not ask about it.

`wskit ssh status` says whether the part is applied and what somebody changed since.

## Undo

```bash
sudo /opt/agent-workstation-kit/bin/wskit ssh revert
sudo /opt/agent-workstation-kit/bin/wskit ssh revert --apply --approve-plan VALUE
```

The undo removes the file of the kit and puts the server back as it was before the first
apply. Nothing else changes. Passwords work again if they did before.

It runs under the safety timer too. If the server was off before, it is off again after
the undo, so confirm the undo at the machine itself.

These stay:

- On a Mac, the entry of the system that somebody turned Remote Login on or off.
- The connections that are open. They end when you close them.
