# Research note: systemd-oomd targeting, memory.oom.group, and cgroup v2 freezer hang risks

[Documentation home](../README.md) · [Resource-limits unit](../resource-limits.md)

This note records the upstream systemd and Linux kernel behaviour behind
`TSK-045` (softer memory behaviour at the limit in `EPC-010`). It answers two
design questions: how `systemd-oomd` and the kernel treat user-manager scopes,
and why a pressure-based freeze of the largest job scope carries hang risks and
remains off by default.

## 1. What systemd-oomd honours for user-manager scopes

### ManagedOOMPreference ownership rules

`systemd.resource-control(5)` specifies that `ManagedOOMPreference=avoid` and
`ManagedOOMPreference=omit` store extended attributes (`user.oomd_avoid` and
`user.oomd_omit`) on the unit's cgroup directory and are honoured by
`systemd-oomd` only under strict ownership conditions:

- **Swap usage relief (`ManagedOOMSwap=kill`):** `systemd-oomd` honours
  `ManagedOOMPreference=` only when the candidate cgroup is owned by `root`.
  Extended attributes set on unprivileged user-manager scopes under
  `/user.slice/user-<UID>.slice/user@<UID>.service/` are ignored for swap-based
  kills.
- **Memory pressure relief (`ManagedOOMMemoryPressure=kill`):** `systemd-oomd`
  honours `ManagedOOMPreference=` when the candidate cgroup is owned by `root`,
  or when the candidate cgroup and the monitored ancestor cgroup share the same
  owner UID.

In this kit, `agent-work.slice` runs under `user@<UID>.service`, so both
`agent-work.slice` and its child scopes are owned by `<UID>`. As a result,
`ManagedOOMPreference=avoid` on agent session scopes is honoured for
memory-pressure candidate selection under `agent-work.slice`, but is ignored
for any swap-based kill or any root-owned ancestor (such as `-.slice`).

### Why the kit combines a dedicated jobs sub-slice with ManagedOOMPreference

Because swap monitoring and root-owned vendor drop-ins ignore user-owned
`ManagedOOMPreference` xattrs, relying on `ManagedOOMPreference=avoid` alone is
not strong enough. The `resource-limits` unit therefore applies two layers
together:

1. **Structural isolation (`agent-work-jobs.slice`):** Heavy jobs run in
   transient scopes under `/etc/systemd/user/agent-work-jobs.slice` (a child of
   `agent-work.slice` by systemd slice naming). `ManagedOOMMemoryPressure=kill`
   is enabled only on `agent-work-jobs.slice`, and `systemd-oomd.service` is
   explicitly enabled and started before reloading systemd managers.
   `agent-work.slice` itself sets `ManagedOOMMemoryPressure=auto` and
   `ManagedOOMSwap=auto`, and vendor oomd drop-ins are overridden to `auto`
   using `[Service]` for `user@.service.d` and `[Slice]` for `-.slice.d`. This
   structurally restricts `systemd-oomd` to job scopes.
2. **Per-session transient service with root-established OOM floor and job scope
   score reset:** Because systemd excludes execution properties such as
   `OOMScoreAdjust=` on `.scope` units and Linux `fs/proc/base.c` refuses
   unprivileged writes below `oom_score_adj_min`, `resource-limits` writes a
   root-owned `OOMScoreAdjust=-200` (configurable within `[-999, -1]`, never
   `-1000`) drop-in on `user@<uid>.service`. PID 1 starts `systemd --user` with
   that negative `oom_score_adj_min` floor, allowing unprivileged
   `systemd-run --user` transient `.service` units under `agent-work.slice` to
   set `OOMScoreAdjust=-200`, `OOMPolicy=continue` (`memory.oom.group=0`), and
   `ManagedOOMPreference=avoid`. Heavy jobs run in dedicated `.scope` units
   under `agent-work-jobs.slice` (`OOMPolicy=kill`, `ManagedOOMPreference=none`,
   page-aligned `MemoryHigh=` and `MemoryMax=`) and invoke `choom -n 0 --` to
   raise `oom_score_adj` back up to `0` unprivileged so child jobs never inherit
   an agent CLI's negative score.

### memory.oom.group and OOMPolicy on session vs job scopes

Per Linux kernel `cgroup-v2.html` and `systemd.service(5)` / `systemd.scope(5)`:

- `memory.oom.group` is `0` by default. Setting it to `1` instructs the kernel
  OOM killer to terminate every process in the cgroup together when any single
  process inside it triggers an OOM kill.
- systemd maps `OOMPolicy=kill` to `memory.oom.group=1`, while
  `OOMPolicy=continue` leaves `memory.oom.group=0`.
- Session scopes must run with `OOMPolicy=continue` (`memory.oom.group=0`) so a
  single memory spike never kills an entire interactive agent session.
- Dedicated heavy job scopes under `agent-work-jobs.slice` run with their own
  `MemoryHigh` and `MemoryMax` and `OOMPolicy=kill`, so a runaway build or test
  suite is stopped cleanly as one isolated job while the agent session survives.

## 2. Cgroup v2 freezer (cgroup.freeze) hang risks

An optional idea considered for `TSK-045` is freezing the largest heavy job
scope via cgroup v2 `cgroup.freeze=1` when memory pressure climbs, then thawing
it after pressure subsides. Upstream Linux kernel documentation
(`cgroup-v2.html`) and operational experience identify four concrete hang and
deadlock risks:

1. **Freezing does not release memory.** Writing `1` to `cgroup.freeze` stops
   task execution, but all anonymous pages, page cache, and kernel allocations
   remain charged to the cgroup. If the system is already near `MemoryMax`,
   freezing a job does not free RAM on its own and can leave the remaining
   active workloads fighting over the same exhausted pool.
2. **Lock-holding deadlocks across sibling processes.** A frozen task cannot
   release user-space locks, flock/fcntl file locks, Git index locks, build
   cache locks, IPC mutexes, or D-Bus/socket connections it holds. Any agent
   session, editor, or desktop helper waiting on a resource held by a frozen job
   hangs until the job is thawed or killed.
3. **Asynchronous freeze stalls under direct reclaim and uninterruptible sleep.**
   `cgroup.freeze` transitions tasks asynchronously at safe kernel exit points,
   reported via `cgroup.events` (`frozen 1`). Tasks blocked in uninterruptible
   I/O sleep (`D` state), direct memory reclaim, or `mmap_lock` contention under
   heavy thrashing may delay or stall freeze completion indefinitely.
4. **Control-plane lock contention under load.** Older kernels serialised
   subtree walks for `cgroup.freeze` on global cgroup locking, causing freeze
   operations themselves to stall during heavy cgroup churn.

Because of these hang risks, `resources.pressure_freeze_largest_job` defaults to
`false` (off) and is shown as off in `plan` with its reason. Enabling it is
blocked in code unless this research note recording the hang risks is present,
and any opt-in is recorded as a high-risk non-default in the plan.

## 3. Primary sources

- systemd resource control (`ManagedOOMMemoryPressure=`, `ManagedOOMSwap=`,
  `ManagedOOMPreference=`, `MemoryLow=`, `MemoryHigh=`, `MemoryMax=`):
  <https://www.freedesktop.org/software/systemd/man/latest/systemd.resource-control.html>
- `systemd-oomd.service(8)` (PSI thresholds and candidate selection):
  <https://www.freedesktop.org/software/systemd/man/latest/systemd-oomd.service.html>
- `systemd.scope(5)` and `systemd.service(5)` (`OOMPolicy=`):
  <https://www.freedesktop.org/software/systemd/man/latest/systemd.scope.html>
- Linux kernel Control Group v2 documentation (`memory.low`, `memory.high`,
  `memory.max`, `memory.stat`, `memory.events`, `memory.oom.group`,
  `cgroup.freeze`):
  <https://docs.kernel.org/admin-guide/cgroup-v2.html>
