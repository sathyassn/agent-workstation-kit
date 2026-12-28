# Agent Workstation Kit

Set up dedicated Ubuntu and macOS machines where AI coding agents (Codex,
Claude Code, Grok Build) run long-lived work, with every change previewed
before it is applied.

Current version: **1.0.0-rc.1**, a release candidate and not 1.0.0. Use it on a
machine that you can set up again. The Linux and macOS hardware exercises in
the [public-release checklist](docs/13-public-release-checklist.md) are still
open. The [changelog](CHANGELOG.md) lists the changes and every point that no real
machine has shown yet.

## What it is

- **Scripts** that install and verify a workstation. Each previews by default
  and changes the machine only with `--apply`.
- **One entry point,** `scripts/setup-workstation.sh`, that plans, runs and
  resumes the setup and checks the result.
- **Machine profiles:** one TOML file per machine describes its platform,
  accounts and tools.
- **A private-fleet template** for the repository where an organisation keeps
  its real machines. This public kit holds no real machines, people or secrets.
- **Guides and a setup skill** for the person and the AI agent doing the setup.
  Agents start with [AGENTS.md](AGENTS.md).

## The new program, `wskit`

`wskit` replaces the scripts step by step. To install it, follow
[Install `wskit`](docs/runbooks/bootstrap-wskit.md).

### What it does today

This describes 1.0.0-rc.1. The version before it, 1.0.0-alpha.1, has only two parts,
`agent-placement` and the GNOME settings of `agent-settings`.

| Area | What `wskit` sets up | Parts |
|---|---|---|
| Record | The state from before the first change as administrator | `baseline` |
| Programs | The programs of the kit from Ubuntu or Homebrew, Node.js, and the exact versions of the tools, among them Codex and Claude Code | `packages` on Ubuntu, `packages-user` on a Mac, `runtimes`, `tools` |
| Accounts and names | The names of the machine; a check of the account for the agents beside those of the people, which an administrator makes by hand, and on Ubuntu the command with which people work in it | `machine-identity`, `accounts`, `agentctl` |
| Work of one account | The zsh setup, the name in Git commits, the project folders | `shell`, `git-identity`, `workspace` |
| Agent programs | Whether Claude Code, Codex, Grok and `agy` ask first, by who uses the login; the same MCP servers for all four; on a Mac the Orca app | `agent-settings`, `mcp`, `orca` |
| Sign-in from another computer | A program on a remote Ubuntu workstation finishes its sign-in in the browser of your own machine | `browser-tunnel` |
| Containers | Podman on Ubuntu, Colima on a Mac | `workloads` |
| Load | A group for agent work, on Ubuntu with a limit for memory and processor; on a Mac a watch that stops runaway programs, and project folders out of the search | `agent-placement`, `resource-limits`, `runaway-watch`, `indexing` |
| Ways in | The private network, SSH only with a key, the firewall, and on Ubuntu your NoMachine server | `mesh-vpn`, `ssh`, `firewall`, `remote-desktop` |
| Way to the office | The traffic to the hosts that you name, through the VPN of your office | `vpn` |
| Always on | On a Mac that stands in one place: no sleep, and a start after a power failure | `power` |
| Care | A check of all parts, and one of an account in which agents work; on Ubuntu a snapshot of a disk with btrfs or ZFS | `doctor`, `audit-agent`, `snapshots` |

[Parts that `wskit` can apply](docs/parts.md) says for each part what it does on Ubuntu
and on a Mac, and who runs it. An administrator runs the parts for the whole machine with
the program at `/opt/agent-workstation-kit/bin/wskit`, and
[puts it there first](docs/runbooks/bootstrap-wskit.md#install-it-for-administrator-steps).

- **Setup in one go:** `wskit setup` shows every part in its order, and
  `wskit setup --apply` applies those of your account. With `sudo` and the program
  for administrators it does those of the machine. See
  [Set up a whole machine](docs/setup.md).
- **Preview first, with one exception:** a command changes the machine only when you
  add `--apply`. The exception is `wskit agent-placement verify --move`: it moves
  running agent processes into the group for agent work at once. On a Mac it lowers
  their priority.
- **A way back when you are shut out:** `ssh`, `firewall`, `remote-desktop` and, on
  Ubuntu, `vpn` can block the way that you came in. If you do not confirm such a change
  within 10 minutes, it goes back by itself. You confirm over a new connection, for
  `vpn` at the machine itself. See [Safety timer](docs/safety-timer.md).
- **Undo:** each part has its own `revert`, for example `wskit shell revert`. It
  previews by default and names what it does not take back, such as installed
  programs. If somebody changed a file or a setting since, it changes nothing there
  and names it. Undo `baseline` last.
- **Approval value:** each command for the whole machine needs `--approve-plan` with
  the value from its preview, for the apply and for the undo. For the parts of one
  account only the undo needs it. The undo of `agent-settings`, `orca` and
  `runaway-watch` needs none.
- **Folders that others can write in:** the parts for one account keep their
  journal below `~/.local/state`. If the group or everybody can write in one of
  these folders or in a folder above, the parts change nothing and exit with
  status 2. On Ubuntu, plain `mkdir` makes such a folder. The preview says so too
  and names the command, for example `chmod g-w ~/.local`.
- **Undo for an account:** `wskit revert --to baseline` undoes the changes of the
  account that runs it. It is not available as root. For `orca` it names
  `wskit orca revert`, which takes the app back too.
- **Health check:** `wskit doctor` asks every part how it is and changes nothing. See
  [Doctor](docs/doctor.md).
- **Sign-in from another computer:** [`wskit tunnel auth`](docs/browser-tunnel.md) opens
  the sign-in of a program on a remote workstation in your own browser.
- **Two commands for tests:** [`wskit resource-limits run`](docs/units/heavy-jobs.md)
  starts a heavy job on a Mac only when memory allows it, and stops the newest one
  when memory is critically short. [`wskit repository-test`](docs/repository-test.md)
  runs a repository's own full test and keeps the result.

### What it cannot do

- **What a person installs or decides:** Homebrew, Tailscale, the NoMachine server,
  every sign-in, passwords, disk encryption and the list Search Privacy of a Mac. The
  previews say when such a step is due.
- **Machine profiles:** `wskit` reads its options from the file of `--config` and not
  from a profile of a fleet. For a machine in a fleet, use the scripts.
- **Putting files back after a crash:** after an interrupted run of an account,
  `wskit resume` names the saved copies with their folder and shows the steps, with
  a command for each file that is not as it was before the run. When the folder of such
  a file is a link now, or not a folder, it shows no command and says why. You run the
  commands by hand. The steps are also in the
  [runbook](docs/runbooks/converge-existing-host.md) (step 3). For the parts of the
  whole machine one command does this: see
  [power](docs/units/power.md#after-an-interruption).
- **Next step:** `wskit next` names the first step and does not move on to the next
  one. Use `wskit setup`.
- **Other commands:** `interview`, `status`, `migrate`, `adopt` and `unmanage`
  change nothing and exit with status 2.

### What no real machine has shown yet

The automated tests use temporary home folders and made-up machines. Five parts also ran
in a throwaway Ubuntu 26.04, in an earlier build and with forced stops and power cuts:
`baseline`, `shell`, `runtimes`, `agent-placement` and `agent-settings`. The release
page says whether this version ran in virtual machines with Ubuntu 26.04 and with macOS,
which parts ran and what was found. Try this version on a machine that you can set up
again.

**No real Mac has run the kit.** Nobody has seen these there yet:

- power settings, sleep, and the start after a power cut
- disk encryption beside the account of the agents
- the whole list of programs from Homebrew
- Remote Login and the firewall of macOS, with a real connection from outside
- containers with Colima, from the sign-in to the sign-out
- the list Search Privacy
- a portable Mac

**On both systems** these are open: a real sign-in to the private network, the speed and
the picture of the remote desktop, and Ubuntu on a physical machine. The section "Not
proven yet" in [Parts that `wskit` can apply](docs/parts.md#not-proven-yet) lists the
points of each part.

## How it fits together

```text
  agent-workstation-kit (public)   your private fleet repository
  scripts, defaults, guides        machines/<host>.toml, policy, assignments
              |                           |
              +---------------------------+  kit.lock pins a kit version
              |                           |
              v                           v
   reviewed kit copy (staged   <---  reviewed profile
   to /opt for root scopes)          for one machine
              |
              v
      setup-workstation.sh: plan -> preview -> person approves -> apply -> verify
              |
              v
      workstation: named people + admin account + shared non-admin agent account
```

Each workstation is reached privately:

```text
person on any device
   |
   +-- Tailscale + NoMachine --> agent desktop (Codex, Claude, Grok, browsers)
   +-- Tailscale + SSH -------> named person's shell --> agentctl --> agent sessions
   +-- Tailscale + KVM -------> firmware, boot and recovery console (if deployed)
```

A remote KVM (keyboard, video, mouse) device is the out-of-band console for when
the operating system or remote desktop is unavailable.

Keep the fleet repository private even though this kit is public. Pin and review
kit releases rather than forking; fork only when local automation must diverge.

## Quick start

You need a freshly installed machine, a person at its console, and a private
fleet repository made from [`templates/private-fleet`](templates/private-fleet).

**Ubuntu:**

1. Before power-on, open the [first Linux pilot checklist](docs/runbooks/first-linux-pilot.md)
   for a new hardware model.
2. Follow [day-zero Linux](docs/runbooks/day-zero-linux.md) to the readiness check.
   Hand control to the setup agent only at that readiness gate.
3. Plan, preview and apply each scope with [automated and resumable setup](docs/runbooks/resumable-setup.md).
4. For a new hardware model, finish the pilot evidence before treating the node
   or model as approved.

**macOS:**

1. Follow [day-zero macOS](docs/runbooks/day-zero-macos.md) to the readiness check.
2. Continue with the [macOS setup path](docs/03-macos-setup.md) and
   [automated and resumable setup](docs/runbooks/resumable-setup.md).

**For a machine in a private fleet,** draft its handoff and check readiness with
[guided fleet setup](docs/runbooks/guided-fleet-setup.md) first.

**Machine profiles:** create a draft with `setup-workstation.sh init` (preview,
then `--write`). The initializer allocates the UUID and checks uniqueness, so
never invent one or replace an existing profile. Resolve every `ask`, get the
profile reviewed, and commit it with the fleet's `kit.lock` before staging.

The entry point in short:

```bash
./scripts/setup-workstation.sh            # guided walkthrough in a terminal
./scripts/setup-workstation.sh --help     # actions: init, plan, run, resume, status,
                                          # check-access, workloads, doctor

# Export the plan for one machine to a private folder outside the kit:
./scripts/setup-workstation.sh plan --fleet-root FLEET \
  --profile machines/HOST.toml --export-plan PRIVATE/execution-plan.json

# Preview one scope; nothing changes until a person approves and you add --apply:
./scripts/setup-workstation.sh run --plan-file PRIVATE/execution-plan.json --scope agent
```

## Learn more

| Need | Guide |
|---|---|
| The full, ordered documentation | [Documentation home](docs/README.md) |
| How the design works | [Architecture and operating model](docs/00-architecture.md) |
| Create a machine profile | [Profile onboarding](docs/01a-onboarding-profile.md) and [field reference](docs/01b-profile-field-reference.md) |
| Configure Ubuntu or macOS | [Linux setup](docs/02-linux-setup.md), [macOS setup](docs/03-macos-setup.md) |
| Reach a Mac remotely | [Remote Mac](docs/runbooks/remote-mac.md) |
| Accept the MS-S1 Max | [Hardware runbook](docs/hardware/minisforum-ms-s1-max.md) |
| Operate or grow the fleet | [Validation](docs/09-validation-and-operations.md), [rollout](docs/12-fleet-rollout-and-change-management.md) |
| Release a new version | [Releasing](docs/maintenance/releasing.md) |

## Repository layout

| Path | Purpose |
|---|---|
| [`scripts/`](scripts) | The entry point and preview-first setup, validation and security scripts |
| [`config/`](config) | Kit defaults and example profiles in `config/profiles/` |
| [`templates/private-fleet/`](templates/private-fleet) | Starting structure for a private fleet repository |
| [`docs/`](docs/README.md) | Guides, runbooks, decisions and vendor sources |
| [`agentctl/`](agentctl) | Shared agent sessions that record which named person started them |
| [`skills/setup-agent-workstation/`](skills/setup-agent-workstation/SKILL.md) | Setup-agent instructions and approval boundaries |
| [`tests/`](tests) | Repository, documentation, profile, security and repeatability checks |
| [`.codeflow/`](.codeflow/README.md), [`.github/`](.github) | Commit, branch and pull-request policy, and CI |

Real profiles, assignments, serial numbers, asset tags and deployment evidence
never belong here; keep them in the private fleet.

## Safety and checks

- Scripts preview by default. `--apply`, `sudo`, account and access changes,
  sign-ins, firmware, recovery and deletion need a person's approval.
- Repository checks do not certify a live machine. Record firmware, drivers,
  endpoint management, remote access, backup and restore, and workload evidence
  separately before approving one.

```bash
make check          # portable repository and unit checks
make ci-check       # adds mandatory ShellCheck
make public-check   # deterministic public-readiness checks
```

The shell checks need Bash 4 or newer. On macOS, install it with Homebrew; see
[CONTRIBUTING.md](CONTRIBUTING.md).

## Contributing and support

- [CONTRIBUTING.md](CONTRIBUTING.md): branches, commits, changelog entries,
  reviews and releases. Local hooks and hosted checks enforce the policy; no
  Codeflow installation is needed.
- [Code of Conduct](CODE_OF_CONDUCT.md), [support](SUPPORT.md) and
  [security policy](SECURITY.md).

## License

Licensed under the [Apache License 2.0](LICENSE). The kit configures independent
vendor products and is not sponsored or endorsed by OpenAI, Anthropic, xAI,
Tailscale, NoMachine, Minisforum, GL.iNet or other referenced vendors.
