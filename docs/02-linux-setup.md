# Linux setup

[Previous: profile fields](01b-profile-field-reference.md) · [Documentation home](README.md) · [Day-zero entry](runbooks/day-zero-linux.md) · [Next: macOS setup](03-macos-setup.md)

Use Ubuntu LTS on the initial production nodes. Follow the [day-zero
guide](runbooks/day-zero-linux.md) for a fresh machine and perform the first
pilot interactively before reusing its profile elsewhere.

## Contents

1. [Human-only installation](#phase-0-human-only-installation)
2. [Read-only assessment](#phase-1-read-only-assessment)
3. [Base installation](#phase-2-scripted-base-installation)
4. [Machine identity](#phase-3-machine-identity)
5. [Accounts and remote access](#phase-4-accounts-and-access)
6. [User tooling and agents](#phase-5-user-space-tooling-and-agents)
7. [Controls and validation](#phase-6-controls-and-validation)
8. [Desktop notifications and crash reporting](#desktop-notifications-and-crash-reporting)

## Phase 0: human-only installation

1. Update firmware and record the device serial number.
2. Install supported **Ubuntu Desktop LTS** from verified installation media.
   The first MS-S1 Max baseline is 24.04.4 LTS. Ubuntu Server is outside this
   baseline unless a separately reviewed graphical desktop and display-manager
   build has been added.
3. Enable full-disk encryption when compatible with the unattended-boot plan.
4. Create the first temporary/bootstrap administrator.
5. Apply firmware and OS updates, reboot, and verify network/display stability.
6. Keep local monitor/keyboard recovery. A remote KVM may be deferred while the pilot remains physically supervised; install and test it before office placement or unattended operation.

These steps cannot be safely delegated to an agent that depends on the unfinished machine.

## Phase 1: read-only assessment

Copy this repository to the machine, create and validate the [onboarding profile](01a-onboarding-profile.md), then run:

```bash
cd "$HOME/setup/agent-workstation-kit"
./scripts/preflight.sh
```

Review hardware, OS, storage, memory, virtualization, desktop, and existing configuration. Resolve unsupported OS or insufficient disk space before proceeding.

After validation, follow the [day-zero staging procedure](runbooks/day-zero-linux.md)
to copy exact reviewed toolkit and private-fleet revisions to root-owned paths
under `/opt`. Run privileged phases only from the staged toolkit and only
against the staged fleet input. Keep ordinary development and proposed updates
in separate user-owned checkouts; promote replacements only after their checks
and review pass.

Use `fleetctl.py plan` to render profile-specific commands and `fleetctl.py run` for single-phase preview or read-only `audit`. Apply phases only through `scripts/setup-workstation.sh` ([resumable setup](runbooks/resumable-setup.md)); direct script commands remain useful for inspection and troubleshooting.

For a node created with an earlier profile/schema, follow the
[v1-to-v2 migration runbook](runbooks/migrate-v1-to-v2.md); do not delete legacy
SSH or systemd files automatically.

## Phase 2: scripted base installation

Preview first from the reviewed bootstrap checkout:

```text
./scripts/bootstrap-linux.sh
```

Apply only after reviewing the plan and moving to the matching root-owned
toolkit snapshot:

```text
cd /opt/agent-workstation-kit
sudo /bin/bash /opt/agent-workstation-kit/scripts/bootstrap-linux.sh --apply
sudo -K
```

The base script installs stable OS packages and security/diagnostic prerequisites. It deliberately does not start SSH, authenticate external services, or install NoMachine. On MS-S1 Max hardware, complete the separate [RTL8127/Secure Boot runbook](hardware/minisforum-ms-s1-max.md).

## Phase 3: machine identity

Preview and then apply the profile's `identity` phase from the root-owned toolkit
snapshot. It sets the stable technical hostname, the human-friendly pretty name,
and `/etc/agent-workstation-kit/identity.toml`. Confirm the audit can read the
record and that it exactly matches the approved private profile.

Before apply, inspect `/etc/hosts`. If it contains the current short hostname,
replace only that existing alias with the approved new technical hostname in a
separately reviewed privileged change. The identity script fails closed while an
old mapping remains; it does not rewrite an organization-managed hosts file.
Keep console or KVM access open, then verify `hostnamectl`, local hostname
resolution, `sudo`, and the identity audit before continuing.

Apply only after recovery is open and tested, by exporting the execution plan
with `--connection-context` and applying the staged `machine` scope through
`scripts/setup-workstation.sh`:

```bash
PROFILE='machines/acme-ws-001.toml'
scripts/setup-workstation.sh plan \
  --fleet-root "$HOME/setup/acme-agent-workstation-fleet" --profile "$PROFILE" \
  --confirm-recovery-tested --connection-context local-console \
  --export-plan /PRIVATE/EVIDENCE/execution-plan.json

# Stage the reviewed plan to /opt/agent-workstation-fleet/plans/execution-plan.json,
# preview without --apply first, then apply as root:
cd /opt/agent-workstation-kit
sudo /bin/bash /opt/agent-workstation-kit/scripts/setup-workstation.sh run \
  --plan-file /opt/agent-workstation-fleet/plans/execution-plan.json \
  --scope machine --apply --approve-plan REVIEWED_EXECUTION_PLAN_ID \
  --confirm-target acme-ws-001 --execution-context host \
  --confirm-recovery-tested --journal /PRIVATE/ROOT_OWNED_DIRECTORY/setup.json
sudo -K
```

When applying through a named-user Tailscale SSH session, pass
`--connection-context tailscale-ssh --ssh-source-ip "$ssh_peer"` when exporting
the plan, as shown for remote hardening below. The explicit context prevents a
privileged identity change from being applied without recording a tested
recovery path. The local-console form checks both the SSH environment and the
full process ancestry for SSH, Tailscale SSH, and Mosh; it fails closed if
ancestry cannot be inspected, including after `sudo` strips the SSH environment.

## Phase 4: accounts and access

Run the account script with explicit names, first without and then with `--apply`. Set passwords or SSH keys through the organization-approved process; do not put them on the command line or in a profile. The script never changes an existing password and leaves a newly created account without one.

Provision public keys for every named SSH user. Install and test Tailscale from
the console, then preview the profile's `remote-hardening` phase. Export the
plan with open, tested recovery and an explicit connection context, stage it,
preview the `machine` scope, and apply through `scripts/setup-workstation.sh`:

```bash
PROFILE='machines/acme-ws-001.toml'
FLEET_ROOT="$HOME/setup/acme-agent-workstation-fleet"

# At a physical console or independently tested KVM:
scripts/setup-workstation.sh plan --fleet-root "$FLEET_ROOT" --profile "$PROFILE" \
  --confirm-recovery-tested --connection-context local-console \
  --export-plan /PRIVATE/EVIDENCE/execution-plan.json

# Or in a named-user SSH shell reached through Tailscale, capture before sudo:
ssh_peer=${SSH_CONNECTION%% *}
scripts/setup-workstation.sh plan --fleet-root "$FLEET_ROOT" --profile "$PROFILE" \
  --confirm-recovery-tested --connection-context tailscale-ssh \
  --ssh-source-ip "$ssh_peer" \
  --export-plan /PRIVATE/EVIDENCE/execution-plan.json

# After staging the reviewed plan, preview without --apply, then apply as root:
cd /opt/agent-workstation-kit
sudo /bin/bash /opt/agent-workstation-kit/scripts/setup-workstation.sh run \
  --plan-file /opt/agent-workstation-fleet/plans/execution-plan.json \
  --scope machine --apply --approve-plan REVIEWED_EXECUTION_PLAN_ID \
  --confirm-target acme-ws-001 --execution-context host \
  --confirm-recovery-tested --journal /PRIVATE/ROOT_OWNED_DIRECTORY/setup.json
sudo -K
```

The remote form verifies the supplied peer with `tailscale whois`; a missing
context fails closed even when `sudo` strips SSH environment variables. The
phase enforces key-only SSH, denies direct SSH for `agent-NN`, and starts SSH
only after the firewall is active. Its UFW rules open SSH and NoMachine on
`tailscale0` and on no other interface. They do not prove that other ports are
closed on `tailscale0`: Tailscale can put rules of its own before those of UFW,
and nobody has checked the order on a real machine yet. Limit what other devices
of the private network can reach in the access rules of Tailscale. The
local-console form independently checks process ancestry and fails
closed if it cannot prove the absence of a remote-login ancestor. Keep recovery
open until a second named-user SSH session succeeds.

Set a long random local password for `agent-NN` using an interactive prompt and store it in the approved vault; it is for graphical login/unlock and recovery, not SSH. Install NoMachine Enterprise Desktop from a verified package, create the agent-owned physical desktop, and authorize named users without sharing that password. Choose a lock mode and test identity, reconnect, observer/controller, clipboard, and file-transfer behavior.

Ubuntu normally allocates subordinate UID/GID ranges when `agent-NN` is created.
If the workload phase reports they are missing, stop and have an administrator
allocate a unique, non-overlapping range in `/etc/subuid` and `/etc/subgid`
through the organization's account-management process; never copy a range from
another account or node blindly.

For vendor `.deb` files such as NoMachine, Chrome, VS Code, the ChatGPT Linux preview, or an approved Ghostty build, use `scripts/install-local-deb-linux.sh`. Preview the package metadata/checksum first and require an independently obtained expected SHA-256 for apply. Do not pipe community installers directly into a shell on work nodes.

## Phase 5: user-space tooling and agents

Log in as the agent account through the graphical workspace or controlled local setup session. Install version-managed runtimes, `gh`, `glab`, Codex, Claude Code, and Grok Build. Authentication is a separate human-approved phase.

Authenticate GitLab, GitHub, and Atlassian only after following the separate
[provider identity ceremony](06-agent-and-source-control-identities.md). Provider
admins create identities from their own trusted machines; only the scoped
runtime credential is brokered to `agent-NN`.

## Phase 6: controls and validation

Run the profile `workloads` phase as a named administrator. It installs rootless Podman with Docker CLI compatibility, Chromium, Xvfb, and supporting packages without adding `agent-NN` to the Docker group. Pin Playwright in each project and install that project's matching browser build. Install Grok Build from xAI's reviewed installer, then record its version.

Apply the balanced resource policy only after measuring the node. Run browser, container, build, multi-agent, reconnect, reboot, backup, and restore tests described in [validation and operations](09-validation-and-operations.md).

Use the [resumable setup plan](runbooks/resumable-setup.md) to bind approvals
and checkpoint evidence to the target and exact plan before phase applies.

## Say who uses the login

Agent programs run commands without a question first only in a login that agents
alone use. In the login of a person the kit stores the mode in which they ask. It
asks once, for each login. Run this as the account itself, after its agent
programs are installed and before they start for the first time:

```bash
wskit agent-settings apply
```

It asks who uses the login and shows what would change, together with the command
that makes the changes. For an account that only agents use, such as `agent-NN`
when no person signs in to it, answer "Agents only". No answer, or a run without
a terminal, means a person. In a setup without a terminal, name the answer:

```bash
wskit agent-settings apply --login-used-by agents-only --apply
```

[Agent settings](agent-settings.md) lists what each answer writes, how to change
the answer and how to undo it.

## Desktop notifications and crash reporting

### Non-root GNOME desktop notification settings

On Ubuntu Desktop workstations, the agent desktop account suppresses noisy lock-screen and settings-daemon banners through non-root user-level `gsettings` via `wskit agent-settings plan` and `wskit agent-settings apply --apply` (`internal/cli/agent_settings.go`, `internal/units/agentsettings/gnome_notifications.go`, `internal/platform/linux/gsettings.go`):

- `org.gnome.desktop.notifications` `show-in-lock-screen` = `false`
- `org.gnome.desktop.notifications.application:/org/gnome/desktop/notifications/application/gnome-settings-daemon/` `enable` = `false`

The unit runs only as the non-root desktop user (never as root), previews changes without side effects by default, checks writability before mutating keys, detects drift on `wskit agent-settings verify` and `wskit agent-settings status`, applies idempotently through state transactions, and reverts via `wskit agent-settings revert --apply` to the prior recorded value (or GNOME's default `true`). On headless Linux hosts without an active GNOME desktop session, user D-Bus bus, initialised dconf runtime state, `gsettings`, or the GNOME notification schemas, and on non-Linux hosts, it skips cleanly without error or filesystem side effects.

### Keep apport enabled and monitor `/var/crash`

Do not disable Ubuntu `apport` crash collection on Linux workstations. Keeping `apport` enabled preserves crash reports when genuine OS, desktop, or runtime crashes happen, so faults can be diagnosed instead of disappearing silently.

Instead, run the read-only doctor crash-report check through `wskit doctor` (or `scripts/setup-workstation.sh doctor`, `internal/units/doctor/crash.go`), which scans `/var/crash` for regular `*.crash` files without reading or modifying them. If any regular `.crash` file is present, the check exits non-zero and raises an alarm naming every quoted `.crash` filename on a single line so a crash backlog cannot accumulate unnoticed. Missing `/var/crash` directories and non-Linux hosts skip cleanly.

### Gate and test runner clean-exit rule on Linux

Every gate, Git hook, validator, and test runner on Linux must report expected failures with a clean diagnostic message on standard error and a non-zero exit code, never an uncaught Python or runtime traceback.

For eligible crashes (such as packaged executables and supported runtime faults), Ubuntu `apport` can intercept uncaught Python exceptions and native crashes, write a `/var/crash/*.crash` report, and trigger desktop "System program problem detected" internal error prompts. Catch expected validation failures, missing prerequisites, policy refusals, and failed checks explicitly so they exit non-zero cleanly without generating avoidable crash reports.

## Installer and native-driver qualification

Record exact Ubuntu image release, architecture, checksum/signature source,
firmware, kernel and NIC driver/firmware versions. Test UEFI boot selection and
keyboard input in both installer and encrypted cold-unlock screens before remote
placement. Try the supported image's native Ethernet driver and current approved
firmware first; record link, DHCP, throughput and reboot results. Use a vendor
DKMS fallback only for a reproduced issue on an exact tested kernel/driver pair,
with Secure Boot retained, signed-module recovery and rollback evidence. The
hardware-specific guide is a conditional recovery path, not an unconditional
first-install step. Do not generalize a pilot workaround to other hardware.

Installer-media preparation is bounded by a reviewed image version, verified
source digest, explicit target device identity/capacity and a tested recovery
path. Unattended installation is a separate qualification task: evaluate the
supported Ubuntu autoinstall mechanism in a disposable VM first, with explicit
target disk selection and non-secret configuration. Destructive media writes or
OS installation require human approval. No unattended installer is qualified by
this documentation change.

Installer reference checked 2026-11-19: [Canonical autoinstall reference](https://github.com/canonical/subiquity/blob/main/doc/reference/autoinstall-reference.rst).

Base and account tooling are now driven through the
[automated setup scopes](runbooks/resumable-setup.md). Optional
`tooling.apt_packages` adds packages to the public baseline; installed selections
are preserved. A new account without mise gets the version in
`config/mise-bootstrap.toml` before its runtimes/agent CLIs. The download is compared
with the SHA-256 in that file; no signature is checked.
Fresh OpenSSH installation stays guarded until remote hardening validates the
policy and firewall; existing service overrides are preserved.
