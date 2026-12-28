# Set up your first Ubuntu machine: what is different from the Mac

[Documentation home](../README.md) · [First Mac mini](first-mac-mini.md) · [Day-zero Linux](day-zero-linux.md)

Follow [the page for the Mac mini](first-mac-mini.md) and read this page beside it.
Only the differences are here. Where a step is not named, it is the same.

> **Nobody has followed this page on a real Ubuntu machine yet.** Every command here
> is **not tried yet** in this order. The page says so where the repository has no
> answer. Ask there; do not guess.

The same rules count: no important work on the machine, do everything at its own
screen, and never type your password into an agent program.

## Before you start

- **A machine with Ubuntu Desktop 24.04 LTS.** The Kit's guides were written for
  this version. Ubuntu Server is not covered.
- **An installer on a USB stick** whose checksum you compared with Ubuntu's page.
- **Step 10 can limit the memory of all agents together.** A Mac cannot do that. It
  needs the Kit's older scripts in `/opt`, and these must be put there **before**
  step 9.2. It is more work, and you need a private fleet folder for it. Decide now;
  see [the memory limit](#the-memory-limit-for-agents).

## Differences in each step

### 1 and 2. Installation, updates, disk encryption

- **Turn on disk encryption in the Ubuntu installer.** Do it there, because this page
  has no way to turn it on later. Store the password for the disk outside this
  machine. It is the first thing that you type after each start.
- Create the first account in the installer. It is an administrator.
- For updates, run these lines and restart. Repeat until nothing is left:

  ```sh
  sudo apt-get update
  sudo apt-get upgrade
  ```

- Leave Secure Boot on. See [day-zero Linux](day-zero-linux.md), sections 3 and 4.

### 3. Who uses the login

The question and the answers are the same. For "agents only", make a second account
without administrator rights in Ubuntu's settings. The repository does not describe
the menus. `id -nG ACCOUNT` must show neither `sudo` nor `docker`.

### 4. Name of the machine

```sh
sudo hostnamectl set-hostname NAME
hostnamectl --static
```

Look at the file `/etc/hosts` too. If the old name is in it, an administrator
replaces only that name with the new one.

### 5 and 6. Basic programs

There is no Homebrew and no `xcode-select`. Ubuntu's own `apt` installs the
programs:

```sh
sudo apt-get install apt-transport-https build-essential ca-certificates curl git git-lfs \
  gnome-keyring gnupg jq python3 rsync shellcheck tmux ufw unattended-upgrades unzip zip zsh htop
mkdir -p -m 0700 ~/setup/installers
```

- **These programs have no fixed version.** `apt` installs the version that Ubuntu
  offers on that day. `mise` below has a fixed version and a fixed checksum.
- **Two programs of the Kit's list are left out on purpose:** `openssh-server`,
  because remote login stays off, and `fail2ban`, which protects remote login.
- **`gh` and `glab` are missing.** The Kit installs them on Ubuntu only through an
  older script, and that script writes the same file as `runtimes` in step 10. Use
  the page of [`gh`](https://cli.github.com) or `glab` for your system.
- **`mise` comes from the Kit,** after you downloaded the Kit in step 9.1. The first
  line shows what it would do:

  ```sh
  cd ~/setup/agent-workstation-kit
  python3 scripts/install-mise.py --baseline
  python3 scripts/install-mise.py --baseline --apply
  ```

  You see `PASS installed mise` with its version, `2026.12.7`. The script compares the
  download with the SHA-256 in `config/mise-bootstrap.toml`; it checks no signature.

  Other answers:

  - `NO-OP existing mise matches approved SHA-256`: the right one is there already.
    Go on.
  - `this account has no right to run it`, or `other accounts may write into` a folder:
    run the `chmod` command at the end of the line. Then run the last line above again.
  - `existing mise differs from the approved binary; no automatic replacement or
    downgrade`: another version lies in `~/.local/bin`. Run `mise --version`. If it
    prints `2026.8.0` or later, keep it and go on; step 10 needs no newer one.
    Otherwise move it away, and run the last line above again:

    ```sh
    mv ~/.local/bin/mise ~/setup/installers/mise-old
    ```
  - `mise already exists elsewhere on PATH; preserve it and review a single installation
    method`: another program installed one. `command -v mise` prints where it is. If
    `mise --version` prints `2026.8.0` or later, keep it and go on. Otherwise remove it
    with the program that installed it, for example `sudo apt-get remove mise`, open a
    new window, and run the last line above again.
- Chrome, Visual Studio Code and Ghostty: the repository has no simple step for them
  on Ubuntu. They are not needed for the Kit.

### 7. Firewall on, remote login off

**Do it at the machine's own screen.** First look whether remote login is there:

```sh
systemctl is-active ssh.service ssh.socket
```

You must see `inactive` twice. If one line says `active`, turn both off:

```sh
sudo systemctl disable --now ssh.service ssh.socket
```

Then turn the firewall on:

```sh
sudo ufw default deny incoming
sudo ufw default allow outgoing
sudo ufw default deny routed
sudo ufw enable
sudo ufw status verbose
```

**You see:** `Status: active` and `deny (incoming)`. Under it there must be no line
with `ALLOW IN`. Restart once and look at both again.

**If not:** a line with `ALLOW IN` lets somebody in. Ask who needs it before you
remove it.

**Do not run** `scripts/harden-remote-access-linux.sh`. It is made for machines with
remote access, needs Tailscale, and turns remote login **on**.

### 8. Agent programs and the agent manager

- **The settings in 8.2 are the same,** with the same files. So is the test in step
  11. Do not leave it out.
- The installers of Claude Code, Codex, Grok and `agy` are the same for Linux.
- **The date of 29 December in 8.3** does not matter with `mise` 2026.12.7 from the
  Kit: this version holds nothing back when a version is named exactly.
- `agy` has its mode `auto` only where its protected area for commands works. On
  some Linux machines it does not, and `agy` then asks by itself. Set the mode all
  the same.
- **Orca:** the Kit does not install it on Linux, and the repository has no steps for
  it. Use its [release page](https://github.com/stablyai/orca/releases).
  `ditto` and `spctl` exist only on a Mac.

### 9. Install the Kit program

- **9.1** is the same. The line starts with `Verified wskit-linux-amd64`, or with
  `wskit-linux-arm64` on an ARM processor.
- **9.2** has other commands. Take the checksum from the row for your processor:

  ```sh
  sudo install -d -o root -g root -m 0755 /opt/agent-workstation-kit /opt/agent-workstation-kit/bin
  sudo install -o root -g root -m 0755 ~/.local/bin/wskit /opt/agent-workstation-kit/bin/wskit.new
  printf '%s  %s\n' SHA256 /opt/agent-workstation-kit/bin/wskit.new | sha256sum --check --strict -
  ```

  Only if the last line ends with `OK`:

  ```sh
  sudo mv -f /opt/agent-workstation-kit/bin/wskit.new /opt/agent-workstation-kit/bin/wskit
  ls -ld / /opt /opt/agent-workstation-kit /opt/agent-workstation-kit/bin /opt/agent-workstation-kit/bin/wskit
  sudo /opt/agent-workstation-kit/bin/wskit version
  ```

Now install `mise`, as under 5 and 6.

### 10. Run the Kit parts

| Part | On Ubuntu |
|---|---|
| `baseline`, `git-identity`, `runtimes`, `workspace` | The same |
| `power` | Leave it out. It is for a Mac only |
| `shell` | It sets up the command line `zsh`, and Ubuntu starts `bash`. Type `zsh` in a new terminal to use it |
| `agent-settings` | The same question. It also turns two notifications of the desktop off |
| `agent-placement` | The same commands. In a new terminal of Orca, `cat /proc/self/cgroup` must show `agent-work.slice` |
| `runaway-watch` | Leave it out. The command refuses with status 2 |
| `resource-limits run` | It works, but it starts each job at once and does not wait |

**Without the memory limit below, nothing on Ubuntu stops agents that use all the
memory.** `agent-work.slice` alone has no limit.

#### The memory limit for agents

An older script of the Kit sets it. It runs only from `/opt`, and only if you
followed [section 10 of day-zero Linux](day-zero-linux.md#10-stage-approved-privileged-code)
before step 9.2. Those steps stop if the folder in `/opt` exists already.

**Login:** administrator. Replace `ACCOUNT` with the login in which the agents run.
The first line only shows the limits:

```sh
sudo /bin/bash /opt/agent-workstation-kit/scripts/apply-resource-policy-linux.sh --agent ACCOUNT
sudo /bin/bash /opt/agent-workstation-kit/scripts/apply-resource-policy-linux.sh --agent ACCOUNT --apply
```

**If you leave it out,** run only one heavy job at a time, and stay at the machine
while agents work.

### 12. Backup

There is no Time Machine, and the repository names no program for a backup on Ubuntu.
Choose one with the person who looks after your machines. The rule is the same: no
work on the machine until you brought one file back from the backup.

### 13. Check

- `./scripts/validate-host.sh` without `sudo` checks only whether programs are there.
  These lines are normal: `FAIL` for `docker`, `podman`, `chromium-browser`, `Xvfb`,
  `bun`, `pnpm` and `herdr`, for each program that you left out, and
  `FAIL Linux security validation requires root`.
- Do not take its full check with `sudo` as a measure for this machine. It demands
  remote login and Tailscale, which you left out.
- Look at the disk encryption yourself. This must show a line with `crypt`:

  ```sh
  lsblk -o NAME,TYPE,MOUNTPOINTS
  ```

- `wskit doctor` looks for reports of crashed programs. It must name none.

### 14. Test one cold start

`wskit power comeback` is for a Mac only. Do the test by hand: shut down, disconnect
the power, wait a minute and connect it. If the machine should start by itself after a
power failure, that is a setting in its firmware; the Kit does not change it. Type the
password for the disk, sign in, and check:

```sh
sudo ufw status
systemctl is-active ssh.service ssh.socket
```

You must see `Status: active`, and `inactive` twice.

### 15. How to undo

The order and the commands are the same, without `runaway-watch` and `power`. The rule
about the agent programs is the same too: after the undo in a login for agents only,
the programs do **not** ask by themselves.

- **The memory limit,** before you remove the Kit from `/opt`. The first line only
  shows the undo:

  ```sh
  sudo /bin/bash /opt/agent-workstation-kit/scripts/apply-resource-policy-linux.sh --agent ACCOUNT --revert
  sudo /bin/bash /opt/agent-workstation-kit/scripts/apply-resource-policy-linux.sh --agent ACCOUNT --revert --apply
  ```

- **`baseline`:** the same commands.
- **The Kit program:** if the older scripts are in `/opt/agent-workstation-kit`, leave
  that folder and remove only the program and the folder `bin`.
- **The last way** is to install Ubuntu again. It deletes everything on the machine.

## Sources

[Day-zero Linux](day-zero-linux.md), [Linux setup](../02-linux-setup.md),
[install the program](bootstrap-wskit.md), [security and resources](../07-security-and-resources.md),
[agent placement](../agent-placement.md), and the modes of
[`agy`](https://antigravity.google/docs/cli/modes), read on 23 December 2026.
