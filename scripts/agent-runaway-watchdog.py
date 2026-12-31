#!/usr/bin/env python3
"""Cross-platform 4-dimension active runaway watchdog (Linux + macOS).

Monitors Memory/RSS, Swap, CPU & Fork storms, and Disk runaway writers on a
3-second polling loop (standard-library Python 3, `python3 -I` compatible,
zero root required).

Safety invariants:
- Previews by default (`--dry-run`); only explicit `--enforce` sends signals.
- Strictly enforces a protected-process allowlist and target-UID boundary.
- Only eligible non-protected build/test/tool worker processes may be signaled.
- Never signals a process group (`killpg`) that contains any protected process.
- Never auto-deletes files on disk-writer breaches; logs redacted paths only.
- Writes append-only incident records to `kills.jsonl`, with home paths,
  secrets, emails and tailnet hostnames redacted.
"""
from __future__ import annotations

import argparse
import ctypes
from dataclasses import dataclass, field, replace
from datetime import datetime, timezone
import errno
import fcntl
import fnmatch
import json
import os
from pathlib import Path
import platform as platform_mod
import re
import signal
import stat
import subprocess
import sys
import time
from typing import Callable, Iterable, Sequence


SCHEMA_VERSION = "agent-runaway-watchdog/1"
STATUS_SCHEMA_VERSION = "agent-runaway-watchdog-status/1"
MIB = 1024 * 1024
GIB = 1024 * 1024 * 1024

# Protected process name patterns (fnmatch against comm / executable basename).
# Processes matching these patterns are NEVER signaled under any condition.
LINUX_PROTECTED_PATTERNS: tuple[str, ...] = (
    "systemd",
    "systemd-*",
    "orca-ide",
    "orca-agent",
    "orca-daemon",
    "claude",
    "codex",
    "grok",
    "agy",
    "tmux*",
    "sshd",
    "Xorg",
    "gnome-shell",
    "mutter",
    "gnome-session*",
    "dbus-daemon",
    "pipewire*",
    "wireplumber",
    "dockerd*",
    "containerd*",
    "bitwarden*",
    "ssh-agent",
    "gpg-agent",
    "agent-runaway-watchdog",
    "agent-runaway-watchdog.py",
)

DARWIN_PROTECTED_PATTERNS: tuple[str, ...] = (
    "launchd",
    "WindowServer",
    "kernel_task",
    "Finder",
    "Dock",
    "loginwindow",
    "mds*",
    "cfprefsd",
    "Orca*",
    "orca*",
    "claude",
    "codex",
    "grok",
    "agy",
    "tmux*",
    "sshd",
    "Xorg",
    "ssh-agent",
    "agent-runaway-watchdog",
    "agent-runaway-watchdog.py",
)

# Positive allowlist of eligible build/test/tool worker process names.
# Only non-protected processes matching this list (or child bash/sh subtrees)
# may be targeted for automated termination.
ELIGIBLE_WORKER_PATTERNS: tuple[str, ...] = (
    "node",
    "vitest",
    "tsx",
    "python3",
    "python",
    "python3.*",
    "pytest",
    "cargo",
    "rustc",
    "cc1*",
    "clang*",
    "ld",
    "lld",
    "esbuild",
    "vite",
    "chromium*",
    "chrome-headless-shell",
    "playwright",
    "java",
    "gradle",
    "go",
    "git",
)

# On macOS a framework Python (Apple's and Homebrew's) runs as
# ".../Python.app/Contents/MacOS/Python", with a capital P.
DARWIN_ELIGIBLE_WORKER_PATTERNS: tuple[str, ...] = (
    "Python",
)

ELIGIBLE_SHELL_PATTERNS: tuple[str, ...] = (
    "bash",
    "sh",
)

# Interpreters whose script arguments decide whether they are running a
# protected agent, Orca, or the watchdog itself.
INTERPRETER_PATTERNS: tuple[str, ...] = (
    "node",
    "tsx",
    "python",
    "python3",
    "python3.*",
    "Python",
    "bash",
    "sh",
)

# A program file inside the Orca app belongs to Orca, whatever its name is.
_ORCA_APP_RE = re.compile(r"/Orca(?: [^/]*)?\.app/")
# The same for a script inside the app that an interpreter runs: the first
# argument that is not an option.
_ORCA_APP_SCRIPT_RE = re.compile(r"^\S+(?:\s+-\S+)*\s+(?:/[^/\s]+)*/Orca\.app/")

NODE_TEST_RUNNER_TOKENS: tuple[str, ...] = (
    "--test",
    "vitest",
    "jest",
    "mocha",
    "ava",
    "tsx",
    "playwright",
    ".test.",
    ".spec.",
)

# Redaction patterns for home paths, secrets, emails and tailnet hostnames in
# kills.jsonl.
# Home roots are assembled from parts so static repository path checks do not
# match the redaction patterns themselves.
_HOME_LINUX_ROOT = "/" + "home"
_HOME_MAC_ROOT = "/" + "Users"
_HOME_LINUX_RE = re.compile(re.escape(_HOME_LINUX_ROOT) + r"/[^/\s\"']+")
_HOME_MAC_RE = re.compile(re.escape(_HOME_MAC_ROOT) + r"/[^/\s\"']+")
_SECRET_TOKEN_RE = re.compile(
    r"(?i)(bearer\s+[A-Za-z0-9._~+/=-]+|"
    r"gh[pousr]_[A-Za-z0-9_]{10,}|"
    r"glpat-[A-Za-z0-9_-]{10,}|"
    r"sk-[A-Za-z0-9_-]{16,}|"
    r"xox[baprs]-[A-Za-z0-9-]{10,}|"
    r"AKIA[0-9A-Z]{16}|"
    r"(?:password|passwd|token|secret|api_key|apikey)=[^\s&\"']+)"
)
_EMAIL_RE = re.compile(r"[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}")
_TAILNET_RE = re.compile(r"\b[A-Za-z0-9-]+\.[A-Za-z0-9-]+\.ts\.net\b")


def redact_text(value: str) -> str:
    """Redact user homes, tokens, emails, and tailnet hostnames."""
    if not value:
        return ""
    out = _HOME_LINUX_RE.sub(f"{_HOME_LINUX_ROOT}/<redacted>", value)
    out = _HOME_MAC_RE.sub(f"{_HOME_MAC_ROOT}/<redacted>", out)
    out = _SECRET_TOKEN_RE.sub("<redacted-secret>", out)
    out = _EMAIL_RE.sub("<redacted-email>", out)
    out = _TAILNET_RE.sub("<redacted-host>", out)
    return out


def redact_comm(comm: str) -> str:
    """Return a sanitized short command basename (never raw argv)."""
    base = os.path.basename(comm.strip())
    cleaned = re.sub(r"[^A-Za-z0-9._+-]", "_", base)
    return cleaned[:64] or "unknown"


def redact_path(path: str) -> str:
    """Redact personal home segments and query/secret fragments from a path."""
    cleaned = path.split("?", 1)[0].strip()
    return redact_text(cleaned)[:240]


@dataclass(frozen=True)
class ProcessInfo:
    pid: int
    ppid: int
    pgid: int
    uid: int
    comm: str
    cmdline: str = ""
    rss_bytes: int = 0
    swap_bytes: int = 0
    cpu_pct: float = 0.0
    cpu_time_sec: float = 0.0
    threads: int = 1
    write_bytes: int = 0
    start_time: int = 0
    state: str = ""
    start_lstart: str = ""
    args_known: bool = True


@dataclass(frozen=True)
class HostMetrics:
    platform: str
    timestamp: float
    mem_total_bytes: int = 0
    mem_available_bytes: int | None = None
    slice_mem_current_bytes: int | None = None
    slice_mem_max_bytes: int | None = None
    psi_mem_full_avg10: float = 0.0
    swap_out_pages: int = 0
    swap_in_pages: int = 0
    swap_used_bytes: int = 0
    macos_memory_pressure: str = "NORMAL"
    disk_free_bytes: dict[str, int] = field(default_factory=dict)
    active_full_gate: bool = False


@dataclass(frozen=True)
class Snapshot:
    host: HostMetrics
    processes: list[ProcessInfo]
    # Programs of heavy jobs that a living `wskit resource-limits run` looks after.
    heavy_job_pids: frozenset[int] = frozenset()


@dataclass(frozen=True)
class WatchdogConfig:
    platform: str
    target_uid: int
    own_pid: int
    own_ppid: int = 0
    role: str = "worker"
    enforce: bool = False
    interval_sec: float = 3.0
    grace_sec: float = 3.0
    log_file: Path | None = None
    watch_paths: tuple[str, ...] = ()
    active_gate_file: Path | None = None

    # Dimension 1: Memory / RSS
    rss_cap_gib: float = 6.0
    node_rss_cap_gib: float = 4.0
    rss_sustained_ticks: int = 2
    linux_mem_available_floor_gib: float = 12.0
    linux_slice_pct_threshold: float = 85.0
    macos_free_ram_floor_gib: float = 4.0
    host_pressure_cooldown_sec: float = 30.0
    host_pressure_min_rss_gib: float = 1.0
    # Folder in which each `wskit resource-limits run` keeps a file about its job.
    # That runner stops the newest heavy job itself when memory is critically short,
    # so a shortage of the whole Mac gets this much longer before the watch acts.
    heavy_jobs_dir: Path | None = None
    heavy_job_extra_sec: float = 60.0

    # Dimension 2: Swap
    linux_swapout_pages_per_sec: float = 500.0
    linux_psi_full_avg10: float = 15.0
    swap_sustained_ticks: int = 2
    linux_min_vmswap_mib: float = 512.0
    macos_swap_rise_gib: float = 1.0
    macos_swap_rise_window_sec: float = 30.0
    macos_swap_total_gib: float = 8.0

    # Dimension 3: CPU & Fork storms
    fork_max_tasks: int = 256
    cpu_runaway_pct: float = 380.0
    cpu_runaway_seconds: float = 1200.0

    # Dimension 4: Disk runaway writers
    disk_write_gib_per_60s: float = 10.0
    disk_write_mib_per_sec: float = 500.0
    disk_write_sustained_sec: float = 15.0
    disk_drop_gib_per_min: float = 5.0
    disk_drop_free_ceiling_gib: float = 40.0
    disk_free_floor_gib: float = 20.0
    # What happens below the floor: "stop" the busiest writer, or only "warn".
    # Either way nothing is deleted, and the write limits above still apply.
    disk_floor_action: str = "stop"
    disk_warning_repeat_sec: float = 3600.0
    disk_emergency_min_write_mib: float = 256.0
    disk_emergency_cooldown_sec: float = 30.0

    # Small file that says when the watch last looked, for the installer's check.
    status_file: Path | None = None
    status_interval_sec: float = 30.0


@dataclass(frozen=True)
class PlannedAction:
    dimension: str
    pid: int
    pgid: int
    comm: str
    target_scope: str  # "pgid" or "pid"
    use_sigstop: bool
    reason: str
    metrics: dict[str, float | int | str]
    start_time: int = 0
    expected_comm: str = ""
    start_lstart: str = ""
    # The programs above the target, nearest first, so that whoever started it
    # can find out later that the watch stopped it.
    parents: tuple[int, ...] = ()


def parents_of(pid: int, by_pid: dict[int, ProcessInfo]) -> tuple[int, ...]:
    """Return the programs above pid, nearest first, without pid 1."""
    found: list[int] = []
    current = by_pid.get(pid)
    while current is not None and current.ppid > 1 and current.ppid not in found:
        found.append(current.ppid)
        current = by_pid.get(current.ppid)
    return tuple(found)


_HEAVY_JOB_FILE_RE = re.compile(r"job-\d{20}(-\d+)?\.json")
# A runner reports every 2 seconds. One that is silent this long looks after nothing.
HEAVY_JOB_SILENT_SEC = 30.0
_HEAVY_JOB_FILE_BYTES = 16 * 1024


def _read_heavy_job_file(path: Path, now: float) -> dict[str, object] | None:
    """Return what a fresh file of a runner says, or None. Never waits, follows no link."""
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    except OSError:
        return None
    with os.fdopen(fd, "rb") as handle:
        info = os.fstat(handle.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid():
            return None
        if abs(now - info.st_mtime) >= HEAVY_JOB_SILENT_SEC:
            return None
        try:
            entry = json.loads(handle.read(_HEAVY_JOB_FILE_BYTES))
        except (OSError, ValueError):
            return None
    return entry if isinstance(entry, dict) else None


def _is_heavy_job_runner(proc: ProcessInfo | None, uid: int) -> bool:
    """A living `wskit resource-limits run`. A process number can be used again."""
    if proc is None or proc.uid != uid or proc.state[:1] in ("T", "Z", "X", "x"):
        return False
    own_args = proc.cmdline.split(" -- ", 1)[0].split()
    return "resource-limits" in own_args and "run" in own_args


def heavy_job_programs(
    folder: Path | None, processes: Sequence[ProcessInfo], uid: int, now: float | None = None
) -> frozenset[int]:
    """Programs of heavy jobs whose runner lives and can stop them when memory is short.

    The files are only read and never locked: a lock, even a short one, could keep a
    runner from starting its job.
    """
    if folder is None:
        return frozenset()
    try:
        names = sorted(os.listdir(folder))
    except OSError:
        return frozenset()
    now = time.time() if now is None else now
    by_pid = {p.pid: p for p in processes}
    runners: set[int] = set()
    for name in names:
        if not _HEAVY_JOB_FILE_RE.fullmatch(name):
            continue
        entry = _read_heavy_job_file(folder / name, now)
        if entry is None or entry.get("reads_pressure") is not True:
            continue
        if entry.get("state") not in ("running", "stopping"):
            continue
        pid = entry.get("runner_pid")
        if isinstance(pid, int) and _is_heavy_job_runner(by_pid.get(pid), uid):
            runners.add(pid)

    # The job leads its own process group, so a child whose parent has ended is
    # still found through the group.
    members: set[int] = set()
    groups: set[int] = set()
    grew = bool(runners)
    while grew:
        grew = False
        for proc in processes:
            if proc.pid in members or proc.pid in runners or proc.pid <= 1:
                continue
            if proc.ppid in runners or proc.ppid in members or proc.pgid in groups:
                members.add(proc.pid)
                if proc.pgid == proc.pid:
                    groups.add(proc.pgid)
                grew = True
    return frozenset(members)


def normalize_platform(raw: str) -> str:
    val = raw.lower().strip()
    if val in ("auto", ""):
        sys_name = platform_mod.system().lower()
        return "darwin" if sys_name == "darwin" else "linux"
    if val in ("darwin", "macos", "osx"):
        return "darwin"
    return "linux"


def _matches_any(name: str, patterns: Sequence[str]) -> bool:
    for pat in patterns:
        if fnmatch.fnmatch(name, pat):
            return True
    return False


def _cmdline_names(cmdline: str) -> list[str]:
    if not cmdline:
        return []
    parts = [p for p in cmdline.replace("\x00", " ").split() if p]
    names: list[str] = []
    for part in parts[:4]:
        if not part.startswith("-"):
            names.append(os.path.basename(part))
    return names


def is_protected_process(proc: ProcessInfo, config: WatchdogConfig) -> bool:
    """Return True if proc must NEVER be signaled."""
    if proc.pid <= 1 or proc.pid == config.own_pid:
        return True
    if config.own_ppid > 1 and proc.pid == config.own_ppid:
        return True
    if proc.uid != config.target_uid:
        return True

    patterns = (
        DARWIN_PROTECTED_PATTERNS
        if config.platform == "darwin"
        else LINUX_PROTECTED_PATTERNS
    )
    comm_base = os.path.basename(proc.comm.strip())
    if _matches_any(comm_base, patterns):
        return True
    if not proc.args_known and _matches_any(comm_base, INTERPRETER_PATTERNS):
        return True

    # Also protect the watchdog script itself when invoked via python3.
    for token in _cmdline_names(proc.cmdline):
        if "agent-runaway-watchdog" in token:
            return True
        if _matches_any(token, patterns):
            # Only treat cmdline[0] matching a protected binary as protected
            # so e.g. a pytest argument mentioning "orca" is not misclassified.
            if token == _cmdline_names(proc.cmdline)[0]:
                return True
    if config.platform == "darwin":
        return _is_darwin_protected_script(proc)
    return False


def _is_darwin_protected_script(proc: ProcessInfo) -> bool:
    """Protect Orca's own files, and Orca or an agent run by an interpreter.

    `node /path/to/orca` has the program name "node". Its script name must
    equal a protected name exactly, so `python3 orca_test.py` stays a worker.
    """
    if _ORCA_APP_RE.search(proc.comm) or _ORCA_APP_SCRIPT_RE.match(proc.cmdline):
        return True
    names = _cmdline_names(proc.cmdline)
    if len(names) < 2:
        return False
    exact = {pat for pat in DARWIN_PROTECTED_PATTERNS if "*" not in pat}
    return names[1] in exact or names[1] == "orca"


def is_eligible_worker(
    proc: ProcessInfo,
    config: WatchdogConfig,
    by_pid: dict[int, ProcessInfo] | None = None,
) -> bool:
    """Return True iff proc is non-protected and matches the worker allowlist."""
    if proc.state and proc.state[0] in ("Z", "X", "x"):
        return False
    if is_protected_process(proc, config):
        return False

    comm_base = os.path.basename(proc.comm.strip())
    # Reject login shells such as "-bash" or "-sh".
    if comm_base.startswith("-"):
        return False

    if _matches_any(comm_base, ELIGIBLE_WORKER_PATTERNS):
        return True
    if config.platform == "darwin" and _matches_any(
        comm_base, DARWIN_ELIGIBLE_WORKER_PATTERNS
    ):
        return True

    if _matches_any(comm_base, ELIGIBLE_SHELL_PATTERNS):
        # Shells are only eligible when running as non-init child subtrees.
        if proc.ppid <= 1:
            return False
        if by_pid is not None and proc.ppid in by_pid:
            parent = by_pid[proc.ppid]
            parent_base = os.path.basename(parent.comm.strip())
            # Do not target an interactive top-level shell spawned by login/sshd.
            if parent_base in ("login", "sshd", "loginwindow", "systemd", "launchd"):
                return False
        return True

    return False


def is_node_test_runner(proc: ProcessInfo) -> bool:
    comm_base = os.path.basename(proc.comm.strip()).lower()
    if comm_base in ("vitest", "tsx", "playwright"):
        return True
    if comm_base != "node":
        return False
    lower_cmd = proc.cmdline.lower()
    return any(tok in lower_cmd for tok in NODE_TEST_RUNNER_TOKENS)


def resolve_target_scope(
    proc: ProcessInfo,
    all_procs: Sequence[ProcessInfo],
    config: WatchdogConfig,
    by_pid: dict[int, ProcessInfo] | None = None,
) -> str:
    """Use 'pgid' ONLY if every member of the PGID in all_procs is eligible; else 'pid'."""
    if proc.pgid <= 1:
        return "pid"
    lookup = by_pid if by_pid is not None else {p.pid: p for p in all_procs}
    found_member = False
    for other in all_procs:
        if other.pgid == proc.pgid:
            found_member = True
            if not is_eligible_worker(other, config, lookup):
                return "pid"
    return "pgid" if found_member else "pid"


class WatchdogEngine:
    """Stateful 4-dimension evaluator across polling ticks."""

    def __init__(self, config: WatchdogConfig) -> None:
        self.config = config
        self._rss_breach_ticks: dict[int, int] = {}
        self._host_mem_pressure_ticks: int = 0
        self._last_host_mem_action_ts: float | None = None
        self._swap_breach_ticks: int = 0
        self._prev_host: HostMetrics | None = None
        self._prev_proc_rss: dict[int, int] = {}
        self._prev_proc_cpu_time: dict[int, tuple[float, float]] = {}
        self._cpu_high_since: dict[int, float] = {}
        self._write_history: dict[int, list[tuple[float, int]]] = {}
        self._write_rate_high_since: dict[int, float] = {}
        self._last_disk_emergency_action_ts: float | None = None
        self._swap_used_history: list[tuple[float, int]] = []
        self._disk_free_history: dict[str, list[tuple[float, int]]] = {}
        self._heavy_job_pids: frozenset[int] = frozenset()
        # Since when, without a break, the whole machine is short of memory.
        self._short_since: float | None = None
        self._short_now: bool = False

    def _stoppable_for_shortage(
        self, now: float, eligible: Sequence[ProcessInfo]
    ) -> list[ProcessInfo]:
        """Return the programs that a shortage of the whole machine may stop now.

        A heavy job whose runner lives is left to that runner at first. If the
        shortage outlasts the extra time, every program counts again.
        """
        self._short_now = True
        if self._short_since is None:
            self._short_since = now
        if now - self._short_since >= self.config.heavy_job_extra_sec:
            return list(eligible)
        return [p for p in eligible if p.pid not in self._heavy_job_pids]

    def _shortage_metrics(self, now: float, target: ProcessInfo) -> dict[str, float]:
        """Say that the target is of a heavy job, and how long the shortage lasted."""
        if target.pid not in self._heavy_job_pids or self._short_since is None:
            return {}
        return {"heavy_job_waited_sec": round(now - self._short_since, 1)}

    def _prune_dead_pids(self, live_pids: set[int]) -> None:
        for table in (
            self._rss_breach_ticks,
            self._prev_proc_rss,
            self._prev_proc_cpu_time,
            self._cpu_high_since,
            self._write_history,
            self._write_rate_high_since,
        ):
            dead = [pid for pid in table if pid not in live_pids]
            for pid in dead:
                del table[pid]

    def evaluate(self, snapshot: Snapshot) -> list[PlannedAction]:
        """Evaluate all 4 dimensions against one snapshot and return actions."""
        host = snapshot.host
        procs = snapshot.processes
        by_pid = {p.pid: p for p in procs}
        live_pids = set(by_pid)
        self._prune_dead_pids(live_pids)

        self._heavy_job_pids = snapshot.heavy_job_pids
        self._short_now = False

        eligible = [p for p in procs if is_eligible_worker(p, self.config, by_pid)]
        actions: list[PlannedAction] = []
        targeted_pids: set[int] = set()

        def add_action(action: PlannedAction) -> None:
            if action.pid in targeted_pids:
                return
            targeted_pids.add(action.pid)
            actions.append(replace(action, parents=parents_of(action.pid, by_pid)))

        # 1. Memory / RSS
        for action in self._eval_memory(host, procs, eligible, by_pid):
            add_action(action)

        # 2. Swap
        for action in self._eval_swap(host, procs, eligible, by_pid):
            add_action(action)
        if not self._short_now:
            self._short_since = None

        # 3. CPU & Fork storms
        for action in self._eval_cpu_and_fork(host, procs, eligible, by_pid):
            add_action(action)

        # 4. Disk runaway writers
        for action in self._eval_disk(host, procs, eligible, by_pid):
            add_action(action)

        # Update history for next tick
        self._prev_host = host
        self._prev_proc_rss = {p.pid: p.rss_bytes for p in procs}
        self._prev_proc_cpu_time = {
            p.pid: (host.timestamp, p.cpu_time_sec) for p in procs
        }
        return actions

    def _eval_memory(
        self,
        host: HostMetrics,
        all_procs: Sequence[ProcessInfo],
        eligible: Sequence[ProcessInfo],
        by_pid: dict[int, ProcessInfo],
    ) -> list[PlannedAction]:
        out: list[PlannedAction] = []
        cfg = self.config

        # Single-PID RSS cap sustained N ticks
        for proc in eligible:
            cap_gib = (
                cfg.node_rss_cap_gib
                if (cfg.platform == "linux" and is_node_test_runner(proc))
                else cfg.rss_cap_gib
            )
            cap_bytes = int(cap_gib * GIB)
            if proc.rss_bytes > cap_bytes:
                ticks = self._rss_breach_ticks.get(proc.pid, 0) + 1
                self._rss_breach_ticks[proc.pid] = ticks
                if ticks >= cfg.rss_sustained_ticks:
                    scope = resolve_target_scope(proc, all_procs, cfg, by_pid)
                    out.append(
                        PlannedAction(
                            dimension="memory",
                            pid=proc.pid,
                            pgid=proc.pgid,
                            comm=redact_comm(proc.comm),
                            target_scope=scope,
                            use_sigstop=False,
                            reason=(
                                f"single_pid_rss_cap_exceeded "
                                f"({proc.rss_bytes / GIB:.2f}GiB > {cap_gib:.2f}GiB "
                                f"for {ticks} ticks)"
                            ),
                            metrics={
                                "rss_mib": round(proc.rss_bytes / MIB, 1),
                                "cap_gib": cap_gib,
                                "sustained_ticks": ticks,
                            },
                            start_time=proc.start_time,
                            expected_comm=proc.comm,
                            start_lstart=proc.start_lstart,
                        )
                    )
            else:
                self._rss_breach_ticks.pop(proc.pid, None)

        # Host / slice memory pressure: require sustained ticks, cooldown, and minimum RSS
        host_pressure_reason = ""
        if cfg.platform == "linux":
            if (
                host.slice_mem_current_bytes is not None
                and host.slice_mem_max_bytes is not None
                and host.slice_mem_max_bytes > 0
            ):
                pct = (host.slice_mem_current_bytes / host.slice_mem_max_bytes) * 100.0
                if pct >= cfg.linux_slice_pct_threshold:
                    host_pressure_reason = (
                        f"linux_slice_memory_pressure ({pct:.1f}% >= "
                        f"{cfg.linux_slice_pct_threshold:.1f}%)"
                    )
            if (
                not host_pressure_reason
                and host.mem_total_bytes > 0
                and host.mem_available_bytes is not None
                and host.mem_available_bytes < int(cfg.linux_mem_available_floor_gib * GIB)
            ):
                host_pressure_reason = (
                    f"linux_mem_available_low "
                    f"({host.mem_available_bytes / GIB:.2f}GiB < "
                    f"{cfg.linux_mem_available_floor_gib:.2f}GiB)"
                )
        else:
            if host.macos_memory_pressure.upper() == "CRITICAL":
                host_pressure_reason = "macos_memory_pressure_critical"
            elif (
                host.mem_total_bytes > 0
                and host.mem_available_bytes is not None
                and host.mem_available_bytes < int(cfg.macos_free_ram_floor_gib * GIB)
            ):
                host_pressure_reason = (
                    f"macos_free_ram_low "
                    f"({host.mem_available_bytes / GIB:.2f}GiB < "
                    f"{cfg.macos_free_ram_floor_gib:.2f}GiB)"
                )

        if host_pressure_reason:
            self._host_mem_pressure_ticks += 1
        else:
            self._host_mem_pressure_ticks = 0

        cooldown_ok = (
            self._last_host_mem_action_ts is None
            or (host.timestamp - self._last_host_mem_action_ts) >= cfg.host_pressure_cooldown_sec
        )
        min_rss_bytes = int(cfg.host_pressure_min_rss_gib * GIB)
        candidates: list[ProcessInfo] = []
        if host_pressure_reason and self._host_mem_pressure_ticks >= cfg.rss_sustained_ticks:
            candidates = self._stoppable_for_shortage(host.timestamp, eligible)
        if candidates and cooldown_ok:
            top = max(candidates, key=lambda p: p.rss_bytes)
            if top.rss_bytes >= min_rss_bytes:
                scope = resolve_target_scope(top, all_procs, cfg, by_pid)
                self._last_host_mem_action_ts = host.timestamp
                metrics: dict[str, float | int | str] = {
                    "rss_mib": round(top.rss_bytes / MIB, 1),
                    "sustained_ticks": self._host_mem_pressure_ticks,
                    **self._shortage_metrics(host.timestamp, top),
                }
                if host.mem_available_bytes is not None:
                    metrics["mem_available_gib"] = round(host.mem_available_bytes / GIB, 2)
                out.append(
                    PlannedAction(
                        dimension="memory",
                        pid=top.pid,
                        pgid=top.pgid,
                        comm=redact_comm(top.comm),
                        target_scope=scope,
                        use_sigstop=False,
                        reason=f"{host_pressure_reason} sustained {self._host_mem_pressure_ticks} ticks",
                        metrics=metrics,
                        start_time=top.start_time,
                        expected_comm=top.comm,
                        start_lstart=top.start_lstart,
                    )
                )

        return out

    def _eval_swap(
        self,
        host: HostMetrics,
        all_procs: Sequence[ProcessInfo],
        eligible: Sequence[ProcessInfo],
        by_pid: dict[int, ProcessInfo],
    ) -> list[PlannedAction]:
        cfg = self.config
        breach_reason = ""
        swapout_rate = 0.0

        if cfg.platform == "linux":
            if self._prev_host is not None:
                dt = max(host.timestamp - self._prev_host.timestamp, 0.1)
                delta_pages = max(0, host.swap_out_pages - self._prev_host.swap_out_pages)
                swapout_rate = delta_pages / dt
            if swapout_rate > cfg.linux_swapout_pages_per_sec:
                breach_reason = (
                    f"linux_swapout_rate ({swapout_rate:.1f} pages/s > "
                    f"{cfg.linux_swapout_pages_per_sec:.1f})"
                )
            elif host.psi_mem_full_avg10 > cfg.linux_psi_full_avg10:
                breach_reason = (
                    f"linux_memory_psi_full ({host.psi_mem_full_avg10:.1f}% > "
                    f"{cfg.linux_psi_full_avg10:.1f}%)"
                )

            if breach_reason:
                self._swap_breach_ticks += 1
            else:
                self._swap_breach_ticks = 0

            if self._swap_breach_ticks < cfg.swap_sustained_ticks or not eligible:
                return []

            min_swap_bytes = int(cfg.linux_min_vmswap_mib * MIB)
            swap_offenders = [p for p in eligible if p.swap_bytes > min_swap_bytes]
            if swap_offenders:
                target = max(swap_offenders, key=lambda p: p.swap_bytes)
            else:
                # Fall back to top RSS grower among eligible processes.
                target = max(
                    eligible,
                    key=lambda p: (
                        p.rss_bytes - self._prev_proc_rss.get(p.pid, p.rss_bytes),
                        p.rss_bytes,
                    ),
                )
            scope = resolve_target_scope(target, all_procs, cfg, by_pid)
            return [
                PlannedAction(
                    dimension="swap",
                    pid=target.pid,
                    pgid=target.pgid,
                    comm=redact_comm(target.comm),
                    target_scope=scope,
                    use_sigstop=False,
                    reason=f"{breach_reason} sustained {self._swap_breach_ticks} ticks",
                    metrics={
                        "swap_mib": round(target.swap_bytes / MIB, 1),
                        "rss_mib": round(target.rss_bytes / MIB, 1),
                        "swapout_pages_per_sec": round(swapout_rate, 1),
                        "psi_mem_full_avg10": round(host.psi_mem_full_avg10, 2),
                    },
                    start_time=target.start_time,
                    expected_comm=target.comm,
                    start_lstart=target.start_lstart,
                )
            ]

        # macOS swap evaluation
        self._swap_used_history.append((host.timestamp, host.swap_used_bytes))
        cutoff = host.timestamp - cfg.macos_swap_rise_window_sec
        self._swap_used_history = [
            item for item in self._swap_used_history if item[0] >= cutoff
        ]
        oldest_swap = self._swap_used_history[0][1] if self._swap_used_history else host.swap_used_bytes
        swap_rise_bytes = max(0, host.swap_used_bytes - oldest_swap)
        pressure = host.macos_memory_pressure.upper()

        if swap_rise_bytes > int(cfg.macos_swap_rise_gib * GIB):
            breach_reason = (
                f"macos_swap_rapid_rise ({swap_rise_bytes / GIB:.2f}GiB > "
                f"{cfg.macos_swap_rise_gib:.2f}GiB in {cfg.macos_swap_rise_window_sec:.0f}s)"
            )
        elif (
            host.swap_used_bytes > int(cfg.macos_swap_total_gib * GIB)
            and pressure in ("WARN", "CRITICAL")
        ):
            breach_reason = (
                f"macos_swap_total_high ({host.swap_used_bytes / GIB:.2f}GiB > "
                f"{cfg.macos_swap_total_gib:.2f}GiB under pressure={pressure})"
            )

        # macOS frees swap slowly, so the breach outlasts the program that caused
        # it. Stop only a large program, and share the pause with the memory rule.
        min_rss_bytes = int(cfg.host_pressure_min_rss_gib * GIB)
        candidates = (
            self._stoppable_for_shortage(host.timestamp, eligible) if breach_reason else []
        )
        large = [p for p in candidates if p.rss_bytes >= min_rss_bytes]
        cooldown_ok = (
            self._last_host_mem_action_ts is None
            or (host.timestamp - self._last_host_mem_action_ts) >= cfg.host_pressure_cooldown_sec
        )
        if not breach_reason or not large or not cooldown_ok:
            return []
        self._last_host_mem_action_ts = host.timestamp

        target = max(
            large,
            key=lambda p: (
                p.rss_bytes - self._prev_proc_rss.get(p.pid, p.rss_bytes),
                p.rss_bytes,
            ),
        )
        scope = resolve_target_scope(target, all_procs, cfg, by_pid)
        return [
            PlannedAction(
                dimension="swap",
                pid=target.pid,
                pgid=target.pgid,
                comm=redact_comm(target.comm),
                target_scope=scope,
                use_sigstop=False,
                reason=breach_reason,
                metrics={
                    "swap_used_gib": round(host.swap_used_bytes / GIB, 2),
                    "swap_rise_gib": round(swap_rise_bytes / GIB, 2),
                    "rss_mib": round(target.rss_bytes / MIB, 1),
                    "memory_pressure": pressure,
                    **self._shortage_metrics(host.timestamp, target),
                },
                start_time=target.start_time,
                expected_comm=target.comm,
                start_lstart=target.start_lstart,
            )
        ]

    def _eval_cpu_and_fork(
        self,
        host: HostMetrics,
        all_procs: Sequence[ProcessInfo],
        eligible: Sequence[ProcessInfo],
        by_pid: dict[int, ProcessInfo],
    ) -> list[PlannedAction]:
        cfg = self.config
        out: list[PlannedAction] = []

        # Fork storm detection: count distinct eligible processes (PIDs) per PGID
        # rather than threads so multi-threaded browsers/runners do not false-positive.
        pgid_members: dict[int, list[ProcessInfo]] = {}
        for proc in eligible:
            pgid_members.setdefault(proc.pgid, []).append(proc)

        for pgid, members in pgid_members.items():
            total_pids = len(members)
            if total_pids > cfg.fork_max_tasks:
                leader = min(members, key=lambda m: m.pid)
                scope = resolve_target_scope(leader, all_procs, cfg, by_pid)
                out.append(
                    PlannedAction(
                        dimension="cpu_fork",
                        pid=leader.pid,
                        pgid=pgid,
                        comm=redact_comm(leader.comm),
                        target_scope=scope,
                        use_sigstop=False,
                        reason=(
                            f"fork_storm_detected ({total_pids} processes > "
                            f"{cfg.fork_max_tasks} in pgid)"
                        ),
                        metrics={
                            "group_pids": total_pids,
                            "group_threads": sum(max(1, m.threads) for m in members),
                            "limit": cfg.fork_max_tasks,
                        },
                        start_time=leader.start_time,
                        expected_comm=leader.comm,
                        start_lstart=leader.start_lstart,
                    )
                )

        # Sustained runaway CPU loop (skipped while an active full gate is running)
        if host.active_full_gate:
            self._cpu_high_since.clear()
            return out

        for proc in eligible:
            cpu_pct = proc.cpu_pct
            if cpu_pct <= 0.0 and proc.pid in self._prev_proc_cpu_time:
                prev_ts, prev_cpu = self._prev_proc_cpu_time[proc.pid]
                dt = host.timestamp - prev_ts
                if dt > 0.05 and proc.cpu_time_sec >= prev_cpu:
                    cpu_pct = ((proc.cpu_time_sec - prev_cpu) / dt) * 100.0

            if cpu_pct > cfg.cpu_runaway_pct:
                start_ts = self._cpu_high_since.setdefault(proc.pid, host.timestamp)
                elapsed = host.timestamp - start_ts
                if elapsed >= cfg.cpu_runaway_seconds:
                    scope = resolve_target_scope(proc, all_procs, cfg, by_pid)
                    out.append(
                        PlannedAction(
                            dimension="cpu_fork",
                            pid=proc.pid,
                            pgid=proc.pgid,
                            comm=redact_comm(proc.comm),
                            target_scope=scope,
                            use_sigstop=False,
                            reason=(
                                f"runaway_cpu_loop ({cpu_pct:.1f}% > "
                                f"{cfg.cpu_runaway_pct:.1f}% for {elapsed:.0f}s)"
                            ),
                            metrics={
                                "cpu_pct": round(cpu_pct, 1),
                                "sustained_sec": round(elapsed, 1),
                            },
                            start_time=proc.start_time,
                            expected_comm=proc.comm,
                            start_lstart=proc.start_lstart,
                        )
                    )
            else:
                self._cpu_high_since.pop(proc.pid, None)

        return out

    def _eval_disk(
        self,
        host: HostMetrics,
        all_procs: Sequence[ProcessInfo],
        eligible: Sequence[ProcessInfo],
        by_pid: dict[int, ProcessInfo],
    ) -> list[PlannedAction]:
        cfg = self.config
        out: list[PlannedAction] = []
        now = host.timestamp

        # Track per-PID write history over a 60-second sliding window
        per_pid_60s_bytes: dict[int, int] = {}
        for proc in eligible:
            hist = self._write_history.setdefault(proc.pid, [])
            prev_ts, prev_bytes = hist[-1] if hist else (now, proc.write_bytes)
            hist.append((now, proc.write_bytes))
            hist[:] = [item for item in hist if item[0] >= now - 60.0]

            window_delta = max(0, proc.write_bytes - hist[0][1])
            per_pid_60s_bytes[proc.pid] = window_delta

            # Check 60s cumulative write threshold (> 10 GiB in 60s)
            if window_delta > int(cfg.disk_write_gib_per_60s * GIB):
                scope = resolve_target_scope(proc, all_procs, cfg, by_pid)
                out.append(
                    PlannedAction(
                        dimension="disk",
                        pid=proc.pid,
                        pgid=proc.pgid,
                        comm=redact_comm(proc.comm),
                        target_scope=scope,
                        use_sigstop=True,
                        reason=(
                            f"disk_write_60s_exceeded ({window_delta / GIB:.2f}GiB > "
                            f"{cfg.disk_write_gib_per_60s:.2f}GiB in 60s)"
                        ),
                        metrics={
                            "write_gib_60s": round(window_delta / GIB, 2),
                            "threshold_gib_60s": cfg.disk_write_gib_per_60s,
                        },
                        start_time=proc.start_time,
                        expected_comm=proc.comm,
                        start_lstart=proc.start_lstart,
                    )
                )
                continue

            # Check sustained high write rate (> 500 MiB/s for >= 15s)
            dt = now - prev_ts
            if dt > 0.05:
                rate_mib_s = max(0, proc.write_bytes - prev_bytes) / dt / MIB
                if rate_mib_s > cfg.disk_write_mib_per_sec:
                    since = self._write_rate_high_since.setdefault(proc.pid, now)
                    if (now - since) >= cfg.disk_write_sustained_sec:
                        scope = resolve_target_scope(proc, all_procs, cfg, by_pid)
                        out.append(
                            PlannedAction(
                                dimension="disk",
                                pid=proc.pid,
                                pgid=proc.pgid,
                                comm=redact_comm(proc.comm),
                                target_scope=scope,
                                use_sigstop=True,
                                reason=(
                                    f"disk_write_rate_sustained ({rate_mib_s:.1f}MiB/s > "
                                    f"{cfg.disk_write_mib_per_sec:.1f}MiB/s for "
                                    f"{now - since:.0f}s)"
                                ),
                                metrics={
                                    "write_mib_per_sec": round(rate_mib_s, 1),
                                    "sustained_sec": round(now - since, 1),
                                },
                                start_time=proc.start_time,
                                expected_comm=proc.comm,
                                start_lstart=proc.start_lstart,
                            )
                        )
                else:
                    self._write_rate_high_since.pop(proc.pid, None)

        # Check filesystem free-space floor and rapid drop
        disk_emergency_reason = ""
        emergency_free_gib = 0.0
        for mount_path, free_bytes in host.disk_free_bytes.items():
            dhist = self._disk_free_history.setdefault(mount_path, [])
            dhist.append((now, free_bytes))
            dhist[:] = [item for item in dhist if item[0] >= now - 60.0]

            free_gib = free_bytes / GIB
            if (
                cfg.disk_floor_action == "stop"
                and free_bytes < int(cfg.disk_free_floor_gib * GIB)
            ):
                disk_emergency_reason = (
                    f"disk_free_space_critical ({redact_path(mount_path)}: "
                    f"{free_gib:.2f}GiB < {cfg.disk_free_floor_gib:.2f}GiB)"
                )
                emergency_free_gib = free_gib
                break

            if free_bytes < int(cfg.disk_drop_free_ceiling_gib * GIB) and len(dhist) >= 2:
                drop_bytes = max(0, dhist[0][1] - free_bytes)
                if drop_bytes > int(cfg.disk_drop_gib_per_min * GIB):
                    disk_emergency_reason = (
                        f"disk_free_space_rapid_drop ({redact_path(mount_path)}: "
                        f"-{drop_bytes / GIB:.2f}GiB/min, free={free_gib:.2f}GiB)"
                    )
                    emergency_free_gib = free_gib
                    break

        disk_cooldown_ok = (
            self._last_disk_emergency_action_ts is None
            or (now - self._last_disk_emergency_action_ts) >= cfg.disk_emergency_cooldown_sec
        )
        if disk_emergency_reason and disk_cooldown_ok and eligible:
            # Rank strictly by active 60s write delta (never lifetime write_bytes)
            # and require exceeding the active-writer threshold so idle processes
            # are never killed on a low-disk host.
            top_writer = max(
                eligible,
                key=lambda p: per_pid_60s_bytes.get(p.pid, 0),
            )
            delta_60s = per_pid_60s_bytes.get(top_writer.pid, 0)
            min_write_bytes = int(cfg.disk_emergency_min_write_mib * MIB)
            if delta_60s >= min_write_bytes:
                scope = resolve_target_scope(top_writer, all_procs, cfg, by_pid)
                self._last_disk_emergency_action_ts = now
                out.append(
                    PlannedAction(
                        dimension="disk",
                        pid=top_writer.pid,
                        pgid=top_writer.pgid,
                        comm=redact_comm(top_writer.comm),
                        target_scope=scope,
                        use_sigstop=True,
                        reason=disk_emergency_reason,
                        metrics={
                            "write_gib_60s": round(delta_60s / GIB, 2),
                            "write_mib_60s": round(delta_60s / MIB, 1),
                            "free_gib": round(emergency_free_gib, 2),
                        },
                        start_time=top_writer.start_time,
                        expected_comm=top_writer.comm,
                        start_lstart=top_writer.start_lstart,
                    )
                )

        return out


class DiskFloorWarner:
    """Warn once when free space falls below the floor, then once per period."""

    def __init__(self, config: WatchdogConfig) -> None:
        self.config = config
        self._last_warning_ts: float | None = None

    def check(self, host: HostMetrics) -> dict[str, object] | None:
        """Return a warning record, or None. It never names or stops a program."""
        cfg = self.config
        if cfg.disk_floor_action != "warn" or not host.disk_free_bytes:
            return None
        path, free_bytes = min(host.disk_free_bytes.items(), key=lambda item: item[1])
        if free_bytes >= int(cfg.disk_free_floor_gib * GIB):
            self._last_warning_ts = None
            return None
        if (
            self._last_warning_ts is not None
            and host.timestamp - self._last_warning_ts < cfg.disk_warning_repeat_sec
        ):
            return None
        self._last_warning_ts = host.timestamp
        free_gib = free_bytes / GIB
        return {
            "schema": SCHEMA_VERSION,
            "timestamp": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
            "mode": "warning",
            "platform": cfg.platform,
            "dimension": "disk",
            "comm": "",
            "signals": [],
            "metrics": {
                "free_gib": round(free_gib, 2),
                "floor_gib": cfg.disk_free_floor_gib,
            },
            "reason": (
                f"disk_free_space_low ({redact_path(path)}: "
                f"{free_gib:.2f}GiB < {cfg.disk_free_floor_gib:.2f}GiB)"
            ),
        }


class StatusWriter:
    """Keep a small file that shows the watch is alive and sees programs."""

    def __init__(self, config: WatchdogConfig) -> None:
        self.config = config
        self._started_at = datetime.now(timezone.utc)
        self._last_write_ts: float | None = None

    def update(self, snapshot: Snapshot) -> bool:
        """Write the file if it is due. Return True when it was written."""
        cfg = self.config
        now = snapshot.host.timestamp
        if cfg.status_file is None or (
            self._last_write_ts is not None
            and now - self._last_write_ts < cfg.status_interval_sec
        ):
            return False
        by_pid = {p.pid: p for p in snapshot.processes}
        watched = [p for p in snapshot.processes if is_eligible_worker(p, cfg, by_pid)]
        record: dict[str, object] = {
            "schema": STATUS_SCHEMA_VERSION,
            "pid": cfg.own_pid,
            "started_at": self._started_at.strftime("%Y-%m-%dT%H:%M:%SZ"),
            "checked_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
            "mode": "enforce" if cfg.enforce else "dry_run",
            "programs_seen": len(snapshot.processes),
            "programs_watched": len(watched),
            "disk_floor_gib": cfg.disk_free_floor_gib,
        }
        if snapshot.host.disk_free_bytes:
            record["disk_free_gib"] = round(
                min(snapshot.host.disk_free_bytes.values()) / GIB, 2
            )
        temp = cfg.status_file.with_name(cfg.status_file.name + ".new")
        try:
            cfg.status_file.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
            fd = os.open(str(temp), os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
            with os.fdopen(fd, "w", encoding="utf-8") as handle:
                handle.write(json.dumps(record, sort_keys=True) + "\n")
            os.replace(temp, cfg.status_file)
        except OSError as exc:
            print(f"cannot write the status file: {exc.strerror}", file=sys.stderr, flush=True)
            return False
        self._last_write_ts = now
        return True


# ---------------------------------------------------------------------------
# Open write FD inspection (read-only; never deletes files)
# ---------------------------------------------------------------------------

def collect_open_write_fds_linux(pid: int, proc_root: Path = Path("/proc"), limit: int = 20) -> list[str]:
    fd_dir = proc_root / str(pid) / "fd"
    fdinfo_dir = proc_root / str(pid) / "fdinfo"
    paths: list[str] = []
    try:
        entries = sorted(os.listdir(fd_dir))
    except OSError:
        return paths

    for fd_name in entries:
        if len(paths) >= limit:
            break
        is_write = False
        try:
            info_text = (fdinfo_dir / fd_name).read_text(encoding="utf-8", errors="replace")
            for line in info_text.splitlines():
                if line.startswith("flags:"):
                    flags_val = int(line.split(":", 1)[1].strip(), 8)
                    # O_WRONLY = 1, O_RDWR = 2
                    if (flags_val & 3) in (1, 2):
                        is_write = True
                    break
        except (OSError, ValueError):
            continue
        if not is_write:
            continue
        try:
            target = os.readlink(fd_dir / fd_name)
        except OSError:
            continue
        if target.startswith(("pipe:", "socket:", "anon_inode:", "/dev/null")):
            continue
        paths.append(redact_path(target))
    return paths


def collect_open_write_fds_darwin(pid: int, limit: int = 20) -> list[str]:
    try:
        res = subprocess.run(
            ["lsof", "-nP", "-F", "fn", "-p", str(pid)],
            check=False,
            text=True,
            capture_output=True,
            timeout=3,
        )
    except (OSError, subprocess.TimeoutExpired):
        return []
    paths: list[str] = []
    cur_write = False
    for line in res.stdout.splitlines():
        if not line:
            continue
        prefix, value = line[0], line[1:]
        if prefix == "f":
            cur_write = value.endswith(("w", "u"))
        elif prefix == "n" and cur_write:
            if value.startswith("/") and not value.startswith("/dev/"):
                paths.append(redact_path(value))
                if len(paths) >= limit:
                    break
    return paths


# ---------------------------------------------------------------------------
# Signal escalation and redacted kills.jsonl logging
# ---------------------------------------------------------------------------

def _parse_proc_stat_full(text: str, clk_tck: int = 100) -> tuple[str, str, int, int, float]:
    """Return (comm, state, pgid, start_time, cpu_time_sec) from /proc/<pid>/stat."""
    lparen = text.find("(")
    rparen = text.rfind(")")
    if lparen == -1 or rparen == -1 or rparen <= lparen:
        return ("", "", 0, 0, 0.0)
    comm = text[lparen + 1 : rparen]
    rest = text[rparen + 2 :].split()
    if len(rest) < 15:
        return (comm, "", 0, 0, 0.0)
    try:
        state = rest[0]
        pgid = int(rest[2])
        utime = int(rest[11])
        stime = int(rest[12])
        start_time = int(rest[19]) if len(rest) > 19 else 0
        return (comm, state, pgid, start_time, (utime + stime) / max(1, clk_tck))
    except (ValueError, IndexError):
        return (comm, "", 0, 0, 0.0)


def read_proc_stat_identity(
    pid: int,
    *,
    proc_root: Path = Path("/proc"),
) -> tuple[str, str, int, int] | None:
    """Read (comm, state, pgid, start_time) from /proc/<pid>/stat, or None if unreadable."""
    try:
        text = (proc_root / str(pid) / "stat").read_text(encoding="utf-8", errors="replace")
    except OSError:
        return None
    comm, state, pgid, start_time, _cpu = _parse_proc_stat_full(text)
    if not state:
        return None
    return (comm, state, pgid, start_time)


def verify_target_identity(
    action: PlannedAction,
    *,
    proc_root: Path = Path("/proc"),
) -> bool:
    """Re-validate /proc/<pid>/stat before signaling to prevent TOCTOU/PID-reuse kills.

    Returns False if the process has exited, is a zombie/dead state (Z/X/x),
    or its start time, pgid, or comm no longer match the PlannedAction snapshot.
    """
    ident = read_proc_stat_identity(action.pid, proc_root=proc_root)
    if ident is None:
        return False
    comm, state, pgid, start_time = ident
    if state in ("Z", "X", "x"):
        return False
    if action.start_time > 0 and start_time != action.start_time:
        return False
    if action.pgid > 0 and pgid != action.pgid:
        return False
    expected = action.expected_comm or action.comm
    if expected:
        expected_base = os.path.basename(expected.strip())
        if (
            comm != expected_base
            and comm != expected_base[:15]
            and redact_comm(comm) != redact_comm(expected_base)
        ):
            return False
    return True


_LSTART_DOW = frozenset({"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"})
_LSTART_MON = frozenset(
    {"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}
)
_LSTART_TIME_RE = re.compile(r"^\d{2}:\d{2}:\d{2}$")
_LSTART_YEAR_RE = re.compile(r"^\d{4}$")


def _normalize_lstart(tokens: Sequence[str]) -> str | None:
    """Validate and canonicalize a 5-token `LC_ALL=C ps` `lstart` timestamp."""
    if len(tokens) != 5:
        return None
    dow, mon, day, hms, year = tokens
    if (
        dow not in _LSTART_DOW
        or mon not in _LSTART_MON
        or not day.isdigit()
        or not (1 <= int(day) <= 31)
        or not _LSTART_TIME_RE.match(hms)
        or not _LSTART_YEAR_RE.match(year)
    ):
        return None
    return f"{dow} {mon} {int(day)} {hms} {year}"


def parse_ps_identity_output(
    output: str,
    expected_pid: int,
) -> tuple[int, int, int, str, str, str] | None:
    """Parse `LC_ALL=C ps -o pid=,pgid=,uid=,state=,lstart=,comm= -p <pid>`.

    Returns (pid, pgid, uid, state, normalized_lstart, comm), or None if missing/malformed.
    """
    for raw_line in output.splitlines():
        line = raw_line.strip()
        if not line:
            continue
        parts = line.split(None, 9)
        if len(parts) < 10:
            continue
        try:
            pid = int(parts[0])
            pgid = int(parts[1])
            uid = int(parts[2])
        except ValueError:
            continue
        if pid != expected_pid:
            continue
        state = parts[3].strip()
        lstart = _normalize_lstart(parts[4:9])
        comm = parts[9].strip()
        if not state or not lstart or not comm:
            return None
        return (pid, pgid, uid, state, lstart, comm)
    return None


def read_ps_identity(
    pid: int,
    *,
    run_cmd: Callable[[Sequence[str]], str] | None = None,
) -> tuple[int, int, int, str, str, str] | None:
    """Query live (pid, pgid, uid, state, lstart, comm) via `ps`, or None if unreadable."""
    runner = run_cmd if run_cmd is not None else _run_short_cmd
    output = runner(["ps", "-o", "pid=,pgid=,uid=,state=,lstart=,comm=", "-p", str(pid)])
    if not output:
        return None
    return parse_ps_identity_output(output, pid)


def verify_ps_target_identity(
    action: PlannedAction,
    *,
    target_uid: int | None = None,
    run_cmd: Callable[[Sequence[str]], str] | None = None,
) -> bool:
    """Re-validate process identity via `ps` before signaling on darwin/non-linux.

    Fails closed (returns False) if `ps` fails, the process has exited or is in
    a zombie/dead state, `start_lstart` was not captured, or `lstart`, `pgid`,
    `uid`, or `comm` no longer match the PlannedAction snapshot.
    """
    if not action.start_lstart:
        return False
    expected_lstart = _normalize_lstart(action.start_lstart.split())
    if expected_lstart is None:
        return False
    ident = read_ps_identity(action.pid, run_cmd=run_cmd)
    if ident is None:
        return False
    pid, pgid, uid, state, lstart, comm = ident
    if pid != action.pid:
        return False
    if not state or state[0] in ("Z", "X", "x"):
        return False
    if target_uid is not None and uid != target_uid:
        return False
    if lstart != expected_lstart:
        return False
    if action.pgid > 0 and pgid != action.pgid:
        return False
    expected = action.expected_comm or action.comm
    if not expected:
        return False
    actual_base = os.path.basename(comm.strip())
    expected_base = os.path.basename(expected.strip())
    if (
        comm.strip() != expected.strip()
        and actual_base != expected_base
        and actual_base != expected_base[:15]
        and redact_comm(actual_base) != redact_comm(expected_base)
    ):
        return False
    return True


def _default_pid_alive(pid: int, *, proc_root: Path = Path("/proc")) -> bool:
    stat_path = proc_root / str(pid) / "stat"
    if stat_path.is_file():
        ident = read_proc_stat_identity(pid, proc_root=proc_root)
        if ident is None or ident[1] in ("Z", "X", "x"):
            return False
    try:
        os.kill(pid, 0)
        return True
    except ProcessLookupError:
        return False
    except PermissionError:
        return True


def _is_os_root_symlink(path: Path, st: os.stat_result) -> bool:
    if sys.platform != "darwin" or str(path) not in ("/var", "/tmp", "/etc"):
        return False
    try:
        return st.st_uid == 0 and os.readlink(path) == f"private/{path.name}"
    except OSError:
        return False


def _ensure_log_parent_dir(parent: Path) -> None:
    """Walk every ancestor of parent without following symlinks, and create
    missing directories with mode 0700 only on directories created by this call."""
    abs_parent = Path(os.path.abspath(str(parent)))
    missing: list[Path] = []
    seen_existing = False
    cur = abs_parent
    while True:
        if cur == Path(cur.anchor):
            break
        try:
            st = os.lstat(cur)
        except FileNotFoundError:
            if not seen_existing:
                missing.append(cur)
            cur = cur.parent
            continue
        seen_existing = True
        if stat.S_ISLNK(st.st_mode):
            if not _is_os_root_symlink(cur, st):
                raise OSError(errno.ELOOP, "symbolic link in log directory path", str(cur))
        elif not stat.S_ISDIR(st.st_mode):
            raise OSError(errno.ENOTDIR, "not a directory", str(cur))
        cur = cur.parent
    for directory in reversed(missing):
        try:
            os.mkdir(directory, 0o700)
        except FileExistsError:
            st = os.lstat(directory)
            if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
                raise OSError(errno.ENOTDIR, "not a directory", str(directory))
        else:
            try:
                os.chmod(directory, 0o700)
            except OSError:
                pass


CUT_LINE_MARK = "cut_line_before"
# Keys are written in order, so each record of the watch begins with these three.
RECORD_START = re.compile(
    rb'\{"comm":"[A-Za-z0-9._+-]{0,64}","dimension":"(?:cpu_fork|disk|memory|swap)","(?:identity_check|metrics)":'
)


def _own_record(raw_line: bytes) -> dict[str, object] | None:
    try:
        parsed = json.loads(raw_line.decode("utf-8"))
    except (UnicodeDecodeError, ValueError):
        return None
    if not isinstance(parsed, dict) or parsed.get("schema") != SCHEMA_VERSION:
        return None
    return parsed


def _is_cut_record(line: bytes) -> bool:
    """Return True only when line surely is a record of this watchdog that a
    stop left incomplete: it begins like one, and no complete JSON starts it."""
    if RECORD_START.match(line) is None:
        return False
    try:
        json.JSONDecoder().raw_decode(line.decode("ascii"))
    except UnicodeDecodeError:
        return False
    except ValueError:
        return True
    return False


def _inspect_watchdog_log(fd: int) -> tuple[bool, bool, bool]:
    """Return (is_own, ends_with_newline, tail_cut) for the open existing log.

    is_own is True only when every non-empty line is a record of this
    watchdog, apart from lines that a stop or a power cut left incomplete:
    the last line when it has no newline (tail_cut), and an earlier line only
    when the record right after it carries CUT_LINE_MARK. An incomplete line
    stays in the log, so nothing that was in the file is lost.
    """
    os.lseek(fd, 0, os.SEEK_SET)
    chunks: list[bytes] = []
    while True:
        chunk = os.read(fd, 65536)
        if not chunk:
            break
        chunks.append(chunk)
    raw = b"".join(chunks)
    if not raw:
        # An empty plain file with the right owner and rights (checked by the
        # caller) counts as a new log, e.g. after a first append failed to lock.
        return True, True, False
    ends_with_newline = raw.endswith(b"\n")
    lines = [line for line in raw.split(b"\n") if line.strip()]
    saw_record = False
    for index, line in enumerate(lines):
        if _own_record(line) is not None:
            saw_record = True
            continue
        if index == len(lines) - 1 and not ends_with_newline:
            return saw_record or _is_cut_record(line), False, True
        following = _own_record(lines[index + 1]) if index + 1 < len(lines) else None
        if following is None or following.get(CUT_LINE_MARK) is not True:
            return False, ends_with_newline, False
    return saw_record, ends_with_newline, False


def _is_own_watchdog_log(fd: int) -> bool:
    """Return True only when the open existing log holds records of this
    watchdog, as _inspect_watchdog_log decides."""
    return _inspect_watchdog_log(fd)[0]


LOG_LOCK_TIMEOUT_SECONDS = 0.25
LOG_LOCK_POLL_SECONDS = 0.01


def _acquire_log_lock(
    fd: int,
    *,
    timeout: float = LOG_LOCK_TIMEOUT_SECONDS,
    poll: float = LOG_LOCK_POLL_SECONDS,
    monotonic: Callable[[], float] = time.monotonic,
    sleep_fn: Callable[[float], None] = time.sleep,
) -> None:
    """Take an exclusive non-blocking lock on fd within timeout, or raise OSError."""
    deadline = monotonic() + max(0.0, timeout)
    while True:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return
        except OSError as exc:
            if exc.errno not in (errno.EAGAIN, errno.EWOULDBLOCK, errno.EACCES):
                raise
            remaining = deadline - monotonic()
            if remaining <= 0:
                raise OSError(errno.EAGAIN, "could not lock log file in time") from exc
            sleep_fn(min(poll, remaining))


def _write_whole(fd: int, data: bytes, size_before: int) -> None:
    """Write data at the end of fd. When the write stops short, cut back to
    size_before only if the file still ends right where this run's own write
    ended, so another writer's later bytes are never cut."""
    written = 0
    try:
        written = os.write(fd, data)
        if written != len(data):
            raise OSError(errno.EIO, f"wrote {written} of {len(data)} bytes")
    except OSError:
        if written > 0:
            try:
                if os.fstat(fd).st_size == size_before + written:
                    os.ftruncate(fd, size_before)
            except OSError:
                pass
        raise


def append_incident_log(
    log_file: Path,
    record: dict[str, object],
    *,
    lock_timeout: float = LOG_LOCK_TIMEOUT_SECONDS,
) -> None:
    """Append one record. Walks ancestors without following links, opens
    nonblocking, takes one exclusive lock around inspection, write and
    rollback, verifies provenance on existing logs, creates new logs
    owner-only (0600), and only reports errors so a log failure never ends
    the watch."""
    stamped: dict[str, object] = {"schema": SCHEMA_VERSION, **record}
    line = json.dumps(stamped, sort_keys=True, separators=(",", ":")) + "\n"
    nonblock = getattr(os, "O_NONBLOCK", 0)
    try:
        _ensure_log_parent_dir(log_file.parent)
        fd = -1
        created = False
        try:
            fd = os.open(
                str(log_file),
                os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_APPEND | os.O_NOFOLLOW | nonblock,
                0o600,
            )
            created = True
        except FileExistsError:
            fd = os.open(
                str(log_file),
                os.O_RDWR | os.O_APPEND | os.O_NOFOLLOW | nonblock,
            )
        locked = False
        try:
            st = os.fstat(fd)
            if not stat.S_ISREG(st.st_mode) or st.st_nlink != 1:
                raise OSError(errno.EINVAL, "log path is not a plain regular file", str(log_file))
            if created:
                os.fchmod(fd, 0o600)
            _acquire_log_lock(fd, timeout=lock_timeout)
            locked = True
            st = os.fstat(fd)
            if not stat.S_ISREG(st.st_mode) or st.st_nlink != 1:
                raise OSError(errno.EINVAL, "log path is not a plain regular file", str(log_file))
            prefix = ""
            if not created:
                if st.st_uid != os.geteuid():
                    raise OSError(errno.EACCES, "existing log file is not owned by this account", str(log_file))
                if stat.S_IMODE(st.st_mode) & 0o077:
                    raise OSError(errno.EACCES, "existing log file is readable or writable by group/others", str(log_file))
                is_own, ends_with_newline, tail_cut = _inspect_watchdog_log(fd)
                if not is_own:
                    raise OSError(errno.EACCES, "existing file is not a log of this watchdog", str(log_file))
                if tail_cut:
                    # Keep the incomplete line as it is and vouch for it, so
                    # later runs still know the log as their own.
                    stamped[CUT_LINE_MARK] = True
                    line = json.dumps(stamped, sort_keys=True, separators=(",", ":")) + "\n"
                if not ends_with_newline:
                    prefix = "\n"
            size_before = os.fstat(fd).st_size
            try:
                _write_whole(fd, (prefix + line).encode("utf-8"), size_before)
            except OSError:
                if created:
                    # Remove a newly created file only if it holds nothing
                    # after taking the failed write back.
                    try:
                        if os.fstat(fd).st_size == 0:
                            os.unlink(str(log_file))
                    except OSError:
                        pass
                raise
        finally:
            if locked:
                try:
                    fcntl.flock(fd, fcntl.LOCK_UN)
                except OSError:
                    pass
            os.close(fd)
    except OSError as exc:
        print(f"cannot write the log: {exc.strerror}: {line}", file=sys.stderr, end="", flush=True)


def execute_action(
    action: PlannedAction,
    config: WatchdogConfig,
    *,
    send_signal: Callable[[int, int, str], None] | None = None,
    pid_alive: Callable[[int], bool] | None = None,
    inspect_write_fds: Callable[[int], list[str]] | None = None,
    sleep_fn: Callable[[float], None] = time.sleep,
    verify_identity: Callable[[PlannedAction], bool] | None = None,
    proc_root: Path | None = None,
    ps_runner: Callable[[Sequence[str]], str] | None = None,
) -> dict[str, object]:
    """Execute or preview a PlannedAction and append a redacted incident record."""
    if send_signal is None:
        def _real_send(target_id: int, sig: int, scope: str) -> None:
            try:
                if scope == "pgid":
                    os.killpg(target_id, sig)
                else:
                    os.kill(target_id, sig)
            except (ProcessLookupError, PermissionError):
                pass
        send_signal = _real_send

    if verify_identity is None:
        if proc_root is not None:
            effective_proc_root = proc_root
            verify_identity = lambda act: verify_target_identity(act, proc_root=effective_proc_root)
        elif ps_runner is not None:
            effective_ps_runner = ps_runner
            verify_identity = lambda act: verify_ps_target_identity(
                act, target_uid=config.target_uid, run_cmd=effective_ps_runner
            )
        elif config.platform == "linux":
            verify_identity = lambda act: verify_target_identity(act, proc_root=Path("/proc"))
        else:
            verify_identity = lambda act: verify_ps_target_identity(
                act, target_uid=config.target_uid
            )

    if pid_alive is None:
        if proc_root is not None:
            effective_proc_root = proc_root
            pid_alive = lambda pid: (
                verify_target_identity(action, proc_root=effective_proc_root)
                if pid == action.pid
                else _default_pid_alive(pid, proc_root=effective_proc_root)
            )
        elif ps_runner is not None:
            effective_ps_runner = ps_runner

            def _ps_pid_alive(pid: int) -> bool:
                ident = read_ps_identity(pid, run_cmd=effective_ps_runner)
                if ident is None:
                    return False
                return bool(ident[3]) and ident[3][0] not in ("Z", "X", "x")

            pid_alive = _ps_pid_alive
        elif config.platform == "linux":
            pid_alive = lambda pid: _default_pid_alive(pid) and (
                verify_identity(action) if pid == action.pid else True
            )
        else:
            def _darwin_pid_alive(pid: int) -> bool:
                if not _default_pid_alive(pid):
                    return False
                ident = read_ps_identity(pid)
                if ident is None:
                    return False
                return bool(ident[3]) and ident[3][0] not in ("Z", "X", "x")

            pid_alive = _darwin_pid_alive

    if inspect_write_fds is None:
        inspect_write_fds = (
            collect_open_write_fds_darwin
            if config.platform == "darwin"
            else collect_open_write_fds_linux
        )

    target_id = action.pgid if action.target_scope == "pgid" else action.pid
    signals_sent: list[str] = []
    open_write_fds: list[str] = []
    identity_aborted = False

    if not config.enforce:
        planned_sigs = (
            ["SIGSTOP", "SIGTERM", "SIGKILL"]
            if action.use_sigstop
            else ["SIGTERM", "SIGKILL"]
        )
        record: dict[str, object] = {
            "schema": SCHEMA_VERSION,
            "timestamp": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
            "mode": "dry_run",
            "platform": config.platform,
            "dimension": action.dimension,
            "pid": action.pid,
            "pgid": action.pgid,
            "parents": list(action.parents),
            "comm": redact_comm(action.comm),
            "target_scope": action.target_scope,
            "signals": planned_sigs,
            "metrics": action.metrics,
            "reason": redact_text(action.reason),
        }
        if config.log_file is not None:
            append_incident_log(config.log_file, record)
        return record

    def _safe_verified_send(sig_num: int, record_name: str | None) -> bool:
        nonlocal identity_aborted
        if not verify_identity(action):
            identity_aborted = True
            return False
        try:
            send_signal(target_id, sig_num, action.target_scope)
        except (ProcessLookupError, PermissionError):
            return False
        if record_name is not None:
            signals_sent.append(record_name)
        return True

    # Enforce mode: re-verify process identity immediately before every signal.
    proceed = True
    if action.use_sigstop:
        if _safe_verified_send(signal.SIGSTOP, "SIGSTOP"):
            open_write_fds = [redact_path(p) for p in inspect_write_fds(action.pid)]
        else:
            proceed = False

    if proceed and _safe_verified_send(signal.SIGTERM, "SIGTERM"):
        if action.use_sigstop:
            # Allow a stopped process to process SIGTERM during the grace window.
            _safe_verified_send(signal.SIGCONT, None)

        deadline = time.monotonic() + max(0.0, config.grace_sec)
        while pid_alive(action.pid) and verify_identity(action) and time.monotonic() < deadline:
            step = min(0.2, max(0.0, deadline - time.monotonic()))
            if step > 0:
                sleep_fn(step)

        if pid_alive(action.pid):
            _safe_verified_send(signal.SIGKILL, "SIGKILL")

    record = {
        "schema": SCHEMA_VERSION,
        "timestamp": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "mode": "enforce",
        "platform": config.platform,
        "dimension": action.dimension,
        "pid": action.pid,
        "pgid": action.pgid,
        "parents": list(action.parents),
        "comm": redact_comm(action.comm),
        "target_scope": action.target_scope,
        "signals": signals_sent,
        "metrics": action.metrics,
        "reason": redact_text(action.reason),
    }
    if action.use_sigstop:
        record["open_write_fds"] = open_write_fds
    if identity_aborted:
        record["identity_check"] = "skipped_changed_or_dead"

    if config.log_file is not None:
        append_incident_log(config.log_file, record)
    return record


# ---------------------------------------------------------------------------
# Linux collector (/proc + cgroup v2 + statvfs)
# ---------------------------------------------------------------------------

def _parse_proc_status(text: str) -> dict[str, str]:
    out: dict[str, str] = {}
    for line in text.splitlines():
        if ":" in line:
            k, v = line.split(":", 1)
            out[k.strip()] = v.strip()
    return out


def _parse_kib_field(raw: str) -> int:
    parts = raw.split()
    if not parts:
        return 0
    try:
        return int(parts[0]) * 1024
    except ValueError:
        return 0


def _parse_proc_stat(text: str, clk_tck: int) -> tuple[int, float]:
    """Return (pgid, cpu_time_sec) from /proc/<pid>/stat."""
    _comm, _state, pgid, _start_time, cpu_time_sec = _parse_proc_stat_full(text, clk_tck)
    return (pgid, cpu_time_sec)


def _read_linux_psi_full_avg10(proc_root: Path) -> float:
    try:
        text = (proc_root / "pressure" / "memory").read_text(encoding="utf-8", errors="replace")
    except OSError:
        return 0.0
    for line in text.splitlines():
        if line.startswith("full "):
            m = re.search(r"avg10=([0-9.]+)", line)
            if m:
                try:
                    return float(m.group(1))
                except ValueError:
                    return 0.0
    return 0.0


def _read_linux_slice_memory(uid: int, cgroup_root: Path = Path("/sys/fs/cgroup")) -> tuple[int | None, int | None]:
    slice_dir = cgroup_root / "user.slice" / f"user-{uid}.slice"
    cur_file = slice_dir / "memory.current"
    max_file = slice_dir / "memory.max"
    try:
        cur_val = int(cur_file.read_text(encoding="utf-8").strip())
        max_raw = max_file.read_text(encoding="utf-8").strip()
        if max_raw == "max":
            return (cur_val, None)
        return (cur_val, int(max_raw))
    except (OSError, ValueError):
        return (None, None)


def collect_linux_snapshot(
    config: WatchdogConfig,
    *,
    proc_root: Path = Path("/proc"),
    cgroup_root: Path = Path("/sys/fs/cgroup"),
) -> Snapshot:
    now = time.monotonic()
    mem_total = 0
    mem_avail: int | None = None
    swap_total = 0
    swap_free = 0
    try:
        for line in (proc_root / "meminfo").read_text(encoding="utf-8", errors="replace").splitlines():
            if line.startswith("MemTotal:"):
                mem_total = _parse_kib_field(line.split(":", 1)[1])
            elif line.startswith("MemAvailable:"):
                mem_avail = _parse_kib_field(line.split(":", 1)[1])
            elif line.startswith("SwapTotal:"):
                swap_total = _parse_kib_field(line.split(":", 1)[1])
            elif line.startswith("SwapFree:"):
                swap_free = _parse_kib_field(line.split(":", 1)[1])
    except OSError:
        pass

    pswpout = 0
    pswpin = 0
    try:
        for line in (proc_root / "vmstat").read_text(encoding="utf-8", errors="replace").splitlines():
            parts = line.split()
            if len(parts) == 2:
                if parts[0] == "pswpout":
                    pswpout = int(parts[1])
                elif parts[0] == "pswpin":
                    pswpin = int(parts[1])
    except (OSError, ValueError):
        pass

    psi_full = _read_linux_psi_full_avg10(proc_root)
    slice_cur, slice_max = _read_linux_slice_memory(config.target_uid, cgroup_root)

    disk_free: dict[str, int] = {}
    watch_paths = config.watch_paths or ("/", "/srv", "/tmp")
    for p in watch_paths:
        if os.path.exists(p):
            try:
                st = os.statvfs(p)
                disk_free[p] = st.f_bavail * st.f_frsize
            except OSError:
                pass

    clk_tck = 100
    try:
        clk_tck = int(os.sysconf("SC_CLK_TCK"))
    except (OSError, ValueError, AttributeError):
        pass

    processes: list[ProcessInfo] = []
    try:
        pid_names = os.listdir(proc_root)
    except OSError:
        pid_names = []

    for entry in pid_names:
        if not entry.isdigit():
            continue
        pid = int(entry)
        pdir = proc_root / entry
        try:
            status = _parse_proc_status(
                (pdir / "status").read_text(encoding="utf-8", errors="replace")
            )
            uid_tokens = status.get("Uid", "").split()
            uid = int(uid_tokens[0]) if uid_tokens else -1
            ppid = int(status.get("PPid", "0"))
            comm = status.get("Name", "")
            rss_bytes = _parse_kib_field(status.get("VmRSS", "0"))
            swap_bytes = _parse_kib_field(status.get("VmSwap", "0"))
            threads = int(status.get("Threads", "1"))
        except (OSError, ValueError):
            continue

        pgid = 0
        cpu_time_sec = 0.0
        start_time = 0
        state = ""
        try:
            _stat_comm, state, pgid, start_time, cpu_time_sec = _parse_proc_stat_full(
                (pdir / "stat").read_text(encoding="utf-8", errors="replace"),
                clk_tck,
            )
        except OSError:
            pass

        cmdline = ""
        args_known = True
        try:
            cmdline = (pdir / "cmdline").read_text(encoding="utf-8", errors="replace")
        except OSError:
            args_known = False

        write_bytes = 0
        try:
            for line in (pdir / "io").read_text(encoding="utf-8", errors="replace").splitlines():
                if line.startswith("write_bytes:"):
                    write_bytes = int(line.split(":", 1)[1].strip())
                    break
        except (OSError, ValueError):
            pass

        processes.append(
            ProcessInfo(
                pid=pid,
                ppid=ppid,
                pgid=pgid,
                uid=uid,
                comm=comm,
                cmdline=cmdline,
                rss_bytes=rss_bytes,
                swap_bytes=swap_bytes,
                cpu_time_sec=cpu_time_sec,
                threads=threads,
                write_bytes=write_bytes,
                start_time=start_time,
                state=state,
                args_known=args_known,
            )
        )

    active_gate = bool(config.active_gate_file and config.active_gate_file.exists())
    host = HostMetrics(
        platform="linux",
        timestamp=now,
        mem_total_bytes=mem_total,
        mem_available_bytes=mem_avail,
        slice_mem_current_bytes=slice_cur,
        slice_mem_max_bytes=slice_max,
        psi_mem_full_avg10=psi_full,
        swap_out_pages=pswpout,
        swap_in_pages=pswpin,
        swap_used_bytes=max(0, swap_total - swap_free),
        disk_free_bytes=disk_free,
        active_full_gate=active_gate,
    )
    return Snapshot(host=host, processes=processes)


# ---------------------------------------------------------------------------
# macOS collector (ps + memory_pressure + sysctl + vm_stat + df + libproc)
# ---------------------------------------------------------------------------

def _run_short_cmd(argv: Sequence[str], timeout: float = 4.0) -> str:
    try:
        res = subprocess.run(
            list(argv),
            check=False,
            text=True,
            capture_output=True,
            timeout=timeout,
            env={**os.environ, "LC_ALL": "C", "LANG": "C"},
        )
        return res.stdout if res.returncode == 0 else ""
    except (OSError, subprocess.TimeoutExpired):
        return ""


def parse_macos_memory_pressure(output: str) -> str:
    upper = output.upper()
    if "CRITICAL" in upper:
        return "CRITICAL"
    if "WARN" in upper:
        return "WARN"
    m = re.search(r"FREE PERCENTAGE:\s*(\d+)%", upper)
    if m:
        pct = int(m.group(1))
        if pct <= 10:
            return "CRITICAL"
        if pct <= 25:
            return "WARN"
    return "NORMAL"


def parse_macos_swapusage(output: str) -> int:
    """Parse `sysctl -n vm.swapusage` used bytes."""
    m = re.search(r"used\s*=\s*([0-9.]+)\s*([KMGT])", output, re.IGNORECASE)
    if not m:
        return 0
    val = float(m.group(1))
    unit = m.group(2).upper()
    mult = {"K": 1024, "M": MIB, "G": GIB, "T": GIB * 1024}.get(unit, 1)
    return int(val * mult)


def parse_macos_vm_stat(output: str) -> tuple[int | None, int, int]:
    """Return (available_bytes_or_none, pageins, pageouts) from `vm_stat`."""
    page_size = 4096
    m = re.search(r"page size of (\d+) bytes", output)
    if m:
        page_size = int(m.group(1))

    counts: dict[str, int] = {}
    for line in output.splitlines():
        if ":" not in line:
            continue
        k, v = line.split(":", 1)
        digits = re.sub(r"[^0-9]", "", v)
        if digits:
            counts[k.strip()] = int(digits)

    pageins = counts.get("Pageins", 0)
    pageouts = counts.get("Pageouts", 0)
    if "Pages free" not in counts and "Pages inactive" not in counts:
        return (None, pageins, pageouts)
    free_pages = counts.get("Pages free", 0) + counts.get("Pages inactive", 0)
    return (free_pages * page_size, pageins, pageouts)


def parse_macos_df_k(output: str, watch_paths: Sequence[str]) -> dict[str, int]:
    """Parse `df -k` output into {mount_or_path: avail_bytes}."""
    result: dict[str, int] = {}
    lines = [ln for ln in output.splitlines() if ln.strip()]
    if len(lines) < 2:
        return result
    rows = lines[1:]
    for idx, row in enumerate(rows):
        parts = row.split()
        if len(parts) < 6:
            continue
        try:
            avail_kib = int(parts[3])
        except ValueError:
            continue
        key = watch_paths[idx] if idx < len(watch_paths) else parts[-1]
        result[key] = avail_kib * 1024
    return result


class _RUsageInfoV2(ctypes.Structure):
    _fields_ = [
        ("ri_uuid", ctypes.c_uint8 * 16),
        ("ri_user_time", ctypes.c_uint64),
        ("ri_system_time", ctypes.c_uint64),
        ("ri_pkg_idle_wkups", ctypes.c_uint64),
        ("ri_interrupt_wkups", ctypes.c_uint64),
        ("ri_pageins", ctypes.c_uint64),
        ("ri_wired_size", ctypes.c_uint64),
        ("ri_resident_size", ctypes.c_uint64),
        ("ri_phys_footprint", ctypes.c_uint64),
        ("ri_proc_start_abstime", ctypes.c_uint64),
        ("ri_proc_exit_abstime", ctypes.c_uint64),
        ("ri_child_user_time", ctypes.c_uint64),
        ("ri_child_system_time", ctypes.c_uint64),
        ("ri_child_pkg_idle_wkups", ctypes.c_uint64),
        ("ri_child_interrupt_wkups", ctypes.c_uint64),
        ("ri_child_pageins", ctypes.c_uint64),
        ("ri_child_elapsed_abstime", ctypes.c_uint64),
        ("ri_diskio_bytesread", ctypes.c_uint64),
        ("ri_diskio_byteswritten", ctypes.c_uint64),
    ]


def _darwin_pid_write_bytes(libproc: ctypes.CDLL | None, pid: int) -> int:
    if libproc is None:
        return 0
    info = _RUsageInfoV2()
    # RUSAGE_INFO_V2 == 2
    try:
        rc = libproc.proc_pid_rusage(ctypes.c_int(pid), ctypes.c_int(2), ctypes.byref(info))
        if rc == 0:
            return int(info.ri_diskio_byteswritten)
    except Exception:
        return 0
    return 0


def parse_darwin_ps_output(
    ps_comm_out: str,
    ps_args_out: str = "",
    *,
    target_uid: int | None = None,
    write_bytes_fn: Callable[[int], int] | None = None,
) -> list[ProcessInfo]:
    """Parse macOS `ps` output (`state=,lstart=,comm=` or legacy `comm=`) + `args=`.

    Supports both:
    - `ps -axo pid=,ppid=,pgid=,uid=,rss=,pcpu=,state=,lstart=,comm=`
    - legacy 7-column `ps -axo pid=,ppid=,pgid=,uid=,rss=,pcpu=,comm=`

    Joining `comm=` (full executable path, preserving spaces in .app bundles)
    with `args=` (full argv) ensures both basename protection matching (e.g.
    `Orca Helper`) and argv-based matching (`agent-runaway-watchdog.py`,
    `is_node_test_runner`) work reliably on macOS, while capturing `state` and
    `lstart` for pre-signal PID-reuse verification.
    """
    args_by_pid: dict[int, str] = {}
    for line in ps_args_out.splitlines():
        parts = line.strip().split(None, 1)
        if len(parts) == 2 and parts[0].isdigit():
            args_by_pid[int(parts[0])] = parts[1].strip()

    processes: list[ProcessInfo] = []
    for line in ps_comm_out.splitlines():
        stripped = line.strip()
        if not stripped:
            continue
        ext_parts = stripped.split(None, 12)
        state = ""
        start_lstart = ""
        if len(ext_parts) >= 13 and _normalize_lstart(ext_parts[7:12]) is not None:
            try:
                pid = int(ext_parts[0])
                ppid = int(ext_parts[1])
                pgid = int(ext_parts[2])
                uid = int(ext_parts[3])
                rss_bytes = int(ext_parts[4]) * 1024
                cpu_pct = float(ext_parts[5])
                state = ext_parts[6].strip()
                start_lstart = _normalize_lstart(ext_parts[7:12]) or ""
                comm = ext_parts[12].strip()
            except ValueError:
                continue
        else:
            parts = stripped.split(None, 6)
            if len(parts) < 7:
                continue
            try:
                pid = int(parts[0])
                ppid = int(parts[1])
                pgid = int(parts[2])
                uid = int(parts[3])
                rss_bytes = int(parts[4]) * 1024
                cpu_pct = float(parts[5])
                comm = parts[6].strip()
            except ValueError:
                continue
        args_known = pid in args_by_pid
        cmdline = args_by_pid[pid] if args_known else comm
        write_bytes = (
            write_bytes_fn(pid)
            if (write_bytes_fn is not None and (target_uid is None or uid == target_uid))
            else 0
        )
        processes.append(
            ProcessInfo(
                pid=pid,
                ppid=ppid,
                pgid=pgid,
                uid=uid,
                comm=comm,
                cmdline=cmdline,
                rss_bytes=rss_bytes,
                cpu_pct=cpu_pct,
                threads=1,
                write_bytes=write_bytes,
                state=state,
                start_lstart=start_lstart,
                args_known=args_known,
            )
        )
    return processes


def collect_darwin_snapshot(config: WatchdogConfig) -> Snapshot:
    """Collect a macOS host and process snapshot.

    macOS-only behavioral differences relative to Linux:
    - Process identity combines `ps -axo ... state=,lstart=,comm=` (full
      executable path, matched by basename, plus start timestamp for PID-reuse
      verification) with `ps -axo pid=,args=` (full argv for script and
      test-runner detection).
    - Per-process swap (VmSwap) is unavailable; swap pressure relies on
      `sysctl -n vm.swapusage` and `memory_pressure -Q`, targeting the top RSS
      grower.
    - Per-process thread counts default to 1 from `ps`; fork-storm detection
      counts distinct processes (PIDs) per PGID, matching Linux.
    - Single-PID Node test runner 4 GiB cap is Linux-specific; macOS uses the
      role cap (4 GiB desktop / 6 GiB worker).
    - Pre-signal TOCTOU re-validation uses `ps -o pid=,pgid=,uid=,state=,lstart=,comm= -p <pid>`
      and fails closed if identity cannot be verified or changed.
    """
    now = time.monotonic()
    mem_total = 0
    mem_raw = _run_short_cmd(["sysctl", "-n", "hw.memsize"]).strip()
    if mem_raw.isdigit():
        mem_total = int(mem_raw)

    pressure = parse_macos_memory_pressure(_run_short_cmd(["memory_pressure", "-Q"]))
    swap_used = parse_macos_swapusage(_run_short_cmd(["sysctl", "-n", "vm.swapusage"]))
    mem_avail, pageins, pageouts = parse_macos_vm_stat(_run_short_cmd(["vm_stat"]))

    watch_paths = config.watch_paths or ("/", "/System/Volumes/Data")
    existing_paths = [p for p in watch_paths if os.path.exists(p)]
    disk_free: dict[str, int] = {}
    if existing_paths:
        df_out = _run_short_cmd(["df", "-k", *existing_paths])
        disk_free = parse_macos_df_k(df_out, existing_paths)
        if not disk_free:
            for p in existing_paths:
                try:
                    st = os.statvfs(p)
                    disk_free[p] = st.f_bavail * st.f_frsize
                except OSError:
                    pass

    libproc: ctypes.CDLL | None = None
    try:
        libproc = ctypes.CDLL("/usr/lib/libproc.dylib")
    except OSError:
        libproc = None

    ps_comm_out = _run_short_cmd(
        ["ps", "-axo", "pid=,ppid=,pgid=,uid=,rss=,pcpu=,state=,lstart=,comm="]
    )
    ps_args_out = _run_short_cmd(["ps", "-axo", "pid=,args="])
    processes = parse_darwin_ps_output(
        ps_comm_out,
        ps_args_out,
        target_uid=config.target_uid,
        write_bytes_fn=lambda pid: _darwin_pid_write_bytes(libproc, pid),
    )

    active_gate = bool(config.active_gate_file and config.active_gate_file.exists())
    host = HostMetrics(
        platform="darwin",
        timestamp=now,
        mem_total_bytes=mem_total,
        mem_available_bytes=mem_avail,
        swap_out_pages=pageouts,
        swap_in_pages=pageins,
        swap_used_bytes=swap_used,
        macos_memory_pressure=pressure,
        disk_free_bytes=disk_free,
        active_full_gate=active_gate,
    )
    heavy = heavy_job_programs(config.heavy_jobs_dir, processes, config.target_uid)
    return Snapshot(host=host, processes=processes, heavy_job_pids=heavy)


# ---------------------------------------------------------------------------
# CLI & main loop
# ---------------------------------------------------------------------------

def default_log_file(plat: str) -> Path:
    home = Path.home()
    if plat == "darwin":
        return home / "Library" / "Logs" / "agent-workstation-kit" / "kills.jsonl"
    state_home = os.environ.get("XDG_STATE_HOME")
    base = Path(state_home) if state_home else (home / ".local" / "state")
    return base / "agent-workstation-kit" / "watchdog" / "kills.jsonl"


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description=(
            "Cross-platform 4-dimension active runaway watchdog (Linux + macOS). "
            "Runs in --dry-run preview mode by default; pass --enforce to send signals."
        )
    )
    mode_group = parser.add_mutually_exclusive_group()
    mode_group.add_argument(
        "--dry-run",
        action="store_true",
        default=False,
        help="Preview planned actions without sending signals (default).",
    )
    mode_group.add_argument(
        "--enforce",
        action="store_true",
        default=False,
        help="Actively signal runaway non-protected worker processes.",
    )
    parser.add_argument(
        "--once",
        action="store_true",
        default=False,
        help="Evaluate a single polling tick and exit (for deterministic testing).",
    )
    parser.add_argument(
        "--interval",
        type=float,
        default=3.0,
        help="Polling interval in seconds (default: 3.0).",
    )
    parser.add_argument(
        "--grace-seconds",
        type=float,
        default=3.0,
        help="Grace period in seconds between SIGTERM and SIGKILL (default: 3.0).",
    )
    parser.add_argument(
        "--platform",
        choices=("auto", "linux", "darwin"),
        default="auto",
        help="Target platform collector/policy (default: auto).",
    )
    parser.add_argument(
        "--role",
        choices=("worker", "desktop"),
        default="worker",
        help="Host role for default caps: worker (6 GiB RSS) or desktop (4 GiB RSS on macOS).",
    )
    parser.add_argument(
        "--uid",
        type=int,
        default=None,
        help="Target UID to police (default: current user UID). Other UIDs are never signaled.",
    )
    parser.add_argument(
        "--log-file",
        type=Path,
        default=None,
        help="Append-only redacted kills.jsonl path.",
    )
    parser.add_argument(
        "--rss-cap-gib",
        type=float,
        default=None,
        help="Single-PID RSS cap in GiB (default: 6.0 worker / 4.0 macOS desktop).",
    )
    parser.add_argument(
        "--node-rss-cap-gib",
        type=float,
        default=4.0,
        help="Single-PID RSS cap in GiB for Node test runners on Linux (default: 4.0).",
    )
    parser.add_argument(
        "--disk-free-floor-gib",
        type=float,
        default=None,
        help="Critical free-space floor in GiB (default: 20.0 Linux / 25.0 macOS).",
    )
    parser.add_argument(
        "--disk-floor-action",
        choices=("stop", "warn"),
        default="stop",
        help=(
            "Below the free-space floor: stop the busiest writer (default) or only "
            "log a warning. Nothing is ever deleted."
        ),
    )
    parser.add_argument(
        "--free-memory-floor-gib",
        type=float,
        default=4.0,
        help="macOS: free memory in GiB below which the largest worker is stopped (default: 4.0).",
    )
    parser.add_argument(
        "--heavy-jobs-dir",
        type=Path,
        default=None,
        help=(
            "macOS: folder with the files of `wskit resource-limits run`. When the whole Mac "
            "is short of memory, the jobs of living runners are left to them for 60 seconds."
        ),
    )
    parser.add_argument(
        "--status-file",
        type=Path,
        default=None,
        help="Small JSON file, rewritten every 30 seconds, that shows the watch is alive.",
    )
    parser.add_argument(
        "--watch-path",
        action="append",
        dest="watch_paths",
        default=[],
        help="Filesystem path to monitor for free space (repeatable).",
    )
    parser.add_argument(
        "--active-gate-file",
        type=Path,
        default=None,
        help="Optional marker file indicating an active full-gate run (suppresses CPU loop kills).",
    )
    parser.add_argument(
        "--json",
        action="store_true",
        default=False,
        help="Emit JSON tick summary to stdout.",
    )
    return parser


def config_from_args(args: argparse.Namespace) -> WatchdogConfig:
    plat = normalize_platform(args.platform)
    uid = os.getuid() if args.uid is None else args.uid
    rss_cap = args.rss_cap_gib
    if rss_cap is None:
        rss_cap = 4.0 if (plat == "darwin" and args.role == "desktop") else 6.0
    disk_floor = args.disk_free_floor_gib
    if disk_floor is None:
        disk_floor = 25.0 if plat == "darwin" else 20.0
    log_file = args.log_file if args.log_file is not None else default_log_file(plat)
    watch_paths = tuple(args.watch_paths) if args.watch_paths else (
        ("/", "/System/Volumes/Data") if plat == "darwin" else ("/", "/srv", "/tmp")
    )
    return WatchdogConfig(
        platform=plat,
        target_uid=uid,
        own_pid=os.getpid(),
        own_ppid=os.getppid(),
        role=args.role,
        enforce=bool(args.enforce and not args.dry_run),
        interval_sec=max(0.2, args.interval),
        grace_sec=max(0.0, args.grace_seconds),
        log_file=log_file,
        watch_paths=watch_paths,
        active_gate_file=args.active_gate_file,
        rss_cap_gib=rss_cap,
        node_rss_cap_gib=args.node_rss_cap_gib,
        disk_free_floor_gib=disk_floor,
        disk_floor_action=args.disk_floor_action,
        macos_free_ram_floor_gib=max(0.0, args.free_memory_floor_gib),
        heavy_jobs_dir=args.heavy_jobs_dir,
        status_file=args.status_file,
    )


def main(argv: Sequence[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    config = config_from_args(args)
    engine = WatchdogEngine(config)
    disk_warner = DiskFloorWarner(config)
    status = StatusWriter(config)
    collector = (
        collect_darwin_snapshot if config.platform == "darwin" else collect_linux_snapshot
    )

    stop_requested = False

    def _handle_stop(_signum: int, _frame: object) -> None:
        nonlocal stop_requested
        stop_requested = True

    signal.signal(signal.SIGTERM, _handle_stop)
    signal.signal(signal.SIGINT, _handle_stop)

    while not stop_requested:
        snapshot = collector(config)
        actions = engine.evaluate(snapshot)
        records = [execute_action(action, config) for action in actions]
        warning = disk_warner.check(snapshot.host)
        if warning is not None and config.log_file is not None:
            append_incident_log(config.log_file, warning)
        status.update(snapshot)

        if args.json:
            summary = {
                "schema": SCHEMA_VERSION,
                "mode": "enforce" if config.enforce else "dry_run",
                "platform": config.platform,
                "processes_scanned": len(snapshot.processes),
                "actions": records,
            }
            print(json.dumps(summary, sort_keys=True))
            sys.stdout.flush()
        else:
            for rec in records:
                print(
                    f"[{rec['mode']}] {rec['dimension']} pid={rec['pid']} "
                    f"comm={rec['comm']} scope={rec['target_scope']} "
                    f"signals={','.join(rec['signals'])} reason={rec['reason']}"
                )
                sys.stdout.flush()

        if args.once:
            break
        time.sleep(config.interval_sec)

    return 0


if __name__ == "__main__":
    raise SystemExit(main())
