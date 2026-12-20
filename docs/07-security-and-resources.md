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

Set it as the agent manager's terminal shell, in the agent account:

- Orca: set the default terminal shell to
  `/opt/agent-workstation-kit/scripts/agent-work-shell`. Orca stores this as
  the `terminalDefaultShell` setting; that key was read from the Orca
  application's own code, and the label of the field in Orca's settings screen
  was not confirmed. Check it on the host, then open a new terminal and confirm
  with `cat /proc/self/cgroup` that the path contains `/agent-work.slice/`.
- Another agent manager: set its terminal shell or shell command to the same
  path, then make the same check.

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

### Desktop-service ceilings and agent jobs in the ceiling

The Go `resource-limits` unit (`wskit resource-limits`,
`internal/units/resourcelimits`) extends the machine-wide ceiling with three
controls registered in `schema/profile.toml`, defined in
`registry/presets.toml`, and backed by vendor references in
`registry/sources.toml`. Preview with `wskit plan --unit resource-limits` or
`wskit resource-limits plan` (and inspect defaults with
`wskit resource-limits explain` or `wskit config explain resources.<key>`).
On Linux, `agent-work.slice` itself is provisioned by `TSK-030`; if the slice
is not yet loaded, `plan` reports that prerequisite explicitly.

- **`resources.desktop_service_ceilings` (on by default).** On Linux, writes a
  managed user-unit drop-in (`50-agent-workstation-kit.conf`) for each
  leak-prone desktop helper in the registry (`pipewire.service`,
  `pipewire-pulse.service`, `wireplumber.service`, `ibus-daemon.service`, and
  `xdg-desktop-portal.service`) setting `MemoryHigh`, `MemoryMax`, `CPUQuota`,
  and `Restart=on-failure`. Every limit is configurable through
  `resources.desktop_service_overrides` (for example
  `"wireplumber.memory_max" = "768M"`) and can be opted out with
  `resources.desktop_service_ceilings = false`. `plan` shows each helper's
  measured normal memory and CPU use beside its planned ceiling. `apply` and
  `revert` update files through the guarded file transaction and reload the
  user manager through recorded containment (`systemctl --user daemon-reload`);
  `revert` removes only the kit's drop-ins (restoring any replaced file from
  its verified backup and leaving sibling vendor drop-ins untouched). On macOS,
  `plan` states that `launchd` agents cannot be memory-capped and writes no
  drop-ins; runaway helpers are reported by `doctor`.
- **`resources.agent_jobs_in_ceiling` (on by default).** On Linux, the capped
  job runner (`wskit resource-limits run-job -- COMMAND [ARGS...]`) previews
  the wrapped command by default and requires explicit `--apply`
  (`wskit resource-limits run-job --apply -- COMMAND [ARGS...]`) to execute.
  When `agent-work.slice` exists, it starts jobs with
  `systemd-run --user --scope --slice=agent-work.slice` and injects
  `--cgroup-parent=agent-work.slice` into `podman`/`docker` `run`/`create`
  runtime options (before the image argument) when not already set. `apply`
  writes user-unit drop-ins setting `Slice=agent-work.slice` on rootless Docker
  (`docker.service`) and Podman (`podman.service`), sets
  `"cgroup-parent": "agent-work.slice"` in the target account's per-user
  rootless Docker config (`$XDG_CONFIG_HOME/docker/daemon.json`, default
  `~/.config/docker/daemon.json`, preserving existing JSON keys and creating
  missing user config folders owned by the target account), and writes a
  managed per-user Podman drop-in under
  `$XDG_CONFIG_HOME/containers/containers.conf.d/50-agent-workstation-kit.conf`
  (default `~/.config/containers/containers.conf.d/50-agent-workstation-kit.conf`)
  with the supported `cgroup_manager = "systemd"` and `cgroups = "enabled"`
  keys (Podman container slice placement uses `--cgroup-parent=agent-work.slice`
  on `podman run`/`create` and `Slice=agent-work.slice` on `podman.service`).
  In separate-account setups, bind the target agent account through
  `accounts.agent` so root staging, apply, revert, and `wskit resume` target
  the agent's bus, cgroup tree, and home rather than the invoking
  administrator's. An absolute `XDG_CONFIG_HOME` is honoured when targeting the
  invoking account; when targeting a separate `accounts.agent` under `sudo`,
  rootless Docker and Podman configs bind to that target account's
  `$HOME/.config/...` instead of inheriting the administrator's
  `XDG_CONFIG_HOME`. If a container service is already active outside
  `agent-work.slice`, `plan` and `apply` surface a person-controlled restart
  transition note rather than restarting running containers automatically.
  `verify` inspects live `/proc` and cgroup v2 trees (including nested
  subordinate-UID container payloads) to confirm that every running rootless
  Docker and Podman container process descends from the one authoritative
  `agent-work.slice` path and is charged to its finite aggregate `memory.max`
  (with `memory` enabled in `cgroup.controllers`). When all drop-ins and
  configs are in place and in-slice workloads are properly charged, existing
  container workloads still running outside `agent-work.slice` return a
  deferred outcome (exit 3) with person-controlled stop/restart/recreate
  hand-over steps so the new drop-ins remain applied; unreadable cgroup
  evidence or uncharged limits are reported as a failure. On macOS, the capped
  job runner applies `resources.macos_agent_qos` (`taskpolicy -c utility` by
  default, `taskpolicy -c background`, or direct execution without
  `taskpolicy -c` for `default`), and Docker Desktop and OrbStack VM memory
  limits are recorded through the guided manual steps below (`apply` emits
  every numbered step to CLI output and `verify` keeps unconfirmed or unknown
  applicable VM caps deferred until confirmed). Because Docker Desktop and
  OrbStack run separate Linux VMs, `plan` states that these separately
  configured VM caps do not form one shared agent-work ceiling with the rest of
  agent work.
- **Allowlisted service restarts (person-triggered only).**
  `wskit resource-limits restart SERVICE` previews by default and requires
  explicit `--apply` from a person to restart an allowlisted restart-safe user
  helper (`systemctl --user restart` on Linux;
  `launchctl kickstart -k gui/<uid>/<label>` on macOS). `apply` never restarts
  services automatically, and system daemons or unlisted services are always
  refused.

#### Guided manual step: Docker Desktop VM memory cap (macOS)

Linux uses automated `Slice=agent-work.slice` drop-ins for rootless Docker
instead of this manual step. On macOS, set the Docker Desktop Linux VM memory
limit to the configured cap (default `8 GiB` / `8192 MiB`, set by
`resources.macos_container_vm_memory_gib`). Note that this VM memory cap is
separate from native macOS processes and does not form one shared agent-work
ceiling with the rest of agent work.

- **Screenshot reference (TSK-049):**
  `docs/images/manual-steps/docker-desktop-memory.macos.png` (follows
  [manual-step screenshots](standards/screenshots.md)).
- **Steps:**
  1. Open Docker Desktop on macOS.
  2. Open **Settings -> Resources -> Advanced**.
  3. Set **Memory limit** to **8 GiB (8192 MiB)** (or your configured
     `resources.macos_container_vm_memory_gib` value).
  4. Select **Apply & Restart** and wait for the Linux VM to finish restarting.
- **Verify:** run `docker --context desktop-linux info --format '{{.OperatingSystem}}\t{{.MemTotal}}'` and confirm the
  endpoint reports `Docker Desktop` and memory matches the chosen cap (about `8589934592` bytes for `8 GiB`).
- **Undo:** open **Docker Desktop -> Settings -> Resources -> Advanced**,
  restore the earlier **Memory limit** value, and select **Apply & Restart**.

#### Guided manual step: OrbStack VM memory cap (macOS)

Linux uses automated `Slice=agent-work.slice` drop-ins for rootless containers
instead of this manual step. On macOS, set the OrbStack Linux VM memory limit
to the configured cap (default `8 GiB` / `8192 MiB`, set by
`resources.macos_container_vm_memory_gib`). As with Docker Desktop, this VM
memory cap does not form one shared agent-work ceiling with the rest of agent
work.

- **Screenshot reference (TSK-049):**
  `docs/images/manual-steps/orbstack-memory.macos.png` (follows
  [manual-step screenshots](standards/screenshots.md)).
- **Steps:**
  1. Open OrbStack on macOS.
  2. Open **Settings -> System -> Memory limit** (or run
     `orb config set memory_mib 8192`).
  3. Set the memory limit to **8 GiB (8192 MiB)** (or your configured value)
     and confirm the change.
- **Verify:** run `orb config get memory_mib` and confirm it prints `8192` (or
  your configured MiB value).
- **Undo:** open **OrbStack -> Settings -> System -> Memory limit** and restore
  the earlier value (or run `orb config set memory_mib <previous-mib>`).

Rollback is phase-specific. The resource phase has an exact `--revert` from
its receipt; the remote-hardening script restores its prior SSH/UFW state
automatically if an apply fails. Account/package removal is intentionally not
automated because it can destroy homes, credentials, or project state. The
pilot rollback exercise must therefore use the documented recovery console,
reviewed package rollback, and backup/restore plan—not a generic destructive
uninstall command.

## Human approval boundaries

Always pause before:

- `sudo` or administrator authentication.
- Account, group, login, firewall, SSH, VPN, remote-desktop, KVM, encryption, or boot changes.
- Installing kernel modules, system extensions, MDM profiles, or endpoint software.
- Creating or granting vendor identities, tokens, OAuth scopes, or repository roles.
- Deleting data, pruning containers, removing caches outside declared paths, or rotating credentials.
- Enabling unattended execution or broad agent auto-approval.
