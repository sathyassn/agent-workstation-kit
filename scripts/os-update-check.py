#!/usr/bin/env python3
"""Read-only Linux OS and snap update checker (zero sudo, phased-aware).

Emits schema `os-update-check/1` JSON with counts by category (security,
kernel, regular, phased, snap), reboot status, and a zero-spam `action_needed`
boolean and `urgency` level.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import time
from typing import Callable


TOOL_NAME = "os-update-check"
REPORT_VERSION = 1
STATE_VERSION = 1
SCHEMA_VERSION = "os-update-check/1"
KERNEL_PREFIXES = ("linux-image-", "linux-headers-", "linux-modules-")
PHASED_RE = re.compile(r"\(phased\s+(\d+)%\)")
APT_UPGRADABLE_RE = re.compile(r"^([^/\s]+)/([^\s]+)\s+([^\s]+)\s+([^\s]+)\s+\[upgradable from:\s+([^\]]+)\]")
DEFAULT_UNATTENDED_STAMP = Path("/var/lib/apt/periodic/unattended-upgrades-stamp")
DEFAULT_UNATTENDED_FALLBACKS = (
    Path("/var/lib/apt/periodic/upgrade-stamp"),
    Path("/var/log/unattended-upgrades/unattended-upgrades.log"),
)


def run_cmd(argv: list[str], timeout: int = 45) -> subprocess.CompletedProcess[str]:
    try:
        return subprocess.run(
            argv,
            check=False,
            text=True,
            capture_output=True,
            timeout=timeout,
            env={**os.environ, "LC_ALL": "C", "LANG": "C"},
        )
    except (OSError, subprocess.TimeoutExpired) as exc:
        return subprocess.CompletedProcess(argv, 127, "", str(exc))


def parse_apt_upgradable(output: str) -> list[dict[str, str]]:
    """Parse `apt list --upgradable` output into package dicts."""
    pkgs: list[dict[str, str]] = []
    for raw in output.splitlines():
        line = raw.strip()
        if not line or line.startswith("Listing"):
            continue
        m = APT_UPGRADABLE_RE.match(line)
        if not m:
            continue
        pkgs.append({
            "name": m.group(1),
            "suite": m.group(2),
            "candidate": m.group(3),
            "arch": m.group(4),
            "installed": m.group(5),
        })
    return pkgs


def parse_apt_policy(output: str) -> dict[str, dict[str, object]]:
    """Parse `apt-cache policy <pkgs...>` output per package.

    Returns {pkg_name: {"candidate": str, "phased": bool, "security": bool}}.
    """
    info: dict[str, dict[str, object]] = {}
    current: str | None = None
    in_candidate_block = False
    candidate_ver = ""
    for raw in output.splitlines():
        if raw and not raw.startswith(" ") and raw.endswith(":"):
            current = raw[:-1].strip()
            info[current] = {"candidate": "", "phased": False, "security": False}
            in_candidate_block = False
            candidate_ver = ""
            continue
        if current is None:
            continue
        stripped = raw.strip()
        if stripped.startswith("Candidate:"):
            candidate_ver = stripped.split(":", 1)[1].strip()
            info[current]["candidate"] = candidate_ver
            in_candidate_block = False
        elif candidate_ver and stripped.startswith(candidate_ver):
            in_candidate_block = True
            if PHASED_RE.search(stripped):
                info[current]["phased"] = True
        elif candidate_ver and stripped.startswith("***"):
            in_candidate_block = False
        elif in_candidate_block:
            if raw.startswith("        ") or raw.startswith("\t"):
                if "-security" in stripped:
                    info[current]["security"] = True
                if PHASED_RE.search(stripped):
                    info[current]["phased"] = True
            else:
                in_candidate_block = False
    return info


def classify_apt_packages(
    upgradable: list[dict[str, str]],
    policy: dict[str, dict[str, object]],
) -> dict[str, list[str]]:
    """Classify upgradable apt packages into security, kernel, regular, phased."""
    buckets: dict[str, list[str]] = {
        "security": [],
        "kernel": [],
        "regular": [],
        "phased": [],
    }
    for pkg in upgradable:
        name = pkg["name"]
        suite = pkg.get("suite", "")
        pol = policy.get(name, {})
        is_phased = bool(pol.get("phased"))
        is_security = bool(pol.get("security")) or ("-security" in suite)
        is_kernel = name.startswith(KERNEL_PREFIXES)
        if is_phased and not is_security:
            buckets["phased"].append(name)
        elif is_security:
            buckets["security"].append(name)
        elif is_kernel:
            buckets["kernel"].append(name)
        else:
            buckets["regular"].append(name)
    for key in buckets:
        buckets[key] = sorted(set(buckets[key]))
    return buckets


def parse_snap_refresh_list(output: str, returncode: int) -> tuple[str, list[str]]:
    """Parse `snap refresh --list` output. Fails soft if snap is absent/offline."""
    if returncode != 0:
        if "All snaps up to date" in output:
            return "ok", []
        return "error", []
    snaps: list[str] = []
    for raw in output.splitlines():
        line = raw.strip()
        if not line or line.startswith("Name ") or "All snaps up to date" in line:
            continue
        fields = line.split()
        if fields:
            snaps.append(fields[0])
    return "ok", sorted(set(snaps))


def detect_reboot_status(
    reboot_flag: Path,
    reboot_pkgs_path: Path,
    running_kernel: str,
    installed_kernels: list[str],
) -> dict[str, object]:
    reboot_required = reboot_flag.exists()
    reboot_pkgs: list[str] = []
    if reboot_pkgs_path.is_file():
        try:
            reboot_pkgs = sorted({
                line.strip()
                for line in reboot_pkgs_path.read_text(encoding="utf-8", errors="replace").splitlines()
                if line.strip()
            })
        except OSError:
            reboot_pkgs = []
    newest_kernel = installed_kernels[-1] if installed_kernels else running_kernel
    kernel_mismatch = bool(installed_kernels and running_kernel and newest_kernel != running_kernel)
    return {
        "reboot_required": reboot_required,
        "reboot_required_pkgs": reboot_pkgs,
        "running_kernel": running_kernel,
        "newest_installed_kernel": newest_kernel,
        "kernel_mismatch": kernel_mismatch,
    }


def list_installed_kernels(dpkg_output: str) -> list[str]:
    versions: list[str] = []
    for line in dpkg_output.splitlines():
        parts = line.split("\t", 1)
        if len(parts) != 2:
            continue
        status, pkg = parts
        if "install ok installed" not in status:
            continue
        if not pkg.startswith("linux-image-"):
            continue
        ver = pkg[len("linux-image-"):]
        if re.match(r"^[0-9]+\.[0-9]+\.", ver):
            versions.append(ver)
    return sorted(set(versions), key=_kernel_sort_key)


def _kernel_sort_key(version: str) -> tuple[tuple[int, str], ...]:
    tokens = re.split(r"([0-9]+)", version)
    return tuple((0, f"{int(tok):010d}") if tok.isdigit() else (1, tok) for tok in tokens if tok)


def read_unattended_upgrade_mtime(stamp_path: Path) -> float | None:
    try:
        return stamp_path.stat().st_mtime
    except OSError:
        return None


def resolve_unattended_upgrade_status(
    stamp_path: Path,
    fallback_paths: tuple[Path, ...] | list[Path] | None = None,
) -> tuple[float | None, str]:
    """Return (mtime, source) checking unattended-upgrades-stamp first, then fallbacks.

    When `fallback_paths` is None and `stamp_path` is the default stamp path,
    checks `upgrade-stamp` and the unattended-upgrades log mtime as fallbacks.
    Returns `(None, "unavailable")` when none of the checked paths exist.
    """
    mtime = read_unattended_upgrade_mtime(stamp_path)
    if mtime is not None:
        return mtime, "stamp"

    candidates = (
        DEFAULT_UNATTENDED_FALLBACKS
        if (fallback_paths is None and stamp_path == DEFAULT_UNATTENDED_STAMP)
        else (fallback_paths or ())
    )
    for fb in candidates:
        fb_mtime = read_unattended_upgrade_mtime(fb)
        if fb_mtime is not None:
            if fb.name == "upgrade-stamp":
                return fb_mtime, "upgrade-stamp-fallback"
            return fb_mtime, "log-mtime-fallback"
    return None, "unavailable"


def compute_fingerprint(
    packages: dict[str, list[str]],
    reboot_required: bool,
    reboot_pkgs: list[str],
) -> str:
    payload = {
        "security": packages.get("security", []),
        "kernel": packages.get("kernel", []),
        "regular": packages.get("regular", []),
        "snap": packages.get("snap", []),
        "reboot_required": reboot_required,
        "reboot_required_pkgs": reboot_pkgs,
    }
    raw = json.dumps(payload, sort_keys=True, separators=(",", ":")).encode("utf-8")
    return hashlib.sha256(raw).hexdigest()


def evaluate_policy(
    *,
    packages: dict[str, list[str]],
    reboot_required: bool,
    reboot_pkgs: list[str],
    kernel_mismatch: bool,
    unattended_last_mtime: float | None,
    now_ts: float,
    batch_threshold: int = 15,
    batch_age_days: int = 7,
    prior_state: dict[str, object] | None = None,
) -> dict[str, object]:
    """Apply zero-spam trigger policy and fingerprint deduplication."""
    sec_cnt = len(packages.get("security", []))
    kern_cnt = len(packages.get("kernel", []))
    reg_cnt = len(packages.get("regular", []))
    snap_cnt = len(packages.get("snap", []))
    non_phased_apt = sec_cnt + kern_cnt + reg_cnt

    fingerprint = compute_fingerprint(packages, reboot_required, reboot_pkgs)

    urgency = "none"
    action_needed = False
    reasons: list[str] = []

    reboot_is_kernel_or_sec = reboot_required and (
        kernel_mismatch
        or any(p.startswith(KERNEL_PREFIXES) or "linux-base" in p for p in reboot_pkgs)
        or sec_cnt > 0
    )

    unattended_stamp_unavailable = unattended_last_mtime is None
    unattended_stale = (
        unattended_last_mtime is not None
        and (now_ts - unattended_last_mtime) >= 24 * 3600
    )

    if sec_cnt > 0 and unattended_stale:
        urgency = "URGENT"
        action_needed = True
        reasons.append(f"{sec_cnt} security apt update(s) not auto-installed within 24h")
    elif reboot_is_kernel_or_sec:
        urgency = "IMPORTANT"
        action_needed = True
        reasons.append("reboot required for kernel or security update")
        if sec_cnt > 0 and unattended_stamp_unavailable:
            reasons.append("unattended-upgrades stamp unavailable; 24h auto-install window unconfirmed")
    elif sec_cnt > 0:
        urgency = "IMPORTANT"
        action_needed = True
        reasons.append(f"{sec_cnt} security apt update(s) pending")
        if unattended_stamp_unavailable:
            reasons.append("unattended-upgrades stamp unavailable; 24h auto-install window unconfirmed")
    elif reboot_required:
        urgency = "normal"
        action_needed = True
        reasons.append("reboot required")

    first_seen_ts = now_ts
    if prior_state and isinstance(prior_state, dict):
        if prior_state.get("fingerprint") == fingerprint and isinstance(prior_state.get("first_seen_ts"), (int, float)):
            first_seen_ts = float(prior_state["first_seen_ts"])

    age_days = (now_ts - first_seen_ts) / 86400.0
    if not action_needed:
        if non_phased_apt >= batch_threshold:
            urgency = "normal"
            action_needed = True
            reasons.append(f"{non_phased_apt} non-phased apt updates waiting (threshold {batch_threshold})")
        elif (non_phased_apt > 0 or snap_cnt > 0) and age_days >= batch_age_days:
            urgency = "normal"
            action_needed = True
            reasons.append(f"{non_phased_apt} apt and {snap_cnt} snap update(s) waiting >= {batch_age_days} days")

    urgency_rank = {"none": 0, "normal": 1, "IMPORTANT": 2, "URGENT": 3}
    deduplicated = False
    if action_needed and prior_state and isinstance(prior_state, dict):
        last_fp = prior_state.get("last_notified_fingerprint")
        last_ts = prior_state.get("last_notified_ts")
        last_urg = str(prior_state.get("last_notified_urgency", "none"))
        if (
            last_fp == fingerprint
            and isinstance(last_ts, (int, float))
            and (now_ts - float(last_ts)) < batch_age_days * 86400.0
            and urgency_rank.get(urgency, 0) <= urgency_rank.get(last_urg, 0)
        ):
            action_needed = False
            deduplicated = True
            reasons.append("deduplicated against recent alert for unchanged fingerprint")

    if not reasons:
        phased_cnt = len(packages.get("phased", []))
        if phased_cnt > 0 and non_phased_apt == 0 and snap_cnt == 0 and not reboot_required:
            reason = f"clean ({phased_cnt} phased apt package(s) held back by rollout)"
        else:
            reason = "clean (no actionable updates or reboot pending)"
    else:
        reason = "; ".join(reasons)

    new_state: dict[str, object] = {
        "tool": TOOL_NAME,
        "state_version": STATE_VERSION,
        "fingerprint": fingerprint,
        "first_seen_ts": first_seen_ts,
        "last_notified_fingerprint": fingerprint if action_needed else (prior_state or {}).get("last_notified_fingerprint"),
        "last_notified_ts": now_ts if action_needed else (prior_state or {}).get("last_notified_ts"),
        "last_notified_urgency": urgency if action_needed else (prior_state or {}).get("last_notified_urgency", "none"),
    }
    stamp_provenance(new_state)

    return {
        "fingerprint": fingerprint,
        "action_needed": action_needed,
        "deduplicated": deduplicated,
        "urgency": urgency,
        "reason": reason,
        "state": new_state,
    }


# Exact schemas for versioned outputs (with self-verifying content_sha256) and
# for recognized unmarked outputs from the previous release.
LEGACY_REPORT_KEYS = frozenset({
    "schema", "generated_at", "apt_status", "snap_status", "running_kernel",
    "newest_installed_kernel", "kernel_mismatch", "reboot_required",
    "reboot_required_pkgs", "unattended_upgrades_last_run",
    "unattended_upgrades_stamp_source", "counts", "packages", "fingerprint",
    "action_needed", "deduplicated", "urgency", "reason",
})
REPORT_KEYS = LEGACY_REPORT_KEYS | frozenset({"tool", "report_version", "content_sha256"})
REPORT_COUNT_KEYS = frozenset({"security", "kernel", "regular", "phased", "snap", "non_phased_apt"})
REPORT_PACKAGE_KEYS = frozenset({"security", "kernel", "regular", "phased", "snap"})

LEGACY_STATE_KEYS = frozenset({
    "fingerprint", "first_seen_ts", "last_notified_fingerprint",
    "last_notified_ts", "last_notified_urgency",
})
STATE_KEYS = LEGACY_STATE_KEYS | frozenset({"tool", "state_version", "content_sha256"})


def compute_content_sha256(payload: dict[str, object]) -> str:
    body = {k: v for k, v in payload.items() if k != "content_sha256"}
    canonical = json.dumps(body, sort_keys=True, separators=(",", ":")).encode("utf-8")
    return hashlib.sha256(canonical).hexdigest()


def stamp_provenance(payload: dict[str, object]) -> dict[str, object]:
    payload["content_sha256"] = compute_content_sha256(payload)
    return payload


def _is_valid_report_shape(loaded: dict[str, object]) -> bool:
    counts = loaded.get("counts")
    packages = loaded.get("packages")
    return (
        loaded.get("schema") == SCHEMA_VERSION
        and isinstance(counts, dict)
        and frozenset(counts.keys()) == REPORT_COUNT_KEYS
        and isinstance(packages, dict)
        and frozenset(packages.keys()) == REPORT_PACKAGE_KEYS
        and isinstance(loaded.get("action_needed"), bool)
        and isinstance(loaded.get("fingerprint"), str)
    )


def _is_valid_state_shape(loaded: dict[str, object]) -> bool:
    return (
        isinstance(loaded.get("fingerprint"), str)
        and isinstance(loaded.get("first_seen_ts"), (int, float))
    )


def inspect_output(path: Path, keys: frozenset[str]) -> tuple[str, dict[str, object] | None, str | None]:
    """Classify an output path without following links.

    Returns (status, snapshot, error_reason) where status is one of:
    'absent', 'owned', 'legacy', or 'foreign'.
    """
    flags = os.O_RDONLY | os.O_NOFOLLOW | getattr(os, "O_NONBLOCK", 0)
    try:
        fd = os.open(path, flags)
    except FileNotFoundError:
        return "absent", None, None
    except OSError:
        return "foreign", None, f"{path} is a link or cannot be opened safely"
    try:
        status = os.fstat(fd)
        if not stat.S_ISREG(status.st_mode):
            return "foreign", None, f"{path} is a link or no plain file"
        with os.fdopen(fd, "rb") as fh:
            fd = -1
            raw = fh.read()
        loaded = json.loads(raw.decode("utf-8"))
    except (OSError, UnicodeDecodeError, ValueError):
        return "foreign", None, f"{path} is no JSON file of this script"
    finally:
        if fd >= 0:
            os.close(fd)
    if not isinstance(loaded, dict):
        return "foreign", None, f"{path} is no JSON file of this script"
    snap: dict[str, object] = {
        "dev": status.st_dev,
        "ino": status.st_ino,
        "uid": status.st_uid,
        "gid": status.st_gid,
        "mode": stat.S_IMODE(status.st_mode),
        "sha256": hashlib.sha256(raw).hexdigest(),
        "raw": raw,
    }
    is_report = keys is REPORT_KEYS or "report_version" in keys
    if is_report:
        if (
            frozenset(loaded.keys()) == REPORT_KEYS
            and loaded.get("tool") == TOOL_NAME
            and loaded.get("report_version") == REPORT_VERSION
            and _is_valid_report_shape(loaded)
            and loaded.get("content_sha256") == compute_content_sha256(loaded)
        ):
            return "owned", snap, None
        if frozenset(loaded.keys()) == LEGACY_REPORT_KEYS and _is_valid_report_shape(loaded):
            return "legacy", snap, None
        return "foreign", None, f"{path} is edited or not a report of this script"
    if (
        frozenset(loaded.keys()) == STATE_KEYS
        and loaded.get("tool") == TOOL_NAME
        and loaded.get("state_version") == STATE_VERSION
        and _is_valid_state_shape(loaded)
        and loaded.get("content_sha256") == compute_content_sha256(loaded)
    ):
        return "owned", snap, None
    if frozenset(loaded.keys()) == LEGACY_STATE_KEYS and _is_valid_state_shape(loaded):
        return "legacy", snap, None
    return "foreign", None, f"{path} is edited or not a state file of this script"


def foreign_output(path: Path, keys: frozenset[str]) -> str | None:
    """Say why the file at path was not written by this script, or None when
    it is absent, an unedited versioned file of this script, or a recognized
    unmarked legacy file of this script."""
    _status, _snap, reason = inspect_output(path, keys)
    return reason


def backup_legacy_file(path: Path, raw: bytes) -> Path:
    """Write a durable owner-only backup copy beside path before migrating legacy output."""
    stamp = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
    for idx in range(1, 101):
        suffix = f".legacy-backup-{stamp}" if idx == 1 else f".legacy-backup-{stamp}-{idx}"
        backup = path.with_name(path.name + suffix)
        try:
            fd = os.open(backup, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        except FileExistsError:
            continue
        try:
            with os.fdopen(fd, "wb") as fh:
                fd = -1
                fh.write(raw)
                fh.flush()
                os.fchmod(fh.fileno(), 0o600)
                os.fsync(fh.fileno())
        finally:
            if fd >= 0:
                os.close(fd)
        dir_fd = os.open(path.parent, os.O_RDONLY)
        try:
            os.fsync(dir_fd)
        finally:
            os.close(dir_fd)
        return backup
    raise OSError(f"cannot allocate backup name beside {path}")


def paths_alias(first: Path, second: Path) -> bool:
    """Return True if first and second refer to the same destination path."""
    try:
        if first.exists() and second.exists() and os.path.samefile(first, second):
            return True
    except OSError:
        pass
    first_resolved = Path(os.path.realpath(str(first.parent))) / first.name
    second_resolved = Path(os.path.realpath(str(second.parent))) / second.name
    return first_resolved == second_resolved


_SNAP_CMP_KEYS = ("dev", "ino", "uid", "gid", "mode", "sha256")


def _same_snapshot(first: dict[str, object], second: dict[str, object]) -> bool:
    return all(first[k] == second[k] for k in _SNAP_CMP_KEYS)


def write_json_atomic(
    path: Path,
    payload: dict[str, object],
    *,
    expected_keys: frozenset[str] | None = None,
    expected_status: str | None = None,
    expected_snapshot: dict[str, object] | None = None,
    _before_final_check: Callable[[int], None] | None = None,
) -> Path | None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=".os-update-", suffix=".tmp", dir=str(path.parent))
    backup_path: Path | None = None
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(payload, fh, indent=2, sort_keys=False)
            fh.write("\n")
            fh.flush()
            os.fsync(fh.fileno())
        if expected_keys is not None:
            cur_status, cur_snap, reason = inspect_output(path, expected_keys)
            if reason is not None:
                raise OSError(f"{reason}; refusing to replace")
            if expected_status == "absent":
                if cur_status != "absent":
                    raise OSError(f"{path} appeared during run; refusing to overwrite")
                try:
                    os.link(tmp_name, path)
                except FileExistsError as exc:
                    raise OSError(f"{path} appeared during run; refusing to overwrite") from exc
                os.unlink(tmp_name)
                tmp_name = ""
            else:
                if expected_snapshot is not None:
                    if cur_snap is None or not _same_snapshot(cur_snap, expected_snapshot):
                        raise OSError(f"{path} changed during run; refusing to overwrite")
                if cur_snap is None:
                    try:
                        os.link(tmp_name, path)
                    except FileExistsError as exc:
                        raise OSError(f"{path} appeared during run; refusing to overwrite") from exc
                    os.unlink(tmp_name)
                    tmp_name = ""
                else:
                    backed_up_sha: str | None = None
                    for attempt in range(2):
                        old_uid = int(cur_snap["uid"])  # type: ignore[arg-type]
                        old_gid = int(cur_snap["gid"])  # type: ignore[arg-type]
                        old_mode = int(cur_snap["mode"])  # type: ignore[arg-type]
                        tmp_st = os.lstat(tmp_name)
                        if (old_uid, old_gid) != (tmp_st.st_uid, tmp_st.st_gid):
                            os.chown(tmp_name, old_uid, old_gid)
                        os.chmod(tmp_name, old_mode)
                        tfd = os.open(tmp_name, os.O_RDONLY | os.O_NOFOLLOW)
                        try:
                            os.fsync(tfd)
                        finally:
                            os.close(tfd)
                        if cur_status == "legacy" and str(cur_snap["sha256"]) != backed_up_sha:
                            backup_path = backup_legacy_file(path, cur_snap["raw"])  # type: ignore[arg-type]
                            backed_up_sha = str(cur_snap["sha256"])
                            sys.stderr.write(f"KEPT legacy copy of {path} at {backup_path}\n")
                        if _before_final_check is not None:
                            _before_final_check(attempt)
                        # The check of the live file comes last, directly before the
                        # rename, after rights and legacy backup are done.
                        final_status, final_snap, final_reason = inspect_output(path, expected_keys)
                        if final_reason is not None:
                            raise OSError(f"{final_reason}; refusing to replace")
                        if final_snap is None or final_status == "absent":
                            raise OSError(f"{path} disappeared before rename; refusing to overwrite")
                        if final_status == cur_status and _same_snapshot(final_snap, cur_snap):
                            os.replace(tmp_name, path)
                            tmp_name = ""
                            break
                        if attempt == 0:
                            cur_status, cur_snap = final_status, final_snap
                            continue
                        raise OSError(f"{path} changed again before rename; refusing to overwrite")
        else:
            def _stat_sig(st: os.stat_result | None) -> tuple[int, ...] | None:
                if st is None:
                    return None
                return (
                    st.st_dev,
                    st.st_ino,
                    st.st_uid,
                    st.st_gid,
                    stat.S_IMODE(st.st_mode),
                    st.st_size,
                    st.st_ctime_ns,
                )

            try:
                existing_st = os.lstat(path)
            except FileNotFoundError:
                existing_st = None
            if existing_st is None:
                try:
                    os.link(tmp_name, path)
                except FileExistsError as exc:
                    raise OSError(f"{path} appeared during run; refusing to overwrite") from exc
                os.unlink(tmp_name)
                tmp_name = ""
            else:
                if not stat.S_ISREG(existing_st.st_mode):
                    raise OSError(f"{path} is a link or no plain file; refusing to replace")
                for attempt in range(2):
                    tmp_st = os.lstat(tmp_name)
                    if (existing_st.st_uid, existing_st.st_gid) != (tmp_st.st_uid, tmp_st.st_gid):
                        os.chown(tmp_name, existing_st.st_uid, existing_st.st_gid)
                    os.chmod(tmp_name, stat.S_IMODE(existing_st.st_mode))
                    tfd = os.open(tmp_name, os.O_RDONLY | os.O_NOFOLLOW)
                    try:
                        os.fsync(tfd)
                    finally:
                        os.close(tfd)
                    if _before_final_check is not None:
                        _before_final_check(attempt)
                    try:
                        after_st = os.lstat(path)
                    except FileNotFoundError as exc:
                        raise OSError(f"{path} disappeared before rename; refusing to overwrite") from exc
                    if not stat.S_ISREG(after_st.st_mode):
                        raise OSError(f"{path} is a link or no plain file; refusing to replace")
                    if _stat_sig(after_st) == _stat_sig(existing_st):
                        os.replace(tmp_name, path)
                        tmp_name = ""
                        break
                    if attempt == 0:
                        existing_st = after_st
                        continue
                    raise OSError(f"{path} changed again before rename; refusing to overwrite")
        dir_fd = os.open(path.parent, os.O_RDONLY)
        try:
            os.fsync(dir_fd)
        finally:
            os.close(dir_fd)
        return backup_path
    except Exception:
        if tmp_name:
            try:
                os.unlink(tmp_name)
            except OSError:
                pass
        raise


def collect_live_status(
    *,
    reboot_flag: Path,
    reboot_pkgs_path: Path,
    unattended_stamp: Path,
    batch_threshold: int,
    batch_age_days: int,
    prior_state: dict[str, object] | None,
) -> tuple[dict[str, object], dict[str, object]]:
    now_ts = time.time()
    apt_status = "unavailable"
    upgradable: list[dict[str, str]] = []
    policy: dict[str, dict[str, object]] = {}
    if shutil.which("apt"):
        res = run_cmd(["apt", "list", "--upgradable"])
        if res.returncode == 0:
            apt_status = "ok"
            upgradable = parse_apt_upgradable(res.stdout)
            if upgradable and shutil.which("apt-cache"):
                pol_res = run_cmd(["apt-cache", "policy", *[p["name"] for p in upgradable]])
                if pol_res.returncode == 0:
                    policy = parse_apt_policy(pol_res.stdout)
        else:
            apt_status = "error"

    apt_buckets = classify_apt_packages(upgradable, policy)

    snap_status = "unavailable"
    snap_pkgs: list[str] = []
    if shutil.which("snap"):
        snap_res = run_cmd(["snap", "refresh", "--list"])
        snap_status, snap_pkgs = parse_snap_refresh_list(snap_res.stdout + "\n" + snap_res.stderr, snap_res.returncode)

    packages = {**apt_buckets, "snap": snap_pkgs}

    running_kernel = os.uname().release
    installed_kernels: list[str] = []
    if shutil.which("dpkg-query"):
        dq = run_cmd(["dpkg-query", "-W", "-f=${Status}\t${Package}\n", "linux-image-*"])
        if dq.returncode == 0:
            installed_kernels = list_installed_kernels(dq.stdout)

    reboot_info = detect_reboot_status(reboot_flag, reboot_pkgs_path, running_kernel, installed_kernels)
    unattended_mtime, unattended_stamp_source = resolve_unattended_upgrade_status(unattended_stamp)

    decision = evaluate_policy(
        packages=packages,
        reboot_required=bool(reboot_info["reboot_required"]),
        reboot_pkgs=list(reboot_info["reboot_required_pkgs"]),  # type: ignore[arg-type]
        kernel_mismatch=bool(reboot_info["kernel_mismatch"]),
        unattended_last_mtime=unattended_mtime,
        now_ts=now_ts,
        batch_threshold=batch_threshold,
        batch_age_days=batch_age_days,
        prior_state=prior_state,
    )

    counts = {
        "security": len(packages["security"]),
        "kernel": len(packages["kernel"]),
        "regular": len(packages["regular"]),
        "phased": len(packages["phased"]),
        "snap": len(packages["snap"]),
        "non_phased_apt": len(packages["security"]) + len(packages["kernel"]) + len(packages["regular"]),
    }

    report: dict[str, object] = {
        "tool": TOOL_NAME,
        "report_version": REPORT_VERSION,
        "schema": SCHEMA_VERSION,
        "generated_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(now_ts)),
        "apt_status": apt_status,
        "snap_status": snap_status,
        "running_kernel": reboot_info["running_kernel"],
        "newest_installed_kernel": reboot_info["newest_installed_kernel"],
        "kernel_mismatch": reboot_info["kernel_mismatch"],
        "reboot_required": reboot_info["reboot_required"],
        "reboot_required_pkgs": reboot_info["reboot_required_pkgs"],
        "unattended_upgrades_last_run": (
            time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(unattended_mtime))
            if unattended_mtime is not None
            else None
        ),
        "unattended_upgrades_stamp_source": unattended_stamp_source,
        "counts": counts,
        "packages": packages,
        "fingerprint": decision["fingerprint"],
        "action_needed": decision["action_needed"],
        "deduplicated": decision["deduplicated"],
        "urgency": decision["urgency"],
        "reason": decision["reason"],
    }
    stamp_provenance(report)
    return report, decision["state"]  # type: ignore[return-value]


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Read-only Linux OS and snap update checker (zero sudo).",
    )
    parser.add_argument("--out", type=Path, default=None, help="Atomic JSON output path")
    parser.add_argument("--state-file", type=Path, default=None, help="Deduplication state JSON path")
    parser.add_argument("--stdout", action="store_true", help="Also print JSON to stdout when --out is set")
    parser.add_argument("--batch-threshold", type=int, default=15, help="Non-phased apt count for normal batch alert")
    parser.add_argument("--batch-age-days", type=int, default=7, help="Days before re-alerting or batching held updates")
    parser.add_argument("--reboot-required-path", type=Path, default=Path("/var/run/reboot-required"))
    parser.add_argument("--reboot-pkgs-path", type=Path, default=Path("/var/run/reboot-required.pkgs"))
    parser.add_argument("--unattended-stamp", type=Path, default=DEFAULT_UNATTENDED_STAMP)
    args = parser.parse_args(argv)

    if args.out and args.state_file and paths_alias(args.out, args.state_file):
        sys.stderr.write(
            f"ERROR: --out ({args.out}) and --state-file ({args.state_file}) refer to the same file. Nothing was written.\n"
        )
        return 2

    # Both output files are checked and snapshotted before anything is written.
    out_status, out_snap, out_reason = inspect_output(args.out, REPORT_KEYS) if args.out else ("absent", None, None)
    state_status, state_snap, state_reason = inspect_output(args.state_file, STATE_KEYS) if args.state_file else ("absent", None, None)
    for reason in (state_reason, out_reason):
        if reason:
            sys.stderr.write(
                f"ERROR: {reason}. Nothing was written. Name a new file, or move this one away.\n"
            )
            return 2

    prior_state: dict[str, object] | None = None
    if args.state_file and state_snap is not None:
        try:
            loaded = json.loads(state_snap["raw"].decode("utf-8"))  # type: ignore[union-attr]
            if isinstance(loaded, dict):
                prior_state = loaded
        except (OSError, UnicodeDecodeError, ValueError):
            prior_state = None

    report, new_state = collect_live_status(
        reboot_flag=args.reboot_required_path,
        reboot_pkgs_path=args.reboot_pkgs_path,
        unattended_stamp=args.unattended_stamp,
        batch_threshold=args.batch_threshold,
        batch_age_days=args.batch_age_days,
        prior_state=prior_state,
    )

    # Publish the report before advancing alert deduplication state so a failed
    # report write never suppresses an alert the user never saw.
    try:
        if args.out:
            write_json_atomic(
                args.out,
                report,
                expected_keys=REPORT_KEYS,
                expected_status=out_status,
                expected_snapshot=out_snap,
            )
        if args.out is None or args.stdout:
            sys.stdout.write(json.dumps(report, indent=2) + "\n")
            sys.stdout.flush()
        if args.state_file:
            write_json_atomic(
                args.state_file,
                new_state,
                expected_keys=STATE_KEYS,
                expected_status=state_status,
                expected_snapshot=state_snap,
            )
    except OSError as exc:
        sys.stderr.write(f"ERROR: {exc}\n")
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
