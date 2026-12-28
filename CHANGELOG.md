# Changelog

All notable changes to this project are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses
[Semantic Versioning](https://semver.org/spec/v2.0.0.html). Before 1.0, a minor
version may change interfaces while live-machine evidence is incorporated.

Do not add entries here in a pull request. Each one adds its own file under
[changelog.d/](changelog.d/README.md), and the release moves those entries here:
see [docs/maintenance/releasing.md](docs/maintenance/releasing.md).

## [Unreleased]

## [1.0.0-rc.1] - 2026-12-26

**This is a release candidate and not 1.0.0.** It is published so that the whole way can
be tried on new machines before 1.0.0. Anything in it can still change.

**What this version is.** `wskit` sets up a machine on which AI coding agents work: Ubuntu
24.04 and 26.04, and a Mac with Apple silicon and macOS 26 or 27. It shows a change before
it makes it, checks the result, and can undo it. An undo leaves some things in place, such
as installed programs.

**No real Mac has run this version, and no real Ubuntu machine has run all of it.** The
lists below name each open point. Use this version on a machine that you can set up again,
and have a backup.

**Where it has been tried**

| Where | Result |
|---|---|
| Ubuntu 26.04 in a virtual machine | An earlier build, on 24 December 2026, with only five parts: `baseline`, `shell`, `runtimes`, `agent-placement` and `agent-settings`. After about 207 forced stops and 8 power cuts, no file of a person was lost. The run gave 23 findings, and each one is repaired or written down. The release page says whether this version ran there, which parts ran and what was found |
| Ubuntu 24.04 in a virtual machine | The release page says whether this version ran there, which parts ran and what was found |
| macOS in a virtual machine | The release page says whether this version ran in a virtual Mac, which parts ran and what was found |
| Ubuntu on a physical machine | Not yet |
| A real Mac | Not yet |

**Which parts can be applied**

All 29 parts can be used in this version. Some are only for Ubuntu or only for a Mac.

A part marked "administrator" changes the whole machine, and an administrator runs it with
the program in `/opt/agent-workstation-kit/bin`. The other parts belong to one account.
`docs/parts.md` has the details of each part.

| Part | Who runs it | On Ubuntu | On a Mac |
|---|---|---|---|
| `baseline` | Administrator | Records the state of the machine before the first change | The same |
| `packages` | Administrator | Installs missing programs with `apt` | Nothing. See `packages-user` |
| `packages-user` | Owner of Homebrew | Nothing. See `packages` | Installs missing programs with Homebrew |
| `machine-identity` | Administrator | Sets the names of the machine | The same |
| `accounts` | Administrator | Checks the account of the agents, those of the people, two groups and the rights of the home folders. An administrator makes them by hand | The same |
| `agentctl` | Administrator | Lets named people work in the account of the agents, or watch it | Not available |
| `workloads` | Administrator on Ubuntu, account of the agents on a Mac | Installs Podman, Chromium and Xvfb | Starts Colima at the sign-in |
| `mesh-vpn` | Administrator | Turns on the service of Tailscale. A person installs it and signs in | The same without the app. With the app it changes nothing |
| `firewall` | Administrator | Turns on UFW and lets SSH in from the private network | Turns on the application firewall, which cannot tell networks apart |
| `ssh` | Administrator | Lets only named people in, only with a key, and not the account of the agents | The same with Remote Login |
| `remote-desktop` | Administrator | Opens a NoMachine server that you installed, on the private network | Nothing. Use Screen Sharing |
| `vpn` | Administrator | Sends the traffic to the hosts that you name through the VPN of your office | You add the connection. The kit checks the route to each host |
| `shell` | Each account | Adds one block to `~/.zshrc` and writes a list of plugins | The same |
| `git-identity` | Each account | Sets the name and the address that Git writes into commits | The same |
| `runtimes` | Each account | Lets mise install one exact version of Node.js. Installs mise if it is missing | The same, but mise must be there |
| `tools` | Each account | Lets mise install exact versions of the tools, among them `gh`, `glab`, Codex and Claude Code | The same |
| `agent-settings` | Each account | Asks once who uses the login, and sets up Claude Code, Codex, Grok and `agy` for the answer | The same |
| `mcp` | Each account | Gives Claude Code, Codex, Grok and `agy` the same MCP servers, which you choose. A person signs in to each server | The same |
| `browser-tunnel` | Each account | Lets a person finish the sign-in of a program on a remote workstation in the browser of their own machine | Only the side of the person's own machine |
| `workspace` | Each account | Makes the folders for projects. It clones no repository | The same |
| `agent-placement` | Each account | Starts agent shells in a group of their own | Starts agent shells at a lower priority |
| `runaway-watch` | Account of the agents | Not available | Stops a build or test program that uses too much memory or processor time |
| `orca` | Each account | Not available | Installs the Orca app in the version that you name |
| `audit-agent` | Account of the agents | Checks whether `shell`, `tools`, `agent-settings` and `mcp` are still in place, and writes a good result into one file. It does not look at sign-ins | The same |
| `resource-limits` | Administrator | Puts one limit for memory and processor around all agent work | Not available. macOS has no such limit |
| `indexing` | Administrator | Not available | Names the project folders that a person takes out of the search, and checks the list |
| `power` | Administrator | Not available | On a Mac that stands in one place: no sleep on wall power, and a start after a power failure |
| `snapshots` | Administrator | Takes a read-only snapshot of a disk with btrfs or ZFS | Not available |
| `doctor` | Everybody | Asks every part how it is. Changes nothing | The same |

Two commands help with tests. `wskit resource-limits run` starts a heavy job on a Mac only
when there is memory for it. `wskit repository-test` runs the full test of a repository and
keeps the result.

**How to install**

1. Take a checkout of the tag of this release from a source that you trust.
2. Run `./scripts/bootstrap.sh`. It shows what it would do and must name the same tag.
3. Run `./scripts/bootstrap.sh --apply`. It downloads the program for your system,
   compares it with `SHA256SUMS` of the release and installs it for your account.
4. For the parts of the administrator, put the program into
   `/opt/agent-workstation-kit/bin` by hand. The commands are in
   `docs/runbooks/bootstrap-wskit.md`, under "Install it for administrator steps".
5. Run `wskit setup`. It lists every part and changes nothing.
6. Run `wskit setup --apply` in a terminal. It applies the parts of your account. `wskit`
   never calls `sudo` itself, so it only prints the command for the parts of the machine.
7. Run that command: `sudo /opt/agent-workstation-kit/bin/wskit setup --apply`. Setup shows
   the preview of each part of the machine and asks for its approval value.
8. Go on with the command that setup prints at its end. If it stops for a step that you must
   do, do the step and start the same command again. It goes on where it stopped. The page
   is `docs/setup.md`.

Without a file for `--config`, `wskit` plans the machine of one person. For a machine on
which agents work in an account of their own, write `purpose = "agent-host"` into that file,
and give it to every `wskit setup` command.

**Before an update from 1.0.0-alpha.1**

1. Close the programs that write your shell startup files, and all agent programs.
2. Copy the state folder to a safe place. It is
   `$XDG_STATE_HOME/agent-workstation-kit` if that variable was set, otherwise
   `~/.local/state/agent-workstation-kit`.

Then update, in this order:

3. Install this version as above. `scripts/bootstrap.sh` replaces the program that it
   installed before, and keeps one that somebody else put there.
4. Run `wskit resume --restore-only`. It changes nothing. If it says that no run was
   interrupted, go on. If it names one, first do the steps that it shows.
5. If the preview of a part says that others can write in a folder, run the `chmod`
   command that it names.
6. On Ubuntu with GNOME, if 1.0.0-alpha.1 changed the two notification settings: run
   `wskit agent-settings revert` and then the command that it shows. The older version did
   not record the state from before. Until you undo it, an answer in point 8 changes
   nothing.
7. Run `wskit agent-placement apply` and then the same with `--apply`. Until then you keep
   the old block in your startup files. With that block, a damaged
   `~/.local/bin/agent-work-shell` can end each login. If agents have the account for
   themselves, add `--topology separate` to both commands.
8. Run `wskit agent-settings apply` and say who uses the login. Until then the agent
   programs keep their settings.

These things are different after the update:

- **Exported plans:** an older export is refused. Export the plan again.
- **Undo in scripts:** `wskit agent-placement revert` and `wskit revert --to baseline` need
  `--approve-plan` with the value from the preview.
- **Back to 1.0.0-alpha.1:** undo your changes with this version first. The older one
  cannot read the new journal.
- **If you also use the older setup scripts:** they now install exact versions, and they do
  not replace your `~/.config/mise/config.toml`. Merge the new list by hand. On a Mac they
  use Colima and no longer OrbStack. An installed OrbStack stays.

**How to undo**

1. Save your work outside the machine, and close the agent programs.
2. Preview the undo of a part, for example `wskit shell revert`. It changes nothing, and it
   names what goes, what stays and the command that does it.
3. Undo a part before the one that it needs, for example `ssh` before `firewall`. Undo
   `baseline` last. If you undo one for the machine and keep a part that depends on it, that
   part waits, and its preview names the check that comes first
   ([after an undo](docs/setup.md#after-you-undo-a-part)).
4. For all parts of one account, use `wskit revert --to baseline`. It does nothing as root,
   and for `orca` it names a command of its own.
5. After the undo of `agent-settings`, look at the mode of each agent program before you
   use it. The settings from before are back, and some programs then run commands without a
   question.
6. Remove the program only when everything is undone, because the undo needs it.

If somebody changed a file after `wskit` wrote it, the undo does not replace it. It names
the file, or takes only the lines of the kit out.

These things stay after an undo:

- programs from `apt` and Homebrew, mise and the tools that it installed;
- containers, the virtual machine of Colima, and snapshots;
- every account with its home folder and its rights, every group and every membership, and on
  Ubuntu the rule for polkit of `wskit accounts`;
- project folders that are not empty;
- Tailscale with its sign-in, the file with your sign-in for the office VPN, and the
  connection in the System Settings of a Mac;
- folders in Search Privacy, until a person removes them;
- empty folders of the kit, and its journal.

**After a crash or a power cut**

Each file is the old or the new version, and none is half written.

- **For the parts of one account,** `wskit` does not put files back by itself.
  `wskit resume --restore-only` changes nothing. It names the saved copies with their
  folder and shows the steps, with a command for each file that is not as it was before
  the run. You run the commands by hand. Until you have done the steps, the parts that
  write files stop with exit status 4. The steps are also in
  `docs/runbooks/converge-existing-host.md`, step 3.
- **For the parts of the machine,** the preview of the same part says that a run was
  interrupted and shows an approval value. With this value the command puts back what the
  run changed. See `docs/units/power.md`, under "After an interruption".
- **An encrypted Mac** must be unlocked by a person, who then signs in. Until then no agent
  works.

**When a change can shut you out.** `ssh`, `firewall`, `remote-desktop` and, on Ubuntu,
`vpn` start a safety timer. Confirm the change within 10 minutes over a new connection, for
`vpn` at the machine itself. Otherwise the machine goes back by itself, at most half a
minute later. The page is `docs/safety-timer.md`. Do not count on it alone: keep a way to
the screen of the machine.

**What no real Mac has shown yet**

A virtual Mac does not count here. The release page says whether this version ran in one.

- The whole way: from a new Mac to all parts with the two commands of `wskit setup`, and
  back with the undo.
- The installation of the program, for an account and for the administrator.
- `baseline`: the record of the Mac, and its undo.
- `packages-user`: that Homebrew installs the whole list.
- `runtimes` and `tools`: that mise installs every version through these parts.
- `shell`, `git-identity` and `workspace` in the account of a person.
- `agent-settings`: that each agent program asks, or does not ask, as set. Also whether
  `agy` keeps its mode at the first start.
- `mcp`: that the four agent programs read the entries, and every sign-in to a server.
- `audit-agent`: the check with the real mise and the real agent programs.
- `browser-tunnel`: a real sign-in in a real browser, that the tunnel closes by itself after
  it, that launchd ends the real `ssh`, and a tunnel while the Mac sleeps.
- `agent-placement` and `orca`: the lower priority in the terminals of Orca, and the start
  of Orca at the sign-in.
- `runaway-watch` and heavy jobs when memory is really short.
- `machine-identity`: the names after a restart.
- `accounts`: the check of accounts, groups and home folders.
- Disk encryption beside the account of the agents, and who can unlock the disk.
- `power`: that the Mac stays awake, the start after a power cut, and what a person must do
  until the agents run again.
- `indexing`: the form of the list Search Privacy, also when it is empty. That an
  administrator can read it without Full Disk Access. That the search forgets the files.
- `workloads`: a container with Colima, its start at the sign-in and its stop at the
  sign-out.
- `mesh-vpn`: the service on a Mac, a real sign-in, and that `verify` then says that the
  network is up.
- `firewall`: the application firewall with a connection from outside, and the words of its
  program before macOS 27.
- `ssh`: a login over the private network after the change, open connections when Remote
  Login goes off, and that the account of the agents stays out.
- The safety timer: that a change goes back without a confirmation, also after a restart,
  and that a login at the screen counts as a new connection.
- `vpn`: a connection to a real gateway, and a route through a connection of the System
  Settings.
- The speed and the picture of Screen Sharing.
- An apply or an undo that a real power cut ends.
- `doctor` with all parts in place.
- A portable Mac: battery, lid, changing networks, and disk encryption. `wskit setup` says
  this before the first change.

**What no real Ubuntu machine has shown yet**

A virtual machine does not count here. The release page says whether this version ran in
one.

- The whole way with the two commands of `wskit setup`, and back with the undo.
- `packages` and `workloads`: that `apt` installs the whole list, that remote login and the
  service of strongSwan stay off meanwhile, and a container that the account of the agents
  starts.
- `runtimes` and `tools`: the installation with the real mise on a new account.
- `audit-agent`: the check with the real mise and the real agent programs.
- `browser-tunnel`: a real sign-in between two machines, and that systemd ends the real
  `ssh` at the time limit, after a crash and at the sign-out.
- `accounts`: the check of accounts, groups and home folders.
- `machine-identity`: the names after a restart, also where cloud-init writes `/etc/hosts`.
- `agentctl`: the rule with the real sudo, a session from the start to the end, and whether
  the programs of the agents run after a restart without a sign-in.
- `resource-limits`: agent work that asks for more memory than there is, and the state
  after a restart.
- `snapshots`: a snapshot on a real disk with btrfs or ZFS.
- `firewall`, `ssh` and the safety timer: a login over the private network after the change,
  that the account of the agents stays out, and the way back when nobody confirms.
- `remote-desktop`: everything with a real NoMachine server, also its speed and picture.
- `mesh-vpn` and `vpn`: a real sign-in, and that a host is reached through the VPN.
- An installation that is cut off and goes on, while an administrator keeps the way in over
  SSH.
- Ubuntu 24.04: no real machine with it has run this version.
- A new installation of Ubuntu, disk encryption, and the unlock after a restart.

**Known limits**

- **Preview first, with one exception:** a command changes the machine only when you add
  `--apply`. The exception is `wskit agent-placement verify --move`: it moves running agent
  processes into the group for agent work at once. On a Mac it lowers their priority.
- **UFW and Tailscale:** do not count on UFW to limit what devices of the private network
  reach. Tailscale adds a rule of its own that can come first. Set these limits in the
  access rules of the private network.
- **The firewall of macOS** decides for each program and knows no networks. SSH stays
  reachable from every network that reaches the Mac.
- **Edits during a run:** do not edit the files that `wskit` writes while it runs. It cannot
  tell such an edit from its own work, so an undo can replace it. `wskit` saves a copy and
  names it. An edit in the moment between the last comparison and the replacement can be
  lost.
- **The shell of your agent manager:** you set it to `~/.local/bin/agent-work-shell` by hand.
  Without that, or without an account that only agents use, agents run outside the group and
  its limit.
- **Versions:** programs from `apt` and Homebrew have the version of the day. Only the tools
  from mise have exact versions.
- **The answer about the login** is taken as it is. `wskit` does not check who signs in. If
  the file with the answer, `login.toml`, is damaged, the commands of `agent-settings` stop
  and change nothing.
- **What `wskit doctor` does not see:** it shows `in-place` for `orca` also when its app is
  gone, and for `agent-settings` also when the question who uses the login is open.
  `wskit orca verify` and `wskit agent-settings status` name these.
- **Office VPN on Ubuntu:** after a start of the machine, a host has no route until the kit
  has set it. That is normally within a minute, and 10 minutes or longer when the first run
  fails, for example without DNS. A new address of a host has no route for up to 10 minutes.
  Without a route, the traffic can go out without the VPN.
- **Snapshots** are no backup. They are on the same disk, and ext4 has none.
- **Fleets:** `wskit` does not read the machine profiles of a private fleet yet. Use the
  setup scripts there. The commands for a fleet and the notices about updates come after
  1.0.0.
- **Commands without a function:** `interview`, `status`, `migrate`, `adopt` and `unmanage`
  change nothing and exit with status 2. `wskit next` names the first step and does not move
  on to the next one. Use `wskit setup`.
- **The check of `audit-agent`** reads the owner and the mode of its record by the name of
  the file, and then opens the file again to read it. Somebody who can already replace a
  file of the account could swap it in between. 1.0.0 takes all three from one open file.
- **Checksums:** they find a damaged download. They do not protect against somebody who can
  change the release itself.

### Added

- `wskit baseline` records the state of a Mac or an Ubuntu machine before the first change as administrator, and can undo that. The preview saves its plan and shows an approval value. Apply and undo need exactly this value and refuse it when there is a newer preview, when it was used, or when the machine changed. An administrator part that `wskit` cannot undo yet is refused with the reason, and nothing changes. The commands are in `docs/units/baseline.md` (TSK-019).
- `wskit browser-tunnel` sets up the sign-in from another computer. On an Ubuntu
  workstation a program that wants to open a browser prints a command for you. On your
  own machine the unit writes the entries for SSH. Preview, apply, verify, status and
  undo work as for every other part (TSK-026).
- `wskit tunnel auth` opens that sign-in in your own browser. If the sign-in needs a
  tunnel, it listens only on your own machine. It closes when a connection to it
  was made and has ended, with Ctrl-C, when the command is gone, and at the time limit.
  `wskit tunnel status` and `wskit tunnel close` show and close tunnels (TSK-026).
- `wskit tunnel open` opens a page of a program on the workstation in your own browser,
  through the same kind of tunnel. It stays open while you use the page, and closes with
  Ctrl-C and at the time limit (TSK-027).
- `wskit resource-limits apply` puts one limit around all agent work of one account on Ubuntu, so that the desktop, SSH and the system stay usable. The preview shows the limits for this machine and why they have this size; `verify` compares them with those in effect; `revert` goes back to the state before the first apply. Options stand under `[resources]` in the file for `--config`. The page is `docs/units/resource-limits.md` (TSK-030).
- `wskit indexing apply` and `wskit indexing plan` help to leave the folders with projects out of the search of macOS. The kit names the folders, checks the list Search Privacy and records which folders were left out before. A person adds them in System Settings, because macOS has no supported command for it. The folders are named once, as `project_folders` under `[indexing]` in the file for `--config`. The steps are in `docs/units/indexing.md` (TSK-033).
- `wskit runaway-watch` installs, checks and removes a watch on a Mac, in the
  account agents use and without administrator rights. The watch stops a
  runaway build, test or tool program and writes down what it stopped, when and
  why; `wskit runaway-watch status` shows the list. Below a floor of free disk
  space it warns and deletes nothing. Its floor for free memory is one eighth
  of the Mac's memory, at most 4 GiB. The guide is `docs/runaway-watch.md`
  (TSK-1021).
- When the whole Mac is short of memory, the watch leaves a job started with
  `wskit resource-limits run` alone for 60 seconds, because that command stops
  the newest heavy job itself. If the shortage lasts longer, or that command no
  longer runs, the watch can stop the job. Its other limits always count
  (TSK-1021).
- The watch program has the options `--disk-floor-action`,
  `--free-memory-floor-gib`, `--heavy-jobs-dir` and `--status-file`
  (`scripts/agent-runaway-watchdog.py`, TSK-1021).
- `wskit tools` lets mise install the exact versions of `config/mise.toml` for one account, on Ubuntu and on a Mac: `gh`, `glab`, Herdr, Python, Bun, pnpm, Codex, Claude Code and both versions of Node.js. During the install mise sees only this list. Afterwards the part compares the versions and starts Claude Code once. The list goes into `~/.config/mise/conf.d/wskit-tools.toml`. The undo removes that file and leaves the tools. Ctrl-C, a closed terminal or a shutdown ends mise, and the file goes. The page is `docs/tools.md` (TSK-1023).
- `wskit tools` adds the lines for Git LFS to `~/.gitconfig` when Git LFS is installed and Git does not know it yet, for this account only. The undo takes out only these lines (TSK-1023).
- `wskit packages-user` installs the missing Mac programs of `config/packages.toml` with Homebrew, as the account that owns Homebrew, after a preview. It neither changes nor updates a program that is there already, also not one in `/Applications` that came without Homebrew. The names of what it installed stand in `~/.wskit-homebrew`. The undo removes that file and leaves the programs. The part needs the baseline. The page is `docs/packages-user.md` (TSK-1024).
- `wskit packages` installs the missing Ubuntu programs of `config/packages.toml` as administrator, after a preview and an approval. It changes no program that is there already and removes none, also not in its undo, which names what stays. `openssh-server` and `fail2ban` come only to a machine with `remote_access = true`, and remote login stays blocked until the part `ssh` turns it on. strongSwan (`charon-systemd` and `strongswan-swanctl`, with `libcharon-extauth-plugins` and `libcharon-extra-plugins` for the sign-in) comes only to a machine whose plan has the part `vpn`, and its service stays blocked until that part turns it on. More packages go into `add` under `[packages]`, and the preview names one that Ubuntu does not offer. The part finishes packages that an interrupted `apt` left half installed, and `status` and `verify` name them and every program that is gone. On a Mac the part does nothing. The page is `docs/packages.md` (TSK-1024).
- `wskit machine-identity` sets the names of a machine and can undo that. On Ubuntu these are the host name, the pretty name and one block in `/etc/hosts`, on a Mac the host name, the computer name and the name in the local network. The options are `hostname`, `pretty_name` and `bonjour_name` in the table `[machine]`. The commands are in `docs/machine-identity.md` (TSK-1027).
- `wskit mcp` gives Claude Code, Codex, Grok and `agy` of one account the same MCP servers, on Ubuntu and on a Mac. `wskit mcp add NAME` and `wskit mcp remove NAME` change one server, and `[mcp] servers` in the file for `--config` names all of them. Without `--apply` they only show the change. Only the entry of a server changes in a settings file. A server that somebody added under the same name stops the change, and an undo leaves what somebody changed since. `wskit` writes no token: a person signs in to a server in each program, and the apply prints the steps. No agent program has read the entries yet, and no sign-in was tested. The page is `docs/mcp.md` (TSK-1028).
- In a login that only agents use, `wskit mcp apply` turns off the connectors of the claude.ai account in Claude Code. In the login of a person they stay as they are, and the preview says so. When agents alone used the login before, the next apply turns them on again, and the preview says that too. `allow_chat_connectors` under `[mcp]` decides it for every login (TSK-1028).
- `wskit mesh-vpn` turns on the service of Tailscale as administrator, after a preview and an approval, and `mesh-vpn verify` says whether this machine is connected to the private network. A person installs Tailscale and signs in; the preview names the command and the lines that it prints. `wskit` never signs in and shows no address, name or ID of the network. The undo brings the service back to how it was. While a connection is up, it changes nothing and asks a person to end it first. The page is `docs/mesh-vpn.md` (TSK-1030).
- `wskit doctor` shows `mesh-vpn` as `waits-for-person` until somebody has signed this machine in, and as `unknown` when nobody can tell how the private network is. It names no address and no name of the network (TSK-1030).
- `wskit agentctl` installs the command `agentctl` on Ubuntu and can undo it. The people in the two groups of `wskit accounts` then open sessions of the agent account or watch them. Nobody gets administrator rights by it. The commands are in `docs/agentctl.md` (TSK-1031).
- `wskit workloads` prepares containers and a browser for the agents. On Ubuntu an administrator installs Podman, Chromium and Xvfb with it, and no container gets administrator rights. It checks that the account of the agents has the user numbers for its containers and gives it none; an administrator sets them by hand. On a Mac the account of the agents starts Colima with it at each sign-in. An undo leaves the programs and the containers. The commands are in `docs/workloads.md` (TSK-1032).
- `wskit restore-points mark-stable` marks a machine on which everything answers as
  `stable`. A person runs it as administrator. It asks the parts for administrators and,
  as the account of the agents, `wskit audit-agent verify`, both live. Without a good
  answer it marks nothing and says why; see `docs/stable-point.md` (TSK-1033).
- `wskit revert --to stable` lists the way back to the mark and changes nothing. It names,
  in the right order, the undo commands of the parts for administrators that were first
  applied after the mark, and a person runs them. It says which parts cannot go back to
  the point, and which options they had at the mark. It also says that after an undo a
  part that stays can wait for a check. The parts of the accounts are not covered
  (TSK-1033).
- Not proven yet for the mark, because it needs a virtual machine: that the check really
  runs as the account of the agents, without the groups of the administrator; that the first group of the account, the only one
  that the check gets, is enough for it; and an account that sets `XDG_STATE_HOME` in its
  own shell, which looks as if it had no apply. In the last two cases no mark is made
  (TSK-1033).
- `wskit audit-agent verify --json`, and that of every other part that compares itself
  with its last apply, names that apply in `last_run` (TSK-1033).
- `wskit audit-agent` checks an account in which agents work. It asks the parts
  `shell`, `tools`, `agent-settings` and `mcp` whether they are still in place, and
  names what is wrong and which command leads on. When all are in place, `apply`
  writes that into one file, which the undo removes. `wskit setup` and
  `wskit doctor` know the part too. It does not look at sign-ins; see
  `docs/audit-agent.md` (TSK-1033).
- `wskit doctor` asks every part of the kit how it is, and names what somebody changed, which step of a person is open, and which command goes on. It warns 90 days before the vendor ends the support of the system. It changes nothing and writes no file. The states and their meaning are in `docs/doctor.md` (TSK-1034).
- `wskit agent-settings` asks once who uses the login, a person or only agents, and sets up Claude Code, Codex, Grok and `agy` for that answer, on Linux and macOS. Agent programs run commands without a question first only in a login that agents alone use. In the login of a person, `wskit` stores the mode in which each program asks, shows it in the preview, and leaves a mode that it did not write. It makes the settings folder of an installed program that never started. No answer, or a run without a terminal, means a person. `--login-used-by` and `[agent_settings] login_used_by` in the file for `--config` give the answer without a question. In doubt the login counts as a person's: a stored answer that no run recorded does not count, and when the answer "agents only" is gone, the next `apply --apply` takes the modes for agents back. When a failed run is put back and a changed settings file with the mode for agents stays, the answer "agents only" stays too and is named with the command that settles it. The engine puts files back in the reverse order of writing, and an undo takes the answer away last. `wskit` leaves a program alone and says so when its settings folder is a link, a setting has a form that it does not know, or its JSON file has a key twice; `apply` then ends with exit code 3. A later change of the answer puts the earlier modes back, and `wskit agent-settings revert` undoes everything. The guide is `docs/agent-settings.md`, and the decision is `docs/decisions/0006-commands-without-questions.md` (TSK-1035).
- `wskit snapshots apply` takes a read-only snapshot of a file system on Ubuntu with btrfs or ZFS. The preview shows its name and the commands; `verify` says whether it is still there; `revert` removes the record of the kit and names the command that deletes the snapshot. On another file system, such as ext4, it changes nothing and says so. Options are `target` and `label` under `[snapshots]` in the file for `--config`. The page is `docs/snapshots.md` (TSK-1036).
- `wskit ssh` lets only the administrator and the named people in over SSH, and
  only with a key. The names come from `[accounts]`, and the account of the agents
  cannot come in. It turns the SSH server on and goes back by itself unless you
  confirm the change over a new connection. The kit writes one file of its own and
  changes none of yours. A key counts only if it is sure to work: the line is a key,
  no option is in the way, and the SSH server may use the file. The preview stops when
  an administrator would lose the way in, when no account has such a key, when another
  file would count instead or keeps a named person out, and when it cannot judge a line
  below a `Match`. `wskit ssh verify` asks the server about each person and the agents,
  for connections from the private network, another network and the machine itself
  (TSK-1038).
- `wskit remote-desktop` opens a NoMachine server on Ubuntu for the private network only, and can undo that. You install the server and hold its licence: the kit buys, downloads and activates nothing. Without a server the part says that the remote desktop is not set up. It needs the part `firewall`. The option is `privacy` in the table `[remote_desktop]`. The change runs under the safety timer and goes back unless you confirm it over a new connection. Nobody has tried it with a real server yet. The page is `docs/remote-desktop.md` (TSK-1039).
- `wskit firewall` turns on the firewall of the system and can undo that. On Ubuntu it uses UFW and closes the machine to every network except the private one. On a Mac it turns on the application firewall, which decides for each program and knows no networks: SSH stays reachable from every network that reaches the Mac. The connection in use stays open, and your own rules stay. The preview stops when a rule of yours keeps out what the kit would let in, also a wider one, and when UFW leaves IPv6 out on a machine that has an address for it. `wskit firewall verify` checks the way in over SSH itself, also when it depends on a rule of yours. The options are `mdns` and `mdns_interfaces` in the table `[firewall]` and `port` in the table `[ssh]`. The change runs under the safety timer and goes back unless you confirm it over a new connection. The page is `docs/firewall.md` (TSK-1040).
- `wskit accounts` checks the account of the agents and those of the people, the two groups that decide who may use the agent account with exactly the named members, counted as the system counts them, and that only its owner can open each home folder, on a Mac also through its access list. On Ubuntu it checks the rule for polkit for the agent account; the page shows its whole text. It makes and changes none of them, also not in an undo or after an interruption: an administrator sets them up by hand, and the preview lists in words what is missing. Its apply writes only its own record. `verify` and `status` look at all of it again. It sets no password and gives nobody administrator rights. The names stand in the table `[accounts]`, and the page is `docs/accounts.md` (TSK-1042).
- The preview of `wskit packages-user revert` and `wskit tools revert` names the
  programs that stay. The previews of `wskit tools` and, on a Mac, `wskit workloads`
  show what a person should know about the change (TSK-1064).
- `make generate` writes every generated file again, among them the new table of
  the parts, `docs/parts.md` (TSK-1064).
- A file for `--config` can hold the options of a part in a table of its own, for
  example `hostname` in `[machine]`. A key that no part knows is still refused
  (TSK-1064).
- `wskit revert --to baseline` undoes the changes that `wskit` made under one account, if every file and setting is still exactly as `wskit` left it. Otherwise it changes nothing, names what differs and exits with status 6. It also undoes files that `1.0.0-alpha.1` changed, but not settings (TSK-1064).
- `wskit resource-limits run -- COMMAND` runs a heavy job, such as a full test,
  on a Mac when memory allows it. The job waits at the warn level or when all
  places are taken, up to the time set with `--wait` (default 30 minutes; exit
  75 when it never started). At the critical level the newest heavy job is
  stopped with its children (exit 79) and logged. Output and exit code of the
  job pass through unchanged. On Linux the job starts at once under the existing
  memory group (TSK-1068).
- `wskit resource-limits jobs` shows the memory level, the number of heavy jobs
  that may run with its reason, and the jobs that run and wait (TSK-1068).
- The optional profile key `resources.heavy_jobs` (1 to 64) sets that number;
  without it the number comes from memory and cores (TSK-1068).
- `wskit repository-test run FOLDER` runs a repository's own full test and keeps
  a record with the commit, the time, the length, the exit code and the output.
  The machine profile names the command, or else the repository's CodeFlow test
  configuration does. Exit status 0 means that the test passed on a clean,
  unchanged commit; a preview ends with 2. A test that the kit stopped because
  of its memory is kept as "stopped for lack of memory" and not as failed
  (TSK-1069).
- `wskit repository-test results` shows the last kept results (TSK-1069).
- The machine profile has two new optional tables, `tooling.repository_tests`
  and `tooling.repository_test_time_limits`. `fleetctl.py validate` checks them
  (TSK-1069).
- `wskit orca` installs the Orca desktop app on a Mac in the version that
  `[orca]` in the setup configuration names, starts it at sign-in at normal
  priority, checks whether its terminals run through `agent-work-shell`, and
  undoes both. What only a person can do is printed as numbered steps. No preset
  selects the unit; see `docs/units/orca.md` (TSK-1070).
- `wskit power` turns off sleep on wall power and turns on starting again after a power failure, on a Mac that stands in one place and has `always_on_services` on. It records the earlier values first and can put them back. It needs the baseline. The unit catalog has the new unit `power`, and the `agent-host` preset selects it. The commands are in `docs/units/power.md` (TSK-1071).
- `wskit power comeback` checks whether a Mac comes back after a power cut and changes nothing. A person confirms one cold start with the date `cold_start_confirmed` under `[power]` in the configuration. The steps for people are in `docs/runbooks/after-power-cut.md` (TSK-1072).
- `wskit setup` shows every part of the kit in its order, and `wskit setup --apply` applies those of your account. With `sudo /opt/agent-workstation-kit/bin/wskit setup --apply` it does those of the machine and asks for the approval value of each one. The same command goes on after a stop. A part of the machine that has nothing to do there, such as `accounts` with one account for everything, says so also to the account in `wskit setup` and with `--json`, and no part of the account waits for it. A part that you asked for and your file leaves out, with `--unit`, `--stage` or no choice, is named with its reason, and setup ends with status 2, also for `--unit agent-placement` or `--unit agent-settings` alone, before anything changes. A part that you name and the system does not have, such as `--unit indexing,orca` on Ubuntu, is named as not available with its reason, and setup does not say that everything is in place. `--done NAME` says that a step of a person is done. On a portable Mac it says first that the setup is not tested there yet. The page is `docs/setup.md` (TSK-1076).
- `wskit shell` and `wskit runtimes` work for one account: `plan`, `apply`, `verify`, `status`, `explain` and `revert`. `shell apply` adds one marked block to `~/.zshrc` and writes the plugin list `~/.zsh_plugins.txt`. `runtimes apply` writes the two files of mise in `~/.config/mise` and lets mise install the pinned Node.js; it reads the published checksums from nodejs.org first. A whole file that you wrote yourself is never replaced: `apply` names it and exits with status 2. `revert` brings back exactly what was there before. If you edited `~/.zshrc` since, it takes only the unchanged block out and keeps every other line. If the block or another file changed, it changes nothing and names it. `wskit revert --to baseline` and `wskit resume` know both parts too. If `shell` and `agent-placement` both wrote into `~/.zshrc`, the message names the order for the undo. While a run of one part is interrupted, the other parts that write files change nothing and exit with status 4 (TSK-1076).
- `wskit git-identity` works for one account, on Ubuntu and on a Mac: `plan`, `apply`, `verify`, `status`, `explain` and `revert`. It sets the name and the email address that Git writes into commits. Both come from `name` and `email` under `[git]` in the file of `--config`. It writes them into `~/.gitconfig-wskit` and adds one marked block to `~/.gitconfig` that makes Git read that file. If you already set another name or address there, it names the line and changes nothing. It asks Git which name it really uses, and from which file, in the home folder and in the project folders of `wskit workspace`; if that is not the file of the kit, it says so and does not report success. With a Git older than 2.26 it compares the name and the address in each of these folders. It does not report success either when somebody changed the list of the folders since the last `wskit workspace apply`, or when there is no Git and an include follows the block. It names a file and a line, and never repeats what stands there. A block or a file that its journal does not know is somebody else's, and it changes nothing. `revert` brings back what was there before; from a `~/.gitconfig` that you edited since, it takes only the block out (TSK-1076).
- `wskit workspace` works for one account, on Ubuntu and on a Mac, with the same six commands. It makes `~/workspace` with `projects` and `scratch` in it, or the folders that `root` and `subdirs` under `[workspace]` name in the file of `--config`. A `workspace.toml` that its journal does not know is never replaced. `revert` removes only folders that it made and that are empty; it names every folder that stays, and no later undo touches those. It clones no repository yet (TSK-1076).
- A change that can shut you out of a machine goes back by itself, unless you
  confirm it within 10 minutes. `wskit disarm`, run in a new connection with the
  code from the first one, keeps the change (TSK-1038).
- After such a change goes back, the service reads its files from before again
  (TSK-1038).
- `wskit vpn` sends only the traffic to the addresses of the hosts that you name
  through the VPN of your office. On Ubuntu it connects with strongSwan, and you write the gateway and
  your sign-in into a file that the kit does not read. On a Mac you add the
  connection yourself, and the kit checks the route to each host (TSK-1030).

### Changed

- Exit status: `wskit baseline apply` and `wskit baseline revert` exit with status 3 without administrator rights, also for the preview, and print the command that an administrator runs (TSK-019).
- `wskit indexing revert` removes the record of the kit and names the folders that a person removes from the list. A folder that you want to keep out of the search for another reason stays there (TSK-033).
- `wskit indexing verify` and `wskit indexing status` need an administrator, because only an administrator can read the list (TSK-033).
- The unit catalog has the new unit `runaway-watch`, for macOS only. The `full`
  tier selects it; the `minimal` and `standard` tiers do not. Export a new
  plan: exports made before this change are refused (TSK-1021).
- The start file `config/launchd/agent-runaway-watchdog.plist.tmpl` has other
  placeholders, and macOS waits 30 seconds before it starts an ended watch
  again. A copy filled in by hand keeps working (TSK-1021).
- `scripts/install-user-tooling.sh` installs exact versions from `config/mise.toml` on Ubuntu and on a Mac, no longer the newest ones: Node.js 24.18.0 as the default with 26.4.0 beside it, Python 3.13.18, Bun 1.4.4, pnpm 12.19.0, `gh` 2.103.3, `glab` 1.130.0, Codex 0.179.0 and Claude Code 2.1.355. Herdr stays at 0.8.2. An account whose `~/.config/mise/config.toml` came from an earlier version of the kit must merge the new file by hand, because the script never overwrites it. Programs from Homebrew and from Ubuntu's packages still have no fixed version, and neither has the optional `gws` (TSK-1023).
- For Claude Code alone, `config/mise.toml` lets mise run the install step of the package, which puts the program in place. No other package may run one. The file now needs mise 2026.10.17 or later, because an earlier one let more packages run their steps (TSK-1023).
- `scripts/install-user-tooling.sh` lets mise see only `config/mise.toml`. A project file, a variable or a file in the home folder no longer chooses another version or lets another package run its step. It no longer passes on access tokens or the settings in `~/.npmrc`. Afterwards it compares the installed versions with the list and starts Claude Code. A difference stops it, and so does a Claude Code without its program. The later check of the `user-tooling` phase does the same (TSK-1023).
- `wskit runtimes` installs Node.js 24.18.0, no longer 22.16.0 (TSK-1023).
- On Ubuntu, `wskit runtimes` installs a missing mise itself, with the checked installer of the kit, which is now part of `wskit`. The preview shows it, and an undo leaves mise installed. On a Mac, `wskit runtimes` and `wskit tools` find the mise of Homebrew also when Homebrew is not in the `PATH` of the account (TSK-1023).
- `wskit runtimes` makes the folder `~/.config/mise` if it is missing. Before, it stopped and asked for the folder. An undo leaves the folder (TSK-1023).
- A new Ubuntu account without mise gets mise 2026.12.7, no longer 2026.10.4. The signature of the maker's checksum list was checked. A mise that is already there stays, and `scripts/install-mise.py --baseline` stops if it is another version (TSK-1023).
- `wskit runtimes` shows mise only its own `config.toml` during the install. Otherwise mise would refuse the tools that the part `tools` names beside it, because they are not in `mise.lock` (TSK-1023).
- Ubuntu programs have no exact version in `wskit packages`, because Ubuntu keeps no older ones in its sources and a held version gets no security updates (TSK-1024).
- `wskit packages` does not install NoMachine, because of its licence. A person installs it. No released version has installed it (TSK-1024).
- `wskit` says which check failed when it takes a change back (TSK-1064).
- The list `registry/mcp.toml` has no server `chat-workspace` any more. Its address was made up, and nobody could use it (TSK-1028).
- The server `context7` in `registry/mcp.toml` is version 4.9.15 instead of 1.0.21 (TSK-1028).
- `agentctl` itself drops the three variables that lead to the desktop and the Kerberos sign-in of the person. The rule for sudo is therefore the same with every version of sudo (TSK-1031).
- On a Mac the setup uses Colima with the `docker` command for containers, no longer OrbStack, because OrbStack needs a paid licence for work. `config/packages.toml` lists both programs, and the `workloads` phase starts Colima and checks it. `scripts/check-project-workloads.sh` has `--start-colima` in place of `--start-orbstack`. An OrbStack that is already installed stays, but the setup no longer uses it (TSK-1032).
- `wskit restore-points` without `--journal` shows every account the points that an
  administrator recorded for the machine. When an administrator runs it, it first writes
  that list again if a command was cut off before that (TSK-1033).
- `wskit doctor` names the parts that only an administrator, or only another account, can check, and then exits with status 3. It exits with status 6 when a part is not as the kit left it (TSK-1034).
- The JSON of `wskit doctor` has `schema_version` 3. It has `outcome`, `hints`, `checks` with a `state`, and `parts`. The fields `ok`, `scope` and `status` are gone (TSK-1034).
- This version does not put files back after an interrupted run. `wskit resume --restore-only` changes nothing and exits with status 2. It names the saved copies with their folder and shows the steps, with a command for each file that is not as it was before the run. You run the commands by hand. The steps are also in `docs/runbooks/converge-existing-host.md`, step 3. They work after an interrupted run of `1.0.0-alpha.1` too (TSK-1064).
- `wskit revert --to baseline` needs `--approve-plan` with `--apply`. The value comes from the preview and fits only what the preview showed (TSK-1064).
- `wskit` compares each file again directly before it replaces or removes it. A file that changed during the run stays as it is, and the run stops (TSK-1064).
- When an apply fails, `wskit` puts back only what its journal proves to be its own finished work, and names everything else with the command that puts it back. The command brings back the content, permissions, owner and group, and it stops if a folder is in the place of the file. The two settings of `wskit agent-settings` go back one by one, so a setting that you changed meanwhile stays (TSK-1064).
- When `wskit` puts files back after a failed apply and must leave one that you changed, it saves a note about that before it changes anything. If the note cannot be saved, for example on a full disk, it changes nothing, exits with status 4 and leaves the run open (TSK-1064).
- Before their first change, an apply and an undo make sure that the present state of their folders survives a power cut. If that fails, they change nothing and exit with an error. Before, a second try could report success for a file whose earlier change was not yet safe (TSK-1064).
- The list of changes in the journal has a number of entries and a checksum. A list that does not fit them is damaged, and an undo then changes nothing (TSK-1064).
- The temporary files of `wskit` now have the run in their name. A restore removes only those of its own run. Before, it removed every file whose name began the same way (TSK-1064).
- When a command did its work and cannot write its journal, for example on a full disk, it exits with status 4 and says that the run is open. Before, some commands exited with status 1 (TSK-1064).
- Not available in this version, with exit status 2 and no change: `resume`, `revert --to baseline` as root or with `--drift keep` or `--drift overwrite`, `revert --to` with another point than `baseline` and `stable`, `adopt` and `unmanage`. `revert --to stable` only lists steps for an administrator and changes nothing. Every part for administrators has its own undo, for example `wskit baseline revert` (TSK-1064).
- Exit status: `wskit power apply` and `wskit power revert` exit with status 3 without administrator rights, also for the preview, and print the command that an administrator runs. `wskit power plan` shows the change without administrator rights. `wskit power apply` exits with status 2 and names the reason when the plan leaves power out, for example on a portable Mac (TSK-1071).
- The macOS jobs on GitHub start only by hand, because GitHub often has no free Mac. A night run lists each Mac check as not run in its summary, and a manual run passes only when every Mac check ran and passed (TSK-1077).
- The parts for one account still refuse when others can write in `~/.local` or another folder above their journal, as after plain `mkdir` on Ubuntu. The preview now says so, the message names the command, for example `chmod g-w ~/.local`, and the exit status is 2 instead of 1. When `~/.local/state` is still missing, the first preview names it as well, and the command makes it. A refusal says "wskit changed nothing", because a tool that `wskit` asks, such as `mise`, can make its own folders (TSK-1064).
- Without `sudo`, `wskit baseline status` no longer says that the baseline was recorded or that there is none, because the account cannot read the record. It says that it cannot tell, names the command with `sudo` and exits with status 3 instead of 0 (TSK-019).
- `wskit agent-placement revert --apply` now needs `--approve-plan` with the value from its preview, like the undo of `shell` and `runtimes`. Without it nothing is changed and the exit status is 3. A script that runs this undo needs the value too (TSK-046).

### Removed

- The table `defaults.resources` in `registry/presets.toml`. Nothing used its values, and they differed from the limits that `wskit resource-limits` computes for the machine (TSK-030).
- The options `--workspace` and `--control-dir` of `wskit indexing verify`, and the configuration fields `indexing.macos_development_volumes` and `indexing.keep_spotlight` in `wskit explain`. They belonged to a separate volume for projects, which no version of `wskit` could set up (TSK-033).
- The options `tailnet`, `tags`, `hostname`, `accept_dns` and `ssh` under `[mesh_vpn]` are gone, and so is the file `mesh-vpn.toml` that would have held them. They would have written names of the private network to the disk or changed the device in it. No released version used them. A person sets these things with the program `tailscale` (TSK-1030).

### Fixed

- The release workflow asks GitHub for the tag at the address that GitHub
  answers. Before, its last check always failed and left a complete release as a
  draft. It now says whether GitHub gave no answer or the tag names another
  commit, and the release rehearsal uses GitHub's recorded answers (TSK-004).
- `wskit agent-placement apply` replaced a block between `# BEGIN wskit agent-placement` and `# END wskit agent-placement` in a startup file, and the file `~/.local/bin/agent-work-shell`, also when `wskit` had not written them. Now it stops before any change and names the file, and the lines of the block, without showing what is in them. What is exactly as `wskit` writes it is still taken over, and an update still replaces what an earlier version wrote (TSK-046).
- On a Mac the watch program now also sees the Python that comes with macOS
  and Homebrew. Its program name has a capital P, and it was never watched
  (TSK-1021).
- On a Mac the watch program leaves everything inside the Orca app alone, and
  also an agent that `node` or a shell runs (TSK-1021).
- On a Mac short of memory, the swap rule could stop one small program every 3
  seconds. It now stops only programs of 1 GiB or more, one every 30 seconds at
  most (TSK-1021).
- A full disk no longer ends the watch program when it cannot write its log
  (TSK-1021).
- `scripts/install-mise.py` could not install mise on Ubuntu. It started the checked download under a temporary name, and mise stops when its file is not called `mise`. The download now has that name, in a private temporary folder (TSK-1023).
- `scripts/install-mise.py` makes missing folders `~/.local`, `~/.local/bin` and `~/.local/state` with mode `0755` before mise runs. Before, in an account whose group may write into new files, as is usual on Ubuntu, mise made `~/.local/state` writable for the group, and then every part of `wskit` for that account refused. The script changes no folder that exists. If other accounts may write into one of the three, the preview and the installation stop before any change and name the `chmod` command (TSK-1023).
- `scripts/install-mise.py` no longer says that nothing is to do when the right mise is there but the account has no right to run it. It names the `chmod` command (TSK-1023).
- `scripts/install-user-tooling.sh` no longer replaces a `~/.config/mise/config.toml` that is a link. It stops and names it, also when the link leads nowhere (TSK-1023).
- Each question to `docker` in `scripts/check-project-workloads.sh` ends after 10 seconds. Before, one that hung stopped the whole check. The script says how long Colima took to start, and how long it took after that until `docker` answered (TSK-1032).
- The page about `runtimes` names the commands that install mise (TSK-1023).
- `wskit tools plan`, `status`, `verify` and the preview of `apply` let mise install a missing tool when Claude Code was already there. Now no question of `wskit` lets mise install anything, and mise writes nothing into its folders in the account while it answers. This holds for `wskit runtimes` and for the check in `scripts/lib/mise_tools.py` too (TSK-1023).
- When Claude Code does not answer in time, `wskit tools` says so. Before, it called Claude Code broken and advised to uninstall it (TSK-1023).
- `scripts/validate-host.sh`, `scripts/bootstrap-linux.sh`, `docs/02-linux-setup.md` and `docs/07-security-and-resources.md` no longer say that UFW limits the ports on `tailscale0`. Tailscale can put rules of its own before those of UFW, and nobody has checked the order on a real machine yet (TSK-1040).
- The preview of `wskit accounts` stops when the home folder of an account belongs to somebody else, for example to `root`, and names both owners (TSK-1042).
- An interrupted run of `wskit accounts apply` and an undo, also those of an earlier version that made accounts, write to no account, home folder, group or membership. The command names each account that stays, and `accounts status` names it afterwards. When the list `kept-accounts` or `last-undo` cannot be written, the run or the undo ends anyway, and a line of its own says so (TSK-1042).
- On Ubuntu, `wskit accounts` refuses a new name for the account of the agents while the account that the rule for polkit names is still there (TSK-1042).
- Release staging in Go (`internal/staging`) gives every folder it creates mode `0755`, whatever the umask. Before, umask `027` opened a new folder only to its owner and group, and umask `077` only to its owner. A folder that already exists keeps its mode. The Makefile target `stage-wskit-release` is unchanged and still follows the umask.
  (TSK-1045)
- The Linux resource-limits unit gives every folder it creates mode `0755`, whatever the umask. Before, a new `/etc/systemd/user/agent.slice.d` hid the agent limits from the agent account's systemd manager under umask `077`, and under umask `027` unless the account was in the folder's group. A folder that already exists keeps its mode.
  (TSK-030)
- `scripts/install-shell-baseline.sh` could replace a file that you saved during the setup at the name of a new file: `~/.zshrc.v0.2.0-rc.7`, `~/.zshrc` or `~/.zsh_plugins.txt`. Now it never replaces anything at these names: it stops, says so and leaves your file. When it replaces the unchanged earlier `~/.zshrc`, it compares the file once more directly before. An edit saved in the moment between that comparison and the replacement can still be lost (TSK-1062).
- The advice for going back to the earlier `~/.zshrc` in `docs/runbooks/resumable-setup.md` was to move the copy back. That dropped every setting added since. It now says how to keep the present file first and bring the new settings over (TSK-1062).
- An edit that you make in a file of `wskit` while one of its commands runs, for example while `wskit runtimes apply` installs Node.js, is no longer lost. `wskit` cannot tell such an edit from a change by the command, so a failed apply or an undo still replaces or removes the file. Before, your edit was gone without a word. Now `wskit` first saves what the file held when the command ended, and the message, the preview of the undo and `wskit runtimes status` name the copy. If it cannot save the copy, it leaves the file as it is and names it. This corrects the notes of `1.0.0-alpha.1`: they say that a file that somebody else changed meanwhile stays as it is, and that is not true for an edit made while a command runs. What the command itself overwrote is not saved (TSK-1064).
- The result of an undo names the folder in which it saved what each file held directly before (TSK-1064).
- When `wskit` cleaned up after a failed run, it could delete a file of yours whose name begins like its own temporary files, such as `..zshrc.wskit-tmp-notes`. Now it deletes only regular files whose name has the ID of that run and 16 hex digits at the end. In its own journal folders it deletes only names that it can have made (TSK-1064).
- An error of `wskit` that lists files, saved copies and commands came out as one long line, so a command ran into the text after it. Each one now has its own line (TSK-1064).
- A later `apply` of an account part, also through `wskit setup --apply`, could replace a file of yours that `wskit` had never written. It happened when the file already held the wanted text at the first apply and you changed it afterwards, for example the list of `wskit tools` or its lines for Git LFS. Now every run stops before such a file and names it, and the preview says so (TSK-1064).
- `status` and `verify` of every administrator part, such as `power`, say when an apply was interrupted, and name the command that goes on. They end with status 6 and 1. Before, only `baseline` did, and `power status` could say that the part is applied (TSK-1064).
- The preview of an administrator part that needs the baseline shows no approval value while the baseline is missing. It ends with status 2 and names `sudo /opt/agent-workstation-kit/bin/wskit baseline apply`. Before, only the apply refused, without the command. A part with nothing to change keeps its preview (TSK-1064).
- The preview of a part for one account says when a tool of an interrupted run still works, such as mise after a killed `wskit runtimes apply`, and what to do. Before, it showed changes, and only the apply refused (TSK-1064).
- The preview of `wskit power` shows the change that you approve, also when
  somebody changes a setting while the preview is made (TSK-1064).
- `wskit` checks a step that a person does before an undo again, right before the
  undo changes something. If the step is open again, it changes nothing and exits
  with status 3 (TSK-1064).
- `agent-work-shell` gives options such as `-l` to the login shell, on a Mac and now on
  Ubuntu too. An agent manager that adds `-l` got a terminal that closed at once (TSK-1070).
  On Ubuntu that login shell now comes from the account database, never from `SHELL`:
  with `SHELL` unset or naming the wrapper, `/bin/sh` started, or the wrapper started
  itself again. Without a usable login shell it starts `/bin/bash`, or `/bin/sh`, and says so. A login shell of `nologin` or `false` is a login that is switched off: then the wrapper says so and starts nothing.
- The block of `agent-placement` started an interactive shell that was given a command, such as `zsh -ilc env` from an editor or `zsh -ic "exec claude"` from `agentctl start`, again without the command: the command did not run, and the shell ended with status 0 or waited, so `agentctl start` said "Started" with an empty shell. Now the block starts only a plain interactive shell again, with no command, script, arguments or option other than interactive and login. Every other shell, such as `zsh -ic CMD`, `zsh -ie` or `bash -i script.sh arg`, zsh and bash alike, is left alone, and so is bash 3 of macOS, which does not show these to its startup files: it runs once, with its options, exit status and arguments, outside the ceiling unless it was started inside. `agentctl start` starts the tool and its check through `agent-work-shell` itself, with `WSKIT_AGENT_INSIDE_ONLY=1`, so the work shell ends with an error instead of starting the tool outside, in the session too. Where the work shell is missing or cannot place the tool, `agentctl start` says so and starts nothing. It says "Started" only when the pane made for the tool still runs a second later, also with `remain-on-exit` or another pane from a hook of tmux, and otherwise that the tool ended at once, with a status other than 0. An option that begins with `+`, such as `+H`, also leaves a shell alone, and `agentctl start TARGET SESSION shell` without agent-placement and outside the slice of the limits says that the shell runs without the limits. Lines that a hook of tmux prints after the pane id do not count. Apply the part again to get the new block; an update and an undo know every earlier one too (TSK-046).
- The undo of `agent-placement` after two applies that both changed a startup file put back the whole file from before the first apply when the file was as the last apply left it. Lines that a person wrote between the applies were lost, and a file that the kit had made was deleted with them. Now the whole file goes back only when nobody changed it between the applies or since. Otherwise only the block of the kit goes out, a block of an earlier installation from before the first apply does not come back, and the file is deleted only when the kit made it and nothing but the block is in it. The preview names `the block of the kit in PATH` or `the file PATH, which holds only the block of the kit` (TSK-046).
- `wskit shell apply` put its block, with its own history file and an option that removes duplicate entries, at the end of an existing `~/.zshrc`, so new shells no longer showed the old history and a person's own `HISTFILE` was overridden. Now the block in a `~/.zshrc` of a person sets nothing about the history, and an update takes the history lines of an earlier block out. A `~/.zshrc` that wskit makes, or that holds only its block, keeps the history in a `HISTFILE` set before it, else in `~/.zsh_history` when that file is there, and its own file only otherwise; it only raises `HISTSIZE` and `SAVEHIST`. The preview says which, and names the file of an earlier block, which stays where it is. wskit no longer sets `HISTFILE` in your own `~/.zshrc`. If neither this file nor the system sets it, zsh saves no history: add `HISTFILE=~/.zsh_history` and `SAVEHIST=10000` (TSK-046).
- The same held for the parts of the machine that put a block of wskit into a file, such as `machine-identity` in `/etc/hosts` on Ubuntu: after two applies with a line of a person between them, the undo put back the whole file from before the first apply, and the line was gone. Now the record notes that the file was changed between the applies, and the undo takes out only the block; its preview says so (TSK-046).
- With `--json --apply`, `wskit setup` answered `"applied": true` also when it had only stopped at a question. Now `applied` is true only when at least one part was applied in this run (TSK-1076).
- `wskit setup --unit NAME,NAME` and `wskit setup --stage NAME` printed a next command without that choice, so the command that you copied went through every part. Now each printed command keeps the choice (TSK-1076).
- `wskit setup --apply` said at the end that every part is in place, also when a part does not fit the machine, such as `snapshots` on a file system without snapshots. Now the last lines name each part that is not there (TSK-1076).
- Before it closed an interrupted apply, `wskit setup --apply` asked for the approval value "to apply" the part, although the preview puts the part back. The question now speaks of what the preview shows (TSK-1076).
- `wskit next` named commands with `--plan-file` that no part but `agent-placement` takes. Now it names only commands that work: `wskit setup --unit NAME`, and the health check for `doctor`. The preview shows what the part would change, not only the plan. For a plan that was made with a configuration file, it asks for `--config` with that file, because a plan does not hold the options of the parts (TSK-1076).
- `wskit shell apply` replaced everything between the lines `# BEGIN wskit-shell` and `# END wskit-shell` in `~/.zshrc`, also when `wskit` had not written that block. A line of yours in it was gone from the file, and the preview did not say so. `wskit shell revert` brought it back only while `~/.zshrc` was not edited since. Now `apply` stops before any change and names the lines, without showing what is in them. A block that is exactly as `wskit` writes it is still taken over (TSK-1076).
- When an apply fails, `wskit` puts its files back and leaves one that you changed meanwhile. The next `apply` of `shell`, `runtimes`, `git-identity` or `workspace` said that `wskit` had not written that file. Now it says that an earlier undo left it and why, and how to go on. It still changes nothing (TSK-1076).
- `wskit packages apply` and `wskit workloads apply` no longer finish a half installed
  `openssh-server` or `charon-systemd` that the plan leaves out. That started the
  service. The preview now stops and names the package (TSK-1024).
- On a machine without package lists, the preview of `wskit packages apply` now says that
  it could not check the names. When `apt-get` fails, the message names the command that
  loads the lists and the next step (TSK-1024).
- The parts `ssh`, `firewall`, `remote-desktop` and `packages` now read in the same way
  whether a machine takes incoming access. For a value that the plan does not write, the
  preview stops. Before, `remote-desktop` opened its port then (TSK-1039).
- `wskit remote-desktop` now stops at a rule of UFW that opens every port on another
  network, and `verify` reports one. Before, the preview only had a note (TSK-1039).
- `agent-placement` with the login hook on: a damaged `~/.local/bin/agent-work-shell` ended every terminal login. The block in the startup files now tries the file first, and it waits until the new shell has started. If something fails or takes more than 10 seconds, you get a normal shell outside the agent-work ceiling, and it says so, also when the file is empty. For this, one small `sh` waits behind each placed shell until the terminal closes. `WSKIT_AGENT_PLACED` is now `1` only in a shell inside the ceiling, and `0` in one that `agent-work-shell` had to start outside. Apply the part again to get the new block; until then the earlier block stays as it is, and an undo takes both out (TSK-046).
- A deleted `~/.local/bin/agent-work-shell` comes back with `wskit agent-placement apply --apply`. Before, both apply and undo stopped, and no command of the kit led on. For a damaged file the message now says to delete it first (TSK-046).
- `agent-placement` remembers the topology and the settings of its last apply. `status`, `verify`, the printed `wskit agent-placement verify --move` and a later `apply` no longer need `--topology separate` again. Before, they reported a correct setup as changed, and an apply without the option removed the login hook. When the kept options are missing or damaged and the journal does not show them, `apply --apply` and `verify --move` change nothing and ask for them. The commands that only read still report what they can: `status` and `verify` compare the files with the last apply and name what is not known, in `status --json` in the new field `not_known`; they do not check whether the hook is still in the startup files, and say so; `verify` then exits with status 3; `plan` and the preview of `apply` are blocked; and `wskit doctor` shows `waits-for-person` (TSK-046).
- `wskit doctor` compares the files of `agent-placement` with the options of its last apply. After somebody deleted the login hook from the startup files, it now shows `failing` and names them. Before, it showed `in-place` (TSK-046).
- `wskit agent-placement status` says "not in place" for an account where the part was never applied or is undone, and no longer "drifted". `wskit agent-placement revert` without anything to undo says "Nothing to undo" and exits with status 0, like `wskit shell revert`. While a run is interrupted, it names that run and exits with status 4 (TSK-046).
- On a Mac, `wskit agent-placement verify` also finds an agent whose path has a blank in it. Before, it did not see one that ran at the normal priority (TSK-046).
- The undo of `agent-placement` says for each file what happens: "remove" for a file that did not exist before, "put back" for one that did, and "take out" when only the block goes. Before, it said "restore" for all of them. If somebody edited inside the block, the preview stops like the undo and names the file and the way on. The undo also checks its list again right before it starts, so a change that another command made after the preview stops it (TSK-046).
- After an interrupted `wskit baseline apply`, the record or the public receipt can stay behind without the other file and stop the next one. `plan`, `apply`, `verify`, `status` and `revert` of `baseline` now name the file and the `sudo rm` command that deletes it each time. Before, only the recovery named the command, once and without `sudo`, and `plan` promised to write the missing receipt. When one of the files was deleted after a finished apply, the commands say to put it back instead (TSK-019).
- As administrator, `wskit baseline status` and `wskit baseline verify` say when a change of an administrator part was interrupted, and name the command that goes on. Before, `status` said "This machine has no baseline" or named a date (TSK-019).
- `wskit power apply` needs the baseline record as well as its public receipt. A receipt alone, as an interrupted `baseline apply` can leave it, no longer counts as a baseline (TSK-019).
- `wskit runtimes apply` puts its two files back when the terminal is closed or the machine shuts down during the install, as it did for Ctrl-C. A stopped command ends with status 130, also when the stop comes before anything was changed. When `wskit` sees no progress of mise for 10 seconds, one line says so, and after a failed install the message names the network when it can be the cause. It also looks where mise 2026.12.7 keeps a running download (TSK-1023).
- On Ubuntu, `wskit runtimes apply` in a shell from `sudo -u`, for an account that is not signed in, stops before it starts and says to sign in as that account. Before, it left an interrupted run (TSK-1023).
- The preview of `shell`, `runtimes` and the other parts for one account says "blocked" and names the way on when a file that `wskit` wrote was changed or deleted since. Before, only `--apply` said so (TSK-1064).
- The preview of `agent-placement`, `shell` and `runtimes` names an interrupted run first and exits with status 4. Before, it showed changes that `--apply` then refused (TSK-1064).
- `wskit agent-placement apply --apply` and `wskit agent-placement revert` name `wskit resume --restore-only` after an interruption, like the other parts, also when the interruption came at the very end of the undo (TSK-1064).
- `wskit agent-placement status` names an interrupted run and exits with status 4, like the status of the other parts. Before, it said "applied", "drifted" or "not in place" (TSK-1064).
- When the disk is full during an apply of a part for one account, the message begins with that and says whether the files are as before (TSK-1064).
- When `~/.local/state` cannot be written, the message names the part that stopped. Before, `wskit shell apply` named `agent-placement` (TSK-1064).
- A command that waits because another `wskit` is changing the account says so (TSK-1064).
- The undo of an administrator part with an approval value that was already used exits with status 3, as its page says, and gives the reason once. Before, it was status 2 and the reason twice (TSK-1064).
- `wskit baseline plan` and `wskit baseline verify` as administrator create no folders and change no modes any more, also when only some of the folders of the kit are there, as after a restart of Ubuntu (TSK-019).
- `scripts/bootstrap.sh --apply` says at its end when the open terminal does not find `wskit` yet, and shows the `export PATH` command for it. Its exit status is still the one of the `wskit` command that it runs (TSK-006).
- A change or an undo of a part for one account, `agent-settings` included, stops when
  `HOME` is not set or names another folder than the home of the account. A command that
  only reads goes on with the home of the account and says so in one line (TSK-1042).
- After an interrupted change of `wskit agent-settings`, the way back brings the stored
  answer and the mode of each program back together. The steps by hand come in an order
  that never gives a program more rights than before or after the change, and keep a
  mode when its answer cannot come back (TSK-1042).
- `wskit firewall` counts a rule of UFW as its own only when it is an allow with the
  comment of the kit. Before, a deny with that comment counted as the kit's (TSK-1042).
- On a Mac, the question before you confirm a change no longer says that your
  connection shows access while a program for remote control runs. It names the program
  (TSK-1042).
- After a broken-off installation, `wskit packages` says that a service runs now, not
  that it can be reached: the firewall can still stop it (TSK-1042).
- `wskit mcp plan` goes on when the journal of another part of the account is damaged,
  and names that part. The apply and the undo still stop (TSK-1042).
- The watch program no longer stops a program for lack of free memory when
  `vm_stat` or `/proc/meminfo` gives no reading, and it counts the time of low memory
  anew after such a gap (TSK-1042).
- The watch program keeps interpreters protected, also against signals to their
  process group, when `ps` or `/proc` cannot read their arguments (TSK-1042).

### Security

- `go.mod` names `golang.org/x/net` v0.64.0 and `github.com/yuin/goldmark` v1.7.17. The
  older versions had CVE-2026-97044, CVE-2026-97047 and CVE-2026-5160. Only a test used
  them; no program of the kit contained them (TSK-1079).

- The server `playwright` in `registry/mcp.toml` is version 0.0.87 instead of 0.0.28. Versions below 0.0.40 have a flaw of high severity, with which a web page can reach the server (GHSA-6fg3-hvw7-2fwq). No released `wskit` wrote the old version (TSK-1028).
- On Ubuntu, `wskit workloads` refuses a range in `/etc/subuid` or `/etc/subgid` that gives the agent account numbers of the machine: the number of an account or a group, or any number below 100000. With such a range a container could work as root on the machine, and the preview still said that no container gets administrator rights. Now the preview names the file and the line, and `verify` fails. `wskit` gives no range itself: without one, the preview says what an administrator sets (TSK-1032).
- `wskit accounts` and `wskit workloads` look at the main group of an account too. Before, an agent account whose main group was `sudo`, `admin` or `docker` passed the preview, although that group gives it administrator rights. Now the preview stops and names the group. An administrator who is one only through the main group is accepted (TSK-1042).
- The safety timer knows the NoMachine server by its account and program, and no longer
  by a name that everybody can give a program. So another account can neither keep nor
  block a change with such a program (TSK-1038).
- The safety timer no longer takes a connection from the machine to itself for one over
  the remote desktop (TSK-1038).
- On Ubuntu, a program can no longer make its connection look like one of the SSH server
  through its name. That kept a person from confirming a change (TSK-1038).
- On Ubuntu, a program that calls itself `loginwindow` no longer keeps a login at a text
  console from confirming a change (TSK-1038).

### Upgrade notes

- An account that `wskit agent-settings` set up before does not change by itself. `wskit agent-settings status` says that the question is open, and the settings of the agent programs stay as they are until somebody answers (TSK-1035).
- Release folders that were staged earlier with the Go package `internal/staging` under umask `027` or `077` keep their mode, also when the same release is staged again. No `wskit` command uses this package yet. To list closed folders without unfinished private ones, run `sudo find /opt/agent-workstation-kit -type d \( -name '.wskit-dir-*' -o -name '.*.tmp-*' \) -prune -o -type d ! -perm -0055 -print`. The list can include folders that the kit did not make. Run `sudo chmod 0755 FOLDER` only for a folder that you have confirmed as the kit's own and that nobody closed on purpose.
  (TSK-1045)
- Files of such a release can also have a mode that the umask cut. Staging the same version again then stops with `mode mismatch on FILE (0750 != 0755)`, even after the folders are repaired. The second number is the mode in the release manifest. Set that mode with `sudo chmod MODE /opt/agent-workstation-kit/releases/VERSION/FILE` and stage again, until no file is named. Staging checks the content of each file too. It never repairs or replaces a release folder that exists.
  (TSK-1045)
- Folders that the Linux resource-limits unit created earlier under umask `027` or `077` keep their mode, and a new apply does not change them. To list closed folders without unfinished private ones, run `sudo find /etc/systemd /etc/sysctl.d /etc/profile.d /etc/agent-workstation-kit -type d -name '.wskit-dir-*' -prune -o -type d ! -perm -0055 -print`; an error about a missing folder is harmless. The list can include folders that the kit did not make. A kit file inside a folder does not prove that the kit made the folder. Run `sudo chmod 0755 FOLDER` only for a folder that you have confirmed as the kit's own and that nobody closed on purpose. Then run `sudo systemctl daemon-reload` and `sudo systemctl --user --machine=AGENT_ACCOUNT@ daemon-reload`, so that systemd reads the limits.
  (TSK-030)
- Close programs that write your shell startup files before you use `--apply`. A file that a program saves between the last comparison and its replacement can be lost (TSK-1064).
- Files named `.NAME.wskit-tmp-` and 16 hexadecimal digits beside your files are unfinished copies of an interrupted run of `1.0.0-alpha.1`. `wskit resume --restore-only` does not name them; you can delete them (TSK-1064).
- `1.0.0-alpha.1` does not record which settings `wskit agent-settings` changed. For a finished run of it, use `wskit agent-settings revert` instead of `wskit revert --to baseline` (TSK-1064).
- `1.0.0-alpha.1` cannot read a journal that this version has written. Undo your changes with this version before you go back to it (TSK-1064).
- The unit catalog and `registry/capabilities.toml` changed. Export a workflow
  plan again (TSK-1070).

## [1.0.0-alpha.1] - 2026-12-23

**This is what runs.** `wskit` 1.0.0-alpha.1 is a first trial version. It
changes two things under one account. It does not set up a workstation; the
scripts still do that.

| Part | On Ubuntu | On a Mac |
|---|---|---|
| `agent-placement` | Installs `~/.local/bin/agent-work-shell`. A shell started with it runs in its own group, `agent-work.slice`. If the user's service manager cannot be reached or refuses, the shell starts outside the group and prints a warning. `wskit` sets no memory limit for that group yet. | Installs the same file. A shell started with it runs at a lower priority. macOS has no memory limit for a group. |
| `agent-settings` | In a GNOME desktop session, turns off notifications on the lock screen and those of the GNOME settings daemon. | Changes nothing and says so. |

- **Which terminals:** with `--topology separate`, for an account that only
  agents use, `agent-placement` also adds a block to the zsh and bash startup
  files, so every interactive shell starts this way. Otherwise you set the file
  as the terminal shell in your agent manager by hand.
- **Preview first, with one exception:** a command changes the two parts only
  when you add `--apply`. The exception is
  `wskit agent-placement verify --move`: it moves running agent processes into
  the group at once, without `--apply`. On a Mac it lowers their priority.
- **Plan and next step:** `wskit plan` shows the whole setup for Ubuntu and
  macOS, but only the two parts above can be applied. `wskit next` names the
  first step and does not move on to the next one.
- **Do not edit the shell files while an apply runs.** Setup can overwrite an
  edit made at that moment.
- **No resume yet:** `wskit resume` and `wskit revert --to` change nothing and
  exit with status 2. Try this version on a test account, not on one you work in.
- **Undo of one part:** `wskit agent-placement revert` and
  `wskit agent-settings revert` preview by default. With `--apply` they brought
  back the old state in test folders; on a real account they are untested. After
  an interrupted apply they do not help: they stop with exit status 2 or 4.
- **Not working yet:** `setup` (except `setup --unit agent-placement`),
  `interview`, `status`, `migrate`, `adopt` and `unmanage` also change nothing
  and exit with status 2.
- **Announced below, but not usable yet:** the code of these parts is in the
  program, but no command can apply them: `accounts`, `agentctl`,
  `audit-agent`, `baseline`, `browser-tunnel`, `doctor`, `firewall`,
  `indexing`, `machine-identity`, `mcp`, `mesh-vpn`, `packages`,
  `remote-desktop`, `resource-limits`, `runtimes`, `shell`, `snapshots`,
  `workloads`, `workspace`, and the part of `agent-settings` that writes the
  settings of the agent programs. The entries about `resume`, `revert --to`,
  `adopt`, `unmanage` and the interview also describe code that no command
  reaches yet.

**If an apply or an undo of one part fails,** `wskit` puts back the files it
changed. A file that somebody else changed meanwhile stays as it is: the command
ends with an error and names the file and the saved copy from before the run. Save
your edit in another place before you apply again. The next apply that you approve
writes the kit's version again: the whole file `agent-work-shell`, and in a
startup file only the kit's block. This holds for files, not for the two GNOME
settings.

**On a full disk,** `wskit` may be unable to note that it left your file: the run
then ends with exit status 4 and the words `record the state after the change`,
and a later recovery can overwrite an edit that equals an earlier state of the
run. After a failed run on a full disk, compare your own files with your copy
before you start a recovery.

**If an apply is interrupted,** for example by Ctrl-C or a power cut, no file is
left half written: each one is the old or the new version, and the old versions
are in a backup. The next apply of the same part then stops with exit status 4
until you clear the interrupted run by hand. The same happens when an apply or an
undo fails and a folder, a file with a second hard link or a file that `wskit`
cannot read is in the place of one of its files: it stops with exit status 4 and
leaves the run open. For an interrupted apply these steps worked in test folders
on a Mac, with a stand-in for the GNOME settings. They have not been tried on a
real account yet:

1. Before anything else, copy the state folder to a safe place. It is
   `$XDG_STATE_HOME/agent-workstation-kit` if that variable was set when you ran
   `wskit`, otherwise `~/.local/state/agent-workstation-kit`. After step 6 the
   next apply deletes the backup of the interrupted run, even if that apply fails.
2. Open `record.json` in the `journal` folder of the state folder (for
   `agent-settings` in `journal/agent-settings`) and note the `run_id`.
3. If `receipts/RUN_ID.json` beside it says `verified`, the run was complete.
   Go to step 6.
4. Otherwise open `backups/RUN_ID/manifest.json` and put the old state back:
   - `absent`: the file was not there before the run. That does not say who made
     the file that is there now, so open it first:
     - It is the kit's own if it has the line `Written by wskit agent-placement`
       or `X-Wskit-Agent-Placement=true`, or if it holds only the block from
       `# BEGIN wskit agent-placement` to `# END wskit agent-placement`. If you
       have not changed it, delete it.
     - If it holds that block and other lines, remove only the block.
     - If you are not sure, or it is something else, keep the file.
   - `file`: first compare the file with the backup file named in `data`. The run
     itself changes only the block from `# BEGIN wskit agent-placement` to
     `# END wskit agent-placement`; it replaces `agent-work-shell` as a whole.
     - If there is no other difference, copy the old content back.
     - If something else differs, or you are not sure, keep the file. In a
       startup file, remove only that block.
   - For `agent-settings`, read the two old values in the backup file `state-0`
     and set them:

     ```bash
     gsettings set org.gnome.desktop.notifications show-in-lock-screen VALUE
     gsettings set org.gnome.desktop.notifications.application:/org/gnome/desktop/notifications/application/gnome-settings-daemon/ enable VALUE
     ```

5. Delete files with `.wskit-tmp-` in their name beside the files from step 4.
   There is at most one.
6. Move `record.json` out of the folder. Preview, then apply again.

Do not only move `record.json`: a later undo would then leave files behind. After
an interrupted undo the same steps bring back the state before the undo; then
run the undo again. The file `after.json` beside `manifest.json` is for `wskit`
itself; you do not need it here.

### Added

- `packages` unit (`internal/units/packages/`, `docs/packages.md`, EPC-013 Unit 2): installs exact-pinned APT packages on Linux (and refuses unpinned root `brew` on macOS, directing Homebrew installs to `packages-user`), rejects wildcards/moving tags and fails closed at `Plan` and `Apply` when a source drops a pin (`ErrPinUnavailable`), masks Linux `ssh.service`, `ssh.socket`, and `nxserver.service` before `apt-get install` and verifies effective masked+inactive state before and after install even on install failure (`ErrMaskFailed`), surfaces lasting masks and installs in `Plan.Changes`/`CannotUndo` and `Plan.ID`, and proves real-engine `Apply` plus backup-digest-verified retry-safe `Revert` (live `wskit` CLI wiring stays in `EPC-003`).
- `orca-seat-cli`, a narrow Orca CLI wrapper for sandboxed agent seats on Linux and macOS (`cmd/orca-seat-cli`, `internal/orcaseat`): it allows only `orchestration check`, `reply` and `send` and `terminal create`, `send` and `read`, each with a flag and value allowlist; it refuses any other subcommand, unknown flags, flags before the subcommand, values that start with `-` (except `--body-file -`), `--flag=value` forms and NUL bytes with exit 2; it runs the Orca CLI through `execve` with no shell, from fixed trusted install paths under the password-database home folder, never `PATH`, `HOME` or `ORCA_CLI_COMMAND`, and drops loader, runtime and remote-server variables. `orca-seat-cli-install plan|apply|verify|revert` (`cmd/orca-seat-cli-install`) keeps a managed copy at `~/.local/bin/orca-seat-cli`, refuses to replace or remove a foreign file or a link, shares its folder checks between plan and apply, and escapes control characters in its one-line records. The managed Claude settings add `"orca-seat-cli *"` to `sandbox.excludedCommands` and keep `"orca *"` (`internal/units/agentsettings`, EPC-009), each with its reason and undo. See [orca-seat-cli](docs/runbooks/orca-seat-cli.md).
- Curated references registry (`registry/sources.toml`, `internal/registry/sources.go`, EPC-026 AC-3): adds `registry/sources.toml` (embedded via `wskit.RegistryFS()`) indexing authoritative `https://` vendor docs per unit, capability, and topic with purpose, `last_verified`, `next_review`, and `review_grace_days`; validates entries strictly against the unit catalog and checks review freshness (warn within grace period, fail after); projects `contract.ExplainSource` slices and unit Markdown source sections; and covers `/registry/` under `.github/CODEOWNERS` and `tests/check_repository.py`.
- A minimal agent account on Linux, in the frozen shell and Python kit (`scripts/`, `agentctl/`, `config/`), as a documented exception to "fixes only" because the Go units are not started: `accounts.agent` accepts `agent-<person>` as well as `agent-NN`, within the 31-character group-name limit (`scripts/fleetctl.py`); the accounts phase sets every interactive home to `0700` and installs a polkit rule that refuses network, DNS, system unit, package, user, disk, power and time actions to `agent-*` accounts (`config/polkit/10-agent-workstation-deny.rules`), and its live check proves both; the agentctl sudoers drop-in sets `use_pty` for the agent, and `env_delete` for `DISPLAY`, `XAUTHORITY` and `KRB5CCNAME` where the host runs the original sudo (sudo-rs has no `env_delete` and always resets the environment); the resources phase caps the agent's whole `user-<uid>.slice` with the agent-work ceiling instead of removing that drop-in; `agentctl shell` runs under the agent's user manager in `agent-work.slice`, `shell` and `start` export `XDG_RUNTIME_DIR` and `DBUS_SESSION_BUS_ADDRESS`, and the new `agentctl keyring-unlock` reads a hidden password and unlocks the agent's gnome-keyring on stdin; the Linux baseline installs `gnome-keyring`; and the doctor fails when `gh` or `glab` keeps a token in a plain config file and warns 14 days before a GitHub or GitLab token expires (`scripts/lib/forge_tokens.py`).
- Fault-injection race tests and lint in Linux and macOS CI, the tagged race suite in `make go-check`, and a Go test (`tests/release/`) that builds and inspects its own binaries for the Go release targets (TSK-042).
- Schema 3 declaration, generated Go types and layered configuration (`schema/profile.toml`, `internal/schema/`, `internal/units/catalog/gen/`, `internal/cli/`, `testdata/profiles/`, TSK-011): declares every Schema 3 field, enum, constraint, metadata entry and safety-floor rule in `schema/profile.toml`; extends the TSK-005 generator (`go generate ./...`) to type-check and atomically generate `internal/schema/types_gen.go` alongside `enums_gen.go`, `catalog_gen.go` and docs tables with rollback on rename failure and staleness checks; implements full Go profile and fleet validation proven at parity against `scripts/fleetctl.py` and `scripts/validate-fleet.py` over 79 fixtures in `testdata/profiles/` plus all example profiles; implements six-layer precedence resolution (`kit-default`, `fleet`, `machine`, `user`, `env`, `flag`) with per-layer type checking, duplicate dotted/nested key refusal, and non-configurable safety-floor refusal (exit 2 naming the rule) across every layer; wires `wskit config get|set|explain|validate` in plain and `--json` modes (preview-by-default for `set`, full key/cross-field validation with secret redaction, metadata-preserving atomic replacement with parent-directory fsync, `WSKIT_*` env layer validation on single-file validate, and running-version default for `--fleet`); and registers `golang.org/x/text` as a direct dependency for Unicode NFKC parity.
- Contributor identity check and optional keyed HMAC digest list (`tests/public_scan_identity.py`, `tests/public_scan_keyed.py`, `tests/check_public_release.py`, TSK-008): reads local git identity, account name/full name, host name, macOS `scutil` / Linux `hostnamectl` names, and Tailscale node/tailnet names in memory at check time (reporting uninstalled Tailscale as absent and failing closed on source errors, timeouts, or missing required values); checks commit author/committer identities in trusted-base CI (`.github/workflows/public-scan.yml`) with incomplete-history refusal and `PUBLIC_SCAN_IDENTITY_VERIFIED=1` verification in `public-scan / result`; keeps the keyed HMAC digest list off by default (`tests/public_scan_modes.json`) with digest-only validation and untracked/CI-secret key loading; supports `block`/`warn`/`off` modes and tracked exemptions (`tests/public_scan_exemptions.json`); covers the new helpers in `.github/CODEOWNERS` and `tests/check_repository.py`; and documents CodeFlow-managed commit hooks and push-time identity enforcement in `docs/13-public-release-checklist.md`.
- `engine.Tx.SetState` and `StateProvider` registry (`internal/engine`, `internal/platform`, TSK-018): enforces SPC-001's order (undeclared-key and unregistered-provider refusal before any provider call, durable snapshot, `Write`, receipt row, with uncancelled bounded restore on write failure and one lock across the sequence) and passes `contracttest.TestTx`; adds `ProviderRegistry` plus Linux (`hostnamectl`) and macOS (`scutil`) `hostname` providers (using `hostname.localname` for the macOS local hostname state key, a pre-1.0 format change from the earlier draft key) with test fakes.
- Full file manifests (`internal/engine`, TSK-018): backs up and restores owner, mode, extended attributes and OS-native ACLs (recording unsupported filesystems as absent, clearing inherited ACLs when none were captured, and keeping the macOS `com.apple.provenance` exemption and symlink refusal), lifting the TSK-013 metadata refusal.
- Verified restore and package-database guard (`internal/engine`, TSK-018): validates the whole manifest before replaying, verifies restored content, metadata and state, runs configured `RestoreValidator` checks, wraps every restore error in `ErrRestoreFailed` (exit 4, intent left unfinished), bumps the intent record version to 2 (recording plan digest kind and plan-time dropped-xattr notes while still reading version 1 records cleanly, pre-1.0), and refuses package-database paths (including case-folded APFS and `/System/Volumes/Data` firmlinks) at backup and restore so packages revert only through the package manager.
- Serialised `SetState` contract check (`internal/contract/contracttest`, TSK-018 AC-4): signals second-call entry before starting the probe wait, checks contiguous event sequences, and documents why proving absence needs a time bound.
- Deterministic public-safety privacy scan (`tests/check_public_release.py`, TSK-007): blocks emails, phone numbers, IPv4/IPv6 addresses (private, public, and partial private prefixes), MAC addresses, real-looking home paths, private DNS names (`*.ts.net`, `*.internal`, `*.local`), cloud account/project IDs, chat/tracker user IDs, and secrets with no secret or name list; decodes and folds JSON/URL escapes, UTF-16, case, confusables, zero-padded octets, and glued prefixes; refuses NUL-byte binaries without a hash-bound exception (`tests/public_scan_binary_exceptions.json`); redacts findings to file, line, and rule only; enforces per-detector modes (`tests/public_scan_modes.json`) and expiring SHA-256 digest-bound exemptions (`tests/public_scan_exemptions.json`); runs from the trusted base revision on Linux and macOS in `.github/workflows/public-scan.yml` and `.github/workflows/ci.yml`; and covers all scan, config, workflow, and `.github/CODEOWNERS` paths with code-owner checks.
- The minimal engine (`internal/engine`, TSK-013): `engine.Tx` with atomic `WriteFile`, `EnsureBlock`, `RemoveBlock`, `Remove` and contained `Run`; per-path backup and manifest, a durable intent record and receipts; restore on failure; `Resume` with an identity check of the executor, a recovery claim, bounded emptying of the containment before the host lock, restore and reapply; the host then journal lock order; a grace period for cancel that never ends a package-manager transaction; a fault-injection harness (a `faultinject` build tag and a kill test at every apply boundary). Containment adapters run each tool in a transient systemd scope on Linux and a launchd job on macOS (`internal/platform/linux`, `internal/platform/darwin`), with fakes in `internal/platform/platformtest`. `cmd/agentctl` refuses everything outside its exact subcommand table with exit 2. Every engine file path is walked from `/` without following links; journal and backup folders are made durable before the intent; supervisors run by trusted absolute paths with a minimal environment, held at a launch gate until their identity is durable; each command's containment is proven empty before the unit moves on, and a containment that cannot be proven empty exits 4 instead of restoring; a live claimant keeps its recovery claim; targets with ACLs or extended attributes are refused (on macOS, the system `com.apple.provenance` attribute excepted) until a full metadata backup exists. A recorded process is signalled only while its identity matches: on Linux through a pidfd opened before the identity check; on macOS, which has no pidfd, the start time is re-read immediately before `kill(2)`, leaving a one-system-call window in which the PID could be reused.
- The `wskit` command tree (`internal/cli`), built with cobra and fang: the SPC-001 command matrix, one command per catalog unit with the unit verbs, the shared flags (`--json`, `--plain`, `--verbose`, `--quiet`, `--apply`, `--config` and `--stage`, with no `--scope`), the per-command flags (`setup --all` and `--unit`, `plan --unit`, `resume --restore-only`, `revert --to`, `disarm --run`), `version`, and bash, zsh and fish completion. Commands not built yet refuse with exit code 2. Errors carry a class that fixes the SPC-001 exit code, and `--json` reports them as `error.schema.json` documents, also when another flag's value is invalid (`github.com/spf13/pflag` becomes a direct dependency for that); `version` and `completion` refuse `--json` until they have a schema. The man page ADR 0005 asks for is deferred to TSK-039 under EPC-003, the CLI epic.
- The event sink (`internal/engine/events`): non-progress events are written to the run log before `Deliver` returns, progress events wait in a bounded buffer, the terminal UI gets every event once and in sequence order through a bounded queue that coalesces only progress events and replays missed events from the run log, writes stay in sequence order when deliveries overlap, coalesced progress never crosses a non-progress event, a stalled UI holds at most 8 waiting progress batches and merges older ones into one `coalesced` marker with the exact number of updates skipped, so a unit's own progress count is never read as skipped updates, `Close` waits until its context ends for the UI to get every event, and the first run-log write or replay error is kept for the engine to fail the step closed.
- `contract.StateProvider.Write`, so `Tx.SetState` can change non-file state: the fakes write through it after the declared-key check and snapshot, and the provider contract test checks read-back and undo through `Restore`.
- The core contracts as a Go package (`internal/contract`): the `Unit`, `Tx`, `DeclarativeTx`, `Sink` and `StateProvider` interfaces with their value and JSON wire types (`Next`, `Handover`, `Failure`, `Explain`, `CLIError`), closed typed enums with decode validation (including generated `UnitID`), JSON schemas with golden fixtures (`schema/json/`, `testdata/json/`), reusable fakes and contract tests (`internal/contract/contracttest`), and the command matrix as a typed table; `github.com/santhosh-tekuri/jsonschema/v6` becomes a direct dependency for schema tests.
- Go CI workflow (`.github/workflows/go.yml`) running `go mod verify`, `gofmt`, `goimports`, `go vet`, `golangci-lint`, `go test -race`, `govulncheck`, `go test ./...` and a release-target binary check on `ubuntu-24.04` and `macos-latest` with SHA-pinned actions, remote action-pin provenance verification (`tests/verify_action_pins.py` against `tests/action_pins.json`) on `ubuntu-24.04` only, Go targets in `.codeflow/test-config.json`, and fail-closed Git-aware scanning plus strict workflow action SHA-pinning enforcement in `tests/check_repository.py`.
- Go module (`go.mod`, `go.sum`), package layout under `cmd/` and `internal/`, root data embedding (`assets.go`), stub `wskit` and `agentctl` binaries that print their build version, `registry/tools.toml` pinning each direct Go library and build tool to its version and `go.sum` hash (checked by `internal/registry`, which refuses `replace` and `exclude`), and a `make go-check` target that tests and builds for Linux and macOS without cgo.
- CodeFlow full tier, on the released CodeFlow 3.1.1 with its digests pinned: skills, project records (`project-management/`), product, capabilities and architecture pages, and the Go roadmap with its 32 epics (`docs/plan/roadmap.md`).
- `.golangci.yml`, the lint configuration the Go code will be held to.
- The unit catalog, `registry/units.toml`, with a check that keeps the shared tables in the roadmap, the core spec and ADR 0005 current, and that finds cycles and dangling edges per OS.
- The engineering standard and review checklist (`docs/standards/`), checked from the pull request template.
- The traceability table from design decisions to epics, tasks and tests.
- Epic EPC-033 for a macOS indexing unit, and the `indexing` unit in the catalog; the resources and indexing epics come right after T2, and an `audit-agent` unit joins the catalog. `registry/presets.toml` holds the preset unit sets and best-practice defaults; the catalog marks conditional edges and waits.
- Day-zero `wskit` bootstrap for Linux and Apple silicon macOS: `scripts/bootstrap.sh --apply` downloads the pinned release from GitHub, checks its SHA-256 and its version, and installs it for the current user. It needs no key (TSK-006).
- Conductor recipe v1 in `AGENTS.md` and `templates/private-fleet/AGENTS.md` (TSK-014): replaces the `planned: issue #5` numbering with `planned: EPC-NNN` roadmap references, documents the `wskit plan` / `wskit next --json` / `WSKIT_PLAIN=1` conductor loop and pilot review/merge rules, and adds `internal/cli/manual_test.go` to check every `wskit` command and flag written in inline code spans or fenced command lines in both manuals.
  (TSK-014)
- Output modes and the plain and JSON front ends (`internal/ui/`, `internal/cli/`, `testdata/ui/`, TSK-015): implements SPC-001 mode precedence (`--json` over `--plain` and `WSKIT_PLAIN=1`, terminal UI only when both standard output and standard error are terminals and `TERM` is not `dumb`, else plain), accessibility resolution (`NO_COLOR`, `TERM=dumb`, non-terminal streams, narrow terminal width), versioned JSON result framing on standard output with JSON-line events on standard error, plain output with ANSI/carriage-return sanitisation and disabled prompts, unconditional suppression of tool output (`EventOutput`) from terminal streams in JSON and plain modes, `EventSink` and `ConsumeEvents` event-stream adapters, golden snapshot tests in `testdata/ui/`, and delegates `internal/cli` mode resolution, terminal checks, `NO_COLOR` fang gating, and error rendering to `internal/ui`.
  (TSK-015)
- Terminal views (`internal/ui`, TSK-016): Bubble Tea views for the plan (units by stage, changes, risks, cannot-undo items and non-default values), live progress, hand-over cards, root confirmations that approve only the exact typed phrase, the final report and the status dashboard, each with a golden file under `internal/ui/testdata/`. `ui.NewProgram` always turns Bubble Tea's signal handler off, ctrl+c in the progress view sends one cancel request to the engine and the view stays up until the run ends, `ui.CancelOnce` merges SIGINT, SIGTERM and UI cancels into one request, and secret prompts show only a mask and never print the value through `fmt`. Commands and verify lines stay outside the cards so they are never wrapped. Wiring the views into `wskit` commands follows TSK-015's output modes.
  (TSK-016)
- Interview rendering shell (`internal/ui/interview.go`, `internal/schema/interview.go`, TSK-017): a typed question model (text, secret, select and confirm questions in groups, each with its why, risk and undo notes, a default, and required or pattern checks) with question-set validation that refuses duplicate IDs, unknown kinds, out-of-list select defaults and any secret default; and a Huh form that renders any such set in quick mode (only questions marked quick, the rest keep their defaults) or custom mode (every question), shows validation errors inline without moving on, shows a why, risk and undo panel for the focused question, masks secret input, and returns the answers with a redacted copy for display. The questions, flags, `interview --json`, `--answers` and the digest parity stay with EPC-025.
  (TSK-017)
- Baseline unit and scope, ownership ledger, state digest, match digest with proven origins, and protected-access closure exemption (`internal/contract/baseline.go`, `internal/units/baseline/`, `internal/engine/`, TSK-019): adds the immutable `baseline` unit (capturing `pre-kit` or `as-found` state without ever overwriting an existing baseline, refusing revert, and publishing a non-secret public receipt for root baselines) and the root baseline scope gate in `engine.Engine` (refusing machine-changing root units and macOS `packages-user` until the public baseline receipt is verified while allowing standalone user-scope units); derives the `OwnershipLedger` (`created`, `created-auto`, `changed`, `removed`) directly from normalised before and after provider views with durable journal persistence and external reverse-dependency retention checks; computes canonical RFC 8785 SHA-256 `StateDigest` and `MatchDigest` with strict APT/dpkg history parsing (`unattended-upgrades`, `dpkg` repair), kit-ledger upgrade provenance, unknown-origin refusal on unrecorded Homebrew formula upgrades, exact bound human/unmanage exceptions, and exact non-wildcard `ProtectedAccessClosure` exemption and report formatting.
  (TSK-019)
- Restore points, `revert --to`, retention, kept `.deb` downgrades, protected-access closure enforcement, and stale-dependant tracking (`internal/engine/`, `internal/cli/`, `docs/reference/man/wskit.1`, TSK-020): adds durable `RestorePoint` recording (`RecordBaselinePoint`, `RecordPoint`, `RestorePoints`, `ResolvePoint` with `baseline` and `stable` alias, cross-account `AccountRefs`, and non-secret public export `restore-points.json`); adds `KeepDeb`/`KeptDebs`/`VerifyKeptDeb` for Ubuntu `.deb` downgrade packages with SHA-256 verification and `RetirePoint`/`Prune` retention that never prunes receipts, manifests, backups, kept `.deb` files, or staged release binaries referenced by any advertised point until retired first; implements `PlanRevert`, `RevertTo`, `RevertUnit` in reverse stage and dependency order with T3/T4 safeguard checks (`ErrSafeguardRequired`), drift detection (`stop`/`keep`/`overwrite`, exit 6), `ProtectedAccessClosure` preservation and post-revert baseline `CompareMatchDigest` verification, and the persisted `OpRevert`/`StatusReverting` interrupted-revert state machine (`UndoReceipt`, `RevertReceipt`, fault boundaries, and `Resume` resuming toward target without ever reapplying or rewriting an existing receipt); tracks applied units and transitive stale dependants in durable `unit-index.json`, refusing applies blocked by stale units (`ErrStaleDependant`) and re-verifying/reapplying them in dependency order via `ReverifyStale` and `Resume`; and wires `wskit restore-points`, `wskit revert --to`, and `wskit resume` in plain and `--json` modes with updated golden fixtures and regenerated man page.
  (TSK-020)
- Private per-step tool logs and structured failure records share one redactor with engine events. The engine reports unit drift and requires a choice before overwriting it (TSK-021). Version 3 intent records store the active step. The current binary still reads versions 1 and 2. A binary that supports up to version 2 treats version 3 records as corrupt.
  (TSK-021)
- Account-local engine transactions for the browser tunnel and a fault-injection stress suite for apply and recovery (TSK-022).
- Unit unmanage, adopt, tombstones, and draft-and-stop workflow (`internal/engine/`, `internal/cli/`, `docs/reference/man/wskit.1`, TSK-025): adds `PlanUnmanage`/`Unmanage`/`Tombstone`/`Tombstones`/`PlanUnmanageFromJournal` to remove active unit membership without touching the machine while persisting durable `UnitTombstone` records (`tombstones/<unit>.json`) that preserve receipt history across `Prune`, keep restore-point references intact, enforce root admission and `ApprovePlan` for root units, and attach bound `OriginUnmanageTombstone` match exceptions so a later `revert --to baseline` passes `CompareMatchDigest`; adds `PlanAdopt`/`Adopt`/`AdoptDrafts`/`IsFleetConfigPath` to transfer ownership back and update local user-scope configs without altering machine files, using the draft-and-stop path (`AdoptDraft` persisted in `drafts/`, exit 3 / `ErrAdoptDrafted`) for root units and fleet configs (detected via `--fleet-config`, `/opt/agent-workstation-fleet`, or `kit.lock` with symlink canonicalisation); and wires `wskit unmanage UNIT` and `wskit adopt UNIT` in plain and `--json` modes with regenerated man page.
  (TSK-025)
- The Go browser-tunnel unit previews, applies, verifies and undoes managed SSH host entries and the Linux workstation's shell hook setting (TSK-026).
  Undo refuses receipt targets from another home directory, and the engine rolls back a preflight failure after a command starts.
  An undo refused before it writes leaves the managed files untouched, so they keep their inode, timestamps, attributes and later edits.
  (TSK-026)
- Linux agent-work resource ceiling and early OOM unit (`internal/units/resourcelimits`, `internal/platform/linux`, EPC-010, TSK-030): computes `MemoryMax`, `MemoryHigh`, `CPUWeight` (on parent `agent.slice`), `CPUQuota` (on `agent-work.slice`) and `TasksMax` at run time from host RAM, CPU cores and desktop/headless role using the ADR 0005 section 7a reserve formula, labels explicit overrides in `plan` (`NonDefaults` and formatted derivations), manages `systemd-oomd` pressure settings and vendor drop-in overrides through a `StateProvider` with a documented kernel-OOM fallback when `systemd-oomd` is absent or opted out, restores slice files and oomd state byte-for-byte on revert, and reports work started outside `agent-work.slice` or outranking user-level overrides in `verify`.
  (TSK-030)
- Linux agent-work swap, zram, `/tmp` policy and disk free-space floors (`internal/units/resourcelimits`, `internal/platform/linux`, EPC-010, TSK-031): sizes `MemorySwapMax` from the swap device (`min(25% of swap device, 8 GiB)`, replacing active zram with planned zram rather than adding to it, never from RAM unless explicitly overridden), manages `vm.swappiness` persistently (`/etc/sysctl.d/60-agent-workstation-swap.conf`) and live through `linux.SysctlProvider`, sizes zram (`/etc/systemd/zram-generator.conf`) with a 25% portable form-factor default and 0% fixed default (refusing with a pointer to the `packages` unit when `systemd-zram-generator` is absent), enforces the `/tmp` policy by masking packaged `tmp.mount` through `linux.UnitMaskProvider` or redirecting agent `TMPDIR` and `XDG_CACHE_HOME` off tmpfs (`/etc/profile.d/60-agent-workstation-tmp-cache.sh`) when `/tmp` is tmpfs from fstab or a local unit, checks disk free-space floors (default 10%, persisted in `/etc/agent-workstation-kit/resource-floors.conf`) with advisory cache-cleanup guidance, implements `CheckPreconditions` for `engine.RootUnit` with fresh-unit persistence from `StagedInputs`, and restores every file and state byte-for-byte on revert while stating which restored changes (`zram`, `/tmp`) take effect only after a reboot.
  (TSK-031)
- macOS development-volume `indexing` unit and Darwin platform adapters (`internal/units/indexing/`, `internal/platform/darwin/`, `internal/registry/presets.go`, `registry/presets.toml`, `registry/sources.toml`, `docs/units/indexing.md`, TSK-033 / EPC-033 AC-1 to AC-6): parses `diskutil apfs list -plist` to detect or create a dedicated APFS development volume in the system container while unconditionally refusing the system volume, Data volume, reserved roles, and `/Volumes` symlinks; checks `.CloudStorage`, `Library/CloudStorage`, and the domains `fileproviderctl dump` reports fail-closed and lists every cloud sync root on refusal; turns off Spotlight (`mdutil -i off`), removes the `.Spotlight-V100` index directory (`mdutil -X`, recorded in `CannotUndo`), writes `.fseventsd/no_log` without following symlinks and restarts `fseventsd` once, and adds a Time Machine exclusion when a destination exists (or only disables the FSEvents on-disk log with `keep_spotlight`); persists a durable first-apply receipt that re-applies never overwrite so retry-safe `Revert` restores Spotlight, `.fseventsd/no_log` (including exact prior bytes and mode), and Time Machine exclusion to the state before the first apply; emits a System Settings Spotlight Privacy hand-over with `.noindex` only on kit-owned caches and a control-gated `mdfind`/`mdls` workspace probe when no dedicated volume exists; enables `indexing` by default for `developer` and `agent-host` across `minimal`, `standard`, and `full` tiers with opt-out and curated Apple documentation sources; and supports deferred initial state snapshots in `internal/engine/backup.go` for volume creation.
  (TSK-033)
- `firewall` unit (`internal/units/firewall/`, `docs/firewall.md`, `registry/presets.toml`, EPC-015 Unit 1, TSK-038): configures Linux UFW (default-deny inbound/routed, mesh-VPN SSH allow, explicit `firewall.mdns` `off`/`on`/`on-interfaces` keeping `5353/udp` off the mesh-VPN interface) and `/etc/avahi/avahi-daemon.conf` (`publish-workstation=no`, preserving operator `deny-interfaces`, `allow-interfaces`, plus `avahi-daemon` stop/disable when `off` and newly-added LAN interface drift detection in `Verify`/`Status`), configures macOS Application Firewall (`socketfilterfw` stealth mode and Bonjour incoming-block without touching `pf`), surfaces mDNS default reason/source/impact and macOS gaps directly in `Plan`, enforces the run+boot-bound dead-man timer / `remote_access=off` console confirmation / earlier-boot recovery claim / mesh-VPN preservation gates, and proves real-engine `Apply` rollback, real `eng.Resume` recovery, and retryable digest/drift-verified `Revert` (live `wskit` CLI wiring stays in `EPC-003` and `Engine.Revert` in `EPC-005`).
  (TSK-038)
- Two-step GitHub repository owner setup with previews, workflow prerequisite checks, and branch protection based on checks observed on the default branch (TSK-040).
- The `agent-placement` unit (`internal/units/agentplacement`, EPC-010, TSK-046) puts agent work inside the agent-work ceiling whatever starts it. A guarded block at the top of `.zprofile`, `.zshrc`, the bash login file and `.bashrc` restarts interactive shells through `~/.local/bin/agent-work-shell` (Linux: `systemd-run --user --scope --slice=agent-work.slice`; macOS: `taskpolicy -c utility` and `nice 5`), with a loop guard and a skip when already inside. The hook is on by default for a dedicated agent account and off, offered in `plan`, in the single-account topology. Optional app launchers (Linux user-unit drop-ins and desktop-file overrides, macOS LaunchAgents) are off by default. The agent-manager terminal shell is a guided hand-over. `verify` lists agent processes outside the ceiling, and a move runs only when the person chooses (Linux `StartTransientUnit` through `busctl`, macOS `taskpolicy` and `renice`). Revert removes the block, the wrapper and the launcher files and keeps the person's own startup lines. The unit joins `registry/units.toml`, the `standard` tier and the `agent-host` purpose, and `registry/capabilities.toml` states the macOS gap and the single-account default. Platform pieces are in `internal/platform/linux/placement.go` and `internal/platform/darwin/placement.go`. See `docs/agent-placement.md`.
  (TSK-046)
- `remote-desktop` unit (`internal/units/remotedesktop/`, `docs/remote-desktop.md`, EPC-017, TSK-048): configures Linux NoMachine (`stage = "remote"` in `registry/units.toml`) for `physical` mode by default (`CreateDisplay 0`, `PhysicalDesktopSharing 1`) or headless `virtual` mode with keyring warnings (refusing `virtual` on macOS), applies work-default privacy settings (`EnableScreenBlanking 1`, `EnableScreenBlankingEffect 0`, `EnableLockScreen 1`) with Wayland input and macOS curtain-mode gap disclosures, keeps `nxserver` masked until the firewall is active and the S5 dead-man barrier is disarmed, preserves file ownership and mode across `Apply`/`Revert`, implements live directive and service drift detection in `Status`, provides macOS Screen Sharing guidance-and-check-only support (firewall + lock-on-disconnect verification and numbered Standard vs High Performance client guides; `stage.macos = "-"` in `registry/units.toml`), and proves real-engine `Apply` rollback, real `eng.Resume` recovery, and retryable byte-for-byte `Revert` (live `wskit` CLI wiring stays in `EPC-003`, `Engine.Revert` in `EPC-005`, and live-host AC-5 desktop proof is an owner follow-up).
  (TSK-048)
- Optional local person-name warning on changed prose before push (`tests/public_scan_person_name.py`, `tests/check_public_release.py`, `tests/public_scan_modes.json`, `registry/tools.toml`, `docs/13-public-release-checklist.md`, TSK-050): scans only changed prose lines (Markdown/text docs outside fenced code blocks, code comments, commit messages, and an optional `--pr-body-file`) using Presidio `presidio-analyzer`, `spacy`, and `en_core_web_sm` (never `en_core_web_lg` by default) pinned by version, source, and SHA-256 checksum in `registry/tools.toml` (with `python-package` validation in `internal/registry`); runs locally only in warn-only mode (`warn` or `off`, printed on every run), exits immediately with a note in CI, enforces a 2.5-second wall-clock budget with graceful single-note skips on timeout, missing tools, or analyzer crash, never prints matched text or fails a push, and applies tracked SHA-256 exemptions from `tests/public_scan_exemptions.json`.
  (TSK-050)
- A link health checker for reference links (`internal/registry/linkcheck/`, TSK-1006): each link gets exactly one of `ok`, `moved` (with the new URL), `broken`, `refused` or `invalid`, with the HTTP status and a reason. It only reads: HEAD, then GET only after 405 or 501, a fixed user agent, no cookie or authorisation header, and at most 64 KiB of any body. A link moved only when its own answer is a permanent redirect; temporary redirects are followed up to five hops; a redirect to plain http, to another scheme, to localhost or to a loopback, private, link-local, shared, multicast or unspecified address is broken and names the rule. An IPv6 address that carries such an IPv4 address (NAT64, local-use NAT64, 6to4, Teredo, IPv4-translated or IPv4-compatible) is refused by the same rule. A result never repeats a credential: user information is removed from the listed URL, and a parse failure gives a fixed reason. It retries once after 429 or 5xx, bounds each request with a timeout, runs at most four requests at once, sorts results by ID, and stops when its context ends. `NewClient` follows no redirect, keeps no cookies, uses no proxy, refuses TLS below 1.2 and refuses to connect to those addresses after name resolution. Reading `registry/sources.toml`, staleness and the scheduled watch job come later in EPC-027.
  (TSK-1006)
- The core for verified kit pin moves in a private fleet (`internal/fleet/lock/`, TSK-1010): reads `kit.lock` (exactly one version line, no link); moves it only forward under semantic versioning, refusing the same version, a downgrade, a pre-release to an older final release and an invalid version, plus an injected platform-support check; verifies a local release folder before it changes the pin, parses `SHA256SUMS` strictly and checks the binary's SHA-256; and writes `kit.lock` atomically only after a plan whose inputs are unchanged. A target whose `kit.lock` line would be over the read limit is refused at `Plan`. When the folder sync fails after the rename, `Apply` returns `ErrNotDurable`, and `kit.lock` already holds the new version. The planner still requires a signature file beside `SHA256SUMS` and the fleet's `policy/allowed_signers`, so it does not accept this release, which carries checksums only. No command uses it yet. The `wskit fleet lock` command and the download come later.
  (TSK-1010)
- One kit pin move at a time on a fleet checkout (`internal/fleet/lock/`, TSK-1015): `Apply` takes an exclusive, non-blocking `flock` on the fleet root folder before it rechecks its inputs and holds it until `kit.lock` is renamed and the folder synced. A second `Apply` on the same checkout fails at once with `ErrMoveInProgress`, naming the fleet root, and writes nothing; a fleet root that is a link or not a folder is refused with `ErrInvalidRequest`. The lock covers one machine; moves on two machines are kept apart by the fleet repository's review of each `kit.lock` commit, and a network filesystem may not honour `flock`.
  (TSK-1015)
- `agent-settings` unit (`internal/units/agentsettings/`, `docs/agent-settings.md`, EPC-009, TSK-1035): adds the `ScopeUser` Go `agent-settings` unit for `contract.UnitAgentSettings` on Linux and macOS (`stage=agent`, depends on `tools`), applying declared no-prompts defaults, the Claude instructions route (AC-13), and the narrow `agy` Orca allow rule (AC-9) across every configured profile home (preserving existing JSON keys and TOML `[table]` structure without duplicate keys), verifying effective `agy` mode (AC-10), exporting library helpers (not auto-run in `Apply`) for owner-allowlisted Codex folder-trust sync (AC-6), project override detection (AC-5), and on-demand exact-path Claude Linux sandbox placeholder inspection/removal (AC-8), reusing `platform.CheckTrustedAncestors`, and covering byte-for-byte metadata revert, rewritten-`agy` create/replace revert, and interrupted-revert recovery.
  (TSK-1035)
- Registry pin-bump workflow (`internal/registry/bump.go`, `tests/check_repository.py`, EPC-026 AC-1, TSK-1044): implements the 5-stage `lookup -> compatibility -> vetting -> permission -> pin + record` pipeline rejecting floating/`latest`/range versions, verifying platforms/constraints/checksums/smoke tests and vetting before advancing (failing closed before smoke tests on checksum or signature errors), enforcing human-merged PR approval bound to tool, version, checksum, and PR head SHA (auto-merge forbidden; explicit operator approval for sensitive boundaries), updating single `[[tool]]` pins in `registry/tools.toml` while preserving comments and other entries, and enforcing exact semver pins in `tests/check_repository.py`.
  (TSK-1044)
- Verified release staging and safe prune (`internal/staging/`, EPC-026 / TSK-1045): stages checksum-verified releases under `/opt/agent-workstation-kit/releases/<version>/` with pre-`MkdirAll` ancestor checks, raw `..` rejection, `O_CREATE|O_EXCL` extraction, full mode-bit and ownership verification on reused releases, pre-swap ownership chain checks, flock-serialized atomic `current` swaps, and safe `Prune` refusing active, advertised rollback-point, armed dead-man timer, symlinked-root, and `os.SameFile` case-alias targets.
  (TSK-1045)
- Non-root Linux GNOME desktop notification settings and read-only `/var/crash` doctor check (`internal/cli/doctor.go`, `internal/cli/agent_settings.go`, `internal/platform/linux/gsettings.go`, `internal/units/agentsettings/gnome_notifications.go`, `internal/units/doctor/crash.go`, `scripts/lib/setup_cli.py`): wires `wskit agent-settings plan|apply|verify|revert|status|explain` to a `gsettings` `StateProvider` and `GnomeNotificationsUnit` that verifies an active GNOME desktop session, user D-Bus socket, and initialised dconf runtime state so preview is side-effect-free and headless or non-Linux hosts skip cleanly, checks key writability before mutating, skips unchanged keys during restore so policy-locked keys do not strand recovery, idempotently sets `org.gnome.desktop.notifications` `show-in-lock-screen=false` and `org.gnome.desktop.notifications.application:/org/gnome/desktop/notifications/application/gnome-settings-daemon/` `enable=false` for non-root desktop accounts (refusing UID 0), and reverts to the prior recorded value or `true`; wires `wskit doctor`, `wskit doctor verify`, and `scripts/setup-workstation.sh doctor` to scan `/var/crash` read-only for regular `*.crash` files while keeping `apport` enabled, quoting each filename on a single alarm line, and skipping cleanly on non-Linux or missing `/var/crash`; and documents keeping `apport` enabled plus the Linux gate/test-runner clean-exit rule in `docs/02-linux-setup.md`, `docs/09-validation-and-operations.md`, and `docs/runbooks/day-zero-linux.md`.
  (TSK-1050)
- Toolchains pinned by managed repositories (`internal/units/runtimes`, TSK-1052): the new `runtimes.repos` key lists repositories whose `go.mod`, `rust-toolchain`, `rust-toolchain.toml`, `.nvmrc`, `.node-version`, `.tool-versions` and `mise.toml` pins the runtimes unit reads without changing anything. The plan lists one `mise:install:<tool>@<version>` change per pinned version. Apply runs `mise install <tool>@<version>` outside the repository and enables `idiomatic_version_file_enable_tools` so the exact version is active in each repository. Verify checks it with `runtimes.repo_pins`, and a repeat apply changes nothing. Inexact, unparseable, unsupported, conflicting, unavailable or unverified pins stop the plan with a diagnostic naming the repository, pin file and version, and the unit never falls back to the host version. By default the unit checks each version upstream with `mise ls-remote` and reads the active version with `mise current` and `mise where`; it fails closed when mise is missing or a query fails. Every version in a pin file is checked, so a second, different version on a line or in a list is a conflict. Pin files over 1 MiB are refused before they are read, and versions with a malformed prerelease suffix such as `1.2.3-..` are refused. See `docs/runtimes.md`.
  (TSK-1052)
- The managed Zsh baseline exports `CLAUDE_AUTOCOMPACT_PCT_OVERRIDE` with a default of `40` when unset or empty and preserves any nonempty value.
  (TSK-1053)
- An opt-in Linux user service drop-in assigns a terminal worker to `agent-work.slice`. The installer previews by default, and the host audit can check the worker's loaded drop-in and live cgroup.
  (TSK-1054)
- `scripts/assemble_changelog.py`, with `make changelog-check` and `make changelog-assemble`, checks the changelog fragments and moves them, together with the `[Unreleased]` entries, under one dated release heading in `CHANGELOG.md`. It previews by default, and only `--apply` writes and deletes the fragments (TSK-1060).
- `browser-tunnel` unit package (`internal/units/browsertunnel/`, `testdata/tunnel/fixtures.json`, `docs/browser-tunnel.md`, EPC-006, SPC-002): implements the `SPC-002` Go protocol interfaces, single-use `0600` handle store (`Hook` never prints the URL; atomic `os.Rename` `Fetch` with `.used` tombstones and `.claimed`/`.tmp` sweep), strict `redirect_uri` loopback-only validation (`localhost`/`127.0.0.1`/`::1`, ports `1024..65535`), split pre-`ssh` `AckRecord` (exact deadline check) and post-`ssh` `PIDRecord`, anchored `^debug1:` + `ListenerProbe` spoof-proof readiness, dual-family IPv4/IPv6 port bind check, `flock` per-port lock with fail-closed `RecoverStaleJob`, separate-agent topology `OutcomeSkipped` gating, disk-backed `Status`, and real-engine `Apply`/`Verify`/`Revert` with interrupted-revert resume (real `systemd --user`/`launchd` supervisors, live `/proc`/`lsof` probes, and `wskit tunnel` CLI subcommands land in `EPC-003`).
  ([#88](https://github.com/sathyassn/agent-workstation-kit/pull/88))
- `shell` unit (`internal/units/shell/`, `dotfiles/zshrc.managed`, `docs/shell.md`, EPC-008): installs the managed `# BEGIN wskit-shell` .. `# END wskit-shell` block in `~/.zshrc` via `EnsureBlock` (preserving all foreign content byte-for-byte) plus `~/.zsh_plugins.txt`, guards interactive extras (`antidote`, `compinit`, prompt, aliases) on presence of `CLAUDECODE` or `AGENT_NONINTERACTIVE` (`-o interactive && -z "${CLAUDECODE+x}" && -z "${AGENT_NONINTERACTIVE+x}"`), supports `shell.prompt` (`default`/`starship`/`none`), and verifies `Apply` through the real engine, retry-safe `Revert` against real engine receipts and durable backups, and real `zsh` subshell behaviour (live `wskit` CLI wiring stays in `EPC-003`).
  ([#70](https://github.com/sathyassn/agent-workstation-kit/pull/70))
- MCP catalog unit (`internal/units/mcp/`, `registry/mcp.toml`, `docs/mcp.md`, EPC-012): implements `contract.UnitMCP` (`ScopeUser`, depends on `agent-settings`) applying exact-version-pinned `stdio` and HTTPS `http` MCP servers across `~/.config/wskit/mcp.toml`, `~/.claude.json` (preserving unrelated JSON keys, numbers, and user servers), and `~/.codex/config.toml` (`# BEGIN wskit-mcp` .. `# END wskit-mcp`); keeps chat-account connectors off by default unless explicitly opted in; emits sign-in hand-overs for interactive OAuth servers; and proves real-engine apply, verify, and interrupted multi-home revert.
  ([#140](https://github.com/sathyassn/agent-workstation-kit/pull/140))
- `accounts` unit (`internal/units/accounts/`, `docs/accounts.md`, EPC-014 Unit 2): supports `separate` (refusing privileged groups such as `sudo`/`wheel`/`admin`/`docker`/`lxd` on the working account) and `single` topologies, executes native macOS `dscl`/`createhomedir`/`dseditgroup` (disabling password before `UniqueID`/`PrimaryGroupID`/home with partial-failure cleanup) and Linux `useradd`/`usermod`/`gpasswd`/`userdel` commands via `tx.Run`, emits Linux `su -P` hand-overs with login keyring warnings ahead of `sudo passwd` (and a disabled-password note on macOS), ships a `unix.Open(O_DIRECTORY|O_NOFOLLOW)` + `openat(O_NOFOLLOW)` + `fstat` `.tar.gz` home archiver (`ArchiveHome` / `ArchiveWorkingHome` + `VerifyArchiveForManifest`, refusing hardlinks and symlink truncation), checks live `SUDO_USER`/session sign-ins and group drift in `Apply`/`Revert`, and proves real-engine `Apply` plus retry-safe `Revert` (live `wskit` CLI wiring stays in `EPC-003`).
  ([#145](https://github.com/sathyassn/agent-workstation-kit/pull/145))
- `machine-identity` unit (`internal/units/machineidentity/`, `docs/machine-identity.md`, EPC-014 Unit 3): validates and applies hostnames through `linux.HostnameProvider` (`hostnamectl`) and `darwin.HostnameProvider` (`scutil`) via `tx.SetState`, manages the Linux `/etc/hosts` `# BEGIN wskit-machine-identity` loopback block while refusing non-loopback conflicts (`ErrHostsConflict`), and proves real-engine `Apply`, `Verify`, and retry-safe snapshot + file `Revert` (live `wskit` CLI wiring stays in `EPC-003`).
  ([#139](https://github.com/sathyassn/agent-workstation-kit/pull/139))
- `mesh-vpn` unit (`internal/units/meshvpn/`, `docs/mesh-vpn.md`, EPC-016): adds the root-scope Go mesh VPN unit for `contract.UnitMeshVPN` on Linux and macOS, verifying root-owned binaries/ancestors, rejecting unknown keys/`tskey-`/`ask` hostnames, managing `tailscaled` via `StateProvider` and `tx.SetState` (with macOS `launchctl enable`/`bootstrap`/`disable`/`bootout`), emitting structured interactive sign-in hand-overs, verifying tailnet, hostname, tags, and mesh IP, and covering rollback, replace-revert, and interrupted revert.
  ([#77](https://github.com/sathyassn/agent-workstation-kit/pull/77))
- `agentctl` unit (`internal/units/agentctl/`, `docs/agentctl.md`, EPC-019): adds the Linux root-scope Go `agentctl` unit for `contract.UnitAgentctl`, verifying root-owned binaries and parent directories, enforcing AC-1 sudoers invariants (naming only `agentctl` with exact allowlisted subcommands, never `wskit` or wildcards), validating with `visudo -c -f` before atomic `0440` installation, and supporting retry-safe interrupted revert.
  ([#141](https://github.com/sathyassn/agent-workstation-kit/pull/141))
- `workloads` unit (`internal/units/workloads/`, `docs/workloads.md`, EPC-019): adds the Go `workloads` unit for `contract.UnitWorkloads` (`ScopeRoot` on Linux depending on `agentctl`; `ScopeUser` on macOS depending on `accounts`), forbidding `docker` group membership and requiring `/etc/subuid`+`/etc/subgid` on Linux, resolving trusted runtime binaries once (strict root-owned on Linux; executing-user or root-owned Homebrew binaries on macOS), recording `workloads.toml` with deferred root-scope readiness hand-over on Linux and `HOME`+trusted-`PATH` readiness probing on macOS, and covering interrupted revert.
  ([#142](https://github.com/sathyassn/agent-workstation-kit/pull/142))
- `snapshots` unit (`internal/units/snapshots/`, `docs/snapshots.md`, EPC-020): adds the Linux root-scope Go snapshots unit for `contract.UnitSnapshots` resolving the filesystem backend and optional ZFS dataset read-only in `Plan`, running `btrfs`/`zfs` snapshot creation inside `tx.Run` containment in `Apply` (with `Describe.Irreversible`/`Plan.CannotUndo` declarations and idempotent repeat `Apply`), guaranteeing snapshot outcomes never change the exit code and revert never depends on snapshots (with `engine.Engine` apply/verify tests and unit-level interrupted-revert tests until `EPC-005` wires full engine revert).
  ([#83](https://github.com/sathyassn/agent-workstation-kit/pull/83))
- Workspace unit (`internal/units/workspace`, EPC-021): creates the user workspace root and subdirectories, clones configured Git repositories with URL, branch, and symlink guards, tracks non-file layout state through `StateProvider` for rollback and fresh-process `engine.Resume`, and fails closed before deleting a repository during revert or restore if it has uncommitted/ignored files, stashes, a detached `HEAD`, unpushed commits or tags, or linked worktrees.
  ([#76](https://github.com/sathyassn/agent-workstation-kit/pull/76))
- `audit-agent` unit (`internal/units/auditagent/`, `docs/audit-agent.md`, EPC-022): adds the `ScopeUser` Go `audit-agent` unit for `contract.UnitAuditAgent` on Linux and macOS, verifying upstream S8b units (`shell`, `tools`, `agent-settings`, `mcp`) via a fail-closed `DependencyVerifier` interface, enforcing non-root account and path-trust guards, reporting a `Plan` blocker when the export parent directory is missing (matching `engine.Engine` until `EPC-005`), writing a redacted non-authoritative summary JSON (never authority for root steps or `stable` tagging), and covering rollback and interrupted revert.
  ([#146](https://github.com/sathyassn/agent-workstation-kit/pull/146))
- `doctor` unit (`internal/units/doctor/`, `docs/doctor.md`, EPC-022): adds the `ScopeRoot` Go `doctor` unit for `contract.UnitDoctor` on Linux and macOS (`stage=audit`), committing masked `0600` full root log + redacted public export output on disk (AC-7 per-run `<run-id>/` directory layout deferred to a follow-up task), surfacing drift with `adopt`/`re-apply`/`ignore` choices and exit-6 `ReadDriftError` (for `EPC-003` CLI wiring), 90-day OS end-of-support warnings, declared-policy and host-health evaluators, read-only coordinated reboot plans, fail-closed `AuditProvider` and root path trust checks, and interrupted-revert recovery.
  ([#147](https://github.com/sathyassn/agent-workstation-kit/pull/147))
- Schema 4 layered configuration library (`internal/schema/v4/`, `docs/reference/config-schema.md`, EPC-025): adds Schema 4 layered resolution (`default`, `derived`, `preset`, `file`, `cli`) aligned with `registry/presets.toml` (`developer`/`agent-host` purposes, `minimal`/`standard`/`full` tiers, purpose-derived `single`/`separate` topology), `Explain` provenance, derived defaults with no guessed git identity and secret/control-char/reserved-account refusal, quick/custom interview question ordering (`purpose -> tier -> topology -> plan`), exact digest parity between interview answers and `--set`/`--add`/`--remove`/`--config` mutations, and CI staleness verification of the generated Markdown schema reference (CLI command wiring follows under `EPC-003`).
  ([#84](https://github.com/sathyassn/agent-workstation-kit/pull/84))
- Fleet adoption runbook and migration guide (`docs/runbooks/converge-existing-host.md`, `docs/fleet-migration.md`, `docs/README.md`, EPC-032): documents `wskit` 1.0.0 host convergence with an as-found baseline, recording earlier hand changes in `records/HOST.toml`, mesh-VPN SSH proof and `wskit disarm`, stopping legacy VPN tunnels before migrating to `wskit vpn` and `wskit fleet` values, and retiring legacy fleet scripts after canary verification.
  ([#90](https://github.com/sathyassn/agent-workstation-kit/pull/90))
- The read-only resource assessment reports total RAM and swap on macOS and accepts `--account NAME` on Linux and macOS for process count, resident memory and CPU totals.
  ([#112](https://github.com/sathyassn/agent-workstation-kit/pull/112))
- Workstation guardrails and maintenance tooling (`scripts/agent-runaway-watchdog.py`, `scripts/run-bounded`, `scripts/proactive-worktree-cleanup.sh`, `scripts/os-update-check.py`, `scripts/apply-os-updates-linux.sh`, `config/systemd/user/`, `config/launchd/`): adds the Linux/macOS 4-dimension runaway watchdog (with pre-signal PID-reuse identity verification via `/proc` on Linux and fail-closed `ps` verification on macOS/non-Linux) and systemd/launchd templates, the `run-bounded` command wrapper, hardened Linux user-slice OOM/cgroup policy at formula v3 (`scripts/apply-resource-policy-linux.sh`, `scripts/lib/common.sh`, `scripts/lib/phase_verification.py`, `scripts/validate-host.sh`: 16 GiB desktop reserve at >=32 GiB RAM, 50% oomd pressure limit with oomd checks gated on `systemd-oomd` presence, 1 GiB disk-only swap cap, ordered 75% `orca_agents.slice` / 85% `agent-work.slice` / 100% `user-<uid>.slice` ceilings, `--protect-desktop-uid`, and refusal of earlier receipts requiring revert then reapply), proactive worktree cleanup, and OS update check and owner-authenticated Linux update helpers with unit and shell tests.
  ([#93](https://github.com/sathyassn/agent-workstation-kit/pull/93))
- A pushed version tag builds and publishes a `wskit` release (`.github/workflows/release.yml`): GitHub checks that the tag fits `VERSION` and points at a commit on `main`, builds the programs for `linux/amd64`, `linux/arm64` and `darwin/arm64` with `CGO_ENABLED=0`, and publishes them with their SHA-256 checksums in `SHA256SUMS`. The release stays a draft until every file is uploaded and read back, only the publish job can write, and no personal key is needed (TSK-004).
- `make release-rehearsal OUT=FOLDER` (`tests/rehearse_release.py`) builds a test release without GitHub: it tags a clone, runs the commands of the release workflow, installs with the unmodified `scripts/bootstrap.sh`, checks that only a complete release becomes public and that the installer refuses broken releases, and leaves a folder that installs offline on another machine (TSK-004).
- The branch policy allows CodeFlow's `task/TSK-NNN-<slug>` branches for
  standalone tasks and `plan/<slug>` or `plan/EPC-NNN-<slug>` branches for
  planning. `task/` takes that form only; every other prefix keeps its rule
  (`scripts/check_git_discipline.py`, `.codeflow/policy.json`, TSK-1001).

### Changed

- Run the repository and Go CI workflows only for pull requests targeting `main`, pushes to `main`, a nightly run and manual dispatches; a Go test (`tests/workflows/`) checks those triggers and the reported job names.
- Versions: the Python `0.2.0-rc` line is frozen and never released as a final 0.2.0; the Go `wskit` releases as `1.0.0-alpha.N`, `-beta.N`, `-rc.N`, then `1.0.0` (`docs/maintenance/releasing.md`).
- `.codeflow/policy.json` sets `git.security_review` and `git.dep_audit` to `warn`, as CodeFlow 3.1.1 writes them for the full tier, so the CI security review stops failing closed on a missing key.
- The branch policy allows the `codeflow/` prefix, so CodeFlow can publish its ID registry branch (`codeflow/registry`).
- The pre-push hook skips the full `make ci-check` gate for a push that only fast-forwards `codeflow/registry` with commits that add or edit `ids/<KIND>/<n>.toml` files; any other ref, delete, new branch, merge commit or other path still runs the gate, and the commit-range privacy scan still runs on those commits.
- The repository scan allows two exact sandbox wildcards only inside CodeFlow's own folders, and skips link checks there. CodeFlow's model-evaluation skill is left out until its eval case IDs stop matching CodeFlow's own secret scan.
- Keep hosted macOS runners free for `main`: every push to `main` gets its own `CI` and `Go CI` concurrency group, so a later push or manual run no longer cancels it (TSK-1059). The long Go checks and every macOS job run at night and by hand, not on a pull request or a push.
- A pull request records its changelog entry in its own file under `changelog.d/` instead of editing `CHANGELOG.md`, so open pull requests no longer conflict there. `make repo-check` now fails when a pull request that is not a release adds an entry to `CHANGELOG.md`, and when a release leaves fragments behind (TSK-1060).
- `scripts/bootstrap.sh` replaces an older `wskit` that it installed itself. It keeps a file that somebody else put there or changed, never goes back to an older version, and keeps the old program when the new one does not match its checksum, does not run or reports another version. It reports success only when the final path then holds a regular file with the right checksum. A second run downloads and checks its files first; if another run is then changing the program, it stops and leaves the program as it is (TSK-006).
- `wskit plan` shows `indexing` on macOS as skipped, "Not available in this version", because `wskit indexing plan` and `wskit indexing apply` are not wired yet. `wskit indexing explain`, `verify`, `status` and `revert` work, and `docs/units/indexing.md` lists all six. Export a new plan: exports made before this change are refused because `registry/capabilities.toml` changed (TSK-1062).
- **Breaking:** the JSON of `wskit doctor` and `wskit doctor verify` has `schema_version` 2. `ok` is `null` for a skipped check, where it was `true`, and `status`, `scope` and `host_audit` are new. A script that reads it must accept version 2, read `status` (`ok`, `alarm` or `skipped`), and treat `"ok": null` as not checked, never as healthy. The exit codes are unchanged (TSK-1062).

### Fixed

- A failed `wskit` apply or undo no longer overwrites a file that somebody else changed while it ran. It compares each file directly before it puts the old one back, and leaves and names a file that is neither the old one nor its own. If a folder, a file with a second hard link or a file that it cannot read is in that place, it still stops with exit status 4 and the run stays open. After a crash the recovery cannot tell whether the last write happened, so it takes the last two recorded states for its own and replaces an edit that equals one of them. A save in the moment between that comparison and the replacement can still be lost (TSK-1001).
- `scripts/check_git_discipline.py` now allows the uppercase CodeFlow task-id token (`TSK-<digits>`) in branch descriptions while keeping lower-case kebab-case required everywhere else and continuing to accept existing lowercase `tsk-<digits>` branches (TSK-1057).
- `.codeflow/git-hooks/reference-transaction` now loads `scripts/check_git_discipline.py` from `HEAD` while keeping transaction input on stdin, falling back to a conflict-free index stage-0 or working-tree checker only when `HEAD` is unborn or lacks the checker, so allowed ref updates succeed during working-copy merge conflicts and orphan/checker-less branch switches while protected-ref policy still fails closed if the checker is missing or invalid; `.codeflow/policy.json` is still read from the working tree (TSK-1046).
- `fleetctl.py validate` now requires ASCII digits (`[0-9]`) instead of Unicode `\d` in `tooling.mise_version`, rejecting non-ASCII numerals at parity with the Go Schema 3 validator.
- A branch that merges `origin/main` can be pushed again. When the remote branch already existed, the pre-push privacy scan (`scripts/check_git_discipline.py`) took every commit since the remote branch's old tip, so it rescanned main's squash commits and refused the GitHub `Co-authored-by` noreply trailer that a pull request merge leaves there. It now leaves out commits reachable from the destination's live branch and tag tips, read with `git ls-remote` at the push location and kept only when this repository holds them, for existing branches as well as new ones. Local remote-tracking refs are no longer trusted, so a branch deleted or rewound on the destination cannot hide a commit from the scan. Commits new to the destination are scanned as before, and when the listing fails, times out or comes back empty only the remote branch's old tip bounds the scan (the whole history for a new branch).
- CodeFlow id reservations can be pushed again. The pre-push hook (`scripts/check_git_discipline.py`) names commits pushed only to `codeflow/registry` with the scan's new `--registry-commits` option, and for those commits alone the email and identity rules skip the `issuer` line of `ids/<KIND>/<NNN>.toml` when that line holds exactly a GitHub noreply address. Every other line, path and ref is scanned as before (TSK-008).
- The `private-dns` check allows Go's local-time selector (the `Local` member of package `time`) as one more exact allowed value; the check is otherwise unchanged. Linear-time checks of the public scan now run million-character inputs in a child process that is killed after 60 s, so only a stall fails them. The scan of a typical change prints the time of the best of five runs and fails no test because of it.
- `fleetctl.py run ... --apply` now exits 2 and prints platform-accurate `setup-workstation.sh` executor commands (with recovery/connection-context flags and staged root apply) or the Linux-only error for `agentctl` on macOS, so changes never bypass locks, receipts, source digests or staged-root checks; preview and read-only `audit` stay, docs now show the executor path, and `tests/check_repository.py` fails if a doc shows `fleetctl run ... --apply` again.
- On macOS, `execute-setup.py` now places the privileged host lock under `/Library/Application Support/agent-workstation-kit/run/` (top folder `0755`, run folder created and required at root-owned `0700` on both OSes, checked with `secure_root_path`; a Linux run folder an earlier executor left at `0755` is tightened to `0700` in place on the same inode, any other loose mode is refused) instead of group-writable `/var/run`, with a macOS CI job verifying real root lock contention.
- `install-local-deb-linux.sh` now refuses to install NoMachine `.deb` packages unless the UFW firewall is active with `DEFAULT_INPUT_POLICY=DROP` and `DEFAULT_FORWARD_POLICY=DROP`.
- `agent-work-shell` falls back to the plain shell, with a warning, when it cannot start a scope in `agent-work.slice`, so a terminal never closes immediately.
- The Linux resource policy now caps agent work in a dedicated `agent-work.slice` under the agent's user manager, with memory shares of RAM, systemd-oomd, swap, zram and `/tmp` policy, a receipt and an exact `--revert`; `agentctl start` runs sessions inside it.
- `scripts/agent-work-shell` runs an agent manager's terminals inside `agent-work.slice`; the host audit and phase verifier fail when a claude, codex, grok or agent-manager pty process runs outside it.
- The resource policy overrides vendor oomd defaults so oomd acts only on `agent-work.slice`, shows the current oomd settings in the preview, and treats static, alias and runtime-enabled oomd as enabled.
- An interrupted resource-policy apply no longer blocks `--revert`.
- The Linux resource policy (`scripts/apply-resource-policy-linux.sh`) now uses reserve-based sizing by default (8 GiB desktop or 2 GiB headless fixed reserve plus 2% of RAM, optional `--measure` baseline at 1.5x non-agent slices, `MemoryHigh = MemoryMax - min(10%, 8 GiB)`, `MemorySwapMax = min(25% of swap, 8 GiB)`, `CPUWeight=50`, `CPUQuota` from reserved cores, refusing below 2 GiB), shows every value's derivation in the preview, keeps percentage flags as explicit overrides, and adds optional profile fields `resources.reserve_fixed_gib`, `resources.reserve_cores`, and `resources.cpu_weight`.
- The memory reserve is a share of RAM: `resources.os_memory_reserve_percent` and `--memory-reserve-percent` replace the deprecated `os_memory_reserve_gib` and `--memory-reserve-gib`; the schema migration check accepts that rename.
- The resource policy puts `CPUWeight` on `agent.slice`, the parent that competes with the desktop's `app.slice` and `session.slice`, instead of on `agent-work.slice`, where it had no sibling to divide CPU with.
- Resource-policy apply and revert write every file atomically, hold a lock on the state directory, and record each step before and after it, so an apply or revert stopped at any point can be reverted or finished.
- `--measure` is informational only: it reads every top-level cgroup except the agent's `agent.slice` and never changes the reserve.
- The resource receipt keeps the approved inputs, readings and values; a repeat apply reuses them, and the phase verifier checks the slices against the receipt and against the values systemd holds.
- The resource policy refuses a host whose user manager does not delegate the cpu controller, integer flags that are not plain numbers of at most six digits, a `--memory-max-percent` that leaves less than the reserve or 2 GiB (unless `--allow-small-reserve`), and a symlinked state path.
- Planned zram counts toward the swap total that sizes `MemorySwapMax`, and the preview says when the core reserve is lowered on 1 or 2 CPUs.
- `validate-host.sh` rejects a MemoryMax below 2 GiB, a MemoryHigh not below MemoryMax, a CPUQuota below 100% and a missing MemorySwapMax or `agent.slice` drop-in weight; the profile migration check no longer ignores `reserve_fixed_gib`, `reserve_cores` and `cpu_weight`.
- Resource-policy `CPUWeight` now lives in `/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf` without `ConditionUser=` so it applies to every user's `agent.slice` (backing up any existing drop-in and removing `.d` only if created by apply), new receipts record the formula version and receipts from an earlier version or formula are refused without migration, the verifier parses systemd timespans (`1min`, `2min 4s`, `500ms`, `infinity`) for `CPUQuotaPerSecUSec`, apply/revert verify `/var/lib`, `/var/lib/agent-workstation-kit`, any existing lock file and `/proc/self/fd/9` before locking `/var/lib/agent-workstation-kit/resource-policy.lock` and flush each new state directory and its parent before writing policy files, and `--zram-percent` replaces any active zram size in the swap total rather than ignoring or adding to it.
- `wskit agent-settings apply --apply` and `wskit agent-placement apply --apply`
  no longer stop on the baseline check on a fresh account: the first apply
  records the account-local baseline in the unit's journal before it changes
  anything. The record captures the files the unit declares and is labelled
  `pre-kit`, or `as-found` when the account already holds kit receipts. An
  existing record, or a link at the record path, is never replaced (TSK-019)
- Repository owner setup reads up to 300 push runs on the default branch, page by page, and reports a check it did not see as not seen in the last N runs; a failed page stops it before any write. Its interactive `before-merge --apply` asks for deploy keys, secrets and variables before it writes any other setting (TSK-040).
- The release guide now says to set the new tag in `scripts/bootstrap.sh`, which accepts only the release it names; a test fails when the installer, its runbook and a `1.0.0` series `VERSION` differ (TSK-004).
- A refused or stopped `scripts/bootstrap.sh` no longer leaves new empty folders in the home folder (TSK-006).
- `wskit doctor` and `wskit doctor verify` no longer report a skipped check as healthy. They say that they check only crash reports in `/var/crash` on Linux, and name `scripts/validate-host.sh` for the full host audit (TSK-1062).
- `wskit plan` no longer says that `wskit doctor` checks indexing on Linux (TSK-1062).
- Setup no longer stops on a `.zshrc` that is the unchanged template of v0.2.0-rc.7. The `agent` scope preview names the replacement, and the approved apply keeps a copy as `.zshrc.v0.2.0-rc.7` and installs the current template. The plan ID covers the replacement, and `scripts/install-shell-baseline.sh` needs `--replace-earlier-zshrc` for it. Any other changed file is still refused, now before Antidote is installed, and so is a link to a missing file (TSK-1062).
- `status` for the `agent` scope shows its receipts without reading `.zshrc`, and no longer prints a plan ID; the preview prints it (TSK-1062).

### Security

- The kit builds with Go 1.26.12, which fixes the standard-library vulnerabilities govulncheck reports as reachable in Go 1.26.1 (in `net/http`, `crypto/tls`, `crypto/x509` and others); the newest is GO-2026-7052 (TSK-1016).

### Upgrade notes

- The scripts still set up a workstation, with the repairs listed above, and now report `1.0.0-alpha.1`. A private fleet that moves to this version changes its `kit.lock` to `1.0.0-alpha.1` in a reviewed pull request.
- Export the execution plan for `setup-workstation.sh` again, then preview and approve the new plan ID.
- Setup replaces a `.zshrc` only when it is the unchanged template of `0.2.0-rc.7` and you approved the preview. It keeps a copy as `.zshrc.v0.2.0-rc.7`. To undo, move the copy back.
- If you built `wskit` from the source before, export its plans again and read `status` in the JSON of `wskit doctor`: `"ok": null` means not checked.

## [0.2.0-rc.7] - 2026-11-20

### Added

- One setup entry point, `scripts/setup-workstation.sh`, with a guided walkthrough in Rich or plain text; UI packages are optional. ([#6])
- The walkthrough validates input, asks for typed approvals, and shows progress, status, and retry and role hand-over guidance. ([#6])
- Owner-scope execution from a portable reviewed plan, with host and scope approval, live postcondition checks, private receipts and resume after failure. ([#6])
- Profile-selected APT and Homebrew packages and apps, installed only when missing. ([#6])
- A pinned, signature-reviewed mise bootstrap for new Linux accounts. ([#6])
- macOS local-account creation with hidden vendor password prompts, and verification of managed accounts. ([#6])
- Project-locked Playwright browser checks and a digest-pinned OrbStack container probe on macOS. ([#6])
- Executable TCP, SSH, SFTP and reconnect checks (`check-access`). ([#6])
- `fleetctl setup PROFILE --handoff-draft` prints a reviewable host handoff for a fleet-managed target and writes nothing. ([#8])
- `fleetctl setup PROFILE` readiness checks the committed profile and handoff, clean source checkouts and optional exact revisions, then runs the platform readiness launcher. ([#8])
- `fleetctl setup` never applies changes; execution and resume stay with `setup-workstation.sh`. ([#8])
- `fleetctl setup --execution-context` is forwarded to the readiness launcher, which reports NOT READY unless it is `host`. ([#8])
- An expanded private-fleet template: source-toolkit context, placeholders, repository boundaries, validation, deployment flow and governance. ([#8])
- A Bash 4 validation gate (`make bash-check`) that also fails for a shell that is not Bash, with macOS contributor instructions. ([#8])
- Regression and subprocess-fixture tests for preview, approval, failed-phase resume, repeat runs, drift, tampered source and configuration preservation. ([#6])
- An agent operating manual in `AGENTS.md` (boundaries, map, rules, task recipes, output formats, hand-over format), and `CLAUDE.md` that includes it. ([#10])
- A release procedure in `docs/maintenance/releasing.md`: version choice, changelog section, annotated tag and GitHub release, decided by the owner. ([#10])
- `make repo-check` fails when a change to `scripts/`, `config/` or `templates/` adds no `[Unreleased]` changelog bullet. ([#10])
- `make repo-check` fails when `AGENTS.md` names a path, setup action, `fleetctl` subcommand or flag that does not exist. ([#10])

### Changed

- `CHANGELOG.md` follows Keep a Changelog, with an `[Unreleased]` section grouped by kind and one linked bullet per change. ([#10])
- The README reads in order: what the kit is, how it fits together, quick start, then details; the docs index lists every runbook. ([#10])
- macOS readiness uses the Homebrew Bash that the macOS day-zero guide now installs. ([#8])
- Cancelling the walkthrough, including with end of input, exits 130 instead of 0. ([#6])
- Plan preview warns when the working tree differs from its commit. ([#6])
- Root commands in the docs name the staged copy absolutely and run through a system interpreter, and the runbook states this root rule. ([#6])

### Fixed

- Fleet entry points report a failed `git worktree list` as an error with exit 2 instead of a traceback. ([#8])
- Planning refuses a symlinked fleet root, as `fleetctl setup` does. ([#8])
- macOS handoff drafts use the day-zero `"$PYTHON_BIN"` instead of a bare `python3`. ([#8])
- Remote-hardening verification works with more than one SSH user (`sshd -T` prints one `AllowUsers` line per user). ([#6])
- Human and admin accounts keep their own shell; only the agent account must use zsh. Failed account and SSH checks print their reason. ([#6])
- The Ubuntu package check requires each unit to be enabled, not just one of them. ([#6])
- Tailnet firewall verification accepts plain `ufw status` output, which omits `IN` for incoming rules, so a correct hardening never verified. ([#6])
- Verbose `ufw status` output is also accepted, and outgoing and routed rules never count, in the setup verifier and in `validate-host.sh`. ([#6])
- The shared installer works with Apple's system Bash, and new Mac agent shells find the selected Homebrew. ([#6])
- If the SSH guard record cannot be written, its masks are removed, or named for manual removal when that also fails. ([#6])
- A running phase keeps the journal lock until it exits, so killing only the executor cannot let a rerun run the same phase alongside it. ([#6])
- When a leftover background process holds the lock, the refusal says so and names the lock file to inspect with `lsof`. ([#6])
- Preview, status, doctor and readiness write no bytecode caches; readiness sends `make check` bytecode to a temporary prefix. ([#6], [#8])
- The guided plan export creates no folders, and readiness runs `git` without optional locks. ([#6], [#8])

### Security

- Root runs only from a fully root-owned `/opt/agent-workstation-kit`, for preview and status as well as apply. ([#6])
- As root, the entry point uses system PATH tools and the system bash before any check, because sudo on macOS keeps the caller's PATH. ([#6])
- Root APT installs and SSH-guard release run the same staged-copy check. ([#6])
- As root, staged helpers re-run themselves with an empty environment and run Python isolated without bytecode (`python3 -I -B`); the macOS package step refuses root. ([#6])
- A fresh OpenSSH install stays guarded until hardening validates the firewall and SSH policy. ([#6])
- Remote-hardening verification evaluates `sshd -T -C` for every SSH user and the agent, from loopback and a tailnet address. ([#6])
- Because test mode cannot evaluate every `Match` criterion, it also refuses any `Match` block that sets password, keyboard-interactive or root-login options. ([#6])
- Account verification proves that the agent and service accounts hold no sudoers command grant. ([#6])
- Planning, `fleetctl setup`, `fleetctl init --fleet-root` and both readiness launchers refuse a private fleet root inside the public kit. ([#6], [#8])

### Upgrade notes

- Schema 3 profiles remain valid; the new package and account choices are optional.
- Use `scripts/setup-workstation.sh` to export a new execution plan, and preview each owner scope before approving it.
- Existing configuration and conflicting installed versions are preserved; a reviewed merge or upgrade may be needed.
- Keep root applies in matching root-owned `/opt` snapshots, never `sudo` on a user checkout, and use one private journal per executing account.
- Software fixtures do not qualify a fresh physical Ubuntu or Mac install, account and Secure Token behaviour, SSH package scripts and recovery, or GUI and reboot acceptance.
- Keep fleet pins unchanged until independent review and live qualification.

[#6]: https://github.com/sathyassn/agent-workstation-kit/pull/6
[#8]: https://github.com/sathyassn/agent-workstation-kit/pull/8
[#10]: https://github.com/sathyassn/agent-workstation-kit/pull/10

## Earlier untagged release candidates

The release candidates below were recorded before releases were tagged. None
of them has a Git tag or a GitHub release.

### 0.2.0-rc.6 (untagged)

- Added a preview-only resumable setup plan with target/content binding and
  private evidence checkpoints for Ubuntu and macOS.
- Added generic remote Mac listener/TCP-before-pairing, Orca reconnect,
  named-user Apple Screen Sharing, transfer, sleep and recovery acceptance.
- Distinguished source worktrees from staged snapshots, full revision/version
  evidence from remote freshness, and host attestation from sandbox probes.
- Enabled non-pruning ref packing with a protected branch that has no upstream;
  tested the installed hook lifecycle and retained ambiguous deletion guards.
  Default ref pruning remains a documented maintenance limitation.
- Clarified native Ethernet qualification, installer recovery boundaries,
  architecture-specific Homebrew and independent per-role authentication.

Upgrade: schema 3 remains unchanged. Run pilot readiness from the source
worktree in an ordinary target-host terminal with `--execution-context host`.
Keep journals outside the public kit; review the new plan and checkpoint scope
before resuming. Optional app/source choices still require a reviewed private
supplement and manual vendor steps. This candidate has no fresh Ubuntu or Mac
hardware qualification; keep the fleet pin unchanged pending live evidence,
independent review and approved release publication.

### 0.2.0-rc.5 (untagged)

- Closed final cross-model release-review gaps in resource-limit boundaries,
  macOS identity/runtime consistency, remote-access hardening, agent session
  delegation, pilot validation, public CI and contributor/security guidance.
- Added regression coverage for the corrected first-use and policy paths.
- Allowed GitHub-authenticated Dependabot branch names and generated PR/commit
  bodies while retaining conventional subjects, secret scans, and test gates.

### 0.2.0-rc.4 (untagged)

- Promoted macOS to a first-class documented target with an ordered day-zero
  path from Setup Assistant through supervised setup-agent handoff.
- Documented operator access from macOS, Windows, Linux, iPadOS, iOS and Android,
  including transport, desktop, shell, file-transfer and recovery boundaries.
- Replaced environment-specific public examples with neutral namespaces and
  added release checks that reject non-neutral concrete hostname examples.
- Hardened macOS snapshot staging, readiness runtime/profile checks and
  privileged trust boundaries after interactive Claude and Grok reviews.
- Reworked the documentation into one explicit entry path and one authoritative
  page per topic; removed historical model-review transcripts from user docs and
  fully introduced the selected remote KVM products.
- Adopted Codeflow's Git discipline as a self-contained branch, commit,
  pull-request, protected-ref, secret, and pre-push policy with local hooks and
  hosted enforcement; the public toolkit has no private Codeflow dependency.

### 0.2.0-rc.3 (untagged)

- Added one ordered day-zero Linux path from first boot through supervised
  setup-agent and operational-agent handoff.
- Added a non-privileged startup readiness command with unit coverage.
- Added a complete documentation map, page navigation, concise contents lists,
  explicit privileged staging instructions and automated discoverability/link
  checks.
- Require the approved private profile to be committed before staging, publish
  toolkit/fleet snapshots through a rollback-capable temporary area, and reject
  symlinked or dirty private-fleet inputs during readiness checks.

### 0.2.0-rc.2 (untagged)

- Added a fleet-unique, human-friendly `machine.display_name` without weakening
  the stable technical hostname and UUID conventions.
- Added a preview-first identity phase that sets Linux pretty names or macOS
  Computer Names and atomically installs a root-owned local identity manifest.
- Added local identity drift, runtime-hostname, and NSS-resolution checks plus
  serialized, case-insensitive fleet display-name collision prevention. The
  canonical ASCII label alphabet rejects mixed-script and whitespace lookalikes;
  local resolution must terminate on a host interface or loopback address.
- Added explicit GitHub, GitLab, and Atlassian provider-principal inputs plus
  service-account creation, credential-brokering, CLI, MCP, and recertification
  guidance.
- Added schema v3 and a read-only schema-2 migration checker/runbook. Hardened
  the privileged identity directory, hostname-resolution preflight, credential-
  shaped input rejection, no-follow allocation locking, retirement/nested-profile
  gates, multi-operator identity rules, error recovery, and audit coverage.
  Privileged identity and remote-hardening applies now verify Tailscale peers or
  inspect process ancestry, so `sudo` cannot turn an SSH session into an
  apparent local-console session merely by clearing `SSH_CONNECTION`.

### 0.2.0-rc.1 (untagged)

- Renamed the toolkit to `agent-workstation-kit` and adopted the final
  `namespace-class-NNN`, `agent-NN`, and assigned `admin-NN` conventions.
- Added schema v2 with deployment ownership, persistent UUIDv4, asset and
  hardware identity, explicit resource headroom, deferred KVM, and Secure Boot.
- Added safe draft generation, external private-fleet support, toolkit locking,
  cross-profile collision checks, and retired-hostname enforcement.
- Added a reusable private-fleet template and separated public automation from
  private inventory.
- Added Minisforum MS-S1 Max acceptance and pinned RTL8127 DKMS guidance that
  retains Secure Boot, verifies MOK enrollment, builds source unprivileged, and
  tests kernel-update prerequisites.
- Updated Linux/macOS workflows, source-control identities, security boundaries,
  release checks, and the bundled setup skill.
- Made apply mode flag-only even under a hostile inherited environment, split
  read-only and mutating `agentctl` delegation, and added exact tmux targeting.
- Pinned Herdr and shell plugins, added toolkit-lock enforcement to every
  external-fleet command, and added migration and public-consistency checks.
- Made remote hardening require an explicit console/Tailscale-SSH context,
  labeled automated versus manual evidence, and added a fail-closed public
  conduct-contact gate.

### 0.1.0-rc.1 (untagged baseline)

- Added preview-first bootstrap, account, access, tooling, workload, resource,
  and host-audit automation.
- Added the shared-account session broker, initial profiles, tests, and guides.
