# Parts that `wskit` can apply

[Documentation home](README.md)

Generated from the files in `registry/parts/`. Change those, then run `make generate`.

## For one account

Run them as that account, not as root.

| Part | On Ubuntu | On a Mac |
|---|---|---|
| [`packages-user`](packages-user.md) | Changes nothing and says so. The programs come with the part `packages`. | Installs the missing programs of `config/packages.toml` with Homebrew, in the versions that Homebrew offers on that day. An undo leaves them installed. It needs the baseline, and Homebrew must already be installed. |
| [`shell`](shell.md) | Adds one marked block to `~/.zshrc` and writes the plugin list `~/.zsh_plugins.txt`. | The same. |
| [`git-identity`](git-identity.md) | Sets the name and the email address that Git writes into commits: one file of the kit, and one marked block in `~/.gitconfig` that makes Git read it. Both values come from the file of `--config`. | The same. |
| [`runtimes`](runtimes.md) | Writes two files of mise and lets mise install the pinned Node.js. Installs mise first if the account has none. An undo leaves mise installed. | The same, but mise must already be installed. It comes from Homebrew, with the part `packages-user`. |
| [`tools`](tools.md) | Writes one file of mise and lets mise install the exact versions of `config/mise.toml`, among them `gh`, `glab`, Codex and Claude Code. Adds the lines for Git LFS to `~/.gitconfig` if they are missing. An undo leaves the tools in the folder of mise. mise must already be installed, for example by the part `runtimes`. | The same. |
| [`agent-settings`](agent-settings.md) | Asks once who uses the login, and sets up Claude Code, Codex, Grok and `agy` for it. They run commands without a question first only in a login that agents alone use. In a GNOME desktop session it also turns off notifications on the lock screen and those of the GNOME settings daemon. | Asks the same question and sets up the same four programs. |
| [`mcp`](mcp.md) | Writes the MCP servers that you choose into the settings of Claude Code, Codex, Grok and `agy`, as far as they are set up. In a login that only agents use, it also turns the claude.ai connectors of Claude Code off. A person signs in to a server in each program. An undo takes out only what it wrote. | The same. |
| [`browser-tunnel`](browser-tunnel.md) | Lets you finish the sign-in of a program on a remote workstation in your own browser. On the workstation, the program prints a command for you. On your own machine, `wskit tunnel auth` opens the sign-in and a tunnel that only this machine can use and that closes itself. `wskit tunnel open` does the same for a page of the workstation. | Only the side of your own machine: the entries for SSH, `wskit tunnel auth` and `wskit tunnel open`. |
| [`workspace`](workspace.md) | Makes `~/workspace` with `projects` and `scratch` in it, or the folders that you name in the file of `--config`. An undo removes only folders that it made and that are empty. It clones no repository yet. | The same. |
| [`agent-placement`](agent-placement.md) | Installs `~/.local/bin/agent-work-shell`. A shell started with it runs in its own group, `agent-work.slice`. If the user's service manager cannot be reached or refuses, the shell starts outside the group and prints a warning. | Installs the same file. A shell started with it runs at a lower priority. macOS has no memory limit for a group. |
| [`runaway-watch`](runaway-watch.md) | Not available. | Installs a watch that stops a runaway build, test or tool program, warns when the disk gets full and lists what it stopped. |
| [`orca`](units/orca.md) | Not available. | Installs the Orca desktop app in the version that you name, starts it at sign-in and checks its terminals. |
| [`audit-agent`](audit-agent.md) | Checks an account in which agents work: asks the parts `shell`, `tools`, `agent-settings` and `mcp` whether they are still in place, and names what is wrong. When all are in place, it writes that into one file. It does not look at sign-ins. | The same. |

## For the whole machine

An administrator runs them with the program at `/opt/agent-workstation-kit/bin/wskit`.

| Part | On Ubuntu | On a Mac |
|---|---|---|
| [`baseline`](units/baseline.md) | Records the state of the machine before the first change as administrator. | The same. |
| [`packages`](packages.md) | Installs the missing programs of `config/packages.toml` with `apt`, in the versions that Ubuntu offers on that day. An undo leaves them installed. It needs the baseline. | Does nothing. The programs come from Homebrew, with the part `packages-user`. |
| [`machine-identity`](machine-identity.md) | Sets the host name and the pretty name, and adds one marked block with the host name to `/etc/hosts`. | Sets the host name, the computer name and the name in the local network. |
| [`accounts`](accounts.md) | With separate accounts: checks that the account of the agents, those of the people and the two groups for the use of the agent account are there, that the groups hold exactly the named members, that only its owner can open each home folder, and that the rule for polkit is in place. It makes and changes none of them: an administrator sets them up by hand. Its apply writes only its own record. | The same without the rule for polkit, and no access list of a home folder may let somebody else in. |
| [`agentctl`](agentctl.md) | With separate accounts: installs the command `agentctl` and a rule for sudo. The people in the two groups of `accounts` then work in the account of the agents or watch it, without administrator rights. Programs of that account go on without a sign-in. | Not available. |
| [`workloads`](workloads.md) | As an administrator: installs Podman with the command `docker`, Chromium and Xvfb, and checks that the account of the agents has the user numbers that its containers need. An administrator gives them by hand. Containers get no administrator rights. An undo leaves the programs installed. | As the account of the agents: writes one file with which Colima starts at the sign-in. The programs come with `packages-user`. An undo leaves the virtual machine of Colima. |
| [`firewall`](firewall.md) | Turns on UFW. It opens SSH on the private network, and the connection that you use now stays open. Your own rules stay. It stops Avahi, or lets it answer only on the network cards that you name. It needs the baseline and runs under the safety timer. | Turns on the application firewall and its stealth mode. This firewall knows no networks, so SSH stays reachable from every network. It needs the baseline and runs under the safety timer. |
| [`ssh`](ssh.md) | Lets only the administrator and the named people in over SSH, only with a key, and turns the SSH server on. The account of the agents cannot come in. The preview stops if an administrator would lose the way in. It runs under the safety timer. | The same with Remote Login. The port is always 22. |
| [`mesh-vpn`](mesh-vpn.md) | Turns on the service of Tailscale and says whether the private network is up. A person installs the program and signs in. The undo stops the service only after a person has ended the connection. It needs the baseline. | The same for the service without the app. With the app of Tailscale it changes nothing and says so. |
| [`remote-desktop`](remote-desktop.md) | Opens a NoMachine server that you installed, on the private network only. The kit does not install one, and without one the part is not set up. It needs the part `firewall` and runs under the safety timer. | Does nothing. Use Screen Sharing in the System Settings. |
| [`vpn`](vpn.md) | Connects to your office with strongSwan and sends only the traffic to the addresses of the hosts that you name through it. You write the gateway and your sign-in yourself. It goes back by itself unless you confirm it at the machine. | You add the connection in System Settings. The kit keeps the names of your hosts and checks whether their routes go through a tunnel. |
| [`resource-limits`](units/resource-limits.md) | Puts one limit around all agent work of one account: memory, processor, tasks and swap. The system and the desktop keep a reserve. It also moves `/tmp` to the disk and warns when a disk is almost full. It needs the baseline. | Not available, because macOS has no memory limit for a group of programs. |
| [`indexing`](units/indexing.md) | Not available. | Leaves the folders with projects out of the search of macOS. The kit names the folders, checks the list and records the state from before; a person adds and removes them in System Settings. It needs the baseline. |
| [`power`](units/power.md) | Not available. | On a Mac that stands in one place: turns off sleep on wall power, and turns on starting again after a power failure. It needs the baseline. |
| [`snapshots`](snapshots.md) | Takes a read-only snapshot of a file system with btrfs or ZFS, from which a person can copy files back. On another file system, such as ext4, it changes nothing and says so. It needs the baseline. | Not available. |
| [`doctor`](doctor.md) | Asks every part how it is, warns before the support of the system ends, and names crash reports. It changes nothing. It also runs without an administrator, and then names the parts that it cannot check. | The same, without the crash reports. |

## Not proven yet

- `packages-user`: That the real Homebrew installs the whole list. The automated tests use a stand-in for `brew`.
- `packages`: That the real `apt` installs the whole list and that remote login and the service of strongSwan stay off meanwhile. The automated tests use a stand-in for `apt`.
- `machine-identity`: The names after a restart, and a restart of an Ubuntu whose `/etc/hosts` cloud-init writes.
- `accounts`: The check of accounts, groups and home folders on a real Ubuntu and a real Mac.
- `accounts`: On a Mac: the access lists of home folders as the real `ls -led` shows them.
- `agentctl`: The rule with the sudo of a real Ubuntu, and a session from the start to the end.
- `agentctl`: Whether the programs of the agent account run after a restart without a sign-in.
- `workloads`: On Ubuntu: the installation with the real `apt`, and a container that the account of the agents starts.
- `workloads`: On a Mac: a start of Colima at the sign-in and its stop at the sign-out. A virtual machine cannot show them.
- `firewall`: UFW and Avahi on a real Ubuntu, and the version of UFW in Ubuntu 26.04.
- `firewall`: Whether a UFW rule limits anything on the interface of Tailscale. By the source of Tailscale it may not.
- `firewall`: The application firewall on a real Mac, and the words of `socketfilterfw` before macOS 27.
- `ssh`: A real login over the private network after the change, and the way back when nobody confirms.
- `ssh`: That open connections go on when the SSH server restarts, and when macOS turns Remote Login off.
- `ssh`: That the SSH server of a real machine refuses the account of the agents.
- `ssh`: A port that somebody gives `ssh.socket` in systemd itself. The part looks only at the settings of the SSH server.
- `mesh-vpn`: A real sign-in, and that `verify` then says that the network is up.
- `mesh-vpn`: Whether a UFW rule limits anything on the interface of Tailscale. By the source of Tailscale it does not.
- `mesh-vpn`: Whether Ubuntu offers Tailscale itself.
- `mesh-vpn`: The service on a real Mac.
- `remote-desktop`: Everything with a real NoMachine server. The tests use a stand-in for it: files, a package and a service, without a connection. A real connection is tried on the first machine that has a licensed server.
- `remote-desktop`: The name of the service. The guide of the maker does not have it, so the part stops where systemd does not know `nxserver.service`.
- `remote-desktop`: Whether a UFW rule limits anything on the interface of Tailscale. By the source of Tailscale it may not.
- `vpn`: A connection to a real gateway, with a real sign-in, for both kinds of connection.
- `vpn`: That a host is reached through the VPN, and that nothing goes out unprotected over its routes while the VPN is down. After each start of an Ubuntu machine, traffic can go out without the VPN until the kit has set the routes.
- `vpn`: On a Mac, a route through a connection from System Settings.
- `runtimes`: On Ubuntu: that the real installer of mise runs through this part on a new account. The automated tests use a stand-in for it.
- `tools`: That the real mise installs the whole list through this part. The automated tests use a stand-in for mise.
- `mcp`: That the four agent programs read the entries. The tests check only the files.
- `mcp`: Every sign-in, above all that to GitHub.
- `mcp`: A write by a running Claude Code at the same moment.
- `browser-tunnel`: A real sign-in, in a real browser, between two real machines.
- `browser-tunnel`: That systemd and launchd end the real `ssh` at the time limit, after a crash and at the sign-out. The tests use a stand-in for `ssh` and for both service managers.
- `browser-tunnel`: On a Mac, that the tunnel of a sign-in closes by itself when a connection to it was made and has ended. It reads the connections with `netstat`, and the tests use a made-up list. If that does not work, the tunnel stays open until Ctrl-C or its time limit.
- `browser-tunnel`: A tunnel while the machine sleeps.
- `resource-limits`: The limits on a real machine: the reload of an open session, agent work that asks for more memory than there is, and the state after a restart. The tests use a made-up Ubuntu.
- `agent-placement`: The memory limit for the group on Ubuntu comes from the part `resource-limits`. Without it the group has none.
- `indexing`: The real form of the list Search Privacy, also when it is empty, and that a terminal without Full Disk Access can read it as administrator.
- `indexing`: That the search of a real Mac forgets the files of an added folder.
- `power`: A real power cut and the start after it. A virtual machine cannot show them.
- `snapshots`: A snapshot on a real disk with btrfs or ZFS. The tests use a made-up Ubuntu.
- `audit-agent`: The check with the real mise and the real agent programs. So far only a stand-in for mise has answered.
- `audit-agent`: That the agents can sign in and work. The check does not look at sign-ins.
