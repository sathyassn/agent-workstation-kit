# Resource-limits unit: softer memory behaviour at the limit

[Documentation home](README.md) · [Security and resource controls](07-security-and-resources.md) · [oomd and freezer research note](research/softer-memory-oomd-and-freezer.md)

The `resource-limits` unit (`EPC-010`, root scope, depends on `baseline`) sets
machine-wide memory and CPU limits for agent work so heavy jobs slow down first,
the desktop and agent sessions stay alive, and any unavoidable kill is logged
and surfaced with the command to resume.

## Memory reserve and refined baseline sizing

Every limit derives from one reserve formula:

- `reserve = fixed_part + 2% of RAM`
- `MemoryMax = RAM - reserve` (refused if below `2.0 GiB`)
- `MemoryHigh = MemoryMax - min(10% of MemoryMax, 8 GiB)`
- `MemorySwapMax = min(25% of total swap, 8 GiB)` (`0` when no swap exists)

`MemoryHigh` is the working limit: work above `MemoryHigh` is slowed and
reclaimed by the kernel rather than killed. `MemoryMax` keeps the reserve-rule
gap as the hard ceiling.

### Non-reclaimable p95 rule

The fixed part starts at the role default (`8 GiB` for a desktop, `2 GiB` for a
headless host). When a baseline exists, it counts non-reclaimable memory outside
agent work (`anon + kernel` from cgroup v2 `memory.stat`, never `file` cache)
and takes the 95th percentile (`p95`) across samples rather than the peak:

- `fixed_part = max(role_default, non_reclaimable_p95 * 1.5)` unless overridden
- An explicit override (`resources.reserve_fixed_gib` or
  `resources.os_memory_reserve_percent`) always wins and is labelled in `plan`.
- With no baseline yet, the role default is used and `plan` notes the missing
  baseline beside the default.
- On macOS, the user-level `ps` RSS estimate uses the same rule and is labelled
  `approximate`.
- `plan` always shows the measured and role-default numbers side by side.

On a `59.5 GiB` desktop where file cache or a single transient app spike reaches
about `16 GiB`, counting cache or the peak would shrink `MemoryMax` to about
`34 GiB`. Counting non-reclaimable `p95` keeps the accepted ~`45 GiB`
`MemoryHigh` (`45.3 GiB`) and ~`50 GiB` `MemoryMax` (`50.3 GiB`).

## Desktop protection, job scopes, and systemd-oomd targeting (Linux)

- **Desktop protection (`MemoryLow`, on by default):** Drop-ins for
  `session.slice` (`40%` of the fixed reserve) and `app.slice` (`60%` of the
  fixed reserve), aligned down to the target host's kernel page granularity
  (`4 KiB` on x86_64/arm64-4k, `64 KiB` on arm64-64k), keep desktop components
  protected during reclaim. Because Linux cgroup v2 caps effective `memory.low`
  by every ancestor, matching ancestor `MemoryLow=` drop-ins are also written on
  `user.slice` (`[Slice]`), `user-<uid>.slice` (`[Slice]`), and
  `user@<uid>.service` (`[Service]`), while `agent.slice` and `agent-work.slice`
  set `MemoryLow=0` so agent work is reclaimed first. Opt out with
  `resources.desktop_memory_low = false`.
- **Isolated heavy job scopes (`agent-work-jobs.slice`):** Heavy jobs run via
  `systemd-run --user --scope --slice=agent-work-jobs.slice` with their own
  page-aligned `MemoryHigh`, `MemoryMax`, `ManagedOOMPreference=none`, and
  `OOMPolicy=kill`, wrapping the command with `choom -n 0 --` so child jobs
  reset `oom_score_adj` back up to `0` unprivileged without passing unsupported
  execution properties to `.scope` units.
- **Protected agent CLI sessions:** `resource-limits` writes a root-owned
  `OOMScoreAdjust=-200` floor drop-in on `user@<uid>.service` (configurable
  within `[-999, -1]`, never `-1000` immune) so `systemd --user` inherits a
  negative `oom_score_adj_min` floor. Agent sessions (`agentctl-session`,
  `agent-work-shell`, and `linux.ScopeLauncher.LaunchSession`) then launch as
  transient user `.service` units under `agent-work.slice` with
  `OOMPolicy=continue` (`memory.oom.group=0`), `ManagedOOMPreference=avoid`,
  and `OOMScoreAdjust=-200` without requiring `CAP_SYS_RESOURCE`.
- **Narrow `systemd-oomd` targeting:** `ManagedOOMMemoryPressure=kill` is
  enabled only on `agent-work-jobs.slice`, `systemd-oomd.service` is enabled
  and started via the state provider, `agent-work.slice` stays `auto`, and
  vendor oomd drop-ins discovered under `/usr/lib/systemd/system` and
  `/lib/systemd/system` are overridden to `auto` using `[Service]` for
  `user@.service.d` and `[Slice]` for `-.slice.d`, followed by system and user
  `systemctl daemon-reload`, user slice activation, and effective-property
  verification (catching conflicting drop-ins). See the
  [oomd and freezer research note](research/softer-memory-oomd-and-freezer.md)
  for primary-source citations.

## Kill logging and surfacing

Heavy Linux jobs launched through `wskit resource-limits run-job --apply`
(backed by `JobRuntime` and `KillReporter`) and macOS heavy-job guards invoked
through `wskit resource-limits pressure-check --apply --approve-plan <digest>`
(backed by `DarwinPressureMonitor` and `darwin.PressureRunner`) correlate each
confirmed kill or critical-pressure stop with tracked job metadata. Both
commands preview read-only without `--apply` (never launching jobs, sending
signals, or writing logs), omit sensitive command and resume arguments from
preview output, and require valid non-zero start/resume metadata before
launching or accepting a tracked job. On Linux, `JobRuntime` omits `--collect`
on transient job scopes so failed OOM-killed scopes preserve `Result=oom-kill`
across kernel cgroup removal (automatically resetting failed units only for
runtime-generated unique per-invocation scope names after durable recording and
a matching invocation recheck, while leaving caller-supplied reusable scope
names untouched), merges retained cgroup `memory.events` counters independently
of path presence, bounds streamed journal lookups to the launch cursor (or
microsecond `--since` fallback) through observed scope exit/disappearance and
the exact scope cgroup path, and streams job stdout and stderr live with bounded
in-memory capture so kernel OOM kills, `systemd-oomd` kills, and
runner-initiated stops of started jobs are classified accurately without
misclassifying an unrelated external `SIGKILL` (`exit 137`) or a startup
failure. On macOS, `pressure-check` preview
and `--apply --approve-plan <digest>` share the same read-only PID start-time
and full-argument identity selection, binding enforcement strictly to the
approved preview target (requiring a fresh preview if that target becomes
stale) and re-verifying identity before `SIGTERM` and throughout the grace
period before `SIGKILL` escalation (withholding `SIGKILL` if any identity drift
is observed while the process remains live).
Every reported kill is summarised to a privacy-safe command name (dropping raw
flags and credentials), redacted for secrets and control characters, surfaced as
a single-line redacted warning event (even if writing the log fails), and
appended to a private `0600` descriptor-walked no-follow JSON-lines log under
private user state (`$XDG_STATE_HOME/agent-workstation-kit/memory-kills.jsonl`
or `$HOME/.local/state/agent-workstation-kit/memory-kills.jsonl`, falling back
to `/var/lib/agent-workstation-kit/memory-kills.jsonl` only for root) with
timestamp, source, scope, command summary, and exact session resume command
(`agentctl attach <target> <session>`).

## Pressure-based freeze (off by default)

`resources.pressure_freeze_largest_job` defaults to `false` (off) and is shown
as off in `plan` with its reason. Freezing a job cgroup does not release RAM
and risks deadlocking tasks holding shared locks or stalled in kernel reclaim
(see [research/softer-memory-oomd-and-freezer.md](research/softer-memory-oomd-and-freezer.md)).
The unit refuses to enable it unless the research note documenting those hang
risks is present, and persists the opt-in policy to
`/etc/agent-workstation-kit/resource-limits.conf`. When enabled, `JobRuntime`
monitors live `memory.pressure` while jobs are running, freezes the largest job
scope under sustained pressure, and thaws it on recovery before the job exits.
On supported shutdown paths (normal exit, monitor error, context cancellation,
`SIGINT`, or `SIGTERM`), `JobRuntime` stops the monitor first and calls
`ThawAll`, surfacing any thaw error rather than discarding it. Uncatchable
termination (`SIGKILL`, kernel panic, or power loss) bypasses in-process
handlers and cannot run `ThawAll`.

## macOS non-goal: no group memory limit

macOS does not provide cgroup-style per-group memory limits; group memory
ceilings are an explicit non-goal on macOS. `plan` states this boundary clearly
and shows the macOS pressure policy instead: heavy jobs are admitted by memory
pressure (`normal` admits, `warn` pauses new heavy-job admission, and `critical`
stops the newest heavy job and surfaces the stop with the session's resume
command).

## Preview, root approval, verify, and revert

- `Plan` is read-only and mutates nothing on disk.
- As a `RootUnit` (`ScopeRoot`), live root apply requires staged root-plan
  approval (`--approve-plan <12-char-digest>`) through the staged binary at
  `/opt/agent-workstation-kit/bin/wskit`, with `CheckPreconditions` verifying
  live state under locks before mutation.
- `Verify` checks managed unit files, fake/live cgroup `memory.low` values on
  `session.slice`, `app.slice`, and `agent-work.slice`, and `memory.oom.group=0`
  on session scopes.
- `Revert` validates receipt digests and backups before mutating anything,
  restores replaced files byte-for-byte, removes newly created files, refuses
  post-apply drift, and is retry-safe if interrupted mid-revert.
