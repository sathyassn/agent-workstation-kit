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

On Ubuntu, `harden-remote-access-linux.sh` is the enforceable baseline: OpenSSH is limited to the profile's complete named-user allowlist, direct SSH to `agent-NN` is denied, root/password/keyboard-interactive SSH is disabled, UFW defaults to deny inbound, and its rules open SSH/NoMachine on `tailscale0` and on no other interface. These rules do not prove that other ports are closed on `tailscale0`: Tailscale can put rules of its own before those of UFW, and nobody has checked the order on a real machine yet. Limit what other devices of the private network can reach in the access rules of Tailscale. Apply it only after named-user keys, Tailscale, and console recovery have been tested. Apply also requires `local-console` or a peer address captured before `sudo` under `tailscale-ssh`; the latter is verified by `tailscale whois`. Existing broader firewall rules cause the script to stop for human review.

For `local-console`, the privileged scripts also walk the process ancestry and
stop on SSH, Tailscale SSH, or Mosh ancestors. They fail closed when ancestry
cannot be inspected. This check is independent of `SSH_CONNECTION`, which
`sudo` may remove.

## Resource policy

Start with observation. Measure idle OS use and realistic peak workloads before enforcing ceilings.
Run the read-only probe with `scripts/resource-assessment.sh [--account NAME]`.
On macOS it reports `ram_total_bytes` and `swap_total`, `swap_used` and
`swap_free` with the `M` (MiB) suffix from macOS for swap. On either platform,
`--account NAME` reports `account_process_count`, `account_rss_kib` and
`account_cpu_percent` for processes with that account's effective UID. RSS and
CPU are sums of the per-process values from `ps`. Failed readings show
`unavailable` and the probe continues.

Use systemd/cgroup controls in this order:

1. `CPUWeight` and `IOWeight` to preserve interactivity under contention.
2. `MemoryHigh` as a soft pressure threshold.
3. `MemoryMax` only as an emergency ceiling with measured headroom.
4. A measured process/task ceiling to catch browser or subagent explosions without constraining normal concurrency.
5. Disk free-space thresholds and bounded caches/logs.

Do not statically reserve large amounts of RAM or cores for the OS. The balanced policy should keep the desktop, SSH, monitoring, and recovery responsive while leaving most resources available to agents.

macOS has no memory limit for a group of programs. There, start full tests and
other heavy jobs through the runner that waits when memory is short; see
[heavy jobs on a Mac](units/heavy-jobs.md).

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
slice or the policy is not installed. If the scope probe fails, the wrapper
warns and opens a plain shell. If the probe succeeds but the subsequent scope
start fails, the terminal can close. Check that each new terminal opens and
that its shell runs in the slice before starting work.

Set it as the agent manager's terminal shell, in the agent account:

- Orca: set the default terminal shell to
  `/opt/agent-workstation-kit/scripts/agent-work-shell`. Orca stores this as
  the `terminalDefaultShell` setting; that key was read from the Orca
  application's own code, and the label of the field in Orca's settings screen
  was not confirmed. Check it on the host, then open a new terminal and confirm
  with `cat /proc/self/cgroup` that the path contains `/agent-work.slice/`.
- Another agent manager: set its terminal shell or shell command to the same
  path, then make the same check.

For a launch path that uses its own terminal-worker user service, install a
drop-in on the unit you observed on the host. Use it for a service whose jobs
inherit its cgroup. Keep `agent-work-shell` for Orca terminals launched in
separate PTY scopes. Leave the Orca server outside the slice so it remains
available if oomd kills work in the slice.

On Linux, run the first command from the agent account's session with the
resource policy installed. Substitute the actual worker unit for
`terminal-worker.service`. Run the second command after approving the preview.

```bash
/opt/agent-workstation-kit/scripts/configure-agent-work-service-linux.sh terminal-worker.service
/opt/agent-workstation-kit/scripts/configure-agent-work-service-linux.sh terminal-worker.service --apply
```

Apply adds `[Service]` and `Slice=agent-work.slice` in
`$XDG_CONFIG_HOME/systemd/user/terminal-worker.service.d/50-agent-workstation-kit.conf`
(`XDG_CONFIG_HOME` defaults to `~/.config`) and reloads the user manager.
Drain the worker's existing jobs before restarting the service. A person runs
the audit from the staged kit, substituting the agent account and the host's
NoMachine port.

```bash
sudo /bin/bash /opt/agent-workstation-kit/scripts/validate-host.sh ACCOUNT 4000 terminal-worker.service
```

The third argument checks that the user manager loaded the drop-in and that
the running unit is in `agent-work.slice`. Existing terminals keep their
placement until restarted. Start with one or two terminals under normal load.
Use `cat /proc/PID/cgroup` to confirm the path contains `/agent-work.slice/`
for a fresh terminal, a resumed session and a representative job from each
launch path. Stop starting new work if a terminal fails the placement check,
a session is lost, or oomd kills a worker.

To undo the service change, drain its jobs, remove the drop-in if apply created
it, reload with `systemctl --user daemon-reload`, and restart the worker. If
you changed Orca's terminal shell, restore the previous `terminalDefaultShell`
value or remove the setting if it was absent. Check placement in a fresh
terminal after restoring it.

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
| Memory reserve | `fixed + 2% of RAM` (never below the fixed part); fixed part is 16 GiB on desktop hosts with at least 32 GiB RAM, 8 GiB on smaller desktop hosts, 2 GiB headless, or `--reserve-fixed-gib` | 16 GiB desktop (>= 32 GiB RAM), 8 GiB smaller desktop, or 2 GiB headless + 2% of RAM | Preview |
| Memory ceiling | `MemoryMax = RAM - reserve` on `user-UID.slice` (refuses when below 2 GiB), 85% of that ceiling on `agent-work.slice`, and 75% on `orca_agents.slice`; `MemoryHigh = MemoryMax - min(10% of MemoryMax, 8 GiB)` per slice | Reserve-based formula (formula v3) | New and restarted work in the slice |
| Swap for agent work | `MemorySwapMax = min(10% of disk swap, 1 GiB)` on disk-only swap; `min(25% of total swap, 8 GiB)` with zram, where total swap is disk swap plus the planned zram when `--zram-percent` is set (replacing any existing zram size rather than adding to it), or active swap otherwise; `0` when there is none | Formula from `/proc/swaps` and `--zram-percent` | Same |
| CPU controls | `CPUWeight=50` in `/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf` and `orca_agents.slice` (omits `ConditionUser=` on `agent.slice`, so it applies to every user's `agent.slice`; `app.slice` and `session.slice` keep 100); `reserved = clamp(ceil(cores * 0.05), 2, 4)`, lowered on 1 or 2 CPUs so agent work keeps one core, and `CPUQuota = (cores - reserved) * 100%` on `agent-work.slice` | Formula from `/proc/cpuinfo` | Same |
| systemd-oomd | Enabled; kills in `agent-work.slice` and `orca_agents.slice` above the pressure limit and on swap, with `/etc/systemd/oomd.conf.d/50-agent-workstation.conf` (`DefaultMemoryPressureDurationSec=10s`, `SwapUsedLimit=50%`) when `systemd-oomd` is installed (states `enabled`, `enabled-runtime`, `static` and `alias` count as enabled) | 50% | At once |
| oomd scope | Overrides each vendor oomd drop-in for `user@.service` and `-.slice` with `ManagedOOM...=auto`, so oomd acts only on user workload slices (`agent-work.slice` and `orca_agents.slice`; `user-UID.slice` omits `ManagedOOM*`) | | At once |
| Swappiness | `vm.swappiness`: 100 with zram, 10 with disk swap only, unchanged with no swap | auto | At once |
| zram | `/etc/systemd/zram-generator.conf` at a share of RAM; needs `systemd-zram-generator` | off (0) | Next boot |
| `/tmp` | Masks the packaged `tmp.mount` when it makes `/tmp` a RAM-backed tmpfs | auto | Next boot |
| Desktop shield | Protects user `session.slice` and `agent-desktop.slice` (`MemoryLow=2G`, `ManagedOOMPreference=omit`, propagated through `user.slice`, `user-UID.slice`, and `user@UID.service`); optional `--protect-desktop-uid UID` shields a separate desktop user slice (`MemoryMin=4G`, `MemoryLow=8G`, `ManagedOOMPreference=omit`, `CPUWeight=200`); refuses legacy `50-agent-fleet.conf` | Enabled (user); optional multi-user | At once |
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
- Other policy flags: `--oomd-pressure-percent N` (default 50),
  `--protect-desktop-uid UID` (shields a separate desktop `user-<UID>.slice`
  with `MemoryMin=4G`, `MemoryLow=8G`, `ManagedOOMPreference=omit`, and
  `CPUWeight=200`), `--swappiness auto|keep|N`, `--zram-percent N`,
  `--tmp auto|disk|keep`.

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
is written. The receipt also keeps the formula version (currently formula v3),
the approved inputs (every flag), the readings the values came from (RAM,
active swap, active zram, planned zram, cores, host role) and every value
written. Formula v3 refuses any receipt from an earlier receipt version or
formula version without migration; revert it with the version that applied it,
then apply again. A repeat apply with the same inputs
reuses those readings and changes nothing, even when the host now reads a
different amount of memory or swap; it says which reading changed. Different
inputs are refused until you revert. The phase verifier derives the expected
slices from the receipt, not from a new reading, and checks the values systemd
holds for both slices (parsing systemd timespans for `CPUQuotaPerSecUSec`).

Every file is written to a temporary file in its destination folder, flushed
to disk, checked against the live file directly before replacement, and then
renamed over the destination, so a file is either the old or the new version.
Between the last check and the rename a very short moment stays, because POSIX
rename has no compare-and-swap on an existing file; a backup copy from before
the change is kept and brings back the earlier version, but a save made in
that moment is not in it and can be lost. Apply and revert hold an exclusive
lock on a persistent file,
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

### Worktree clean-up

`scripts/proactive-worktree-cleanup.sh` previews by default (`--dry-run`) and
only removes merged worktrees when run by hand with `--apply`. An ignored
folder counts as made by a tool only when the tool's own mark lies directly in
it with the right content: `target/` with `CACHEDIR.TAG` and its signature
line, `.venv/` or `venv/` with `pyvenv.cfg`, `node_modules/` with
`.package-lock.json`, `.modules.yaml` or `.yarn-state.yml`, or `__pycache__/`
holding only `.pyc` files. Known limit: a file of your own that you put inside
such a marked tool folder is deleted with the worktree; the preview names these
folders. Without that mark, every ignored file keeps the worktree and is named.

## Human approval boundaries

Always pause before:

- `sudo` or administrator authentication.
- Account, group, login, firewall, SSH, VPN, remote-desktop, KVM, encryption, or boot changes.
- Installing kernel modules, system extensions, MDM profiles, or endpoint software.
- Creating or granting vendor identities, tokens, OAuth scopes, or repository roles.
- Deleting data, pruning containers, removing caches outside declared paths, or rotating credentials.
- Enabling unattended execution or broad agent auto-approval.
