#!/usr/bin/env python3
"""Unit tests for scripts/agent-runaway-watchdog.py and its user service templates."""
from __future__ import annotations

import contextlib
import errno
import fcntl
import importlib.util
import io
import json
import os
from pathlib import Path
import plistlib
import signal
import subprocess
import sys
import tempfile
import unittest
from unittest import mock


REPO_ROOT = Path(__file__).resolve().parent.parent
SCRIPT_PATH = REPO_ROOT / "scripts" / "agent-runaway-watchdog.py"
SYSTEMD_UNIT_PATH = REPO_ROOT / "config" / "systemd" / "user" / "agent-runaway-watchdog.service"
LAUNCHD_TMPL_PATH = REPO_ROOT / "config" / "launchd" / "agent-runaway-watchdog.plist.tmpl"


def _load_watchdog_module():
    spec = importlib.util.spec_from_file_location("agent_runaway_watchdog", SCRIPT_PATH)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = mod
    spec.loader.exec_module(mod)
    return mod


wd = _load_watchdog_module()
GIB = wd.GIB
MIB = wd.MIB


def _linux_config(**overrides) -> wd.WatchdogConfig:
    defaults = dict(
        platform="linux",
        target_uid=1004,
        own_pid=99999,
        own_ppid=99998,
        role="worker",
        enforce=False,
        interval_sec=3.0,
        grace_sec=0.05,
        disk_free_floor_gib=20.0,
    )
    defaults.update(overrides)
    return wd.WatchdogConfig(**defaults)


def _darwin_config(**overrides) -> wd.WatchdogConfig:
    defaults = dict(
        platform="darwin",
        target_uid=501,
        own_pid=99999,
        own_ppid=99998,
        role="worker",
        enforce=False,
        interval_sec=3.0,
        grace_sec=0.05,
        rss_cap_gib=6.0,
        disk_free_floor_gib=25.0,
    )
    defaults.update(overrides)
    return wd.WatchdogConfig(**defaults)


class TestProtectedAllowlistAndUidBoundary(unittest.TestCase):
    def test_linux_protected_processes_never_signaled_under_extreme_breach(self) -> None:
        cfg = _linux_config()
        engine = wd.WatchdogEngine(cfg)
        protected_comms = [
            "systemd",
            "systemd-journald",
            "orca-ide",
            "orca-agent",
            "orca-daemon",
            "claude",
            "codex",
            "grok",
            "agy",
            "tmux",
            "tmux: server",
            "sshd",
            "Xorg",
            "gnome-shell",
            "mutter",
            "gnome-session-binary",
            "dbus-daemon",
            "pipewire",
            "pipewire-pulse",
            "wireplumber",
            "dockerd",
            "containerd",
            "bitwarden-desktop",
            "ssh-agent",
            "gpg-agent",
            "agent-runaway-watchdog",
        ]
        procs = [
            wd.ProcessInfo(
                pid=100 + idx,
                ppid=1,
                pgid=100 + idx,
                uid=1004,
                comm=name,
                cmdline=name,
                rss_bytes=48 * GIB,
                swap_bytes=8 * GIB,
                cpu_pct=800.0,
                threads=400,
                write_bytes=0,
            )
            for idx, name in enumerate(protected_comms)
        ]
        # Also include python3 running agent-runaway-watchdog.py
        procs.append(
            wd.ProcessInfo(
                pid=900,
                ppid=1,
                pgid=900,
                uid=1004,
                comm="python3",
                cmdline="/usr/bin/python3 -I /usr/local/lib/agent-workstation-kit/agent-runaway-watchdog.py",
                rss_bytes=48 * GIB,
                swap_bytes=8 * GIB,
                cpu_pct=800.0,
                threads=400,
                write_bytes=0,
            )
        )
        # Non-matching UID running an eligible worker name must also NEVER be signaled
        procs.append(
            wd.ProcessInfo(
                pid=901,
                ppid=10,
                pgid=901,
                uid=1002,
                comm="node",
                cmdline="node --test runaway.test.mjs",
                rss_bytes=48 * GIB,
                swap_bytes=8 * GIB,
                cpu_pct=800.0,
                threads=400,
                write_bytes=0,
            )
        )
        # Non-eligible user app must also NEVER be signaled
        procs.append(
            wd.ProcessInfo(
                pid=902,
                ppid=10,
                pgid=902,
                uid=1004,
                comm="firefox",
                cmdline="firefox",
                rss_bytes=48 * GIB,
                swap_bytes=8 * GIB,
                cpu_pct=800.0,
                threads=400,
                write_bytes=0,
            )
        )

        # Simulate 3 ticks of extreme pressure across all 4 dimensions
        for tick in range(3):
            ts = 1000.0 + tick * 20.0
            tick_procs = [
                wd.ProcessInfo(
                    pid=p.pid,
                    ppid=p.ppid,
                    pgid=p.pgid,
                    uid=p.uid,
                    comm=p.comm,
                    cmdline=p.cmdline,
                    rss_bytes=p.rss_bytes,
                    swap_bytes=p.swap_bytes,
                    cpu_pct=p.cpu_pct,
                    threads=p.threads,
                    write_bytes=tick * 20 * GIB,
                )
                for p in procs
            ]
            host = wd.HostMetrics(
                platform="linux",
                timestamp=ts,
                mem_total_bytes=60 * GIB,
                mem_available_bytes=2 * GIB,
                slice_mem_current_bytes=40 * GIB,
                slice_mem_max_bytes=42 * GIB,
                psi_mem_full_avg10=45.0,
                swap_out_pages=tick * 50000,
                disk_free_bytes={"/": 5 * GIB},
            )
            actions = engine.evaluate(wd.Snapshot(host=host, processes=tick_procs))
            self.assertEqual(actions, [], f"Protected/other-UID process signaled on tick {tick}: {actions}")

    def test_darwin_protected_processes_never_signaled_under_extreme_breach(self) -> None:
        cfg = _darwin_config()
        engine = wd.WatchdogEngine(cfg)
        protected_comms = [
            "launchd",
            "WindowServer",
            "kernel_task",
            "Finder",
            "Dock",
            "loginwindow",
            "mds_stores",
            "cfprefsd",
            "Orca Helper",
            "orca-daemon",
            "ssh-agent",
            "agent-runaway-watchdog",
        ]
        for tick in range(3):
            ts = 2000.0 + tick * 10.0
            procs = [
                wd.ProcessInfo(
                    pid=200 + idx,
                    ppid=1,
                    pgid=200 + idx,
                    uid=501,
                    comm=name,
                    cmdline=name,
                    rss_bytes=32 * GIB,
                    cpu_pct=900.0,
                    threads=400,
                    write_bytes=tick * 15 * GIB,
                )
                for idx, name in enumerate(protected_comms)
            ]
            # Other UID worker
            procs.append(
                wd.ProcessInfo(
                    pid=888,
                    ppid=1,
                    pgid=888,
                    uid=0,
                    comm="node",
                    cmdline="node --test foo.test.js",
                    rss_bytes=32 * GIB,
                    cpu_pct=900.0,
                    threads=400,
                    write_bytes=tick * 15 * GIB,
                )
            )
            host = wd.HostMetrics(
                platform="darwin",
                timestamp=ts,
                mem_total_bytes=32 * GIB,
                mem_available_bytes=1 * GIB,
                swap_used_bytes=(2 + tick * 4) * GIB,
                macos_memory_pressure="CRITICAL",
                disk_free_bytes={"/": 5 * GIB},
            )
            actions = engine.evaluate(wd.Snapshot(host=host, processes=procs))
            self.assertEqual(actions, [], f"macOS protected process signaled: {actions}")

    def test_shared_pgid_with_protected_or_non_eligible_falls_back_to_pid_scope(self) -> None:
        cfg = _linux_config()
        orca = wd.ProcessInfo(pid=500, ppid=1, pgid=500, uid=1004, comm="orca-agent")
        worker = wd.ProcessInfo(
            pid=501,
            ppid=500,
            pgid=500,
            uid=1004,
            comm="node",
            cmdline="node --test runaway.test.mjs",
            rss_bytes=5 * GIB,
        )
        self.assertEqual(wd.resolve_target_scope(worker, [orca, worker], cfg), "pid")

        # Non-eligible user app (firefox) or agent CLI (claude) sharing PGID must also fall back to pid scope
        firefox = wd.ProcessInfo(pid=600, ppid=1, pgid=600, uid=1004, comm="firefox")
        worker2 = wd.ProcessInfo(pid=601, ppid=600, pgid=600, uid=1004, comm="node", rss_bytes=5 * GIB)
        self.assertEqual(wd.resolve_target_scope(worker2, [firefox, worker2], cfg), "pid")

        claude = wd.ProcessInfo(pid=700, ppid=1, pgid=700, uid=1004, comm="claude")
        worker3 = wd.ProcessInfo(pid=701, ppid=700, pgid=700, uid=1004, comm="git", rss_bytes=5 * GIB)
        self.assertEqual(wd.resolve_target_scope(worker3, [claude, worker3], cfg), "pid")

        isolated = wd.ProcessInfo(
            pid=502,
            ppid=500,
            pgid=502,
            uid=1004,
            comm="node",
            cmdline="node --test runaway.test.mjs",
            rss_bytes=5 * GIB,
        )
        self.assertEqual(wd.resolve_target_scope(isolated, [orca, isolated], cfg), "pgid")


class TestLinuxFourDimensions(unittest.TestCase):
    def test_memory_node_test_runner_4gib_sustained_2_ticks(self) -> None:
        cfg = _linux_config()
        engine = wd.WatchdogEngine(cfg)
        node_proc = wd.ProcessInfo(
            pid=2001,
            ppid=100,
            pgid=2001,
            uid=1004,
            comm="node",
            cmdline="node --test shell-copy.test.ts",
            rss_bytes=int(4.5 * GIB),
        )
        cargo_proc = wd.ProcessInfo(
            pid=2002,
            ppid=100,
            pgid=2002,
            uid=1004,
            comm="cargo",
            cmdline="cargo test",
            rss_bytes=int(5.0 * GIB),  # Below 6 GiB general cap
        )
        host1 = wd.HostMetrics(platform="linux", timestamp=100.0, mem_total_bytes=60 * GIB, mem_available_bytes=30 * GIB)
        self.assertEqual(engine.evaluate(wd.Snapshot(host=host1, processes=[node_proc, cargo_proc])), [])

        host2 = wd.HostMetrics(platform="linux", timestamp=103.0, mem_total_bytes=60 * GIB, mem_available_bytes=30 * GIB)
        actions = engine.evaluate(wd.Snapshot(host=host2, processes=[node_proc, cargo_proc]))
        self.assertEqual(len(actions), 1)
        self.assertEqual(actions[0].dimension, "memory")
        self.assertEqual(actions[0].pid, 2001)
        self.assertEqual(actions[0].target_scope, "pgid")

    def test_memory_host_pressure_sustained_cooldown_and_min_rss(self) -> None:
        cfg = _linux_config()
        engine = wd.WatchdogEngine(cfg)
        small = wd.ProcessInfo(pid=2101, ppid=100, pgid=2101, uid=1004, comm="pytest", rss_bytes=512 * MIB)
        big = wd.ProcessInfo(pid=2102, ppid=100, pgid=2102, uid=1004, comm="rustc", rss_bytes=3 * GIB)
        host_t1 = wd.HostMetrics(
            platform="linux",
            timestamp=100.0,
            mem_total_bytes=60 * GIB,
            mem_available_bytes=20 * GIB,
            slice_mem_current_bytes=int(37 * GIB),
            slice_mem_max_bytes=int(42 * GIB),  # 88.1% >= 85%
        )
        # Tick 1 does not trigger immediately (requires rss_sustained_ticks=2)
        self.assertEqual(engine.evaluate(wd.Snapshot(host=host_t1, processes=[small, big])), [])

        # Tick 2 triggers on big (>= 1 GiB)
        host_t2 = wd.HostMetrics(
            platform="linux",
            timestamp=103.0,
            mem_total_bytes=60 * GIB,
            mem_available_bytes=20 * GIB,
            slice_mem_current_bytes=int(37 * GIB),
            slice_mem_max_bytes=int(42 * GIB),
        )
        actions = engine.evaluate(wd.Snapshot(host=host_t2, processes=[small, big]))
        self.assertEqual(len(actions), 1)
        self.assertEqual(actions[0].dimension, "memory")
        self.assertEqual(actions[0].pid, 2102)

        # Tick 3 inside 30s cooldown is suppressed
        host_t3 = wd.HostMetrics(
            platform="linux",
            timestamp=106.0,
            mem_total_bytes=60 * GIB,
            mem_available_bytes=20 * GIB,
            slice_mem_current_bytes=int(37 * GIB),
            slice_mem_max_bytes=int(42 * GIB),
        )
        self.assertEqual(engine.evaluate(wd.Snapshot(host=host_t3, processes=[small, big])), [])

        # After cooldown elapses, process below 1 GiB min RSS is NOT killed
        host_t4 = wd.HostMetrics(
            platform="linux",
            timestamp=140.0,
            mem_total_bytes=60 * GIB,
            mem_available_bytes=8 * GIB,
        )
        self.assertEqual(engine.evaluate(wd.Snapshot(host=host_t4, processes=[small])), [])

        # With a >= 1 GiB process after cooldown, it triggers
        actions_after_cd = engine.evaluate(wd.Snapshot(host=host_t4, processes=[small, big]))
        self.assertEqual(len(actions_after_cd), 1)
        self.assertEqual(actions_after_cd[0].pid, 2102)

    def test_swap_pressure_kills_top_vmswap_offender(self) -> None:
        cfg = _linux_config()
        engine = wd.WatchdogEngine(cfg)
        p1 = wd.ProcessInfo(pid=2201, ppid=100, pgid=2201, uid=1004, comm="python3", rss_bytes=1 * GIB, swap_bytes=200 * MIB)
        p2 = wd.ProcessInfo(pid=2202, ppid=100, pgid=2202, uid=1004, comm="node", rss_bytes=2 * GIB, swap_bytes=900 * MIB)

        # Baseline tick
        engine.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(platform="linux", timestamp=100.0, mem_total_bytes=60 * GIB, mem_available_bytes=25 * GIB, swap_out_pages=1000),
                processes=[p1, p2],
            )
        )
        # Breach tick 1 (swapout > 500 pages/s -> 3000 pages / 3s = 1000/s)
        a1 = engine.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(platform="linux", timestamp=103.0, mem_total_bytes=60 * GIB, mem_available_bytes=25 * GIB, swap_out_pages=4000),
                processes=[p1, p2],
            )
        )
        self.assertEqual(a1, [])
        # Breach tick 2 -> triggers
        a2 = engine.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(platform="linux", timestamp=106.0, mem_total_bytes=60 * GIB, mem_available_bytes=25 * GIB, swap_out_pages=7000),
                processes=[p1, p2],
            )
        )
        self.assertEqual(len(a2), 1)
        self.assertEqual(a2[0].dimension, "swap")
        self.assertEqual(a2[0].pid, 2202)

    def test_cpu_fork_storm_counts_processes_and_respects_scope(self) -> None:
        cfg = _linux_config(cpu_runaway_seconds=60.0)
        engine = wd.WatchdogEngine(cfg)
        # Multi-threaded processes (2 processes with 261 threads total, like Chromium/Playwright)
        # must NOT trigger a fork storm.
        threaded = [
            wd.ProcessInfo(pid=3000, ppid=100, pgid=3000, uid=1004, comm="chromium", threads=130),
            wd.ProcessInfo(pid=3001, ppid=3000, pgid=3000, uid=1004, comm="chromium", threads=131),
        ]
        self.assertEqual(
            engine.evaluate(
                wd.Snapshot(
                    host=wd.HostMetrics(platform="linux", timestamp=100.0, mem_total_bytes=60 * GIB, mem_available_bytes=30 * GIB),
                    processes=threaded,
                )
            ),
            [],
        )

        # True fork storm: 257 distinct eligible processes in pgid 3050 -> triggers pgid scope
        storm = [
            wd.ProcessInfo(pid=3050 + i, ppid=3050 if i > 0 else 100, pgid=3050, uid=1004, comm="bash", threads=1)
            for i in range(257)
        ]
        actions = engine.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(platform="linux", timestamp=103.0, mem_total_bytes=60 * GIB, mem_available_bytes=30 * GIB),
                processes=storm,
            )
        )
        self.assertEqual(len(actions), 1)
        self.assertEqual(actions[0].dimension, "cpu_fork")
        self.assertEqual(actions[0].pgid, 3050)
        self.assertEqual(actions[0].target_scope, "pgid")

        # Fork storm sharing PGID with a protected/non-eligible process (claude) falls back to pid scope
        mixed_storm = [
            wd.ProcessInfo(pid=3500, ppid=1, pgid=3500, uid=1004, comm="claude", threads=4),
            *[
                wd.ProcessInfo(pid=3501 + i, ppid=3500, pgid=3500, uid=1004, comm="node", threads=1)
                for i in range(257)
            ],
        ]
        mixed_actions = engine.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(platform="linux", timestamp=106.0, mem_total_bytes=60 * GIB, mem_available_bytes=30 * GIB),
                processes=mixed_storm,
            )
        )
        self.assertEqual(len(mixed_actions), 1)
        self.assertEqual(mixed_actions[0].target_scope, "pid")
        self.assertEqual(mixed_actions[0].pid, 3501)

        # Runaway CPU loop suppressed during active full gate, triggered otherwise
        spinner = wd.ProcessInfo(pid=3100, ppid=100, pgid=3100, uid=1004, comm="rustc", cpu_pct=420.0, threads=4)
        engine2 = wd.WatchdogEngine(cfg)
        for ts in (100.0, 170.0):
            act = engine2.evaluate(
                wd.Snapshot(
                    host=wd.HostMetrics(platform="linux", timestamp=ts, mem_total_bytes=60 * GIB, mem_available_bytes=30 * GIB, active_full_gate=True),
                    processes=[spinner],
                )
            )
            self.assertEqual(act, [])

        engine2.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(platform="linux", timestamp=200.0, mem_total_bytes=60 * GIB, mem_available_bytes=30 * GIB, active_full_gate=False),
                processes=[spinner],
            )
        )
        act_final = engine2.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(platform="linux", timestamp=265.0, mem_total_bytes=60 * GIB, mem_available_bytes=30 * GIB, active_full_gate=False),
                processes=[spinner],
            )
        )
        self.assertEqual(len(act_final), 1)
        self.assertEqual(act_final[0].dimension, "cpu_fork")
        self.assertEqual(act_final[0].pid, 3100)

    def test_disk_runaway_writer_60s_and_emergency_requires_active_delta_and_cooldown(self) -> None:
        cfg = _linux_config()
        engine = wd.WatchdogEngine(cfg)
        writer_t0 = wd.ProcessInfo(pid=4001, ppid=100, pgid=4001, uid=1004, comm="python3", write_bytes=1 * GIB)
        writer_t1 = wd.ProcessInfo(pid=4001, ppid=100, pgid=4001, uid=1004, comm="python3", write_bytes=12 * GIB)
        engine.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(platform="linux", timestamp=100.0, mem_total_bytes=60 * GIB, mem_available_bytes=30 * GIB, disk_free_bytes={"/": 100 * GIB}),
                processes=[writer_t0],
            )
        )
        actions = engine.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(platform="linux", timestamp=130.0, mem_total_bytes=60 * GIB, mem_available_bytes=30 * GIB, disk_free_bytes={"/": 89 * GIB}),
                processes=[writer_t1],
            )
        )
        self.assertEqual(len(actions), 1)
        self.assertEqual(actions[0].dimension, "disk")
        self.assertTrue(actions[0].use_sigstop)
        self.assertEqual(actions[0].pid, 4001)

        # Low-disk emergency must NOT kill an idle process with high lifetime write_bytes
        engine_low = wd.WatchdogEngine(cfg)
        idle_proc = wd.ProcessInfo(pid=4100, ppid=100, pgid=4100, uid=1004, comm="python3", write_bytes=50 * GIB)
        for ts in (100.0, 103.0, 106.0):
            acts = engine_low.evaluate(
                wd.Snapshot(
                    host=wd.HostMetrics(platform="linux", timestamp=ts, mem_total_bytes=60 * GIB, mem_available_bytes=30 * GIB, disk_free_bytes={"/": 10 * GIB}),
                    processes=[idle_proc],
                )
            )
            self.assertEqual(acts, [], f"Idle process killed under low disk on ts={ts}")

        # Active writer exceeding 256 MiB 60s delta under low disk IS killed, then cooldown suppresses repeat
        active_t1 = wd.ProcessInfo(pid=4101, ppid=100, pgid=4101, uid=1004, comm="python3", write_bytes=100 * MIB)
        active_t2 = wd.ProcessInfo(pid=4101, ppid=100, pgid=4101, uid=1004, comm="python3", write_bytes=400 * MIB)
        active_t3 = wd.ProcessInfo(pid=4101, ppid=100, pgid=4101, uid=1004, comm="python3", write_bytes=700 * MIB)
        self.assertEqual(
            engine_low.evaluate(
                wd.Snapshot(
                    host=wd.HostMetrics(platform="linux", timestamp=110.0, mem_total_bytes=60 * GIB, mem_available_bytes=30 * GIB, disk_free_bytes={"/": 10 * GIB}),
                    processes=[idle_proc, active_t1],
                )
            ),
            [],
        )
        acts_em = engine_low.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(platform="linux", timestamp=113.0, mem_total_bytes=60 * GIB, mem_available_bytes=30 * GIB, disk_free_bytes={"/": 10 * GIB}),
                processes=[idle_proc, active_t2],
            )
        )
        self.assertEqual(len(acts_em), 1)
        self.assertEqual(acts_em[0].pid, 4101)
        # Cooldown suppresses immediate repeat kill
        acts_cd = engine_low.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(platform="linux", timestamp=116.0, mem_total_bytes=60 * GIB, mem_available_bytes=30 * GIB, disk_free_bytes={"/": 10 * GIB}),
                processes=[idle_proc, active_t3],
            )
        )
        self.assertEqual(acts_cd, [])


class TestDarwinFourDimensionsAndParsers(unittest.TestCase):
    def test_darwin_desktop_rss_cap_and_critical_pressure(self) -> None:
        cfg = _darwin_config(role="desktop", rss_cap_gib=4.0)
        engine = wd.WatchdogEngine(cfg)
        proc = wd.ProcessInfo(pid=5001, ppid=10, pgid=5001, uid=501, comm="node", rss_bytes=int(4.5 * GIB))
        h1 = wd.HostMetrics(platform="darwin", timestamp=10.0, mem_total_bytes=32 * GIB, mem_available_bytes=10 * GIB)
        self.assertEqual(engine.evaluate(wd.Snapshot(host=h1, processes=[proc])), [])
        h2 = wd.HostMetrics(platform="darwin", timestamp=13.0, mem_total_bytes=32 * GIB, mem_available_bytes=10 * GIB)
        acts = engine.evaluate(wd.Snapshot(host=h2, processes=[proc]))
        self.assertEqual(len(acts), 1)
        self.assertEqual(acts[0].dimension, "memory")

        # Critical memory pressure requires rss_sustained_ticks (2 ticks) and >= 1 GiB RSS
        engine2 = wd.WatchdogEngine(_darwin_config())
        small = wd.ProcessInfo(pid=5002, ppid=10, pgid=5002, uid=501, comm="vitest", rss_bytes=2 * GIB)
        h_crit1 = wd.HostMetrics(
            platform="darwin",
            timestamp=20.0,
            mem_total_bytes=32 * GIB,
            mem_available_bytes=2 * GIB,
            macos_memory_pressure="CRITICAL",
        )
        self.assertEqual(engine2.evaluate(wd.Snapshot(host=h_crit1, processes=[small])), [])
        h_crit2 = wd.HostMetrics(
            platform="darwin",
            timestamp=23.0,
            mem_total_bytes=32 * GIB,
            mem_available_bytes=2 * GIB,
            macos_memory_pressure="CRITICAL",
        )
        acts_crit = engine2.evaluate(wd.Snapshot(host=h_crit2, processes=[small]))
        self.assertEqual(len(acts_crit), 1)
        self.assertEqual(acts_crit[0].pid, 5002)

    def test_darwin_swap_rise_and_total_breach(self) -> None:
        cfg = _darwin_config()
        engine = wd.WatchdogEngine(cfg)
        p = wd.ProcessInfo(pid=5101, ppid=10, pgid=5101, uid=501, comm="cargo", rss_bytes=2 * GIB)
        engine.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(platform="darwin", timestamp=10.0, mem_total_bytes=32 * GIB, mem_available_bytes=10 * GIB, swap_used_bytes=1 * GIB),
                processes=[p],
            )
        )
        # Rise of 1.5 GiB in 15s (> 1 GiB in 30s)
        acts = engine.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(platform="darwin", timestamp=25.0, mem_total_bytes=32 * GIB, mem_available_bytes=10 * GIB, swap_used_bytes=int(2.5 * GIB)),
                processes=[p],
            )
        )
        self.assertEqual(len(acts), 1)
        self.assertEqual(acts[0].dimension, "swap")

        # Total > 8 GiB under WARN triggers, under NORMAL does not
        engine2 = wd.WatchdogEngine(cfg)
        self.assertEqual(
            engine2.evaluate(
                wd.Snapshot(
                    host=wd.HostMetrics(platform="darwin", timestamp=10.0, mem_total_bytes=32 * GIB, mem_available_bytes=10 * GIB, swap_used_bytes=9 * GIB, macos_memory_pressure="NORMAL"),
                    processes=[p],
                )
            ),
            [],
        )
        acts2 = engine2.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(platform="darwin", timestamp=13.0, mem_total_bytes=32 * GIB, mem_available_bytes=10 * GIB, swap_used_bytes=9 * GIB, macos_memory_pressure="WARN"),
                processes=[p],
            )
        )
        self.assertEqual(len(acts2), 1)
        self.assertEqual(acts2[0].dimension, "swap")

    def test_darwin_disk_floor_25gib_requires_active_writer(self) -> None:
        cfg = _darwin_config(disk_free_floor_gib=25.0)
        engine = wd.WatchdogEngine(cfg)
        writer_t1 = wd.ProcessInfo(pid=5201, ppid=10, pgid=5201, uid=501, comm="gradle", write_bytes=500 * MIB)
        writer_t2 = wd.ProcessInfo(pid=5201, ppid=10, pgid=5201, uid=501, comm="gradle", write_bytes=800 * MIB)
        # Tick 1 (0 delta) must not kill
        self.assertEqual(
            engine.evaluate(
                wd.Snapshot(
                    host=wd.HostMetrics(
                        platform="darwin",
                        timestamp=10.0,
                        mem_total_bytes=32 * GIB,
                        mem_available_bytes=12 * GIB,
                        disk_free_bytes={"/System/Volumes/Data": 20 * GIB},
                    ),
                    processes=[writer_t1],
                )
            ),
            [],
        )
        # Tick 2 (+300 MiB delta >= 256 MiB) kills active writer
        acts = engine.evaluate(
            wd.Snapshot(
                host=wd.HostMetrics(
                    platform="darwin",
                    timestamp=13.0,
                    mem_total_bytes=32 * GIB,
                    mem_available_bytes=12 * GIB,
                    disk_free_bytes={"/System/Volumes/Data": 19 * GIB},
                ),
                processes=[writer_t2],
            )
        )
        self.assertEqual(len(acts), 1)
        self.assertEqual(acts[0].dimension, "disk")
        self.assertTrue(acts[0].use_sigstop)

    def test_darwin_ps_argv_joining_and_full_path_comm(self) -> None:
        cfg = _darwin_config()
        ps_comm = (
            "  500     1   500   501  102400  1.0 /Applications/Orca.app/Contents/MacOS/Orca Helper\n"
            "  501     1   501   501   51200  0.2 /usr/bin/python3\n"
            "  502   500   502   501  204800 10.0 /opt/homebrew/bin/node\n"
        )
        ps_args = (
            "  500 /Applications/Orca.app/Contents/MacOS/Orca Helper --type=renderer\n"
            "  501 /usr/bin/python3 -I /usr/local/lib/agent-workstation-kit/agent-runaway-watchdog.py --enforce\n"
            "  502 /opt/homebrew/bin/node --test app.test.ts\n"
        )
        procs = wd.parse_darwin_ps_output(ps_comm, ps_args, target_uid=501)
        self.assertEqual(len(procs), 3)
        by_pid = {p.pid: p for p in procs}
        self.assertTrue(wd.is_protected_process(by_pid[500], cfg))
        self.assertTrue(wd.is_protected_process(by_pid[501], cfg))
        self.assertFalse(wd.is_protected_process(by_pid[502], cfg))
        self.assertTrue(wd.is_node_test_runner(by_pid[502]))

    def test_darwin_parsers(self) -> None:
        self.assertEqual(wd.parse_macos_memory_pressure("The system has 8% free.\nSystem-wide memory free percentage: 8%"), "CRITICAL")
        self.assertEqual(wd.parse_macos_memory_pressure("System-wide memory free percentage: 65%"), "NORMAL")
        self.assertEqual(wd.parse_macos_swapusage("total = 4096.00M  used = 2048.00M  free = 2048.00M"), 2048 * MIB)
        avail, pin, pout = wd.parse_macos_vm_stat(
            "Mach Virtual Memory Statistics: (page size of 16384 bytes)\n"
            "Pages free:                               1000.\n"
            "Pages inactive:                           2000.\n"
            "Pageins:                                  55.\n"
            "Pageouts:                                 99.\n"
        )
        self.assertEqual(avail, 3000 * 16384)
        self.assertEqual(pin, 55)
        self.assertEqual(pout, 99)
        df_map = wd.parse_macos_df_k(
            "Filesystem 1024-blocks Used Available Capacity Mounted on\n"
            "/dev/disk3s1 1000000 500000 400000 50% /\n",
            ["/"],
        )
        self.assertEqual(df_map["/"], 400000 * 1024)


def _mac_proc(pid: int, comm: str, cmdline: str = "", **fields) -> wd.ProcessInfo:
    return wd.ProcessInfo(
        pid=pid, ppid=10, pgid=pid, uid=501, comm=comm, cmdline=cmdline or comm, **fields
    )


def _mac_host(timestamp: float, **fields) -> wd.HostMetrics:
    defaults = dict(
        platform="darwin",
        timestamp=timestamp,
        mem_total_bytes=32 * GIB,
        mem_available_bytes=12 * GIB,
    )
    defaults.update(fields)
    return wd.HostMetrics(**defaults)


class TestInstalledMacWatch(unittest.TestCase):
    """What the watch must do before a Mac runs it all day."""

    def test_framework_python_is_watched(self) -> None:
        cfg = _darwin_config()
        python = _mac_proc(
            5301,
            "/Library/Developer/CommandLineTools/Library/Frameworks/Python3.framework"
            "/Versions/3.9/Resources/Python.app/Contents/MacOS/Python",
            "Python3.framework/Resources/Python.app/Contents/MacOS/Python -m pytest",
            rss_bytes=7 * GIB,
        )
        self.assertTrue(wd.is_eligible_worker(python, cfg, {python.pid: python}))
        engine = wd.WatchdogEngine(cfg)
        engine.evaluate(wd.Snapshot(host=_mac_host(10.0), processes=[python]))
        actions = engine.evaluate(wd.Snapshot(host=_mac_host(13.0), processes=[python]))
        self.assertEqual([a.pid for a in actions], [5301])

    def test_orca_and_agents_behind_an_interpreter_are_left_alone(self) -> None:
        cfg = _darwin_config()
        for comm, cmdline in (
            ("/Applications/Orca.app/Contents/Resources/bin/node", "node server.js"),
            ("/Applications/Orca Beta.app/Contents/Frameworks/node", "node server.js"),
            ("bash", "/bin/bash /Applications/Orca.app/Contents/Resources/bin/start"),
            ("node", "node --no-warnings /Applications/Orca.app/Contents/Resources/cli.js serve"),
            ("node", "node /opt/homebrew/bin/orca serve"),
            ("node", "node /opt/homebrew/bin/codex"),
            ("node", "node /opt/homebrew/bin/claude --resume"),
        ):
            with self.subTest(cmdline=cmdline, comm=comm):
                proc = _mac_proc(5310, comm, cmdline, rss_bytes=30 * GIB)
                self.assertTrue(wd.is_protected_process(proc, cfg))
                self.assertFalse(wd.is_eligible_worker(proc, cfg, {proc.pid: proc}))

    def test_a_worker_that_only_mentions_orca_stays_a_worker(self) -> None:
        cfg = _darwin_config()
        for comm, cmdline in (
            ("python3", "python3 orca_test.py"),
            ("python3", "python3 -m pytest tests/orca"),
            ("node", "node build.js --out /Applications/Orca.app/x"),
        ):
            with self.subTest(cmdline=cmdline):
                proc = _mac_proc(5320, comm, cmdline)
                self.assertTrue(wd.is_eligible_worker(proc, cfg, {proc.pid: proc}))

    def test_swap_rule_pauses_between_two_programs(self) -> None:
        engine = wd.WatchdogEngine(_darwin_config())
        first = _mac_proc(5401, "cargo", rss_bytes=3 * GIB)
        second = _mac_proc(5402, "clang", rss_bytes=2 * GIB)
        full = dict(swap_used_bytes=9 * GIB, macos_memory_pressure="WARN")

        def stopped(at: float, *procs: wd.ProcessInfo) -> list[int]:
            actions = engine.evaluate(wd.Snapshot(host=_mac_host(at, **full), processes=list(procs)))
            return [a.pid for a in actions]

        self.assertEqual(stopped(10.0, first, second), [5401])
        self.assertEqual(stopped(13.0, second), [])
        self.assertEqual(stopped(41.0, second), [5402])

    def test_swap_rule_leaves_small_programs_alone(self) -> None:
        engine = wd.WatchdogEngine(_darwin_config())
        small = _mac_proc(5403, "git", rss_bytes=200 * MIB)
        host = _mac_host(10.0, swap_used_bytes=9 * GIB, macos_memory_pressure="WARN")
        self.assertEqual(engine.evaluate(wd.Snapshot(host=host, processes=[small])), [])

    def test_low_disk_in_warn_mode_stops_nothing(self) -> None:
        engine = wd.WatchdogEngine(_darwin_config(disk_floor_action="warn"))
        free = {"/System/Volumes/Data": 10 * GIB}
        for tick, written in enumerate((500 * MIB, 900 * MIB, 1400 * MIB)):
            proc = _mac_proc(5501, "gradle", write_bytes=written)
            host = _mac_host(10.0 + 3 * tick, disk_free_bytes=free)
            self.assertEqual(engine.evaluate(wd.Snapshot(host=host, processes=[proc])), [])

    def test_write_limit_still_counts_in_warn_mode(self) -> None:
        engine = wd.WatchdogEngine(_darwin_config(disk_floor_action="warn"))
        free = {"/System/Volumes/Data": 10 * GIB}
        engine.evaluate(
            wd.Snapshot(
                host=_mac_host(10.0, disk_free_bytes=free),
                processes=[_mac_proc(5502, "gradle", write_bytes=0)],
            )
        )
        actions = engine.evaluate(
            wd.Snapshot(
                host=_mac_host(40.0, disk_free_bytes=free),
                processes=[_mac_proc(5502, "gradle", write_bytes=11 * GIB)],
            )
        )
        self.assertEqual([a.pid for a in actions], [5502])
        self.assertIn("disk_write_60s_exceeded", actions[0].reason)

    def test_low_disk_warning_repeats_hourly_and_starts_again(self) -> None:
        warner = wd.DiskFloorWarner(_darwin_config(disk_floor_action="warn"))

        def check(at: float, free_gib: float) -> dict[str, object] | None:
            free = {"/": 500 * GIB, "/System/Volumes/Data": int(free_gib * GIB)}
            return warner.check(_mac_host(at, disk_free_bytes=free))

        self.assertIsNone(check(0.0, 30.0))
        warning = check(3.0, 20.0)
        assert warning is not None
        self.assertEqual(warning["mode"], "warning")
        self.assertEqual(warning["signals"], [])
        self.assertEqual(warning["metrics"], {"free_gib": 20.0, "floor_gib": 25.0})
        self.assertTrue(str(warning["reason"]).startswith("disk_free_space_low "))
        self.assertNotIn("pid", warning)
        self.assertIsNone(check(3000.0, 19.0))
        self.assertIsNotNone(check(3603.0, 19.0))
        # Enough space again, then low again: this is news, whatever the hour.
        self.assertIsNone(check(3606.0, 30.0))
        self.assertIsNotNone(check(3609.0, 20.0))

    def test_no_warning_when_the_floor_stops_the_writer(self) -> None:
        warner = wd.DiskFloorWarner(_darwin_config())
        self.assertIsNone(warner.check(_mac_host(3.0, disk_free_bytes={"/": 1 * GIB})))

    def test_status_file_says_what_the_watch_sees(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "logs" / "watch-status.json"
            writer = wd.StatusWriter(_darwin_config(enforce=True, status_file=path))
            procs = [_mac_proc(5601, "node"), _mac_proc(5602, "Finder")]
            snapshot = wd.Snapshot(
                host=_mac_host(10.0, disk_free_bytes={"/": 50 * GIB}), processes=procs
            )
            self.assertTrue(writer.update(snapshot))
            record = json.loads(path.read_text(encoding="utf-8"))
            self.assertEqual(record["schema"], "agent-runaway-watchdog-status/1")
            self.assertEqual(record["pid"], 99999)
            self.assertEqual(record["mode"], "enforce")
            self.assertEqual((record["programs_seen"], record["programs_watched"]), (2, 1))
            self.assertEqual((record["disk_free_gib"], record["disk_floor_gib"]), (50.0, 25.0))
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
            # Not every three seconds, but every thirty.
            self.assertFalse(writer.update(wd.Snapshot(host=_mac_host(13.0), processes=procs)))
            self.assertTrue(writer.update(wd.Snapshot(host=_mac_host(40.0), processes=procs)))

    def test_a_log_that_cannot_be_written_does_not_end_the_watch(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            blocker = Path(tmp) / "file"
            blocker.write_text("x", encoding="utf-8")
            errors = io.StringIO()
            with contextlib.redirect_stderr(errors):
                wd.append_incident_log(blocker / "kills.jsonl", {"reason": "made up"})
                status = wd.StatusWriter(_darwin_config(status_file=blocker / "status.json"))
                self.assertFalse(status.update(wd.Snapshot(host=_mac_host(1.0), processes=[])))
            self.assertIn("cannot write the log", errors.getvalue())
            self.assertIn("made up", errors.getvalue())
            self.assertIn("cannot write the status file", errors.getvalue())

    def test_the_log_keeps_the_mode_of_an_existing_folder(self) -> None:
        # A18: only a folder that the watch makes gets mode 0700.
        with tempfile.TemporaryDirectory() as tmp:
            shared = Path(tmp) / "shared"
            shared.mkdir()
            shared.chmod(0o750)
            wd.append_incident_log(shared / "kills.jsonl", {"reason": "made up"})
            self.assertEqual(0o750, shared.stat().st_mode & 0o777)
            made = Path(tmp) / "made" / "logs"
            wd.append_incident_log(made / "kills.jsonl", {"reason": "made up"})
            self.assertEqual(0o700, made.stat().st_mode & 0o777)
            self.assertEqual(0o600, (made / "kills.jsonl").stat().st_mode & 0o777)
            self.assertIn("made up", (made / "kills.jsonl").read_text(encoding="utf-8"))

    def test_append_incident_log_refuses_symlinks_and_non_private_logs(self) -> None:
        # Point 18: refuse a log that is a link or non-private, and create new
        # logs owner-only (0600) even under a permissive umask.
        with tempfile.TemporaryDirectory() as tmp:
            top = Path(tmp)
            target = top / "target.jsonl"
            target.write_text("original\n", encoding="utf-8")
            target.chmod(0o600)
            link = top / "link.jsonl"
            link.symlink_to(target)

            errors = io.StringIO()
            with contextlib.redirect_stderr(errors):
                wd.append_incident_log(link, {"reason": "via-link"})
            self.assertIn("cannot write the log", errors.getvalue())
            self.assertEqual("original\n", target.read_text(encoding="utf-8"))

            wide = top / "wide.jsonl"
            wide.write_text("existing\n", encoding="utf-8")
            wide.chmod(0o644)
            errors2 = io.StringIO()
            with contextlib.redirect_stderr(errors2):
                wd.append_incident_log(wide, {"reason": "to-wide"})
            self.assertIn("cannot write the log", errors2.getvalue())
            self.assertEqual("existing\n", wide.read_text(encoding="utf-8"))

            old_umask = os.umask(0o002)
            try:
                fresh = top / "fresh.jsonl"
                wd.append_incident_log(fresh, {"reason": "owner-only"})
            finally:
                os.umask(old_umask)
            self.assertEqual(0o600, fresh.stat().st_mode & 0o777)
            self.assertIn("owner-only", fresh.read_text(encoding="utf-8"))

            # Appending to an existing private (0600) log of this watchdog succeeds.
            wd.append_incident_log(fresh, {"reason": "second-line"})
            self.assertIn("second-line", fresh.read_text(encoding="utf-8"))

            # Point 8: refuse an ancestor symlink above an existing real subdirectory.
            real_base = top / "real-base"
            real_sub = real_base / "sub"
            real_sub.mkdir(parents=True)
            linked_ancestor = top / "linked-ancestor"
            linked_ancestor.symlink_to(real_base)
            errors3 = io.StringIO()
            with contextlib.redirect_stderr(errors3):
                wd.append_incident_log(linked_ancestor / "sub" / "kills.jsonl", {"reason": "via-ancestor-link"})
            self.assertIn("cannot write the log", errors3.getvalue())
            self.assertFalse((real_sub / "kills.jsonl").exists())

            # Point 8 & final point 10: refuse a FIFO without blocking (bounded by a timeout).
            fifo_path = top / "pipe.jsonl"
            os.mkfifo(fifo_path)
            fifo_proc = subprocess.run(
                [
                    sys.executable,
                    "-c",
                    (
                        "import importlib.util, pathlib, sys; "
                        "spec = importlib.util.spec_from_file_location('wd', sys.argv[1]); "
                        "mod = importlib.util.module_from_spec(spec); "
                        "sys.modules[spec.name] = mod; "
                        "spec.loader.exec_module(mod); "
                        "mod.append_incident_log(pathlib.Path(sys.argv[2]), {'reason': 'to-fifo'})"
                    ),
                    str(SCRIPT_PATH),
                    str(fifo_path),
                ],
                capture_output=True,
                text=True,
                timeout=5,
                check=False,
            )
            self.assertEqual(0, fifo_proc.returncode)
            self.assertIn("cannot write the log", fifo_proc.stderr)

            # Final point 10: a last log line without a trailing newline must get
            # a newline first so the next record never spoils it.
            no_nl = top / "no-newline.jsonl"
            first_rec = json.dumps({"schema": wd.SCHEMA_VERSION, "reason": "first"}, sort_keys=True, separators=(",", ":"))
            no_nl.write_text(first_rec, encoding="utf-8")
            no_nl.chmod(0o600)
            wd.append_incident_log(no_nl, {"reason": "second"})
            lines_no_nl = no_nl.read_text(encoding="utf-8").splitlines()
            self.assertEqual(2, len(lines_no_nl), lines_no_nl)
            self.assertEqual("first", json.loads(lines_no_nl[0])["reason"])
            self.assertEqual("second", json.loads(lines_no_nl[1])["reason"])
            wd.append_incident_log(no_nl, {"reason": "third"})
            lines_after = no_nl.read_text(encoding="utf-8").splitlines()
            self.assertEqual(3, len(lines_after), lines_after)
            self.assertEqual("third", json.loads(lines_after[2])["reason"])

            # Point 8: refuse an existing owner-private (0600) file that is not our log.
            foreign_private = top / "private-key.txt"
            foreign_private.write_text("PRIVATE KEY CONTENT\n", encoding="utf-8")
            foreign_private.chmod(0o600)
            errors5 = io.StringIO()
            with contextlib.redirect_stderr(errors5):
                wd.append_incident_log(foreign_private, {"reason": "corrupt-private"})
            self.assertIn("cannot write the log", errors5.getvalue())
            self.assertEqual("PRIVATE KEY CONTENT\n", foreign_private.read_text(encoding="utf-8"))

            foreign_json = top / "other-tool.jsonl"
            foreign_json.write_text('{"schema": "other-tool/1", "x": 1}\n', encoding="utf-8")
            foreign_json.chmod(0o600)
            errors6 = io.StringIO()
            with contextlib.redirect_stderr(errors6):
                wd.append_incident_log(foreign_json, {"reason": "corrupt-json"})
            self.assertIn("cannot write the log", errors6.getvalue())
            self.assertEqual('{"schema": "other-tool/1", "x": 1}\n', foreign_json.read_text(encoding="utf-8"))

    def test_append_incident_log_survives_a_cut_record(self) -> None:
        # A record cut by a stop in the middle of an append, or by a power cut,
        # stays in the log, and later runs still append.
        def record(reason: str) -> str:
            return json.dumps({"schema": wd.SCHEMA_VERSION, "reason": reason}, sort_keys=True, separators=(",", ":"))

        with tempfile.TemporaryDirectory() as tmp:
            top = Path(tmp)
            cut = top / "cut.jsonl"
            cut_tail = record("half")[:20]
            cut.write_text(record("first") + "\n" + cut_tail, encoding="utf-8")
            cut.chmod(0o600)
            for reason in ("after-cut", "later-run"):
                errors = io.StringIO()
                with contextlib.redirect_stderr(errors):
                    wd.append_incident_log(cut, {"reason": reason})
                self.assertEqual("", errors.getvalue())
            lines = cut.read_text(encoding="utf-8").splitlines()
            self.assertEqual(4, len(lines), lines)
            self.assertEqual("first", json.loads(lines[0])["reason"])
            self.assertEqual(cut_tail, lines[1])
            after = json.loads(lines[2])
            self.assertEqual("after-cut", after["reason"])
            self.assertTrue(after["cut_line_before"])
            self.assertEqual("later-run", json.loads(lines[3])["reason"])

            # A broken line in the middle that no record of the watchdog vouches
            # for is no log of this watchdog.
            broken = top / "broken.jsonl"
            broken_text = record("first") + "\nnot json\n" + record("second") + "\n"
            broken.write_text(broken_text, encoding="utf-8")
            broken.chmod(0o600)
            errors = io.StringIO()
            with contextlib.redirect_stderr(errors):
                wd.append_incident_log(broken, {"reason": "refused"})
            self.assertIn("cannot write the log", errors.getvalue())
            self.assertEqual(broken_text, broken.read_text(encoding="utf-8"))

            # A short write is taken back, so no half record stays behind.
            short = top / "short.jsonl"
            short.write_text(record("first") + "\n", encoding="utf-8")
            short.chmod(0o600)
            real_write = os.write

            def half_write(fd: int, data: bytes) -> int:
                return real_write(fd, data[: len(data) // 2])

            errors = io.StringIO()
            with mock.patch.object(wd.os, "write", half_write), contextlib.redirect_stderr(errors):
                wd.append_incident_log(short, {"reason": "short"})
            self.assertIn("cannot write the log", errors.getvalue())
            self.assertEqual(record("first") + "\n", short.read_text(encoding="utf-8"))
            wd.append_incident_log(short, {"reason": "next"})
            self.assertEqual("next", json.loads(short.read_text(encoding="utf-8").splitlines()[1])["reason"])

    def test_append_incident_log_survives_a_cut_first_record(self) -> None:
        # A power cut in the very first append leaves one incomplete record and
        # nothing else. Later runs keep it and still append.
        warning = {"mode": "warning", "dimension": "disk", "comm": "", "metrics": {"free_gib": 1.5}, "reason": "disk"}
        whole = json.dumps({"schema": wd.SCHEMA_VERSION, **warning}, sort_keys=True, separators=(",", ":"))
        known_from = whole.index('"metrics":') + len('"metrics":')
        with tempfile.TemporaryDirectory() as tmp:
            top = Path(tmp)
            for size in (known_from, known_from + 5, len(whole) - 1):
                with self.subTest(size=size):
                    cut = top / f"cut-{size}.jsonl"
                    cut.write_text(whole[:size], encoding="utf-8")
                    cut.chmod(0o600)
                    for reason in ("after-cut", "later-run"):
                        errors = io.StringIO()
                        with contextlib.redirect_stderr(errors):
                            wd.append_incident_log(cut, {**warning, "reason": reason})
                        self.assertEqual("", errors.getvalue())
                    lines = cut.read_text(encoding="utf-8").splitlines()
                    self.assertEqual(3, len(lines), lines)
                    self.assertEqual(whole[:size], lines[0])
                    self.assertTrue(json.loads(lines[1])[wd.CUT_LINE_MARK])
                    self.assertEqual("later-run", json.loads(lines[2])["reason"])

            # One line without a newline that is not surely a cut record of the
            # watch stays as it is: other content, complete JSON with the same
            # first keys, and a piece too short to tell.
            same_keys = whole.replace(wd.SCHEMA_VERSION, "other-tool/1")
            for name, text in (
                ("key.txt", "PRIVATE KEY CONTENT"),
                ("other.json", '{"schema":"other-tool/1"'),
                ("complete.json", '{"comm":"other tool","x":1}'),
                ("same-keys.json", same_keys),
                ("same-keys-more.json", same_keys + ","),
                ("cut-other.json", '{"comm":"other tool","x":'),
                ("brace.json", "{"),
                ("short.json", whole[: known_from - 1]),
            ):
                with self.subTest(name=name):
                    foreign = top / name
                    foreign.write_text(text, encoding="utf-8")
                    foreign.chmod(0o600)
                    errors = io.StringIO()
                    with contextlib.redirect_stderr(errors):
                        wd.append_incident_log(foreign, {**warning, "reason": "refused"})
                    self.assertIn("not a log of this watchdog", errors.getvalue())
                    self.assertEqual(text, foreign.read_text(encoding="utf-8"))

    def test_append_incident_log_locks_and_guards_rollback(self) -> None:
        # KTR112 point 6: one exclusive lock covers inspect, write, and rollback;
        # without the lock in a short time nothing is written and stderr says so;
        # rollback cuts only when the file ends right where this run's write ended.
        def record(reason: str) -> str:
            return json.dumps({"schema": wd.SCHEMA_VERSION, "reason": reason}, sort_keys=True, separators=(",", ":"))

        with tempfile.TemporaryDirectory() as tmp:
            top = Path(tmp)

            # 1. Held lock: timeout expires without writing, and stderr says why.
            locked_log = top / "locked.jsonl"
            initial = record("first") + "\n"
            locked_log.write_text(initial, encoding="utf-8")
            locked_log.chmod(0o600)
            hold_fd = os.open(str(locked_log), os.O_RDWR)
            try:
                fcntl.flock(hold_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                errors = io.StringIO()
                with contextlib.redirect_stderr(errors):
                    wd.append_incident_log(locked_log, {"reason": "blocked"}, lock_timeout=0.0)
            finally:
                try:
                    fcntl.flock(hold_fd, fcntl.LOCK_UN)
                finally:
                    os.close(hold_fd)
            self.assertIn("cannot write the log", errors.getvalue())
            self.assertIn("could not lock log file in time", errors.getvalue())
            self.assertEqual(initial, locked_log.read_text(encoding="utf-8"))

            # 2. Guarded rollback: if another writer appended bytes after our
            # short write (so st_size != size_before + written), rollback must
            # NOT truncate away the other writer's bytes.
            raced_log = top / "raced-rollback.jsonl"
            raced_log.write_text(initial, encoding="utf-8")
            raced_log.chmod(0o600)
            other_record = (record("from-other-writer") + "\n").encode("utf-8")
            real_write = os.write
            truncate_calls: list[int] = []
            real_ftruncate = os.ftruncate

            def short_write_then_other_append(fd: int, data: bytes) -> int:
                half = len(data) // 2
                n = real_write(fd, data[:half])
                other_fd = os.open(str(raced_log), os.O_WRONLY | os.O_APPEND)
                try:
                    real_write(other_fd, other_record)
                finally:
                    os.close(other_fd)
                return n

            def spy_ftruncate(fd: int, length: int) -> None:
                truncate_calls.append(length)
                real_ftruncate(fd, length)

            errors2 = io.StringIO()
            with mock.patch.object(wd.os, "write", short_write_then_other_append), \
                mock.patch.object(wd.os, "ftruncate", spy_ftruncate), \
                contextlib.redirect_stderr(errors2):
                wd.append_incident_log(raced_log, {"reason": "short-raced"})
            self.assertIn("cannot write the log", errors2.getvalue())
            self.assertEqual([], truncate_calls)
            self.assertIn(other_record, raced_log.read_bytes())

            # 3. KTR118 point 4: lock fails on the very first append after
            # creating an empty 0600 log file; the next run must accept the
            # empty plain file of the right owner and rights and write cleanly.
            first_empty = top / "first-lock-fail.jsonl"

            def fail_lock(_fd: int, _op: int) -> None:
                raise BlockingIOError(errno.EAGAIN, "locked")

            errors3 = io.StringIO()
            with mock.patch.object(wd.fcntl, "flock", side_effect=fail_lock), \
                contextlib.redirect_stderr(errors3):
                wd.append_incident_log(first_empty, {"reason": "first-blocked"}, lock_timeout=0.0)
            self.assertIn("cannot write the log", errors3.getvalue())
            self.assertIn("could not lock log file in time", errors3.getvalue())
            self.assertTrue(first_empty.exists())
            self.assertEqual(0, first_empty.stat().st_size)
            self.assertEqual(0o600, first_empty.stat().st_mode & 0o777)

            errors4 = io.StringIO()
            with contextlib.redirect_stderr(errors4):
                wd.append_incident_log(first_empty, {"reason": "next-run-writes"})
            self.assertEqual("", errors4.getvalue())
            raw_after = first_empty.read_text(encoding="utf-8")
            self.assertFalse(raw_after.startswith("\n"), raw_after)
            lines_after = raw_after.splitlines()
            self.assertEqual(1, len(lines_after), lines_after)
            parsed = json.loads(lines_after[0])
            self.assertEqual("next-run-writes", parsed["reason"])
            self.assertNotIn(wd.CUT_LINE_MARK, parsed)

    def test_new_flags_reach_the_rules(self) -> None:
        def config(*flags: str) -> wd.WatchdogConfig:
            return wd.config_from_args(
                wd.build_parser().parse_args(["--platform", "darwin", "--uid", "501", *flags])
            )

        plain = config()
        self.assertEqual(plain.disk_floor_action, "stop")
        self.assertEqual(plain.macos_free_ram_floor_gib, 4.0)
        self.assertIsNone(plain.status_file)
        chosen = config(
            "--disk-floor-action", "warn",
            "--free-memory-floor-gib", "2.5",
            "--status-file", "/made/up/status.json",
            "--heavy-jobs-dir", "/made/up/heavy-jobs",
        )
        self.assertEqual(chosen.disk_floor_action, "warn")
        self.assertEqual(chosen.macos_free_ram_floor_gib, 2.5)
        self.assertEqual(chosen.status_file, Path("/made/up/status.json"))
        self.assertIsNone(plain.heavy_jobs_dir)
        self.assertEqual(chosen.heavy_jobs_dir, Path("/made/up/heavy-jobs"))


class TestHeavyJobsAndTheWatch(unittest.TestCase):
    """The memory hold stops its newest job itself; the watch gives it 60 seconds."""

    HOLD, JOB, CHILD, OUTSIDE = 6001, 6002, 6003, 6010

    def setUp(self) -> None:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.folder = Path(tmp.name)
        self.engine = wd.WatchdogEngine(_darwin_config(heavy_jobs_dir=self.folder))
        self.ticket()

    def ticket(self, name: str = f"job-{1:020d}.json", **fields) -> Path:
        entry = dict(
            schema_version=1, name="make", state="running", arrival=1, start=1,
            reads_pressure=True, runner_pid=self.HOLD,
        )
        entry.update(fields)
        path = self.folder / name
        path.write_text(json.dumps(entry), encoding="utf-8")
        return path

    def programs(self, *, hold: bool = True, outside_gib: float = 0.0) -> list[wd.ProcessInfo]:
        """A hold with make, its large compiler, and perhaps a program outside."""
        procs = [
            wd.ProcessInfo(
                pid=self.JOB, ppid=self.HOLD if hold else 1, pgid=self.JOB, uid=501,
                comm="make", cmdline="make ci-check", rss_bytes=20 * MIB,
            ),
            wd.ProcessInfo(
                pid=self.CHILD, ppid=self.JOB, pgid=self.JOB, uid=501,
                comm="clang", cmdline="clang -c x.c", rss_bytes=5 * GIB,
            ),
        ]
        if hold:
            procs.append(
                wd.ProcessInfo(
                    pid=self.HOLD, ppid=10, pgid=self.HOLD, uid=501, comm="/made/up/wskit",
                    cmdline="/made/up/wskit resource-limits run --wait 45m -- make ci-check",
                )
            )
        if outside_gib:
            procs.append(_mac_proc(self.OUTSIDE, "node", rss_bytes=int(outside_gib * GIB)))
        return procs

    def tick(self, at: float, procs: list[wd.ProcessInfo], **host) -> list[wd.PlannedAction]:
        host = host or dict(macos_memory_pressure="CRITICAL")
        held = wd.heavy_job_programs(self.folder, procs, 501)
        return self.engine.evaluate(
            wd.Snapshot(host=_mac_host(at, **host), processes=procs, heavy_job_pids=held)
        )

    def stopped(self, at: float, procs: list[wd.ProcessInfo], **host) -> list[int]:
        return [action.pid for action in self.tick(at, procs, **host)]

    def test_a_short_shortage_is_left_to_the_living_hold(self) -> None:
        for at in range(10, 70, 3):
            self.assertEqual(self.stopped(float(at), self.programs()), [], at)
        # Enough memory again, then short again: the time starts anew.
        self.assertEqual(self.stopped(70.0, self.programs(), macos_memory_pressure="NORMAL"), [])
        for at in range(73, 133, 3):
            self.assertEqual(self.stopped(float(at), self.programs()), [], at)

    def test_a_shortage_longer_than_60_seconds_is_for_the_watch(self) -> None:
        self.assertEqual(self.stopped(10.0, self.programs()), [])
        self.assertEqual(self.stopped(13.0, self.programs()), [])  # here it would have acted
        self.assertEqual(self.stopped(72.9, self.programs()), [])
        actions = self.tick(73.0, self.programs())
        self.assertEqual([a.pid for a in actions], [self.CHILD])
        self.assertTrue(actions[0].reason.startswith("macos_memory_pressure_critical"))
        self.assertEqual(actions[0].metrics["heavy_job_waited_sec"], 60.0)
        self.assertEqual(actions[0].parents, (self.JOB, self.HOLD, 10))

    def test_without_the_hold_the_watch_acts_at_once(self) -> None:
        # Its file is still there: nobody removes it after a crash.
        self.assertEqual(self.stopped(10.0, self.programs(hold=False)), [])
        self.assertEqual(self.stopped(13.0, self.programs(hold=False)), [self.CHILD])

    def test_a_hold_that_dies_during_the_shortage_ends_the_wait(self) -> None:
        self.assertEqual(self.stopped(10.0, self.programs()), [])
        self.assertEqual(self.stopped(13.0, self.programs()), [])
        self.assertEqual(self.stopped(16.0, self.programs(hold=False)), [self.CHILD])

    def test_a_program_outside_every_heavy_job_is_stopped_as_before(self) -> None:
        procs = self.programs(outside_gib=2.0)
        self.assertEqual(self.stopped(10.0, procs), [])
        self.assertEqual(self.stopped(13.0, procs), [self.OUTSIDE])

    def test_low_free_memory_and_swap_leave_the_job_to_the_hold_too(self) -> None:
        for host in (
            dict(mem_available_bytes=1 * GIB),
            dict(swap_used_bytes=9 * GIB, macos_memory_pressure="WARN"),
        ):
            with self.subTest(host=host):
                self.engine = wd.WatchdogEngine(_darwin_config(heavy_jobs_dir=self.folder))
                self.assertEqual(self.stopped(10.0, self.programs(), **host), [])
                self.assertEqual(self.stopped(13.0, self.programs(), **host), [])
                self.assertEqual(self.stopped(73.0, self.programs(), **host), [self.CHILD])

    def test_the_limit_for_one_program_still_counts(self) -> None:
        procs = [
            wd.replace(p, rss_bytes=7 * GIB) if p.pid == self.CHILD else p for p in self.programs()
        ]
        self.assertEqual(self.stopped(10.0, procs, macos_memory_pressure="NORMAL"), [])
        self.assertEqual(
            self.stopped(13.0, procs, macos_memory_pressure="NORMAL"), [self.CHILD]
        )

    def test_only_a_living_hold_that_can_stop_its_job_counts(self) -> None:
        procs = self.programs()
        held = frozenset({self.JOB, self.CHILD})
        self.assertEqual(wd.heavy_job_programs(self.folder, procs, 501), held)
        self.assertEqual(wd.heavy_job_programs(None, procs, 501), frozenset())
        self.assertEqual(wd.heavy_job_programs(self.folder / "gone", procs, 501), frozenset())

        # A child whose parent has ended is found through the group of the job.
        orphan = [wd.replace(p, ppid=1) if p.pid == self.CHILD else p for p in procs]
        self.assertEqual(wd.heavy_job_programs(self.folder, orphan, 501), held)

        def changed(**fields) -> list[wd.ProcessInfo]:
            return [wd.replace(p, **fields) if p.pid == self.HOLD else p for p in procs]

        for name, other in {
            "suspended": changed(state="T"),
            "ended": changed(state="Z"),
            "another account": changed(uid=502),
            "another program with the number": changed(cmdline="vim resource-limits.md"),
        }.items():
            with self.subTest(hold=name):
                self.assertEqual(wd.heavy_job_programs(self.folder, other, 501), frozenset())

        for fields in (dict(reads_pressure=False), dict(state="waiting"), dict(runner_pid="6001")):
            with self.subTest(file=fields):
                self.ticket(**fields)
                self.assertEqual(wd.heavy_job_programs(self.folder, procs, 501), frozenset())

        path = self.ticket()
        silent = path.stat().st_mtime + 30
        self.assertEqual(wd.heavy_job_programs(self.folder, procs, 501, silent), frozenset())
        path.write_text("not JSON", encoding="utf-8")
        self.assertEqual(wd.heavy_job_programs(self.folder, procs, 501), frozenset())
        path.unlink()
        self.ticket("job-mine.json")
        self.assertEqual(wd.heavy_job_programs(self.folder, procs, 501), frozenset())
        path.symlink_to(self.folder / "job-mine.json")
        self.assertEqual(wd.heavy_job_programs(self.folder, procs, 501), frozenset())


class TestEscalationDryRunAndRedactedLogging(unittest.TestCase):
    def test_dry_run_sends_zero_signals_and_logs_planned_action(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            log_path = Path(tmp) / "kills.jsonl"
            cfg = _linux_config(enforce=False, log_file=log_path)
            sent: list[tuple[int, int, str]] = []
            action = wd.PlannedAction(
                dimension="memory",
                pid=6001,
                pgid=6001,
                comm="node",
                target_scope="pgid",
                use_sigstop=False,
                reason="single_pid_rss_cap_exceeded",
                metrics={"rss_mib": 4608.0},
            )
            rec = wd.execute_action(
                action,
                cfg,
                send_signal=lambda tid, sig, sc: sent.append((tid, sig, sc)),
            )
            self.assertEqual(sent, [])
            self.assertEqual(rec["mode"], "dry_run")
            self.assertEqual(rec["signals"], ["SIGTERM", "SIGKILL"])
            lines = log_path.read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(lines), 1)
            parsed = json.loads(lines[0])
            self.assertEqual(parsed["schema"], "agent-runaway-watchdog/1")

    def test_enforce_disk_breach_sigstop_fd_capture_sigterm_sigkill_and_redaction(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            log_path = Path(tmp) / "kills.jsonl"
            scratch_file = Path(tmp) / "runaway.log"
            scratch_file.write_text("do-not-delete", encoding="utf-8")

            cfg = _linux_config(enforce=True, grace_sec=0.01, log_file=log_path)
            sent: list[tuple[int, int, str]] = []
            fake_gh = "ghp_" + "1234567890abcdef"
            fake_gl = "glpat-" + "secret123456"
            action = wd.PlannedAction(
                dimension="disk",
                pid=7001,
                pgid=7001,
                comm="python3",
                target_scope="pgid",
                use_sigstop=True,
                reason=f"disk_write_60s_exceeded token={fake_gh}",
                metrics={"write_gib_60s": 11.2},
            )
            linux_root = "/" + "home"
            mac_root = "/" + "Users"
            raw_fds = [
                f"{linux_root}/alice/work/runaway.log?token={fake_gl}",
                f"{mac_root}/bob/Library/Caches/dump.bin",
                str(scratch_file),
            ]
            rec = wd.execute_action(
                action,
                cfg,
                send_signal=lambda tid, sig, sc: sent.append((tid, sig, sc)),
                pid_alive=lambda _pid: True,
                inspect_write_fds=lambda _pid: raw_fds,
                sleep_fn=lambda _s: None,
                verify_identity=lambda _act: True,
            )
            # Order: SIGSTOP -> SIGTERM -> SIGCONT -> SIGKILL
            sigs = [s for _, s, _ in sent]
            self.assertEqual(sigs, [signal.SIGSTOP, signal.SIGTERM, signal.SIGCONT, signal.SIGKILL])
            # Never deletes files
            self.assertTrue(scratch_file.exists())

            # Verify home-path and secret redaction in kills.jsonl
            content = log_path.read_text(encoding="utf-8")
            self.assertNotIn("alice", content)
            self.assertNotIn("bob", content)
            self.assertNotIn(fake_gh, content)
            self.assertNotIn(fake_gl, content)
            self.assertIn(f"{linux_root}/<redacted>/work/runaway.log", content)
            self.assertIn(f"{mac_root}/<redacted>/Library/Caches/dump.bin", content)
            self.assertEqual(rec["signals"], ["SIGSTOP", "SIGTERM", "SIGKILL"])

    def test_enforce_skips_sigkill_when_process_exits_after_sigterm(self) -> None:
        cfg = _linux_config(enforce=True, grace_sec=0.05)
        sent: list[int] = []
        alive_state = {"alive": True}

        def fake_send(_tid: int, sig: int, _scope: str) -> None:
            sent.append(sig)
            if sig == signal.SIGTERM:
                alive_state["alive"] = False

        action = wd.PlannedAction(
            dimension="memory",
            pid=7100,
            pgid=7100,
            comm="node",
            target_scope="pid",
            use_sigstop=False,
            reason="single_pid_rss_cap_exceeded",
            metrics={"rss_mib": 5000.0},
        )
        rec = wd.execute_action(
            action,
            cfg,
            send_signal=fake_send,
            pid_alive=lambda _pid: alive_state["alive"],
            sleep_fn=lambda _s: None,
            verify_identity=lambda _act: True,
        )
        self.assertEqual(sent, [signal.SIGTERM])
        self.assertEqual(rec["signals"], ["SIGTERM"])

    def test_toctou_pid_reuse_zombie_and_permission_error_safety(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            proc_root = Path(tmp) / "proc"
            (proc_root / "8001").mkdir(parents=True)
            stat_tmpl = "8001 ({comm}) {state} 100 {pgid} 100 0 -1 4194304 0 0 0 0 10 5 0 0 20 0 1 0 {start} 0 0\n"
            cfg = _linux_config(enforce=True, grace_sec=0.01)
            action = wd.PlannedAction(
                dimension="memory",
                pid=8001,
                pgid=8001,
                comm="node",
                target_scope="pid",
                use_sigstop=False,
                reason="single_pid_rss_cap_exceeded",
                metrics={"rss_mib": 5000.0},
                start_time=123456,
                expected_comm="node",
            )

            # 1. Zombie state is treated as dead -> zero signals sent
            (proc_root / "8001" / "stat").write_text(
                stat_tmpl.format(comm="node", state="Z", pgid=8001, start=123456), encoding="utf-8"
            )
            sent: list[int] = []
            rec_z = wd.execute_action(
                action, cfg, send_signal=lambda _t, sig, _s: sent.append(sig), proc_root=proc_root, sleep_fn=lambda _s: None
            )
            self.assertEqual(sent, [])
            self.assertEqual(rec_z["signals"], [])
            self.assertEqual(rec_z["identity_check"], "skipped_changed_or_dead")

            # 2. PID reused (start_time changed) before SIGTERM -> zero signals sent
            (proc_root / "8001" / "stat").write_text(
                stat_tmpl.format(comm="node", state="S", pgid=8001, start=999999), encoding="utf-8"
            )
            rec_reuse = wd.execute_action(
                action, cfg, send_signal=lambda _t, sig, _s: sent.append(sig), proc_root=proc_root, sleep_fn=lambda _s: None
            )
            self.assertEqual(sent, [])
            self.assertEqual(rec_reuse["signals"], [])

            # 3. Comm or PGID changed -> zero signals sent
            (proc_root / "8001" / "stat").write_text(
                stat_tmpl.format(comm="claude", state="S", pgid=8001, start=123456), encoding="utf-8"
            )
            self.assertFalse(wd.verify_target_identity(action, proc_root=proc_root))
            (proc_root / "8001" / "stat").write_text(
                stat_tmpl.format(comm="node", state="S", pgid=9999, start=123456), encoding="utf-8"
            )
            self.assertFalse(wd.verify_target_identity(action, proc_root=proc_root))

            # 4. PID reused mid-grace-window (between SIGTERM and SIGKILL) -> SIGKILL skipped
            (proc_root / "8001" / "stat").write_text(
                stat_tmpl.format(comm="node", state="S", pgid=8001, start=123456), encoding="utf-8"
            )
            mid_sent: list[int] = []

            def reuse_on_sigterm(_t: int, sig: int, _s: str) -> None:
                mid_sent.append(sig)
                if sig == signal.SIGTERM:
                    (proc_root / "8001" / "stat").write_text(
                        stat_tmpl.format(comm="node", state="S", pgid=8001, start=777777), encoding="utf-8"
                    )

            rec_mid = wd.execute_action(
                action, cfg, send_signal=reuse_on_sigterm, proc_root=proc_root, sleep_fn=lambda _s: None
            )
            self.assertEqual(mid_sent, [signal.SIGTERM])
            self.assertEqual(rec_mid["signals"], ["SIGTERM"])

            # 5. PermissionError during signaling never crashes the loop
            (proc_root / "8001" / "stat").write_text(
                stat_tmpl.format(comm="node", state="S", pgid=8001, start=123456), encoding="utf-8"
            )

            def raise_perm(_t: int, _sig: int, _s: str) -> None:
                raise PermissionError("operation not permitted")

            rec_perm = wd.execute_action(
                action, cfg, send_signal=raise_perm, proc_root=proc_root, sleep_fn=lambda _s: None
            )
            self.assertEqual(rec_perm["signals"], [])

    def test_darwin_ps_extended_lstart_and_identity_verification_fail_closed(self) -> None:
        cfg = _darwin_config(enforce=True, grace_sec=0.01)

        # 1. Extended `state=,lstart=,comm=` parsing captures state and normalized start_lstart
        ps_comm = (
            "  500     1   500   501  102400  1.0 S    Tue Dec  1 12:13:55 2026 /Applications/Orca.app/Contents/MacOS/Orca Helper\n"
            "  502   500   502   501 6500000 10.0 R    Fri Dec 18 21:51:54 2026 /opt/homebrew/bin/node\n"
            "  503   500   503   501  204800  0.0 ZN   Fri Dec 18 21:51:54 2026 /opt/homebrew/bin/node\n"
        )
        ps_args = (
            "  500 /Applications/Orca.app/Contents/MacOS/Orca Helper --type=renderer\n"
            "  502 /opt/homebrew/bin/node --test app.test.ts\n"
            "  503 /opt/homebrew/bin/node --test zombie.test.ts\n"
        )
        procs = wd.parse_darwin_ps_output(ps_comm, ps_args, target_uid=501)
        by_pid = {p.pid: p for p in procs}
        self.assertEqual(by_pid[500].start_lstart, "Tue Dec 1 12:13:55 2026")
        self.assertEqual(by_pid[502].start_lstart, "Fri Dec 18 21:51:54 2026")
        self.assertEqual(by_pid[502].state, "R")
        # Multi-character BSD zombie state (`ZN`) is never eligible
        self.assertFalse(wd.is_eligible_worker(by_pid[503], cfg, by_pid))

        # Engine propagates start_lstart into PlannedAction
        engine = wd.WatchdogEngine(cfg)
        h1 = wd.HostMetrics(platform="darwin", timestamp=10.0, mem_total_bytes=32 * GIB, mem_available_bytes=12 * GIB)
        h2 = wd.HostMetrics(platform="darwin", timestamp=13.0, mem_total_bytes=32 * GIB, mem_available_bytes=12 * GIB)
        self.assertEqual(engine.evaluate(wd.Snapshot(host=h1, processes=[by_pid[502]])), [])
        acts = engine.evaluate(wd.Snapshot(host=h2, processes=[by_pid[502]]))
        self.assertEqual(len(acts), 1)
        self.assertEqual(acts[0].start_lstart, "Fri Dec 18 21:51:54 2026")

        action = wd.PlannedAction(
            dimension="disk",
            pid=9001,
            pgid=9001,
            comm="node",
            target_scope="pgid",
            use_sigstop=True,
            reason="disk_write_60s_exceeded",
            metrics={"write_gib_60s": 11.0},
            expected_comm="/opt/homebrew/bin/node",
            start_lstart="Fri Dec 18 21:51:54 2026",
        )
        valid_ps_line = "  9001  9001   501 S    Fri Dec 18 21:51:54 2026 /opt/homebrew/bin/node\n"

        # 2. Matching identity -> SIGSTOP, SIGTERM, SIGCONT, SIGKILL proceed
        sent_ok: list[int] = []
        rec_ok = wd.execute_action(
            action,
            cfg,
            send_signal=lambda _t, sig, _s: sent_ok.append(sig),
            inspect_write_fds=lambda _pid: [],
            sleep_fn=lambda _s: None,
            ps_runner=lambda _argv: valid_ps_line,
        )
        self.assertEqual(sent_ok, [signal.SIGSTOP, signal.SIGTERM, signal.SIGCONT, signal.SIGKILL])
        self.assertEqual(rec_ok["signals"], ["SIGSTOP", "SIGTERM", "SIGKILL"])
        self.assertNotIn("identity_check", rec_ok)

        # 3. Missing start_lstart on PlannedAction -> fails closed, zero signals
        action_no_lstart = wd.PlannedAction(
            dimension="memory",
            pid=9001,
            pgid=9001,
            comm="node",
            target_scope="pid",
            use_sigstop=False,
            reason="single_pid_rss_cap_exceeded",
            metrics={"rss_mib": 5000.0},
            expected_comm="/opt/homebrew/bin/node",
            start_lstart="",
        )
        sent_empty: list[int] = []
        rec_no_lstart = wd.execute_action(
            action_no_lstart,
            cfg,
            send_signal=lambda _t, sig, _s: sent_empty.append(sig),
            sleep_fn=lambda _s: None,
            ps_runner=lambda _argv: valid_ps_line,
        )
        self.assertEqual(sent_empty, [])
        self.assertEqual(rec_no_lstart["signals"], [])
        self.assertEqual(rec_no_lstart["identity_check"], "skipped_changed_or_dead")

        # 4. ps unavailable / empty output, zombie state, lstart/pgid/comm/uid mismatch -> all fail closed
        mismatch_cases = [
            ("ps_empty", ""),
            ("ps_malformed", "not a valid ps line\n"),
            ("zombie_state", "  9001  9001   501 ZN   Fri Dec 18 21:51:54 2026 /opt/homebrew/bin/node\n"),
            ("lstart_changed", "  9001  9001   501 S    Fri Dec 18 21:51:59 2026 /opt/homebrew/bin/node\n"),
            ("pgid_changed", "  9001  9999   501 S    Fri Dec 18 21:51:54 2026 /opt/homebrew/bin/node\n"),
            ("comm_changed", "  9001  9001   501 S    Fri Dec 18 21:51:54 2026 /usr/local/bin/claude\n"),
            ("uid_changed", "  9001  9001   502 S    Fri Dec 18 21:51:54 2026 /opt/homebrew/bin/node\n"),
        ]
        for label, ps_out in mismatch_cases:
            with self.subTest(case=label):
                sent_case: list[int] = []
                rec_case = wd.execute_action(
                    action,
                    cfg,
                    send_signal=lambda _t, sig, _s, buf=sent_case: buf.append(sig),
                    inspect_write_fds=lambda _pid: [],
                    sleep_fn=lambda _s: None,
                    ps_runner=lambda _argv, out=ps_out: out,
                )
                self.assertEqual(sent_case, [], f"expected zero signals for {label}")
                self.assertEqual(rec_case["signals"], [])
                self.assertEqual(rec_case["identity_check"], "skipped_changed_or_dead")

        # 5. PID reused mid-grace-window (between SIGTERM and SIGKILL) -> SIGKILL skipped and logged
        state = {"ps_out": valid_ps_line}
        mid_sent: list[int] = []

        def reuse_after_sigterm(_t: int, sig: int, _s: str) -> None:
            mid_sent.append(sig)
            if sig == signal.SIGTERM:
                state["ps_out"] = "  9001  9001   501 S    Fri Dec 18 21:52:01 2026 /opt/homebrew/bin/node\n"

        mem_action = wd.PlannedAction(
            dimension="memory",
            pid=9001,
            pgid=9001,
            comm="node",
            target_scope="pid",
            use_sigstop=False,
            reason="single_pid_rss_cap_exceeded",
            metrics={"rss_mib": 5000.0},
            expected_comm="/opt/homebrew/bin/node",
            start_lstart="Fri Dec 18 21:51:54 2026",
        )
        rec_mid = wd.execute_action(
            mem_action,
            cfg,
            send_signal=reuse_after_sigterm,
            sleep_fn=lambda _s: None,
            ps_runner=lambda _argv: state["ps_out"],
        )
        self.assertEqual(mid_sent, [signal.SIGTERM])
        self.assertEqual(rec_mid["signals"], ["SIGTERM"])
        self.assertEqual(rec_mid["identity_check"], "skipped_changed_or_dead")

        # 6. Default execute_action on darwin without ps_runner/verify_identity never fails open
        sent_default: list[int] = []
        rec_default = wd.execute_action(
            action_no_lstart,
            cfg,
            send_signal=lambda _t, sig, _s: sent_default.append(sig),
            sleep_fn=lambda _s: None,
        )
        self.assertEqual(sent_default, [])
        self.assertEqual(rec_default["signals"], [])
        self.assertEqual(rec_default["identity_check"], "skipped_changed_or_dead")


class TestLinuxProcFixtureAndTemplates(unittest.TestCase):
    def test_collect_linux_snapshot_from_fixture_proc(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            proc_root = Path(tmp) / "proc"
            cg_root = Path(tmp) / "cgroup"
            (proc_root / "pressure").mkdir(parents=True)
            (proc_root / "1234").mkdir(parents=True)
            (cg_root / "user.slice" / "user-1004.slice").mkdir(parents=True)

            (proc_root / "meminfo").write_text(
                "MemTotal:       62914560 kB\n"
                "MemAvailable:   31457280 kB\n"
                "SwapTotal:       8388608 kB\n"
                "SwapFree:        8000000 kB\n",
                encoding="utf-8",
            )
            (proc_root / "vmstat").write_text("pswpin 10\npswpout 42\n", encoding="utf-8")
            (proc_root / "pressure" / "memory").write_text(
                "some avg10=1.20 avg60=0.50 avg300=0.10 total=100\n"
                "full avg10=18.50 avg60=5.00 avg300=1.00 total=200\n",
                encoding="utf-8",
            )
            (cg_root / "user.slice" / "user-1004.slice" / "memory.current").write_text(str(20 * GIB), encoding="utf-8")
            (cg_root / "user.slice" / "user-1004.slice" / "memory.max").write_text(str(42 * GIB), encoding="utf-8")
            (proc_root / "1234" / "status").write_text(
                "Name:\tnode\nPPid:\t100\nUid:\t1004\t1004\t1004\t1004\n"
                "VmRSS:\t2097152 kB\nVmSwap:\t131072 kB\nThreads:\t6\n",
                encoding="utf-8",
            )
            (proc_root / "1234" / "stat").write_text(
                "1234 (node) S 100 1234 100 0 -1 4194304 0 0 0 0 250 50 0 0 20 0 6 0 0 0 0\n",
                encoding="utf-8",
            )
            (proc_root / "1234" / "cmdline").write_text("node\x00--test\x00app.test.js\x00", encoding="utf-8")
            (proc_root / "1234" / "io").write_text("read_bytes: 1024\nwrite_bytes: 4096\n", encoding="utf-8")

            cfg = _linux_config(watch_paths=(tmp,))
            snap = wd.collect_linux_snapshot(cfg, proc_root=proc_root, cgroup_root=cg_root)
            self.assertEqual(snap.host.swap_out_pages, 42)
            self.assertAlmostEqual(snap.host.psi_mem_full_avg10, 18.5)
            self.assertEqual(snap.host.slice_mem_current_bytes, 20 * GIB)
            self.assertEqual(len(snap.processes), 1)
            p = snap.processes[0]
            self.assertEqual(p.pid, 1234)
            self.assertEqual(p.pgid, 1234)
            self.assertEqual(p.rss_bytes, 2 * GIB)
            self.assertEqual(p.swap_bytes, 128 * MIB)
            self.assertEqual(p.write_bytes, 4096)

    def test_cli_isolated_mode_once_dry_run_json(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            log_path = Path(tmp) / "kills.jsonl"
            res = subprocess.run(
                [
                    sys.executable,
                    "-I",
                    str(SCRIPT_PATH),
                    "--once",
                    "--dry-run",
                    "--json",
                    "--log-file",
                    str(log_path),
                ],
                check=False,
                text=True,
                capture_output=True,
                timeout=120,
            )
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            payload = json.loads(res.stdout.strip())
            self.assertEqual(payload["schema"], "agent-runaway-watchdog/1")
            self.assertEqual(payload["mode"], "dry_run")
            self.assertGreaterEqual(payload["processes_scanned"], 1)

    def test_service_templates_valid_and_public_safe(self) -> None:
        self.assertTrue(SYSTEMD_UNIT_PATH.is_file())
        unit_text = SYSTEMD_UNIT_PATH.read_text(encoding="utf-8")
        self.assertIn("python3 -I", unit_text)
        self.assertIn("agent-runaway-watchdog.py", unit_text)
        self.assertIn("--uid %U", unit_text)
        self.assertIn("--role worker", unit_text)
        self.assertIn("--enforce", unit_text)
        self.assertIn("MemoryMax=128M", unit_text)
        self.assertIn("TasksMax=32", unit_text)
        self.assertIn("Restart=on-failure", unit_text)
        self.assertIn("NoNewPrivileges=yes", unit_text)

        self.assertTrue(LAUNCHD_TMPL_PATH.is_file())
        plist_bytes = LAUNCHD_TMPL_PATH.read_bytes()
        parsed = plistlib.loads(plist_bytes)
        self.assertEqual(parsed["Label"], "__LAUNCHD_LABEL__")
        self.assertTrue(parsed["RunAtLoad"])
        self.assertTrue(parsed["KeepAlive"])
        # wskit runaway-watch fills these in and tests the result.
        self.assertEqual(parsed["ProgramArguments"], ["__PROGRAM_ARGUMENTS__"])
        self.assertEqual(parsed["StandardErrorPath"], "__ERROR_LOG__")
        self.assertEqual(parsed["StandardOutPath"], "/dev/null")
        self.assertEqual(parsed["ThrottleInterval"], 30)
        self.assertEqual(parsed["Nice"], 5)
        self.assertTrue(parsed["LowPriorityIO"])

    def test_darwin_failed_vm_stat_never_triggers_free_memory_stop(self) -> None:
        cfg = _darwin_config()
        engine = wd.WatchdogEngine(cfg)
        avail_empty, pin, pout = wd.parse_macos_vm_stat("")
        self.assertIsNone(avail_empty)
        self.assertEqual((pin, pout), (0, 0))
        avail_header_only, _, _ = wd.parse_macos_vm_stat(
            "Mach Virtual Memory Statistics: (page size of 16384 bytes)\n"
        )
        self.assertIsNone(avail_header_only)

        worker = _mac_proc(600, "cargo", rss_bytes=2 * GIB)
        # First tick: genuinely low memory (1 tick, below threshold of 2).
        low1 = wd.HostMetrics(
            platform="darwin", timestamp=10.0, mem_total_bytes=32 * GIB, mem_available_bytes=2 * GIB
        )
        self.assertEqual(engine.evaluate(wd.Snapshot(host=low1, processes=[worker])), [])
        # Two ticks with failed vm_stat: must plan no action and reset the low-memory count.
        for ts in (13.0, 16.0):
            unknown = wd.HostMetrics(
                platform="darwin",
                timestamp=ts,
                mem_total_bytes=32 * GIB,
                mem_available_bytes=avail_empty,
            )
            self.assertEqual(engine.evaluate(wd.Snapshot(host=unknown, processes=[worker])), [])
        # A single low tick afterwards must still be tick 1 (reset held), so no action yet.
        low2 = wd.HostMetrics(
            platform="darwin", timestamp=19.0, mem_total_bytes=32 * GIB, mem_available_bytes=2 * GIB
        )
        self.assertEqual(engine.evaluate(wd.Snapshot(host=low2, processes=[worker])), [])

    def test_darwin_missing_args_keeps_interpreter_protected(self) -> None:
        cfg = _darwin_config()
        ps_comm = (
            "  700     1   700   501 7000000 10.0 R    Fri Dec 18 21:51:54 2026 /opt/homebrew/bin/node\n"
            "  701   700   700   501 7000000 10.0 R    Fri Dec 18 21:51:54 2026 /opt/homebrew/bin/cargo\n"
        )
        procs = wd.parse_darwin_ps_output(ps_comm, "", target_uid=501)
        by_pid = {p.pid: p for p in procs}
        self.assertFalse(by_pid[700].args_known)
        self.assertTrue(wd.is_protected_process(by_pid[700], cfg))
        self.assertFalse(wd.is_eligible_worker(by_pid[700], cfg, by_pid))
        # A non-interpreter worker sharing the process group must fall back to pid scope.
        self.assertTrue(wd.is_eligible_worker(by_pid[701], cfg, by_pid))
        self.assertEqual(wd.resolve_target_scope(by_pid[701], procs, cfg, by_pid), "pid")


if __name__ == "__main__":
    unittest.main()
