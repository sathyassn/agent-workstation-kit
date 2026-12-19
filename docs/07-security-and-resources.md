# Security and resource controls

[Previous: provider identities](06-agent-and-source-control-identities.md) · [Documentation home](README.md) · [Next: remote access](08-network-remote-access-and-files.md)

## Security baseline

- Full-disk encryption and tested recovery.
- Firmware updates and secure boot where supported.
- Named users, separate administrators, non-admin agent account.
- SSH keys, Tailscale ACLs/device approval, host firewall, and no public remote-desktop port.
- No direct root login and no password-based SSH after key access is validated.
- Scoped workload identities with rotation and revocation owners.
- Automatic security updates with scheduled reboot coordination.
- Backups with periodic restore tests.
- Central or retained logs for access, `agentctl`, agents, and resource events.
- Browser and project separation for work and personal profiles.

Do not add the shared agent account to unrestricted `sudo` or the Docker group. Docker group membership is effectively root access. Prefer rootless containers for the shared account or a narrowly managed container service.

On Ubuntu, `harden-remote-access-linux.sh` is the enforceable baseline: OpenSSH is limited to the profile's complete named-user allowlist, direct SSH to `agent-NN` is denied, root/password/keyboard-interactive SSH is disabled, UFW defaults to deny inbound, and SSH/NoMachine are allowed only on `tailscale0`. Apply it only after named-user keys, Tailscale, and console recovery have been tested. Apply also requires `local-console` or a peer address captured before `sudo` under `tailscale-ssh`; the latter is verified by `tailscale whois`. Existing broader firewall rules cause the script to stop for human review.

For `local-console`, the privileged scripts also walk the process ancestry and
stop on SSH, Tailscale SSH, or Mosh ancestors. They fail closed when ancestry
cannot be inspected. This check is independent of `SSH_CONNECTION`, which
`sudo` may remove.

## Resource policy

Start with observation. Measure idle OS use and realistic peak workloads before enforcing ceilings.

Use systemd/cgroup controls in this order:

1. `CPUWeight` and `IOWeight` to preserve interactivity under contention.
2. `MemoryHigh` as a soft pressure threshold.
3. `MemoryMax` only as an emergency ceiling with measured headroom.
4. A measured process/task ceiling to catch browser or subagent explosions without constraining normal concurrency.
5. Disk free-space thresholds and bounded caches/logs.

Do not statically reserve large amounts of RAM or cores for the OS. The balanced policy should keep the desktop, SSH, monitoring, and recovery responsive while leaving most resources available to agents.

### Agent work ceiling on Linux

`apply-resource-policy-linux.sh` gives agent work one machine-wide memory and
CPU ceiling. It previews by default; `--apply` changes the machine and needs
root.

```text
-.slice
`-- user.slice
    `-- user-UID.slice              agent account (not limited as a whole)
        |-- session-N.scope         the agent's login session
        `-- user@UID.service        the agent's user manager
            |-- app.slice           desktop apps (not limited)
            |-- session.slice       desktop shell (not limited)
            |-- orca_ptys_*.slice   agent-manager ptys (left by agent-work-shell)
            `-- agent.slice         CPUWeight (the parent systemd implies; see slice naming)
                `-- agent-work.slice  CPUQuota, MemoryHigh, MemoryMax, MemorySwapMax, oomd
                    |-- agent services   (Slice=agent-work.slice)
                    |-- agentctl tmux sessions
                    `-- agent-manager terminals (through agent-work-shell)
```

**Where the ceiling applies, and why.** The policy is a user-level slice,
`/etc/systemd/user/agent-work.slice`, under the agent account's user manager,
with its CPU weight in a drop-in on the parent slice,
`/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf`, so any other
definitions or vendor settings on `agent.slice` are not shadowed.
Earlier versions limited the whole `user-UID.slice`. That slice also holds the
agent account's desktop, so a ceiling there throttled the desktop with the
jobs, and it missed `agentctl` sessions completely: `sudo` keeps a delegated
process in the operator's login session, outside the agent's slice. The choice
rests on systemd's documented behaviour:

- `user@.service` delegates the `memory`, `pids` and `cpu` controllers to the
  user manager, so a user-level slice can carry `MemoryHigh`, `MemoryMax`,
  `MemorySwapMax`, `TasksMax`, `CPUWeight` and `CPUQuota`. The script refuses
  when the memory or cpu controller is not available or not delegated.
- `CPUWeight` only divides CPU time between siblings. `agent-work.slice` has
  no siblings inside `agent.slice`, so a weight there would have no effect.
  `agent.slice` competes with `app.slice` and `session.slice` (weight 100)
  inside the agent's user manager, so its `CPUWeight=50` is what keeps the
  agent account's desktop responsive while agents run. The `CPUQuota` hard cap
  stays on `agent-work.slice`.
- Units in `/etc/systemd/user` are root-owned and load in every user manager.
  `ConditionUser=` keeps `agent-work.slice` to the agent account. The
  `agent.slice.d` drop-in omits `ConditionUser=`, so `CPUWeight=50` applies to
  every user's `agent.slice`; that slice exists only as the implicit parent of
  `agent-work.slice`, so a lower weight there is the intended policy for anyone.
- systemd-oomd acts on user units (systemd 248 and newer), so the slice can
  carry `ManagedOOMMemoryPressure=kill` with its own pressure limit.
- A system-level slice would need root to place each process in it, while
  `agentctl` runs as the agent account. The user manager can place work itself.

**Limit of this design.** The agent account's own systemd configuration
(`~/.config/systemd/user`, or `systemctl --user set-property`) outranks
`/etc/systemd/user`, and work started outside the slice is not limited.
`validate-host.sh` and the phase verifier fail when an override for
`agent-work.slice` or `agent.slice` exists. Start agent services with `Slice=agent-work.slice`.

**Placement check.** `validate-host.sh` and the phase verifier fail when a
process of the agent account runs outside `agent-work.slice` and is a `claude`,
`codex` or `grok` process (by name or by its first two arguments, so a
Node-launched CLI counts), or any process in an agent manager's pty slice
(`orca_ptys_*.slice`). Desktop apps outside the slice are not flagged.

### Agent-manager terminals

An agent manager such as Orca starts each terminal in its own pty slice,
`orca_ptys_<daemon scope>.slice`, directly under the user manager and outside
`agent-work.slice`. Run its terminals through the wrapper
`scripts/agent-work-shell`; staged, that is
`/opt/agent-workstation-kit/scripts/agent-work-shell`. The wrapper runs
`systemd-run --user --scope --slice=agent-work.slice` around the account's
login shell (`$SHELL -l`), so the terminal and every agent started in it move
under the ceiling. It runs the shell directly when it is already inside the
slice or the policy is not installed. When it cannot start the scope (no user
bus, or a scope error), it prints a one-line warning on standard error and
runs the plain shell, so a terminal never closes immediately; `validate-host.sh`
then reports that terminal's agents as outside the slice.

Set it as the agent manager's terminal shell in the agent account. Because Orca stores `terminalDefaultShell` in its local profile database with no settings CLI on either OS (recorded in [primary sources](11-primary-sources.md#source-interpretation-notes)), setup prints a hand-over with numbered steps, the exact value, how to verify and how to undo. Sanitised UI screenshots of the Orca terminal-shell panel for both OSes (`docs/images/manual-steps/terminal-shell-setting.linux.png` and `docs/images/manual-steps/terminal-shell-setting.macos.png`, per [manual-step screenshots](standards/screenshots.md)) are tracked in [TSK-049](../project-management/tasks/TSK-049.md).

#### Linux manual step

1. Open Orca as the agent account (for example `agent-01`).
2. Open **Settings -> Terminal -> Terminal shell** (`terminalDefaultShell`).
3. Enter the exact value `/opt/agent-workstation-kit/scripts/agent-work-shell` and save.
4. Open a new terminal in Orca so the shell starts inside `agent-work.slice`.

- **Verify:** in the new Orca terminal, run `wskit resource-limits verify-terminal --os linux` (or confirm `cat /proc/self/cgroup` contains `/agent-work.slice/`). It passes when the shell runs inside `agent-work.slice` and fails when it runs in an uncapped `orca_ptys_*.slice` or login session.
- **Undo:** open **Settings -> Terminal -> Terminal shell** (`terminalDefaultShell`), clear the custom value so Orca falls back to the account's default login shell, save, and open a new terminal.

#### macOS manual step

1. Open Orca in the agent account's graphical session (for example `agent-01`).
2. Open **Settings -> Terminal -> Terminal shell** (`terminalDefaultShell`).
3. Enter the exact value `/usr/local/libexec/agent-workstation-kit/agent-work-shell` (the unit-owned macOS agent-work wrapper installed outside `/opt/agent-workstation-kit`, which by default starts the login shell at `utility` QoS with `nice 5` via `/usr/sbin/taskpolicy -c utility /usr/bin/nice -n 5`; setting `resources.macos_qos = default` omits `taskpolicy -c` while keeping `nice`, and setting `resources.macos_nice = 0` omits `/usr/bin/nice`) and save.
4. Open a new terminal in Orca so the shell starts through the wrapper.

- **Verify:** in the new Orca terminal, run `wskit resource-limits verify-terminal --os darwin` (or the verify command printed by the hand-over, which includes `--qos` and `--min-nice` when defaults are overridden). It inspects the process's effective QoS clamp (`taskinfo`) and nice value (`ps -o ni=`), passing at the configured QoS (default `utility`, or stricter) and minimum nice (default `5`), and failing on an unset terminal. Live macOS 26 `taskinfo` output capture remains pending Mac qualification; current parser tests use synthetic fixtures.
- **Undo:** open **Settings -> Terminal -> Terminal shell** (`terminalDefaultShell`), clear the custom value so Orca falls back to `/bin/zsh`, save, and open a new terminal.

- Another agent manager: set its terminal shell or shell command to the matching OS wrapper path above, then run the same verify command.

**Slice naming.** systemd places a slice in the tree by its name: each dash
marks a level, so `foo-bar.slice` is a child of `foo.slice`
([systemd.slice](https://www.freedesktop.org/software/systemd/man/latest/systemd.slice.html)).
That is why `agent-work.slice` sits under an implied `agent.slice`, and why a
slice named `agent-work-NAME.slice` would be a child of `agent-work.slice` and
held by its ceiling. An agent manager that lets you name its pty slices can
use that form instead of the wrapper. Orca cannot: its slice name is fixed in
code as `orca_ptys_` plus its daemon scope name, with every other character
replaced by `_`, so the wrapper is the supported route.

**What apply changes.** Each item is shown in the preview with its derivation
and source (formula or explicit override) before apply.

| Change | Setting | Default | When it takes effect |
|---|---|---|---|
| Memory reserve | `fixed + 2% of RAM` (never below the fixed part); fixed part is 8 GiB when `graphical.target` or a display manager is active, 2 GiB headless, or `--reserve-fixed-gib` | 8 GiB desktop or 2 GiB headless + 2% of RAM | Preview |
| Memory ceiling | `MemoryMax = RAM - reserve` (refuses when below 2 GiB); `MemoryHigh = MemoryMax - min(10% of MemoryMax, 8 GiB)` | Reserve-based formula | New and restarted work in the slice |
| Swap for agent work | `MemorySwapMax = min(25% of total swap, 8 GiB)`, where total swap is disk swap plus the planned zram when `--zram-percent` is set (replacing any existing zram size rather than adding to it), or active swap otherwise; `0` when there is none | Formula from `/proc/swaps` and `--zram-percent` | Same |
| CPU controls | `CPUWeight=50` in `/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf` (omits `ConditionUser=`, so it applies to every user's `agent.slice`; `app.slice` and `session.slice` keep 100); `reserved = clamp(ceil(cores * 0.05), 2, 4)`, lowered on 1 or 2 CPUs so agent work keeps one core, and `CPUQuota = (cores - reserved) * 100%` on `agent-work.slice` | Formula from `/proc/cpuinfo` | Same |
| systemd-oomd | Enabled; kills in the slice above the pressure limit (states `enabled`, `enabled-runtime`, `static` and `alias` count as enabled) | 60% | At once |
| oomd scope | Overrides each vendor oomd drop-in for `user@.service` and `-.slice` with `ManagedOOM...=auto`, so oomd acts only on `agent-work.slice` | | At once |
| Swappiness | `vm.swappiness`: 100 with zram, 10 with disk swap only, unchanged with no swap | auto | At once |
| zram | `/etc/systemd/zram-generator.conf` at a share of RAM; needs `systemd-zram-generator` | off (0) | Next boot |
| `/tmp` | Masks the packaged `tmp.mount` when it makes `/tmp` a RAM-backed tmpfs | auto | Next boot |
| Old policy | Removes the earlier `user-UID.slice` drop-in | | At once |
| Lingering | `loginctl enable-linger` so the user manager runs at boot | | At once |

Reserve-based sizing is the default: it reserves what the OS and desktop need
and gives agent work the remainder, rather than taking a fixed percentage on
every host size. The reserve comes only from the role default or
`--reserve-fixed-gib`. `--measure` is informational: it sums `memory.current`
of every top-level cgroup (`init.scope`, `system.slice`, `user.slice` and any
other) minus the agent's `agent.slice` subtree, multiplies by `1.5`, and
prints that next to the role default, labelled "informational, not applied".
Compare the two, and pass `--reserve-fixed-gib` if the host needs more.

Flags for tuning or explicit overrides:

- Reserve and CPU tuning: `--reserve-fixed-gib N`, `--measure`
  (informational), `--reserve-cores N`, `--cpu-weight N`.
- Explicit percentage overrides that win over the formula (labelled in the
  preview): `--memory-high-percent N`, `--memory-max-percent N`,
  `--swap-max-percent N`, `--memory-reserve-percent N`.
- Whole-number flags take at most six digits and no leading zeros; `08`,
  `-1`, `abc`, an empty value and an overflowing number are refused before
  any arithmetic.
- A `--memory-max-percent` that leaves less than the reserve, or less than
  2 GiB, outside agent work is refused unless `--allow-small-reserve` is
  given. The preview then labels the reserve "overridden" and says when it was
  accepted below the reserve.
- Other policy flags: `--oomd-pressure-percent N`, `--swappiness auto|keep|N`,
  `--zram-percent N`, `--tmp auto|disk|keep`.

The `resources` phase of a plan uses the reserve-based formula by default and
passes `--reserve-fixed-gib`, `--reserve-cores`, `--cpu-weight`, or
`--memory-reserve-percent` only when the matching optional field
(`resources.reserve_fixed_gib`, `resources.reserve_cores`,
`resources.cpu_weight`, or `resources.os_memory_reserve_percent`) is set in the
profile. The older `os_memory_reserve_gib` field and `--memory-reserve-gib`
flag are deprecated: profiles that still carry the field validate, but the
policy no longer reads it, and the script refuses the old flag.
`os_cpu_reserve_threads` remains capacity-planning headroom, and `TasksMax`
scales from 4,096 to 16,384 with RAM.

**oomd scope.** Ubuntu's `systemd-oomd` package can ship vendor drop-ins such
as `user@.service.d/10-oomd-user-service-defaults.conf` and
`-.slice.d/10-oomd-root-slice-defaults.conf`, which let oomd kill across every
user manager, desktop included, or across the whole machine on swap use. The
preview prints the current `ManagedOOM` lines from `systemctl cat` for the
agent's user manager and `-.slice`, and the first lines of `oomctl dump`. Apply
writes a drop-in with the same name in `/etc/systemd/system/`, which replaces
the vendor file, setting `ManagedOOMMemoryPressure=auto` and
`ManagedOOMSwap=auto`. Each override is in the receipt and reverted like every
other change. This also turns those defaults off for human accounts' user
managers.

When systemd-oomd is not installed, the slice carries no `ManagedOOM` keys:
`MemoryHigh` throttles agent work under pressure, and at `MemoryMax` the
kernel OOM killer acts inside the slice only, so the desktop is spared.

The script prefers a disk-backed `/tmp` over redirecting caches: a RAM-backed
`/tmp` holds pages that can only go to swap, which is what refills swap under
load. It does not edit `/etc/fstab`; a tmpfs `/tmp` from fstab is left alone
with a warning, and `--tmp disk` refuses it.

The script refuses, with a message, when systemd is not the init system, is
older than 248, the unified cgroup v2 memory or cpu controller is missing, the
user manager does not delegate memory and cpu, `--zram-percent` is set without
`systemd-zram-generator`, the shares break the reserve, an existing receipt
comes from an earlier version or formula, the state directory, lock file,
receipt or one of their parents is a symbolic link, or `/var/lib`,
`/var/lib/agent-workstation-kit` or an existing lock file is not root-owned
(or a parent directory is group- or world-writable).

**Receipt and exact undo.** Apply copies each file it replaces or removes into
`/var/lib/agent-workstation-kit/resource-policy/backups/` before changing it,
and records every change (files, directories created by this apply such as
`agent.slice.d`, the tmp.mount mask, the earlier swappiness, lingering and the
oomd service) in `receipt.tsv` there. Each newly created state folder
(`/var/lib/agent-workstation-kit`, `resource-policy`, `backups/` and
`installed/`) and its parent are flushed to disk before the first policy file
is written. The receipt also keeps the formula version, the approved inputs
(every flag), the readings the values came from (RAM, active swap, active
zram, planned zram, cores, host role) and every value written. A receipt from
an earlier version or formula is refused without migration; revert it with the
version that applied it, then apply again. A repeat apply with the same inputs
reuses those readings and changes nothing, even when the host now reads a
different amount of memory or swap; it says which reading changed. Different
inputs are refused until you revert. The phase verifier derives the expected
slices from the receipt, not from a new reading, and checks the values systemd
holds for both slices (parsing systemd timespans for `CPUQuotaPerSecUSec`).

Every file is written to a temporary file in its destination folder, flushed
to disk, then renamed over the destination, so a file is either the old or the
new version. Apply and revert hold an exclusive lock on a persistent file,
`/var/lib/agent-workstation-kit/resource-policy.lock` (`0600` in a `0755`
root-owned parent), which revert never removes even when it deletes
`resource-policy/`, so two runs never interleave. Before locking, the script
checks that `/var/lib` and `/var/lib/agent-workstation-kit` are real
root-owned directories that are not group- or world-writable and that any
existing lock file is a root-owned regular file, opens the lock descriptor
relative to `/var/lib/agent-workstation-kit`, and confirms through
`/proc/self/fd/9` that the open descriptor resolves to the expected root-owned
regular file. Revert reloads both the system manager and the affected user
manager, as apply does.

```bash
# Preview, then apply after review (root, from the staged copy)
sudo /bin/bash /opt/agent-workstation-kit/scripts/apply-resource-policy-linux.sh --agent ACCOUNT
sudo /bin/bash /opt/agent-workstation-kit/scripts/apply-resource-policy-linux.sh --agent ACCOUNT --apply

# Preview the undo, then restore exactly what the receipt lists
sudo /bin/bash /opt/agent-workstation-kit/scripts/apply-resource-policy-linux.sh --agent ACCOUNT --revert
sudo /bin/bash /opt/agent-workstation-kit/scripts/apply-resource-policy-linux.sh --agent ACCOUNT --revert --apply
```

Apply records each step just before making it and again once it is made, and
marks the receipt complete at the end. If apply stops part way, even from a
power loss, a new apply refuses the incomplete receipt and names the revert
command; revert accepts a step that was recorded but not finished in either
state (a missing mask link, a file not yet written or not yet removed), so an
interrupted apply never blocks the undo. Revert records each restore in the
same way, so a stopped revert can be run again to finish. Revert refuses, and
changes nothing, when a managed file changed after apply.
`--remove` is an alias of `--revert`. Disabling lingering stops the agent's
user manager when the agent has no login session.

After the first apply, stop all `agentctl` sessions once so the tmux server
restarts inside the slice; `agentctl start` refuses while the server runs
outside it. Replace the defaults with burn-in evidence, and check placement
under load with `systemd-cgls` and `systemctl --user -M ACCOUNT@ status agent-work.slice`.

Rollback is phase-specific. The resource phase has an exact `--revert` from
its receipt; the remote-hardening script restores its prior SSH/UFW state
automatically if an apply fails. Account/package removal is intentionally not
automated because it can destroy homes, credentials, or project state. The
pilot rollback exercise must therefore use the documented recovery console,
reviewed package rollback, and backup/restore plan—not a generic destructive
uninstall command.

### Agent work equivalents on macOS

macOS has no per-group memory ceiling or CPU quota equivalent to Linux cgroups and `systemd-oomd` (recorded as a capability gap in `registry/capabilities.toml` and shown in `wskit plan` and `wskit resource-limits plan`). The `resource-limits` unit applies the available macOS controls instead:

| Control | macOS mechanism | Default | Notes |
|---|---|---|---|
| Open-file limit | `launchctl limit maxfiles` + `/Library/LaunchDaemons/dev.agent-workstation-kit.resource-limits.plist` | `65536` soft / `524288` hard | Prevents `EMFILE` errors during concurrent builds and watchers |
| Process limit | `launchctl limit maxproc` + boot LaunchDaemon plist | `2048` soft / `4096` hard | Bounds runaway fork storms where macOS lacks `TasksMax` |
| Service priority | `/Library/Application Support/agent-workstation-kit/agent-service-policy.plist` | `ProcessType = Background`, `Nice = 5` | Lowers CPU and I/O priority for agent launchd services |
| Agent terminal shell | `/usr/local/libexec/agent-workstation-kit/agent-work-shell` | `taskpolicy -c utility` + `nice -n 5` | Unit-owned wrapper outside `/opt/agent-workstation-kit`; set in Orca via the [macOS manual step](#macos-manual-step) and verified with `wskit resource-limits verify-terminal --os darwin` |
| Memory-pressure policy | `wskit resource-limits check-pressure` reading `kern.memorystatus_vm_pressure_level` | `warn = defer-heavy`, `critical = stop-newest-heavy` | Reports admission and stop decisions (`warn` defers heavy jobs; `critical` directs the runner to stop the newest heavy job; unreadable pressure is treated conservatively as `warn`) |
| Reserve baseline | `footprint -a -f bytes` (root) or `ps` RSS excluding the agent account (non-root) | 8 GiB desktop / 2 GiB headless + 2% of RAM | Single-point snapshots are labelled approximate and informational (not applied as p95) until a real p95 baseline is recorded; `footprint` parsing is fixture-verified pending live Mac capture |
| `/tmp` | Already disk-backed on macOS | Report only | No tmpfs mount change needed |

**Inspecting defaults, planning, applying and verifying.** Every resource default lives in `registry/presets.toml` with curated primary references in `registry/sources.toml`, and overrides live under `[resources]` in `schema/profile.toml` or `--set`:

```bash
wskit explain resource-limits
wskit explain resource-limits --sources
wskit explain resources.macos_qos
wskit setup --stage resources
wskit resource-limits plan --platform darwin
wskit resource-limits verify --os darwin
wskit resource-limits check-pressure
```

**Safe rollback.** Reverting `resource-limits` verifies every managed file and live `launchctl limit` value against the applied receipt and verifies every pre-apply backup before changing anything. If a managed file or limit changed after apply, or a backup is missing, revert fails closed without mutating the host.

## Human approval boundaries

Always pause before:

- `sudo` or administrator authentication.
- Account, group, login, firewall, SSH, VPN, remote-desktop, KVM, encryption, or boot changes.
- Installing kernel modules, system extensions, MDM profiles, or endpoint software.
- Creating or granting vendor identities, tokens, OAuth scopes, or repository roles.
- Deleting data, pruning containers, removing caches outside declared paths, or rotating credentials.
- Enabling unattended execution or broad agent auto-approval.
