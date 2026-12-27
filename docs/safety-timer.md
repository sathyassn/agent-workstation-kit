# Safety timer: a change that can shut you out goes back by itself

[Documentation home](README.md) · [SSH](ssh.md) · [Firewall](firewall.md) · [Remote desktop](remote-desktop.md)

Some changes can shut you out of a machine: SSH, the firewall, the remote desktop
and, on Ubuntu, the VPN. For these, `wskit` starts a safety timer before the first change. You
then have 10 minutes to show, in a new connection, that you still get in. If you
do not, everything goes back as it was.

You do not start the timer yourself. The preview names the ways in that the
change can block. If it names none, no timer runs.

## Make the change and keep it

1. Preview the change, and make it with the approval value from the preview:

   ```bash
   sudo /opt/agent-workstation-kit/bin/wskit ssh apply
   sudo /opt/agent-workstation-kit/bin/wskit ssh apply --apply --approve-plan VALUE
   ```

   The command ends with status 3, because the change waits for you. It shows a
   code and the command for step 3.
2. Keep this connection open. Open a new one over a way that the command names,
   for example SSH over the private network.
3. In the new connection, run the command that you saw. `RUN` is the run that it
   names:

   ```bash
   sudo /opt/agent-workstation-kit/bin/wskit disarm --run RUN
   ```

4. Type the code. The change now stays.

An undo with `revert` works the same way.

## What counts as a new connection

| Way in | What proves it |
|---|---|
| SSH over the private network | A connection to the SSH server of the system, opened after the change, with an address of the private network at both ends |
| The remote desktop | A connection from another machine to the installed NoMachine server, opened after the change |
| The login at the machine itself | A login at its screen, or on Ubuntu at a text console, begun after the change |

These do not count:

- A connection that was open before the change was finished. It says nothing about
  a new one.
- An SSH login through the client of the private network. It does not use the
  settings of the SSH server that was changed.
- A program that only has the name of the NoMachine server. The process must run with
  the server's own account `nx` or as administrator. On Ubuntu it must also be a program
  from `/usr/NX/bin`.
- A command without a person at a terminal, for example one of an agent. An agent
  shows you the code and the command, and you confirm.

### What it does not prove

- **It does not prove who opened the connection to the remote desktop.** A program on
  the screen does not say how you see that screen. While somebody is connected over the
  remote desktop, every program on the screen counts as part of the newest such
  connection. So a new login at the screen does not count as one at the machine then, and
  a new connection of another person can stand for yours. Disconnect the remote desktop
  before you confirm at the machine itself.
- **On a Mac, it does not tell Screen Sharing from the screen itself.** Both count as the
  login at the machine.
- **It does not prove from which network a remote desktop connection came.** Only for SSH
  must both ends have an address of the private network.
- **It does not prove that the private network is yours.** Tailscale gives each machine an
  address from the range that carriers share
  ([RFC 6598](https://www.rfc-editor.org/rfc/rfc6598)). Every address of that range counts
  as the private network, and so do the IPv6 addresses of Tailscale. Some internet
  providers use the shared range for their customers too. SSH between two machines in such
  a network then counts as well.
- **It says nothing about another way in.** A new SSH connection does not show that the
  remote desktop works. The command names only ways that the change can block.

## When the change goes back

- Nobody confirms within 10 minutes.
- The machine starts again before that.
- The program that makes the change ends before it is finished, or takes longer
  than 30 minutes.
- The timer cannot read what it needs to decide, 20 checks in a row. If it cannot count
  these checks either, the change goes back at once.

A job of the system makes the check every 30 seconds and shortly after each start, so the
change goes back up to half a minute after the time is over. Then the service, for
example the SSH server, reads its files from before.

The change begins only after the first checks of the job have read when the time is over,
which takes a few seconds. If they do not, the command ends with an error and changes
nothing.

While a change waits, `wskit` makes no other administrator change. It exits with
status 4 and names `wskit disarm`.

## See how it ended

```bash
sudo /opt/agent-workstation-kit/bin/wskit disarm
```

Without a waiting change, this shows how the last one ended: confirmed, or back
with the reason. If something could not go back, it names it and, where there is
one, the command that puts it back.

A line that begins with `Attention` means that the job of the system failed, did not
check for more than two minutes, or did not put the change back in time. Then the change may not go back by itself. Run the same
command again when the time is over: it puts the change back. `wskit doctor`, run by an
administrator, shows the same under `doctor.safety_timer`.

## If you do not get in

Wait until the time is over, and connect again. If that does not work either, log
in at the machine itself:

1. Run `sudo /opt/agent-workstation-kit/bin/wskit disarm`. When the time is over
   and the change is not back yet, this puts it back at once.
2. If a program hangs and the change does not go back, start the machine again
   with `sudo shutdown -r now`. The first check after the start puts it back.
3. If the message says that the folder of the timer cannot be opened, move the
   folder away. The next check makes a new one and puts the change back, unless you
   had confirmed it.

   | System | Folder |
   |---|---|
   | Ubuntu | `/var/lib/agent-workstation-kit/safety-timer` |
   | macOS | `/Library/Application Support/agent-workstation-kit/safety-timer` |

   ```bash
   sudo mv FOLDER FOLDER.broken
   ```

## What it leaves on the machine

While a change waits, the system has one job for it. The job is removed when the
change is confirmed or back.

| System | Job |
|---|---|
| Ubuntu | `/etc/systemd/system/wskit-safety-timer-RUN.timer` and `.service` |
| macOS | `/Library/LaunchDaemons/dev.agent-workstation-kit.safety-timer.RUN.plist` |

The folder of the timer stays. It holds how the last change ended. During a change
it also holds a copy of `wskit`, so an update cannot change the program that puts
things back. The system checks that copy before each use. On a Mac, `job-errors.log` in
this folder holds what a check wrote when it could not work.

The design is in [ADR 0005, section 6](design/setup-architecture.md).
