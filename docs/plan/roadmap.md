# Roadmap: the Go kit to 1.0.0

[Documentation home](../README.md)

## The way to 1.0.0

**The whole Kit, with all 27 parts, is to be published as 1.0.0 on Monday
4 January 2027 (goal, set by the owner).** `wskit setup` then sets up an agent
workstation on Ubuntu or macOS. The setup survives an interruption and can be
undone. An undo can leave installed packages and folders that the Kit created.

The number 27 counts the parts of this goal, and all of them are in the release candidate.
The catalog below has 29 parts. The other two, `runaway-watch` and `orca`, came later, are
in the release candidate too and are only for a Mac.

The dates before 4 January are estimates.

**On 25 December 2026:**

- **Published by then:** 1.0.0-alpha.1, with 2 of the 27 parts.
- **In the release candidate 1.0.0-rc.1:** all 27 parts, and `runaway-watch` and `orca`.
- **Tested on 24 December:** the first run as administrator on Ubuntu 26.04, in a throwaway machine, which is set up only for the test. It used an earlier build with five parts: `baseline`, `shell`, `runtimes`, `agent-placement` and `agent-settings`. After about 207 forced stops and 8 power cuts, no file of a person was lost. The run gave 23 findings. Each one is repaired or written down.
- **Planned before the publication of 1.0.0-rc.1:** a run on Ubuntu 26.04 and one on macOS, each in a virtual machine and with administrator rights. The release page says whether they took place, which parts ran and what was found.

**When the parts come together.** Finished parts join the common version, the one
branch that collects them for the release. The table says when the code of a part
joins, not in which order a setup runs. A setup follows the order and the
dependencies in the catalog below. The name in brackets is the name of the part
there.

| Day | What joins |
|---|---|
| Joined by 24 December, for the whole machine | The record of the first state (`baseline`), machine name (`machine-identity`), basic programs on Ubuntu (`packages`), the check of the logins, which an administrator makes by hand (`accounts`), start of agent sessions on Ubuntu (`agentctl`), containers (`workloads`), private network between the machines (`mesh-vpn`), firewall (`firewall`), remote login (`ssh`), remote desktop on Ubuntu (`remote-desktop`), office VPN (`vpn`), memory limit on Ubuntu (`resource-limits`), search index of a Mac (`indexing`), sleep and power failures on a Mac (`power`), disk snapshots (`snapshots`), health check (`doctor`), and the safety timer, which takes a change to the ways into a machine back if no person confirms it in time |
| Joined by 24 December, for one account | Homebrew programs (`packages-user`), the zsh setup (`shell`), the name shown in code changes (`git-identity`), Node.js (`runtimes`), tools and agent programs (`tools`), the settings of the agent programs with the question of who uses a login, a person or agents alone (`agent-settings`), project folders (`workspace`), the group for agent work (`agent-placement`), the watch on a Mac (`runaway-watch`), the Orca app on a Mac (`orca`) |
| Joined by 24 December, for both | `wskit setup`, which goes through all parts in their order |
| Joined on 25 December, for one account | Extra services for agents (`mcp`), check of an account in which agents work (`audit-agent`), sign-in from another computer (`browser-tunnel`) |
| Joined on 25 December, for the whole machine | The mark `stable` for a machine on which everything answers (`wskit restore-points mark-stable`), and the command that lists the way back to it (`wskit revert --to stable`) |

**From the release candidate to the first real Mac:**

| Day (estimate) | What happens |
|---|---|
| 26 December | The version 1.0.0-rc.1 is cut, with all 29 parts. It can be published a few days later |
| 1 and 2 January | The whole path on new machines, on Ubuntu and on macOS, with interruptions; then repairs. The Mac is a virtual machine |
| 3 January | Last read by an independent reader, and all tests |
| 4 January (goal, set by the owner) | Publication of 1.0.0 |
| After 4 January, no day set | The Kit runs on a real Mac for the first time. One day for repairs follows |
| Planned, no day set | `wskit accounts` makes the logins, their home folders, groups and memberships. Until then an administrator does that by hand |

**Not shown when 1.0.0 is published.** The release text names each of these points:

- power settings, sleep, and the start after a power cut
- disk encryption
- containers on a Mac
- the real connection of the private network and of the office VPN
- speed and picture of the remote desktop
- the run on a portable Mac
- Ubuntu on a physical machine: fresh install, recovery after an interruption, restart

**Released and finished are two steps.** 1.0.0 is released after tests on Ubuntu and
on a virtual Mac, when the
[criteria for 1.0.0](../maintenance/releasing.md#criteria-for-100) hold. The Kit
counts as finished only after it has passed on the first real Mac.

**Not part of 1.0.0:** the commands for a whole fleet of machines (EPC-018) and the
update notices (EPC-027). Their date is to be set on 31 December (estimate).

**For the first version after 1.0.0:**

- **`agent-settings` with a damaged `login.toml` or list of settings folders
  (EPC-009).** Today `status`, `verify`, `plan` and `apply` stop and change nothing;
  for `login.toml`, [its page](../agent-settings.md) says so. Proposal: `status`,
  `verify` and `plan` name the damaged file, count the login as a person's and report
  the rest, and `verify` does not succeed. `apply --apply` still stops. The change
  needs a test for each command and its own independent review, because the file
  decides whether agents ask before they run commands.
- **`wskit doctor` and `orca` (EPC-013).** Today doctor shows `in-place` also when the
  app of Orca, its record or its start entry is gone. It names only a record or a start
  entry that somebody edited, and it does not make the checks of `wskit orca verify`.
  Proposal: doctor uses these checks, with a test for each missing piece.
- **`wskit doctor` and `agent-settings` (EPC-009).** Today doctor does not say that the
  question who uses the login is open, nor that `login.toml` is gone. For an account
  that was set up before the question existed, it looks only at the notification
  settings, and on a Mac at nothing, and shows `in-place`. `wskit agent-settings status`
  names the open question. Proposal: doctor shows `waits-for-person` with that question,
  with a test for an open question and for a missing file.

**Decided by the owner:**

- **Test machines:** throwaway machines. The first real Mac comes after 4 January.
- **Scope:** the office VPN is part of 1.0.0. The fleet commands and the update notices are not.
- **Tools:** the list of the tools that the Kit installs exists.
- **Logins:** agent programs work without asking only in a login that agents alone use. Without an answer, a login belongs to a person.

## How this page is organised

The section above sets the order of the work. The rest of this page is the map
behind it: phases, epics, units and versions of the Go binary `wskit`, from the
design in ADR 0005 (`docs/design/setup-architecture.md`). Each epic is a record
in `project-management/epics/`. The page changes only through reviewed pull
requests. For building, the days above hold also where a dependency below is wider:
the code of a part can join before the parts that a setup runs first.

## Phases

In 1.0.0-rc.1, P0 is done except for small tasks, and most of P1 is written. Every part
of P2 has its commands. Of P3, `wskit setup` is there. The rest of P3, and P4 and P5, have
only single pieces and documents.

```text
P0 Foundation --> P1 Core --> P2 Units --> P3 Composition
                                                |
              P5 Cutover <-- P4 Acceptance <----+
```

| Phase | Outcome | Epics |
|---|---|---|
| P0 Foundation | The repository is ready for Go: CodeFlow full tier, layout, module, CI with lint, tests, vulnerability scan and a release build, code generation from the schema, and the day-zero `bootstrap.sh` | EPC-001, EPC-002 |
| P1 Core | `wskit` runs: the CLI skeleton and contracts, the unit catalog and domains, schema-generated types, platforms, `plan`, `next --json`, the UI layer, and the transaction engine | EPC-003, EPC-004, EPC-005 |
| P2 Units | Each part of the setup is a standalone unit with its own epic and PR series. Waves A, B and C below were the order of writing them; the day table above says when each one joins | EPC-006 to EPC-017, EPC-019 to EPC-022, EPC-033 |
| P3 Composition | Stages and gates compose the units; lockout guarantees, one config and the interview, the registry and staging, and the conductor recipe | EPC-023 to EPC-026, EPC-028 |
| P4 Acceptance | 1.0.0: a clean agent-driven run on Linux and macOS, with an interrupt and resume, and revert to baseline passing the match digest | EPC-030 |
| P5 Cutover | `wskit` is the only tool for the kit and every fleet; the frozen Python and shell are deleted at parity, and the tree matches the documented layout | EPC-031, EPC-032 |
| After 1.0.0, alongside P5 | Fleet commands; the update watch; organisation units: declarative units built from typed operations, with command steps and plugins later | EPC-018, EPC-027, EPC-029 |

## Epics

Every epic's acceptance includes standalone apply and revert tests for each
unit it owns, and an interrupted revert that resumes (ADR 0005 section 2c).

EPC-018 and EPC-027 come after 1.0.0, so EPC-023 and EPC-030 do not wait for them.

| Epic | Phase | Outcome: after it merges, ... | Depends on | Units |
|---|---|---|---|---|
| EPC-001 Foundation for the Go kit | P0 | contributors build, lint, test and release `wskit` for Linux and macOS from a CodeFlow full-tier repository | none | none |
| EPC-002 Public-safety scan hardening | P0 | the public scan blocks personal and identifying details with detectors that need no list and the contributor's own identity, fails closed, and never prints what it found; a keyed list is optional and off by default | none | none |
| EPC-003 CLI skeleton and contracts (T1a to T1c) | P1 | an agent runs `wskit plan` and `wskit next --json`, units register through the generated catalog, and root steps run only from the staged binary | EPC-001 | none |
| EPC-004 Terminal UI and plain output (T1d) | P1 | people get the guided terminal UI and agents get stable JSON and plain output from the same events | EPC-003 | none |
| EPC-005 Transaction engine (T2) | P1 | every unit change is previewed, backed up, applied under intent, verified, receipted and revertible, and the baseline is captured | EPC-003 | baseline |
| EPC-006 Browser tunnel unit | P2 A | a person finishes a remote CLI's localhost sign-in in their own browser over a loopback-only tunnel that closes itself | EPC-003 (EPC-005 to move onto the engine) | browser-tunnel |
| EPC-007 VPN unit | P2 A | every fleet reaches office-only services through one generic `wskit vpn` unit, with provider profiles and typed destination sources | EPC-005, EPC-015 | vpn |
| EPC-008 Shell unit | P2 A | the shell baseline is a managed block that coexists with other tools, with a prompt option and an agent-shell guard | EPC-005 | shell |
| EPC-009 Agent settings unit (T7) | P2 A | every agent config home gets the declared settings and narrow sandbox exceptions | EPC-005, EPC-011 | agent-settings |
| EPC-010 Resources unit | P2 A | on Ubuntu, agent work runs under a machine-wide ceiling sized from a reserve, with early OOM handling, swap and zram sizing, a `/tmp` policy and free-space floors, all on by default; macOS has no such memory ceiling, so agent work gets a lower priority and process limits there; pilot hosts are covered meanwhile by the frozen script fix | EPC-005 | resource-limits, agent-placement, power |
| EPC-011 Registry-driven tools unit | P2 A | a CLI is added or removed with `wskit tools add|remove` from a reviewed registry entry, with no code | EPC-005 | tools |
| EPC-033 macOS indexing unit | P2 A | a dedicated APFS development volume on macOS is excluded from Spotlight and the FSEvents on-disk log by default, after a File Provider check, with a revert to the state before the first apply; Linux GNOME localsearch is checked and development roots without `.git` are ignored; a macOS test host is covered meanwhile by the reference script | EPC-005 | indexing |
| EPC-012 MCP catalog unit | P2 A | an MCP server is added to every agent config home with `wskit mcp add`, with sign-in as a hand-over | EPC-009 | mcp |
| EPC-013 Packages and runtimes units | P2 B | OS packages and runtimes install at exact pins, with the SSH and remote-desktop install guards | EPC-005 | packages-user, packages, runtimes |
| EPC-014 Identity and accounts units | P2 B | hostnames, accounts, groups and git identity are set and revertible for both account topologies, with homes archived before removal | EPC-005 | machine-identity, accounts, git-identity |
| EPC-015 SSH and firewall units | P2 B | SSH and firewall changes apply and revert under the dead-man timer, which ships in this epic, on both OSes | EPC-005, EPC-013, EPC-014, EPC-016 | ssh, firewall |
| EPC-016 Mesh VPN unit | P2 B | the mesh VPN is configured and verified, with its sign-in as a hand-over | EPC-013 | mesh-vpn |
| EPC-017 Remote desktop unit | P2 B | remote desktop is installed masked and released only behind the firewall | EPC-013, EPC-015 | remote-desktop |
| EPC-018 Fleet commands | after 1.0.0 | a fleet maintainer manages a private fleet of config and records with `wskit fleet` | EPC-003, EPC-005 | none (command group) |
| EPC-019 Workloads and agentctl units | P2 C | workloads and the narrow `agentctl` helper are installed with an atomic sudoers rule | EPC-005, EPC-014 | agentctl, workloads |
| EPC-020 Snapshots unit | P2 C | filesystem snapshots are taken at baseline and stable points where supported | EPC-005 | snapshots |
| EPC-021 Workspace unit | P2 C | the agent workspace and its repositories are set up from config | EPC-011, EPC-014 | workspace |
| EPC-022 Doctor and audits (T8) | P2 C | a person or agent runs one read-only check of every unit, drift and end-of-support date; root and agent audits record the stable point | EPC-005 | doctor, audit-agent |
| EPC-023 Stages and gates (T3) | P3 | the full setup runs as stages composing units, with gates, hand-overs and stable points | EPC-006 to EPC-017, EPC-019 to EPC-022, EPC-033 | all (composition) |
| EPC-024 Lockout and convergence guarantees (T4) | P3 | no interruption leaves a locked-out or half-converged machine, proven across units | EPC-023 | all (checks) |
| EPC-025 One config and the interview (T5) | P3 | a person or agent writes a machine config through the interview, with layered values, `[tools]` and `[mcp]` choices, and generated docs | EPC-003, EPC-011, EPC-012 | none |
| EPC-026 Registry and staging (T6) | P3 | tools move only through `registry bump`, releases are staged, and the one-liner verifies them | EPC-001, EPC-005 | none |
| EPC-027 Update watch | after 1.0.0 | upcoming tool updates and end-of-support dates are flagged before they matter | EPC-026 | none |
| EPC-028 Conductor recipe | P3 | an agent conducts setup from `AGENTS.md`, in the kit and in a private fleet | EPC-023 | none |
| EPC-029 Organisation units | after 1.0.0 | a fleet adds declarative units built from typed operations, through the same engine; command steps and plugins come later | EPC-005, EPC-018 | declarative units |
| EPC-030 Acceptance for 1.0.0 | P4 | the release criteria hold on one Linux and one macOS machine | EPC-023 to EPC-026, EPC-028 | all |
| EPC-031 Cutover | P5 | the frozen Python and shell are gone | EPC-030 | all |
| EPC-032 Fleet adoption | P5 | existing hosts are converged, fleets use `wskit fleet`, and fleet scripts are retired | EPC-029, EPC-030 | all |

The dependency graph has no cycles. Integration dependencies are listed here; interface work can start once a contract exists (for example TSK-015 after TSK-023).

## Versions and milestones

The Go `wskit` is a new major version, 1.0.0. The Python `0.2.0-rc` line is
frozen for fixes and is never released as a final 0.2.0.

| Milestone | Release tags | What it contains |
|---|---|---|
| alpha | `1.0.0-alpha.1` | Published, with 2 parts. No second alpha is published |
| beta | none | Not planned. The work of P3 goes into the release candidate and 1.0.0 |
| rc | `1.0.0-rc.N` | `1.0.0-rc.1`, cut on 26 December (estimate), with all 29 parts and `wskit setup` |
| 1.0.0 | `1.0.0` | 4 January 2027 (goal, set by the owner): all 27 parts of the goal and `wskit setup`, after P4's criteria hold |

The catalog below gives each unit the milestone `alpha`. That is the phase in which
the unit was planned, P1 or P2. The day table above says when it joins.

## Unit catalog

Generated from `registry/units.toml` by `tests/catalog_tables.py`; edit the
TOML file, never this table. The same table appears in SPC-001 and in ADR
0005 section 15.

"Waits for s5-disarm" applies only when `firewall` and `ssh` ran in the same setup.
The part then starts after a person has confirmed their change and the safety timer,
if one ran, is off. Without them there is no wait: a portable Mac of a developer can
set up `vpn` with incoming access switched off. S5 is the setup stage `remote`.

<!-- catalog:units:begin -->
| Unit | Domain | Linux stage | Linux runs as | macOS stage | macOS runs as | Depends on (Linux; macOS) | Epic | Milestone |
|---|---|---|---|---|---|---|---|---|
| `baseline` | system | baseline | root | baseline | root | none; none | EPC-005 | alpha |
| `packages-user` | system | none | none | packages-user | package-owner | none; baseline | EPC-013 | alpha |
| `packages` | system | packages | root | packages | root | baseline; packages-user | EPC-013 | alpha |
| `machine-identity` | identity | identity | root | identity | root | packages; packages | EPC-014 | alpha |
| `accounts` | identity | identity | root | identity | root | machine-identity; machine-identity | EPC-014 | alpha |
| `agentctl` | system | services | root | none | none | accounts; none | EPC-019 | alpha |
| `workloads` | system | services | root | agent | agent | agentctl; accounts | EPC-019 | alpha |
| `firewall` | network | remote | root | remote | root | packages, mesh-vpn (if remote-access); packages, mesh-vpn (if remote-access) | EPC-015 | alpha |
| `ssh` | remote | remote | root | remote | root | accounts, firewall, mesh-vpn (if remote-access); accounts, firewall, mesh-vpn (if remote-access) | EPC-015 | alpha |
| `mesh-vpn` | network | remote | root | remote | root | packages; packages | EPC-016 | alpha |
| `remote-desktop` | remote | remote | root | none | none | packages, firewall; none; waits for s5-disarm | EPC-017 | alpha |
| `vpn` | network | remote | root | remote | root | packages; packages; waits for s5-disarm | EPC-007 | alpha |
| `shell` | agent | agent | agent | agent | agent | accounts; accounts | EPC-008 | alpha |
| `git-identity` | identity | agent | agent | agent | agent | accounts; accounts | EPC-014 | alpha |
| `runtimes` | agent | agent | agent | agent | agent | shell; shell | EPC-013 | alpha |
| `tools` | agent | agent | agent | agent | agent | runtimes; runtimes | EPC-011 | alpha |
| `agent-settings` | agent | agent | agent | agent | agent | tools; tools | EPC-009 | alpha |
| `mcp` | agent | agent | agent | agent | agent | agent-settings; agent-settings | EPC-012 | alpha |
| `browser-tunnel` | remote | agent | user | agent | user | none; none | EPC-006 | alpha |
| `workspace` | workspace | agent | agent | agent | agent | tools, git-identity; tools, git-identity | EPC-021 | alpha |
| `resource-limits` | ops | resources | root | resources | root | baseline; baseline | EPC-010 | alpha |
| `agent-placement` | ops | agent | agent | agent | agent | shell; shell | EPC-010 | alpha |
| `runaway-watch` | ops | none | none | agent | agent | none; none | EPC-010 | alpha |
| `orca` | agent | none | none | agent | agent | none; agent-placement | EPC-013 | alpha |
| `indexing` | system | none | none | resources | root | none; baseline | EPC-033 | alpha |
| `power` | ops | none | none | resources | root | none; baseline | EPC-010 | alpha |
| `snapshots` | data | resources | root | none | none | baseline; none | EPC-020 | alpha |
| `doctor` | ops | audit | root | audit | root | none; none | EPC-022 | alpha |
| `audit-agent` | ops | audit-agent | agent | audit-agent | agent | shell, tools, agent-settings, mcp; shell, tools, agent-settings, mcp | EPC-022 | alpha |
<!-- catalog:units:end -->

## Mappings

**ADR items to epics.** T1 is EPC-003 and EPC-004 (milestones T1a to T1d), T2 is
EPC-005, T3 is EPC-023, T4 is EPC-024, T5 is EPC-025, T6 is EPC-026, T7 is EPC-009 and T8 is EPC-022.
The tunnel of ADR section 10a is EPC-006; the fleet commands are EPC-018; the
extensibility of section 2d is EPC-003 (catalog and domains) and EPC-029.

**Units to epics.** The unit catalog above maps each unit to exactly one
epic and one stage per OS.

Traceability from each ADR decision to its epic, tasks and tests is in
[traceability](traceability.md).

**Plan items from issue #5 to epics,** each tracked once:

| Item | Epic |
|---|---|
| Shell baseline gaps (managed block, prompt option, agent-shell guard) | EPC-008; the drift check in EPC-022 |
| MCP servers declared once, every config home | EPC-012 |
| Agent sandbox exceptions | EPC-009 |
| Resources from the pilot (reserve, ceiling, OOM, pressure, `/tmp`) | EPC-010 |
| VPN destinations, status file and prompts | EPC-007 |
| Browser tunnel | EPC-006 |
| Admin hand-overs with `su -P` on Ubuntu 26.04 | EPC-023 (hand-over generator), tested in EPC-014 |
| Public-safety scan design | EPC-002 |
| Review and merge rules for agents | EPC-003 (`AGENTS.md`) |

## Gates

- **Every review,** also of plans and designs: one read by another model that
  tries to break the work, one repair, one check of the repair. Since
  23 December this replaces the reviews by several models and the four-part
  stress test for plans and designs (ADR 0005 section 12).
- **Implementation pull requests:** also tests, a run that is interrupted at
  every step, a docs-only walkthrough by a fresh agent, and a changelog entry.
- **Parallel work.** Once EPC-001 and EPC-003 merge, each unit epic gets its own
  worktree and worker. Workers never edit `internal/engine`; engine changes
  go through one owner.

## Standards

Code standards are enforced in CI from EPC-001: `gofmt` and `goimports`,
`go vet`, `golangci-lint` with the checked-in `.golangci.yml`, and
`govulncheck`. The rest of the standards (wrapped errors, contexts, typed
constants, generated schema types, table-driven tests) are in the
`## Stack standards` section of `AGENTS.md`.
