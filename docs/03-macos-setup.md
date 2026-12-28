# macOS setup

[Previous: Linux setup](02-linux-setup.md) · [Documentation home](README.md) · [Day-zero entry](runbooks/day-zero-macos.md) · [Next: accounts](04-accounts-and-access.md)

Use this path for Mac mini and Mac Studio workstations. Start a new Mac with the
[day-zero guide](runbooks/day-zero-macos.md); this page continues from its
readiness and setup-agent handoff.

## Contents

1. [Phase 0: human bootstrap](#phase-0-human-bootstrap)
2. [Phase 1: assess and declare](#phase-1-assess-and-declare)
3. [Phase 2: base applications](#phase-2-base-applications)
4. [Phase 3: machine identity](#phase-3-machine-identity)
5. [Phase 4: accounts](#phase-4-accounts)
6. [Phase 5: network and remote access](#phase-5-network-and-remote-access)
7. [Phase 6: operational agent environment](#phase-6-operational-agent-environment)
8. [Phase 7: Apple and browser workloads](#phase-7-apple-and-browser-workloads)
9. [Phase 8: validation and burn-in](#phase-8-validation-and-burn-in)

```text
day zero -> profile -> base -> identity -> accounts -> remote access
                                                   |
                                                   v
                    validation <- workloads <- agent desktop
```

## Phase 0: human bootstrap

Complete [day-zero macOS](runbooks/day-zero-macos.md) first. The named human
owns these gates:

- Setup Assistant, Apple ownership/activation and MDM enrollment.
- FileVault enablement, recovery escrow and tested cold-boot unlock.
- macOS updates and Xcode Command Line Tools.
- Temporary `bootstrap-admin`, local console and recovery access.
- One temporary authenticated setup-agent CLI.

## Phase 1: assess and declare

Run the read-only readiness check and preflight:

```bash
PYTHON_BIN="$(brew --prefix python@3.13)/bin/python3.13"
"$PYTHON_BIN" scripts/start-macos-pilot.py --execution-context host \
  --fleet-root "$HOME/setup/acme-agent-workstation-fleet"
./scripts/preflight.sh
```

Create a `platform = "macos"` profile through `fleetctl init`. Resolve every
`ask`, validate the complete fleet, review the exact diff and commit it before
any apply:

```bash
PROFILE='machines/acme-mac-001.toml'
FLEET_ROOT="$HOME/setup/acme-agent-workstation-fleet"
PYTHON_BIN="$(brew --prefix python@3.13)/bin/python3.13"

"$PYTHON_BIN" ./scripts/fleetctl.py \
  --fleet-root "$FLEET_ROOT" validate "$PROFILE" --ready
"$PYTHON_BIN" ./scripts/validate-fleet.py "$FLEET_ROOT"
"$PYTHON_BIN" ./scripts/fleetctl.py \
  --fleet-root "$FLEET_ROOT" plan "$PROFILE"
git -C "$FLEET_ROOT" status --short
```

The profile's `deployment.namespace` is a short operator-chosen prefix for the
private fleet, such as `acme`, `lab` or `home`; it is not fixed by this kit.
Technical hostname, assigned display name and UUID must remain unique.

## Phase 2: base applications

Day zero installs the human-approved Homebrew and Python prerequisite. Confirm
the same package-owning user and runtime; do not reinstall or change ownership:

```bash
brew --version
PYTHON_BIN="$(brew --prefix python@3.13)/bin/python3.13"
"$PYTHON_BIN" --version
```

Then preview the base phase:

```bash
"$PYTHON_BIN" ./scripts/fleetctl.py \
  --fleet-root "$FLEET_ROOT" run "$PROFILE" base
```

After reviewing every package and cask, export the execution plan, preview the
`packages` scope, and apply as that same package owner through
`scripts/setup-workstation.sh`:

```bash
AWK_PYTHON="$PYTHON_BIN" ./scripts/setup-workstation.sh plan \
  --fleet-root "$FLEET_ROOT" --profile "$PROFILE" \
  --export-plan /PRIVATE/EVIDENCE/execution-plan.json

AWK_PYTHON="$PYTHON_BIN" ./scripts/setup-workstation.sh run \
  --plan-file /PRIVATE/EVIDENCE/execution-plan.json --scope packages

AWK_PYTHON="$PYTHON_BIN" ./scripts/setup-workstation.sh run \
  --plan-file /PRIVATE/EVIDENCE/execution-plan.json --scope packages \
  --apply --approve-plan REVIEWED_EXECUTION_PLAN_ID \
  --confirm-target acme-mac-001 --execution-context host \
  --journal /PRIVATE/PER_EXECUTOR_DIRECTORY/setup.json
```

The baseline installs missing selected packages and preserves installed versions.
`tooling.brew_formulae` and `tooling.brew_casks` add approved selections.
The baseline includes Git/LFS, `gh`, `glab`, `jq`, `mise`, Python, ShellCheck,
tmux, Ghostty, Chrome, VS Code, and Colima with the `docker` command. It does
not create accounts, authenticate services, grant privacy permissions or enable
remote access. OrbStack is not in the list, because it needs a paid licence for
work. An OrbStack that is already installed stays.

Run `brew doctor` and record package versions. Do not accept automatic changes
to an organization-managed shell, endpoint agent or system extension.

## Phase 3: machine identity

The identity phase sets:

- `HostName`: stable technical hostname, for example `acme-mac-001`.
- `LocalHostName`: the same DNS-safe technical identity.
- `ComputerName`: fleet-unique assigned name, for example `Orchard`.
- `/Library/Application Support/Agent Workstation Kit/identity.toml`: root-owned
  non-secret local record, mode `0644`.

Keep local console or KVM recovery open. Preview from the clean ordinary
checkout, export the execution plan with an explicit connection context, then
complete the
[root-owned macOS staging procedure](runbooks/stage-approved-macos-snapshots.md).
A named human previews and applies the staged `machine` scope through
`scripts/setup-workstation.sh`:

```bash
"$PYTHON_BIN" ./scripts/fleetctl.py \
  --fleet-root "$FLEET_ROOT" run "$PROFILE" identity

AWK_PYTHON="$PYTHON_BIN" ./scripts/setup-workstation.sh plan \
  --fleet-root "$FLEET_ROOT" --profile "$PROFILE" \
  --confirm-recovery-tested --connection-context local-console \
  --export-plan /PRIVATE/EVIDENCE/execution-plan.json

# Stage the reviewed plan to /opt/agent-workstation-fleet/plans/execution-plan.json,
# preview without --apply first, then apply as root:
cd /opt/agent-workstation-kit
sudo /bin/bash /opt/agent-workstation-kit/scripts/setup-workstation.sh run \
  --plan-file /opt/agent-workstation-fleet/plans/execution-plan.json \
  --scope machine

sudo /bin/bash /opt/agent-workstation-kit/scripts/setup-workstation.sh run \
  --plan-file /opt/agent-workstation-fleet/plans/execution-plan.json \
  --scope machine --apply --approve-plan REVIEWED_EXECUTION_PLAN_ID \
  --confirm-target acme-mac-001 --execution-context host \
  --confirm-recovery-tested --journal /PRIVATE/ROOT_OWNED_DIRECTORY/setup.json
sudo -K
```

For Tailscale SSH, pass `--connection-context tailscale-ssh` and
`--ssh-source-ip "$ssh_peer"` (captured from `${SSH_CONNECTION%% *}` before
`sudo`) when exporting the plan. The identity helper checks process ancestry
and fails closed when it cannot prove the declared context.

Verify:

```bash
scutil --get HostName
scutil --get LocalHostName
scutil --get ComputerName
cat '/Library/Application Support/Agent Workstation Kit/identity.toml'
```

## Phase 4: accounts

Select `accounts.macos_provisioning` in the approved profile. The `accounts`
phase now calls `setup-accounts-macos.sh`: managed mode verifies the approved
MDM-created accounts and roles; explicit local mode creates missing accounts
through native hidden password prompts during human-approved apply. Existing
passwords and roles are preserved. A role mismatch stops for review. System
Settings remains an alternative human workflow, not a prerequisite to scripted
local creation.

| Account | Purpose | Admin | Graphical session |
|---|---|---:|---:|
| named human, e.g. `alice` | attributable daily/recovery access | No | Optional |
| assigned `admin-NN` | privileged changes for one named owner | Yes | Recovery/setup only |
| `agent-NN` | shared agent runtimes and headed tests | No | Yes |
| `bootstrap-admin` | day-zero only | Temporary | Setup only |

Requirements:

- Never share a named-human or assigned-admin credential.
- Store the `agent-NN` local recovery password in the approved vault; humans
  normally reach its existing desktop through authorized remote-session policy.
- Decide which human/admin accounts can unlock FileVault. Do not grant Secure
  Token merely for convenience.
- Do not run GUI applications as `agent-NN` with `sudo -u`. Log into the actual
  `agent-NN` graphical session.
- With FileVault on, a person unlocks the disk and signs in after each power
  cut. Test it once and follow [After a power cut](runbooks/after-power-cut.md).
  The [power unit](units/power.md) covers sleep and starting again.

## Phase 5: network and remote access

Follow the [cross-platform access matrix](08-network-remote-access-and-files.md):

1. Install Tailscale using the approved macOS distribution path.
2. Enroll the target as a tagged non-human node; each operator uses an individual
   Tailscale identity on macOS, Windows, Linux, iPadOS, iOS or Android.
3. Install NoMachine Enterprise Desktop for a uniform cross-platform physical
   desktop. A Mac operator may additionally use Apple's Screen Sharing.
4. Enable Remote Login only for named allowlisted users; do not allow all users
   or direct `agent-NN` SSH.
5. Keep ports private to Tailscale. Test local-console recovery before tightening
   the firewall or access policy.

macOS privacy prompts may require Screen Recording, Accessibility, Automation,
Input Monitoring or Full Disk Access. Grant only the minimum required app and
record the approving human and reason. Use MDM privacy-policy payloads when the
organization manages them.

## Phase 6: operational agent environment

Log into the `agent-NN` graphical desktop and install user-space tooling there:

- Managed Zsh configuration with Antidote plugins, completions and suggestions.
- tmux and Herdr; validate detach, reattach and restart recovery.
- `mise`-managed Node.js, Python and Bun versions.
- Codex CLI, Claude Code, Grok Build, `gh` and `glab`.
- Optional `gws` and secret-vault CLIs only when selected in the profile.

Provider administrators create GitHub, GitLab and Atlassian workload identities
from a separate trusted administrative machine. Authenticate their scoped
credentials under `agent-NN` only after following the
[provider identity ceremony](06-agent-and-source-control-identities.md).

Do not copy `bootstrap-admin` caches, browser profiles, keychains, `.ssh` or
model credentials into `agent-NN`.

Then say who uses the login. Agent programs run commands without a question
first only in a login that agents alone use. In the login of a person the kit
stores the mode in which they ask. Run this as the account itself, after its
agent programs are installed and before they start for the first time:

```bash
wskit agent-settings apply
```

It asks who uses the login and shows what would change, together with the command
that makes the changes. No answer, or a run without a terminal, means a person.
In a setup without a terminal, add `--login-used-by agents-only --apply` for an
account that only agents use. [Agent settings](agent-settings.md) lists what each
answer writes, how to change the answer and how to undo it.

## Phase 7: Apple and browser workloads

As a named human, complete only the project-required items:

- Install Xcode from the approved Apple or managed distribution path.
- Accept the Xcode license and install required SDKs/simulator runtimes.
- Configure signing identities through the approved Keychain/CI process.
- Grant Developer Tools, Screen Recording, Accessibility and Automation access
  only to reviewed tools that need them.
- Validate Colima's Docker-compatible path; use Docker Desktop only for a
  documented compatibility requirement.
- Install project-pinned Playwright packages and their matching browsers.

A KVM is not required for headed Playwright. Start headed tests inside the
active `agent-NN` desktop and observe them through NoMachine or Screen Sharing.
The KVM remains the out-of-band boot/recovery path.

## Phase 8: validation and burn-in

Before production use, capture evidence for:

- Profile, local identity record and live macOS names agree.
- FileVault cold-boot unlock and approved recovery work.
- MDM/EDR, firewall, Tailscale, desktop and SSH policies survive reboot.
- Operators from each required client OS can connect with individual identities.
- Codex, Claude, Grok, GitHub, GitLab and optional Atlassian access use the
  intended workload identity and least privilege.
- Xcode build/simulator, headed and headless browser tests, containers, backup
  and restore work.
- Realistic multi-session load retains measured OS headroom without crippling
  agent throughput.

The repository path is implemented and testable, but live Mac evidence remains
pending until these checks are exercised on the selected Mac mini or Mac Studio.
Record results in the private fleet evidence, not this public repository.

[Previous: Linux setup](02-linux-setup.md) · [Documentation home](README.md) · [Next: accounts and access](04-accounts-and-access.md)

Use the [resumable setup plan](runbooks/resumable-setup.md) to bind approvals
and checkpoint evidence to the target and exact plan before phase applies.

For remote Mac mini/Studio hosts, follow the [remote Mac acceptance recipe](runbooks/remote-mac.md):
verify listener and client TCP before Orca pairing, then authenticated reconnect
and independently selected named-user Apple Screen Sharing. The
[Orca unit](units/orca.md) installs Orca, starts it at sign-in and prints the
pairing steps.

## Architecture and installer qualification

Record OS/build, hardware architecture, enrollment state, FileVault escrow and
cold-unlock evidence before setup acceptance. Confirm Xcode tools and `brew
--prefix` under the intended package owner: native Apple silicon Homebrew uses
`/opt/homebrew`; Intel uses `/usr/local`. Detect Rosetta execution before choosing
a prefix and never repair ownership or migrate an existing installation silently.
Setup Assistant and organization enrollment remain human-owned ceremonies.

Evaluate supported MDM automated enrollment and vendor restore/install workflows
separately on a representative test Mac. Record exact installer/restore version,
source verification, explicit target storage identity, prompts and a tested
recovery route. This kit does not implement or qualify unattended macOS erasure
or installation. Keep activation, signing, Secure Token and escrow credentials
outside profiles and checkpoint evidence.

Homebrew prefixes checked 2026-11-19: [Homebrew installation](https://docs.brew.sh/Installation).

The `workloads` phase now calls `check-project-workloads.sh` in the real agent
account. Its project option installs locked Playwright browsers and runs a
headless smoke test; its digest-pinned image option runs the container
smoke test in Colima. See the [automated setup scopes](runbooks/resumable-setup.md).
