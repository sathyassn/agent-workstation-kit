# Documentation

[Repository home](../README.md) · [Start Linux](runbooks/day-zero-linux.md) · [Start macOS](runbooks/day-zero-macos.md)

This is the complete documentation index. A day-zero runbook is the controlling
procedure for a new host; the topic guides it links explain decisions or provide
reference detail. Do not combine fragments from several pages into a new setup
sequence.

## Choose a path

| Goal | Start here |
|---|---|
| Set up the first Linux pilot | [First Linux pilot](runbooks/first-linux-pilot.md), then [day-zero Linux](runbooks/day-zero-linux.md) |
| Set up another Linux host | [Day-zero Linux](runbooks/day-zero-linux.md) |
| Draft a fleet machine's handoff and check readiness | [Guided fleet setup](runbooks/guided-fleet-setup.md) |
| Plan, run and resume the setup of a host | [Automated and resumable setup](runbooks/resumable-setup.md) |
| Set up a first Mac mini by hand, without a fleet and without knowing the Kit | [First Mac mini](runbooks/first-mac-mini.md) |
| Do the same on a first Ubuntu machine | [What is different on Ubuntu](runbooks/first-ubuntu-machine.md) |
| Set up a whole machine with `wskit setup` | [Setup](setup.md) |
| Set up a Mac | [Day-zero macOS](runbooks/day-zero-macos.md) |
| Configure an already prepared host | [Linux setup](02-linux-setup.md) or [macOS setup](03-macos-setup.md) |
| Converge an existing host onto `wskit` (`wskit` 1.0.0+) | [Converge an existing host](runbooks/converge-existing-host.md) |
| Migrate a private fleet from frozen scripts to `wskit` (`wskit` 1.0.0+) | [Fleet migration guide](fleet-migration.md) |
| Create or change a machine profile | [Profile onboarding](01a-onboarding-profile.md) |
| Operate, validate, or troubleshoot a host | [Validation and operations](09-validation-and-operations.md) |
| Contribute to the toolkit | [Contributing guide](../CONTRIBUTING.md) |

```text
choose platform and recovery
          |
          +--> first Linux/new model: pilot before-power-on checklist
          |
          v
day-zero OS + bootstrap account
          |
          v
validated private profile + reviewed snapshots
          |
          v
supervised setup agent, one phase at a time
          |
          v
remote access + acceptance tests + burn-in
          |
          v
approve one host, then canary later changes
```

## New-machine sequence

Read the row for the current stage. The linked runbook tells you when a human,
script, or setup agent acts and where approval is required.

| Stage | Controlling page | Result |
|---|---|---|
| 1. Understand | [Architecture](00-architecture.md) and [selected stack](00a-final-stack.md) | Trust boundaries, identities, repositories, and default products are understood. |
| 2. Decide | [Planning worksheet](01-planning.md) | Ownership, naming, recovery, access, policy, and optional tools are decided. |
| 3. Prepare a Linux pilot | [First Linux pilot](runbooks/first-linux-pilot.md) | Before-power-on decisions and evidence are ready for the first node or a new hardware model; skip this stage for an already approved model. |
| 4A. Start Linux | [Day-zero Linux](runbooks/day-zero-linux.md) | Ubuntu, the bootstrap account, committed profile, and safe setup-agent handoff are complete. |
| 4B. Start macOS | [Day-zero macOS](runbooks/day-zero-macos.md) | Setup Assistant, recovery, committed profile, and safe setup-agent handoff are complete. |
| 5A. Configure Linux | [Linux setup](02-linux-setup.md) | Approved Linux phases are applied and checked. |
| 5B. Configure macOS | [macOS setup](03-macos-setup.md) | Approved macOS phases and manual gates are complete. |
| 6. Connect safely | [Security and resources](07-security-and-resources.md), then [remote access and files](08-network-remote-access-and-files.md) | The host remains recoverable and responsive while remote work is enabled. |
| 7. Prove readiness | [Validation and operations](09-validation-and-operations.md) | Reboot, access, load, browser, restore, and recovery evidence is recorded. |
| 8. Roll out | [Fleet rollout](12-fleet-rollout-and-change-management.md) | A proven change advances through canaries and reviewed cohorts. |

## One authoritative page per topic

These pages own their subject. Other pages should link here instead of
restating changing product choices, field definitions, or operating rules.

| Topic | Authoritative page |
|---|---|
| System design and identity flows | [Architecture and operating model](00-architecture.md) |
| Default product choices | [Selected workstation stack](00a-final-stack.md) |
| Required decisions and optional-tool interview | [Planning worksheet](01-planning.md) |
| Profile workflow and private-fleet boundary | [Profile onboarding](01a-onboarding-profile.md) |
| Every TOML field and allowed value | [Profile field reference](01b-profile-field-reference.md) |
| Schema 4 generated configuration reference (`wskit config explain`) | [Configuration schema reference](reference/config-schema.md) |
| Linux configuration phases | [Linux setup](02-linux-setup.md) |
| macOS configuration phases | [macOS setup](03-macos-setup.md) |
| What each part of `wskit` does on Ubuntu and on a Mac | [Parts that `wskit` can apply](parts.md) |
| How the remaining parts are built side by side | [Agreement for the remaining parts](plan/full-kit-agreement.md) |
| Local users, privileges, and `agentctl` | [Accounts and access](04-accounts-and-access.md) |
| The names of a machine | [Machine identity](machine-identity.md) |
| How people work in the account of the agents | [agentctl](agentctl.md) |
| Containers and a browser for the agents | [Workloads](workloads.md) |
| Who works on the machine | [Accounts](accounts.md) |
| Installed developer tools | [Development tooling](05-tooling.md) |
| Pinned language runtimes (`mise`) | [Runtimes unit](runtimes.md) |
| The programs of the kit on Ubuntu | [Packages](packages.md) |
| The programs of the kit on a Mac, with Homebrew | [Packages for a Mac](packages-user.md) |
| The exact versions of the tools of an account | [Tools](tools.md) |
| Shell baseline, managed `.zshrc` block, and `CLAUDECODE` guard | [Shell unit](shell.md) |
| Name and address that Git writes into commits | [Git identity unit](git-identity.md) |
| Project folders of an account, and repositories | [Workspace unit](workspace.md) |
| The same MCP servers for every agent program (`wskit mcp`) | [Extra services for agents](mcp.md) |
| Who uses a login, and whether the agent programs ask first (`wskit agent-settings`) | [Agent settings](agent-settings.md) |
| Record of the machine before the first administrator change (`wskit baseline`) | [Baseline](units/baseline.md) |
| Project folders out of the Mac search | [Indexing unit](units/indexing.md) |
| Sleep and restart after a power failure on a fixed Mac | [Power unit](units/power.md) |
| GitHub, GitLab, Atlassian, and model identities | [Agent and provider identities](06-agent-and-source-control-identities.md) |
| Host security and resource controls | [Security and resource controls](07-security-and-resources.md) |
| Agent work cannot take the whole machine | [Resource limits unit](units/resource-limits.md) |
| Agent work inside the ceiling from any terminal or app | [Agent placement unit](agent-placement.md) |
| Heavy jobs that wait when a Mac is short of memory | [Heavy jobs on a Mac](units/heavy-jobs.md) |
| Watch that stops a runaway program on a Mac and shows what it stopped | [Runaway watch unit](runaway-watch.md) |
| Orca on a Mac: install, start at sign-in, terminal check | [Orca unit](units/orca.md) |
| Changes that can shut you out, and how they go back by themselves | [Safety timer](safety-timer.md) |
| Who gets in over SSH | [SSH](ssh.md) |
| The private network with Tailscale, and who signs in | [Mesh VPN](mesh-vpn.md) |
| The VPN of your office, only for the hosts that you name | [VPN](vpn.md) |
| Snapshots of a disk | [Snapshots unit](snapshots.md) |
| The firewall on Ubuntu and on a Mac | [Firewall](firewall.md) |
| Whether an account in which agents work is still set up | [Audit-agent](audit-agent.md) |
| Mark a machine on which everything answers as `stable` | [Stable point](stable-point.md) |
| Network, remote desktop, KVM, and file movement | [Network, remote access, and files](08-network-remote-access-and-files.md) |
| Finish the sign-in of a remote program in your own browser (`wskit tunnel`) | [Browser tunnel](browser-tunnel.md) |
| Your NoMachine server on the private network only | [Remote desktop](remote-desktop.md) |
| Acceptance, burn-in, and maintenance | [Validation and operations](09-validation-and-operations.md) |
| A repository's own full test and its kept result (`wskit repository-test`) | [Repository test](repository-test.md) |
| Health check of every part and of the machine (`wskit doctor`) | [Doctor unit](doctor.md) |
| Human/script/setup-agent boundaries | [Responsibility matrix](10-human-script-agent-matrix.md) |
| Vendor claims and research dates | [Primary-source register](11-primary-sources.md) |
| Inventory, migrations, canaries, and cohorts | [Fleet rollout and change management](12-fleet-rollout-and-change-management.md) |
| Migrating a private fleet to `wskit` (`wskit` 1.0.0+) | [Fleet migration guide](fleet-migration.md) |
| Publication and production gates | [Production and public-release checklist](13-public-release-checklist.md) |
| Product purpose, users and non-goals | [Product](product.md) |
| What the kit does, by capability | [Capabilities](capabilities.md) |
| Code layout and areas of the Go kit | [Architecture](architecture.md) |
| `wskit` commands, flags and exit statuses | [wskit manual](reference/README.md) |
| Phases, epics and their order | [Roadmap](plan/roadmap.md) |
| Which epic, task and test proves each design decision | [Traceability](plan/traceability.md) |
| One named agent account per person, and what it can and cannot do | [Minimal agent account](plan/minimal-agent-account.md) and its [stress test](plan/minimal-agent-account-stress-test.md) |

## Task runbooks

| Task | Runbook |
|---|---|
| Install the pinned Go binary as the setup user, and for administrator steps | [Bootstrap `wskit`](runbooks/bootstrap-wskit.md) |
| Start and hand off a Linux host | [Day-zero Linux](runbooks/day-zero-linux.md) |
| Start and hand off a Mac | [Day-zero macOS](runbooks/day-zero-macos.md) |
| Draft a handoff and check readiness for a fleet machine | [Guided fleet setup](runbooks/guided-fleet-setup.md) |
| Plan, preview, apply and resume each setup scope | [Automated and resumable setup](runbooks/resumable-setup.md) |
| Accept remote access to a Mac (listener, pairing, Screen Sharing) | [Remote Mac](runbooks/remote-mac.md) |
| Bring a Mac that runs agents back after a power cut | [After a power cut](runbooks/after-power-cut.md) |
| Test the kit on the first real Mac mini, smallest risk first | [Order of the tests](runbooks/first-real-mac-tests.md) |
| Stage reviewed macOS inputs | [Root-owned macOS snapshots](runbooks/stage-approved-macos-snapshots.md) |
| Record first-node evidence | [First Linux pilot](runbooks/first-linux-pilot.md) |
| Accept Minisforum MS-S1 Max hardware | [MS-S1 Max acceptance](hardware/minisforum-ms-s1-max.md) |
| Create a draft PR or MR as the agent identity | [Draft change](runbooks/create-draft-change.md) |
| Move a Linux host's agents to one named agent account | [Agent account switch](runbooks/agent-account-switch-linux.md) |
| Let sandboxed agent seats run a few Orca CLI calls | [orca-seat-cli](runbooks/orca-seat-cli.md) |
| Migrate legacy profiles | [Pre-v2 migration](runbooks/migrate-v1-to-v2.md) or [schema 2 to 3](runbooks/migrate-v2-to-v3.md) |
| Converge an existing host onto `wskit` (`wskit` 1.0.0+) | [Converge an existing host](runbooks/converge-existing-host.md) |

## Maintaining the kit

| Task | Page |
|---|---|
| Prepare and publish a release | [Releasing](maintenance/releasing.md) |
| Know which tool versions GitHub's runners use | [Runner tools](maintenance/hosted-runner-tools.md) |
| Work in this repository as an agent | [Agent operating manual](../AGENTS.md) |
| Write a new decision record | [Decision template](decisions/template.md) |
| Meet the engineering standard for a pull request | [Engineering standard](standards/engineering.md) |
| Prepare a manual-step screenshot | [Manual-step screenshots](standards/screenshots.md) |
| Review a pull request | [Review checklist](standards/review-checklist.md) |

## Design decisions and evidence

Architecture decision records explain why the current design was selected:

- [Ubuntu first and multiple nodes](decisions/0001-platform-and-nodes.md)
- [Tailscale, NoMachine, and staged remote KVM](decisions/0002-network-and-remote-access.md)
- [Named humans plus a shared agent workspace](decisions/0003-shared-agent-account.md)
- [mise first; reproducibility and backup remain separate](decisions/0004-reproducibility-and-backup.md)
- [Setup architecture: one apply path, transactions, restore points and a conductor agent (proposed)](design/setup-architecture.md)
- [Agent programs run commands without a question only in a login that agents alone use](decisions/0006-commands-without-questions.md)
- [The health check asks every part and changes nothing (proposed)](decisions/0007-health-check-reads-only.md)
- [Project folders leave the Mac search through the list Search Privacy (proposed)](decisions/0008-mac-search-through-the-privacy-list.md)
- [A person installs the NoMachine server](decisions/0009-a-person-installs-the-nomachine-server.md)

Current automated checks and outstanding live-host proof are maintained in the
[production and public-release checklist](13-public-release-checklist.md).
Historical reviewer transcripts belong in pull requests or private assurance
records; they are not operating instructions and are not a second source of
product truth.

## Reading conventions

- Commands are preview-only unless the example explicitly includes `--apply`.
- `PROFILE`, `FLEET_ROOT`, URLs, namespaces, and display names are placeholders
  until a preceding step assigns them.
- Run commands from the toolkit root unless the page says otherwise.
- Never publish private profiles, serial numbers, asset tags, identifiers, or
  evidence containing organization details.
- Stop at every `sudo`, credential, firmware, recovery, or remote-access gate.
- For a changing vendor fact, follow the citation in the
  [primary-source register](11-primary-sources.md) and recheck it before use.

[Repository home](../README.md) · [Start with architecture](00-architecture.md)
