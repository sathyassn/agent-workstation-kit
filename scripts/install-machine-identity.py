#!/usr/bin/env python3
"""Install a durable, non-secret machine identity record.

The private fleet profile remains authoritative. This local copy makes a live
host self-identifying without placing credentials, hardware serials, or tokens
on disk. Apply is explicit and requires root.
"""

from __future__ import annotations

import argparse
import difflib
import hashlib
import ipaddress
import os
import re
import shutil
import socket
import stat
import subprocess
import sys
import tempfile
import time
import unicodedata
import uuid
from pathlib import Path


HOSTNAME = re.compile(r"^[a-z0-9]{2,8}-(?:ws|mac|hv|vws|nas|mgmt|srv)-[0-9]{3}$")
TARGETS = {
    "linux": Path("/etc/agent-workstation-kit/identity.toml"),
    "macos": Path("/Library/Application Support/Agent Workstation Kit/identity.toml"),
}


def toml_string(value: str) -> str:
    return '"' + value.replace("\\", "\\\\").replace('"', '\\"') + '"'


def actual_platform() -> str:
    if sys.platform.startswith("linux"):
        return "linux"
    if sys.platform == "darwin":
        return "macos"
    return "unsupported"


def valid_display_name(value: str) -> bool:
    return (
        value == value.strip()
        and "  " not in value
        and re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9 ._-]{0,63}", value) is not None
    )


def valid_uuid4(value: str) -> bool:
    try:
        parsed = uuid.UUID(value)
    except ValueError:
        return False
    return parsed.version == 4 and str(parsed) == value


def valid_plain_value(value: str) -> bool:
    return (
        value == value.strip()
        and not value.startswith("-")
        and 1 <= len(value) <= 128
        and value == unicodedata.normalize("NFKC", value)
        and all(
            character.isprintable() and not unicodedata.category(character).startswith("C")
            for character in value
        )
    )


RECORD_FIELDS = ("hostname", "display_name", "uuid", "asset_tag", "namespace", "platform", "role")
RECORD_HEAD = [
    "# Managed by agent-workstation-kit. Non-secret identity only.",
    "schema_version = 1",
    "",
    "[identity]",
]
RECORD_LINE = re.compile(r'([a-z_]+) = "((?:[^"\\]|\\.)*)"')
# Copies of a replaced record and the names from before an apply.
BACKUP_ROOTS = {
    "linux": Path("/var/lib/agent-workstation-kit/backups/identity"),
    "macos": Path("/Library/Application Support/Agent Workstation Kit/backups/identity"),
}


def render_values(values: dict[str, str]) -> str:
    lines = [
        *RECORD_HEAD,
        *(f"{key} = {toml_string(values[key])}" for key in RECORD_FIELDS),
        "",
    ]
    return "\n".join(lines)


def render(args: argparse.Namespace) -> str:
    return render_values({key: getattr(args, key) for key in RECORD_FIELDS})


def kit_record_values(text: str) -> dict[str, str] | None:
    """Return the values of a record that this script wrote, or None for a
    file with other content, such as an edit by a person."""
    lines = text.split("\n")
    if lines[: len(RECORD_HEAD)] != RECORD_HEAD:
        return None
    values: dict[str, str] = {}
    for line in lines[len(RECORD_HEAD) : -1]:
        match = RECORD_LINE.fullmatch(line)
        if match is None or match[1] in values:
            return None
        values[match[1]] = re.sub(r"\\(.)", r"\1", match[2])
    if tuple(values) != RECORD_FIELDS:
        return None
    return values if render_values(values) == text else None


def is_trusted_owner(uid: int) -> bool:
    """Return True only for root ownership."""
    return uid == 0


def is_os_root_symlink(path: Path) -> bool:
    """Return True only for macOS root-owned system links (/var, /tmp, /etc -> private/...)."""
    if sys.platform != "darwin":
        return False
    if str(path) not in ("/var", "/tmp", "/etc"):
        return False
    try:
        st = os.lstat(path)
        return st.st_uid == 0 and stat.S_ISLNK(st.st_mode) and os.readlink(path) == f"private/{path.name}"
    except OSError:
        return False


def verify_no_symlink_ancestors(path: Path) -> None:
    """Raise OSError if any existing ancestor folder of path is a symlink."""
    for ancestor in reversed(path.parents):
        if ancestor == Path(ancestor.anchor):
            continue
        try:
            st = os.lstat(ancestor)
        except FileNotFoundError:
            continue
        if stat.S_ISLNK(st.st_mode):
            if is_os_root_symlink(ancestor):
                continue
            raise OSError(f"refusing to traverse symbolic link ancestor: {ancestor}")
        if not stat.S_ISDIR(st.st_mode):
            raise OSError(f"ancestor path is not a directory: {ancestor}")


def verify_trusted_directory(directory: Path) -> os.stat_result:
    """Verify directory and its existing ancestors are real, root-owned, and not group/world writable."""
    verify_no_symlink_ancestors(directory)
    for ancestor in reversed(directory.parents):
        if ancestor == Path(ancestor.anchor):
            continue
        try:
            st = os.lstat(ancestor)
        except FileNotFoundError:
            continue
        if stat.S_ISLNK(st.st_mode) and is_os_root_symlink(ancestor):
            continue
        if not stat.S_ISDIR(st.st_mode):
            raise OSError(f"identity ancestor is not a real directory: {ancestor}")
        if not is_trusted_owner(st.st_uid):
            raise OSError(f"identity ancestor must be owned by root: {ancestor}")
        if st.st_mode & 0o022:
            raise OSError(f"identity ancestor can be written by group or others: {ancestor}")
    dir_fd = os.open(directory, os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | os.O_NOFOLLOW)
    try:
        st = os.fstat(dir_fd)
    finally:
        os.close(dir_fd)
    if not stat.S_ISDIR(st.st_mode):
        raise OSError(f"identity directory must be a real directory: {directory}")
    if not is_trusted_owner(st.st_uid):
        raise OSError(f"identity directory must be owned by root: {directory}")
    if st.st_mode & 0o022:
        raise OSError(f"identity directory can be written by group or others: {directory}")
    return st


def record_state(target: Path, content: str) -> tuple[str, str | None]:
    """Compare the record at target with content without following links or
    normalizing line endings. The state is new, same, kit, other, link,
    nonregular, hardlink, unsafe_link, or unreadable."""
    try:
        verify_no_symlink_ancestors(target)
    except OSError:
        return "unsafe_link", None
    flags = os.O_RDONLY | os.O_NOFOLLOW | getattr(os, "O_NONBLOCK", 0)
    try:
        fd = os.open(target, flags)
    except FileNotFoundError:
        return "new", None
    except PermissionError:
        return "unreadable", None
    except OSError as exc:
        if exc.errno == getattr(os, "ELOOP", None) or target.is_symlink():
            return "link", None
        try:
            st_check = target.lstat()
            if stat.S_ISLNK(st_check.st_mode):
                return "link", None
            if not stat.S_ISREG(st_check.st_mode):
                return "nonregular", None
        except OSError:
            pass
        return "unreadable", None
    try:
        status = os.fstat(fd)
        if not stat.S_ISREG(status.st_mode):
            return "nonregular", None
        if status.st_nlink != 1:
            return "hardlink", None
        with os.fdopen(fd, "rb") as handle:
            fd = -1
            raw = handle.read()
    except OSError:
        return "unreadable", None
    finally:
        if fd >= 0:
            os.close(fd)
    if raw == content.encode("utf-8"):
        return "same", content
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError:
        return "other", None
    if "\r" not in text and kit_record_values(text) is not None:
        return "kit", text
    return "other", text


def installed_state(target: Path, content: str) -> tuple[str, str | None]:
    """Return record_state, but "access" instead of "same" when the record is
    not root's with mode 0644."""
    state, old = record_state(target, content)
    if state == "same":
        status = target.lstat()
        if not is_trusted_owner(status.st_uid) or stat.S_IMODE(status.st_mode) != 0o644:
            return "access", old
    return state, old


def folder_mode_refusal(folder: Path) -> str | None:
    """Say why the record cannot go into folder when it exists with another
    mode than 0755. That mode can protect other files, so it is never changed."""
    try:
        status = folder.lstat()
    except OSError:
        return None
    mode = stat.S_IMODE(status.st_mode)
    if not stat.S_ISDIR(status.st_mode) or mode == 0o755:
        return None
    return (
        f"{folder} has mode {mode:04o}, but the identity record needs a folder with mode 0755; "
        "check what else the folder holds, then change its mode by hand and run this again"
    )


def extract_known_fields(text: str) -> dict[str, str]:
    """Extract only recognized RECORD_FIELDS from an identity file, ignoring any
    custom comments or user-added lines."""
    values: dict[str, str] = {}
    in_identity = False
    for line in text.splitlines():
        stripped = line.strip()
        if stripped.startswith("[") and stripped.endswith("]"):
            in_identity = stripped == "[identity]"
            continue
        if not in_identity:
            continue
        match = RECORD_LINE.fullmatch(line)
        if match is not None and match[1] in RECORD_FIELDS and match[1] not in values:
            values[match[1]] = re.sub(r"\\(.)", r"\1", match[2])
    return values


def show_record_change(
    target: Path,
    state: str,
    old: str | None,
    content: str,
    *,
    backup_root: Path | None = None,
) -> None:
    if state == "new":
        print(f"NEW {target}")
    elif state == "same":
        print(f"SAME {target}: no change")
    elif state == "access":
        print(f"REPLACE {target}: the content is the same; the record becomes root's with mode 0644")
    elif state == "unreadable":
        print(f"CHECK {target}: this account cannot read it; the apply compares it first")
    elif state in ("link", "unsafe_link"):
        print(f"REFUSE {target}: symbolic link in path or target")
    elif state == "nonregular":
        print(f"REFUSE {target}: not a regular file")
    elif state == "hardlink":
        print(f"REFUSE {target}: file has multiple hard links")
    elif state == "kit" and old is not None:
        print(f"REPLACE {target}; the difference:")
        sys.stdout.writelines(
            difflib.unified_diff(
                old.splitlines(keepends=True),
                content.splitlines(keepends=True),
                fromfile=f"{target} (now)",
                tofile=f"{target} (new)",
            )
        )
    else:
        print(f"REPLACE {target}; known field changes (custom lines omitted):")
        new_fields = extract_known_fields(content)
        old_fields = extract_known_fields(old) if old is not None else {}
        shown = False
        for key in RECORD_FIELDS:
            old_val = old_fields.get(key)
            new_val = new_fields.get(key, "")
            if old_val != new_val:
                if old_val is not None:
                    print(f"-{key} = {toml_string(old_val)}")
                print(f"+{key} = {toml_string(new_val)}")
                shown = True
        if not shown:
            print("(no known identity field changed; custom lines differ)")
        if backup_root is not None:
            print(f"Private backup copy will be kept under {backup_root} on apply.")


def read_single_os_name(platform: str, key: str) -> str | None:
    """Read one OS name right before reading or replacing it.

    Returns '' when genuinely unset, and None when the query failed.
    """
    if platform == "linux":
        flag_map = {
            "static hostname": "--static",
            "transient hostname": "--transient",
            "pretty name": "--pretty",
        }
        flag = flag_map[key]
        try:
            result = subprocess.run(
                ["hostnamectl", "hostname", flag], check=False, text=True, capture_output=True
            )
        except OSError:
            return None
        if result.returncode != 0:
            return None
        return result.stdout.strip()
    try:
        result = subprocess.run(["scutil", "--get", key], check=False, text=True, capture_output=True)
    except OSError:
        return None
    if result.returncode == 0:
        return result.stdout.strip()
    combined = f"{result.stdout}\n{result.stderr}".strip()
    if result.returncode == 1 and combined == f"{key}: not set":
        return ""
    return None


def current_os_names(platform: str) -> dict[str, str | None]:
    """Read the names that an apply replaces. Return '' when genuinely unset,
    and None when the query failed."""
    if platform == "linux":
        keys = ("static hostname", "transient hostname", "pretty name")
    else:
        keys = ("HostName", "LocalHostName", "ComputerName")
    return {key: read_single_os_name(platform, key) for key in keys}


def fsync_dir(path: Path) -> None:
    """Make the names in the folder path durable."""
    fd = os.open(path, os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


# The system writes its own provenance mark on every file that a tracked
# process creates, the copy included; it is no data of a person.
SYSTEM_SET_ATTRIBUTES = frozenset({"com.apple.provenance"})


def _mac_attribute_names(source: Path) -> list[str]:
    listed = subprocess.run(["/usr/bin/xattr", str(source)], capture_output=True, text=True, check=False)
    if listed.returncode != 0:
        raise OSError(
            f"cannot read the extended attributes of {source}; nothing was changed: {listed.stderr.strip()}"
        )
    return [name for name in listed.stdout.splitlines() if name and name not in SYSTEM_SET_ATTRIBUTES]


def copy_extended_attributes(source: Path, copy: Path) -> None:
    """Give copy the extended attributes of source. On Linux the ACL is one of
    them. On a Mac each attribute goes over with /usr/bin/xattr, and an ACL was
    refused before anything was written (refuse_unkept_attributes)."""
    if hasattr(os, "listxattr"):
        for name in os.listxattr(source, follow_symlinks=False):
            value = os.getxattr(source, name, follow_symlinks=False)
            os.setxattr(copy, name, value, follow_symlinks=False)
        return
    for name in _mac_attribute_names(source):
        value = subprocess.run(
            ["/usr/bin/xattr", "-px", name, str(source)], capture_output=True, text=True, check=False
        )
        written = None
        if value.returncode == 0:
            written = subprocess.run(
                ["/usr/bin/xattr", "-wx", name, value.stdout.strip(), str(copy)],
                capture_output=True, text=True, check=False,
            )
        if written is None or written.returncode != 0:
            raise OSError(
                f"cannot keep the extended attribute {name} of {source} in the copy {copy}; "
                "the record was not changed"
            )


def refuse_unkept_attributes(source: Path) -> None:
    """On a Mac, stop when source has an ACL, because the backup copy could
    not keep it, and when its attributes cannot be read."""
    if hasattr(os, "listxattr"):
        return
    _mac_attribute_names(source)
    listing = subprocess.run(["/bin/ls", "-lde", str(source)], capture_output=True, text=True, check=False)
    if listing.returncode != 0 or len(listing.stdout.strip().splitlines()) > 1:
        raise OSError(
            f"{source} has an ACL that the backup copy cannot keep; "
            "nothing was changed. Remove it or copy the file by hand first"
        )


def mkdir_no_follow(path: Path, mode: int, *, set_root_owner: bool = False) -> None:
    """Create missing directories along path without traversing symlinks, and
    make each new name durable in the folder that holds it."""
    verify_no_symlink_ancestors(path)
    missing: list[Path] = []
    cur = path
    while cur != Path(cur.anchor):
        try:
            st = os.lstat(cur)
        except FileNotFoundError:
            missing.append(cur)
            cur = cur.parent
            continue
        if stat.S_ISLNK(st.st_mode):
            if is_os_root_symlink(cur):
                break
            raise OSError(f"refusing to traverse symbolic link directory: {cur}")
        if not stat.S_ISDIR(st.st_mode):
            raise OSError(f"path exists and is not a directory: {cur}")
        break
    for directory in reversed(missing):
        os.mkdir(directory, mode)
        if set_root_owner:
            os.chown(directory, 0, 0)
        os.chmod(directory, mode)
        fsync_dir(directory.parent)


def snapshot_plain_file(target: Path) -> dict[str, object]:
    """Read raw bytes and metadata of target without following links."""
    verify_no_symlink_ancestors(target)
    fd = os.open(target, os.O_RDONLY | os.O_NOFOLLOW | getattr(os, "O_NONBLOCK", 0))
    try:
        status = os.fstat(fd)
        if not stat.S_ISREG(status.st_mode) or status.st_nlink != 1:
            raise OSError(f"refusing non-plain identity record: {target}")
        with os.fdopen(fd, "rb") as handle:
            fd = -1
            payload = handle.read()
    finally:
        if fd >= 0:
            os.close(fd)
    return {
        "dev": status.st_dev,
        "ino": status.st_ino,
        "uid": status.st_uid,
        "gid": status.st_gid,
        "mode": stat.S_IMODE(status.st_mode),
        "atime_ns": status.st_atime_ns,
        "mtime_ns": status.st_mtime_ns,
        "sha256": hashlib.sha256(payload).hexdigest(),
        "payload": payload,
    }


def keep_old_state(
    run_dir: Path,
    target: Path,
    names: dict[str, str],
    keep_record: bool,
) -> dict[str, object] | None:
    """Keep the names from before the apply and, when the apply replaces the
    record, a copy of it with its owner and mode, in run_dir, without following
    symbolic links. Returns the backed-up record snapshot when keep_record is True.
    The copy keeps the extended attributes and ACL of the record, or the run
    stops before it writes anything; each new name is synced in its folder."""
    if keep_record:
        refuse_unkept_attributes(target)
    mkdir_no_follow(run_dir, 0o700)
    run_fd = os.open(run_dir, os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | os.O_NOFOLLOW)
    try:
        os.fchmod(run_fd, 0o700)
    finally:
        os.close(run_fd)
    names_file = run_dir / "os-names.txt"
    names_fd = os.open(names_file, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    try:
        with os.fdopen(names_fd, "w", encoding="utf-8") as handle:
            names_fd = -1
            handle.write("".join(f"{key}: {value}\n" for key, value in names.items()))
            handle.flush()
            os.fsync(handle.fileno())
    finally:
        if names_fd >= 0:
            os.close(names_fd)
    fsync_dir(run_dir)
    print(f"KEPT the names from before this run in {names_file}")
    if not keep_record:
        return None
    snap = snapshot_plain_file(target)
    payload = snap["payload"]
    assert isinstance(payload, bytes)
    copy = run_dir / target.relative_to(target.anchor)
    mkdir_no_follow(copy.parent, 0o700)
    dst_fd = os.open(copy, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    try:
        with os.fdopen(dst_fd, "wb") as dst_handle:
            dst_fd = -1
            dst_handle.write(payload)
            dst_handle.flush()
            os.fchmod(dst_handle.fileno(), int(snap["mode"]))  # type: ignore[arg-type]
            os.fsync(dst_handle.fileno())
    finally:
        if dst_fd >= 0:
            os.close(dst_fd)
    os.chown(copy, int(snap["uid"]), int(snap["gid"]), follow_symlinks=False)  # type: ignore[arg-type]
    copy_extended_attributes(target, copy)
    os.utime(copy, ns=(int(snap["atime_ns"]), int(snap["mtime_ns"])), follow_symlinks=False)  # type: ignore[arg-type]
    copy_fd = os.open(copy, os.O_RDONLY | os.O_NOFOLLOW)
    try:
        os.fsync(copy_fd)
    finally:
        os.close(copy_fd)
    fsync_dir(copy.parent)
    print(f"KEPT a copy of {target} (mode {int(snap['mode']):04o}) at {copy}")  # type: ignore[arg-type]
    return snap


def _append_journal_line(journal_path: Path | None, line: str) -> None:
    if journal_path is None:
        return
    existed = journal_path.exists()
    fd = os.open(journal_path, os.O_WRONLY | os.O_CREAT | os.O_APPEND | os.O_NOFOLLOW, 0o600)
    try:
        with os.fdopen(fd, "a", encoding="utf-8") as fh:
            fd = -1
            fh.write(line + "\n")
            fh.flush()
            os.fsync(fh.fileno())
    finally:
        if fd >= 0:
            os.close(fd)
    if not existed:
        dir_fd = os.open(journal_path.parent, os.O_RDONLY)
        try:
            os.fsync(dir_fd)
        finally:
            os.close(dir_fd)


def set_os_names(
    args: argparse.Namespace,
    *,
    journal_path: Path | None = None,
    prior_names: dict[str, str] | None = None,
) -> None:
    if args.platform == "linux":
        steps = [
            ("static hostname", args.hostname, ["hostnamectl", "set-hostname", args.hostname, "--static"]),
            ("transient hostname", args.hostname, ["hostnamectl", "set-hostname", args.hostname, "--transient"]),
            ("pretty name", args.display_name, ["hostnamectl", "set-hostname", args.display_name, "--pretty"]),
        ]
    else:
        steps = [
            ("HostName", args.hostname, ["scutil", "--set", "HostName", args.hostname]),
            ("LocalHostName", args.hostname, ["scutil", "--set", "LocalHostName", args.hostname]),
            ("ComputerName", args.display_name, ["scutil", "--set", "ComputerName", args.display_name]),
        ]
    for key, new_val, cmd in steps:
        live_val = read_single_os_name(args.platform, key)
        if live_val is None:
            _append_journal_line(journal_path, f"unreadable\t{key}\t\t{new_val}")
            raise OSError(f"cannot read current {key} right before changing it")
        # An earlier step can already have set the new value: --static also sets --transient.
        if prior_names is not None and key in prior_names and live_val not in (prior_names[key], new_val):
            _append_journal_line(journal_path, f"changed\t{key}\t{prior_names[key]}\t{live_val}")
            raise OSError(
                f"{key} changed from {prior_names[key]!r} to {live_val!r} right before changing it"
            )
        _append_journal_line(journal_path, f"begin\t{key}\t{live_val}\t{new_val}")
        subprocess.run(cmd, check=True)
        _append_journal_line(journal_path, f"done\t{key}\t{live_val}\t{new_val}")


def linux_hosts_conflicts(new_hostname: str, hosts_path: Path = Path("/etc/hosts")) -> str | None:
    """Return the old short hostname if /etc/hosts still binds it."""
    old_hostname = socket.gethostname().split(".", 1)[0]
    if old_hostname == new_hostname:
        return None
    lines = hosts_path.read_text(encoding="utf-8").splitlines()
    for line in lines:
        tokens = line.split("#", 1)[0].split()
        if old_hostname in tokens[1:]:
            return old_hostname
    return None


def linux_hostname_resolves_locally(hostname: str) -> bool:
    """Return true only when NSS resolves the name to this host or loopback."""
    try:
        resolved = subprocess.run(
            ["getent", "hosts", hostname], check=False, text=True, capture_output=True
        )
        interfaces = subprocess.run(
            ["ip", "-o", "addr", "show"], check=False, text=True, capture_output=True
        )
    except OSError:
        return False
    if resolved.returncode != 0 or interfaces.returncode != 0:
        return False
    try:
        local_addresses = {
            ipaddress.ip_address(fields[fields.index(family) + 1].split("/", 1)[0])
            for line in interfaces.stdout.splitlines()
            for fields in (line.split(),)
            for family in ("inet", "inet6")
            if family in fields
        }
        resolved_addresses = [
            ipaddress.ip_address(line.split()[0])
            for line in resolved.stdout.splitlines()
            if line.split()
        ]
    except (ValueError, IndexError):
        return False
    return bool(resolved_addresses) and any(
        address.is_loopback or address in local_addresses for address in resolved_addresses
    )


REMOTE_ANCESTOR_NAMES = {"sshd", "tailscaled", "mosh-server"}


def remote_login_ancestor_detected() -> bool | None:
    """Detect an SSH/Tailscale/Mosh ancestor even when sudo strips SSH_*.

    Return None when the process chain cannot be inspected. Local-console mode
    treats that as a failure: an unprovable console claim must not authorize a
    hostname change.
    """
    pid = os.getpid()
    seen: set[int] = set()
    for _ in range(128):
        if pid <= 1:
            return False
        if pid in seen:
            return None
        seen.add(pid)
        try:
            if sys.platform.startswith("linux"):
                process_name = Path(f"/proc/{pid}/comm").read_text(encoding="utf-8").strip()
                stat_line = Path(f"/proc/{pid}/stat").read_text(encoding="utf-8")
                closing = stat_line.rfind(")")
                fields = stat_line[closing + 2 :].split() if closing >= 0 else []
                if len(fields) < 2:
                    return None
                parent = int(fields[1])
            elif sys.platform == "darwin":
                result = subprocess.run(
                    ["/bin/ps", "-o", "ppid=", "-o", "comm=", "-p", str(pid)],
                    check=False,
                    text=True,
                    capture_output=True,
                )
                if result.returncode != 0 or not result.stdout.strip():
                    return None
                parent_text, process_name = result.stdout.strip().split(maxsplit=1)
                parent = int(parent_text)
            else:
                return None
        except (OSError, ValueError):
            return None
        if Path(process_name).name.casefold() in REMOTE_ANCESTOR_NAMES:
            return True
        pid = parent
    return None


def connection_context_is_valid(context: str, ssh_source_ip: str | None) -> bool:
    """Verify observable session evidence; the recovery confirmation remains human."""
    reported_fields = os.environ.get("SSH_CONNECTION", "").split(maxsplit=1)
    reported_source = reported_fields[0] if reported_fields else ""
    if context == "local-console":
        if ssh_source_ip is not None or reported_source:
            return False
        return remote_login_ancestor_detected() is False
    if not ssh_source_ip or ssh_source_ip.startswith("-") or any(character.isspace() for character in ssh_source_ip):
        return False
    if reported_source and reported_source != ssh_source_ip:
        return False
    try:
        result = subprocess.run(
            ["tailscale", "whois", ssh_source_ip],
            check=False,
            text=True,
            capture_output=True,
        )
    except OSError:
        return False
    return result.returncode == 0


def atomic_install(
    target: Path,
    content: str,
    *,
    expect_absent: bool = False,
    expected_snapshot: dict[str, object] | None = None,
) -> None:
    verify_no_symlink_ancestors(target.parent)
    try:
        os.lstat(target.parent)
        created = False
    except FileNotFoundError:
        created = True
    if created:
        # Existing ancestors above the newly created folder must already be trusted.
        for ancestor in reversed(target.parent.parents):
            if ancestor == Path(ancestor.anchor):
                continue
            try:
                st = os.lstat(ancestor)
            except FileNotFoundError:
                continue
            if stat.S_ISLNK(st.st_mode) and is_os_root_symlink(ancestor):
                continue
            if not stat.S_ISDIR(st.st_mode):
                raise OSError(f"identity ancestor is not a real directory: {ancestor}")
            if not is_trusted_owner(st.st_uid):
                raise OSError(f"identity ancestor must be owned by root: {ancestor}")
            if st.st_mode & 0o022:
                raise OSError(f"identity ancestor can be written by group or others: {ancestor}")
        mkdir_no_follow(target.parent, 0o755, set_root_owner=True)
    else:
        verify_trusted_directory(target.parent)
    try:
        target_stat = os.lstat(target)
    except FileNotFoundError:
        target_stat = None
    if target_stat is not None:
        if stat.S_ISLNK(target_stat.st_mode) or not stat.S_ISREG(target_stat.st_mode) or target_stat.st_nlink != 1:
            raise OSError(f"refusing to replace non-plain identity record: {target}")
    descriptor, temporary = tempfile.mkstemp(prefix=".identity.", dir=target.parent)
    try:
        with os.fdopen(descriptor, "wb") as handle:
            handle.write(content.encode("utf-8"))
            handle.flush()
            os.fsync(handle.fileno())
        os.chmod(temporary, 0o644)
        os.chown(temporary, 0, 0)
        if expect_absent:
            try:
                os.link(temporary, target)
            except FileExistsError as exc:
                raise OSError(f"identity record appeared before publication: {target}") from exc
            os.unlink(temporary)
        else:
            if expected_snapshot is not None:
                cur = snapshot_plain_file(target)
                for field in ("dev", "ino", "uid", "gid", "mode", "sha256"):
                    if cur[field] != expected_snapshot[field]:
                        raise OSError(
                            f"identity record changed after backup ({field}); refusing to overwrite {target}"
                        )
            os.replace(temporary, target)
        directory = os.open(target.parent, os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | os.O_NOFOLLOW)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
    finally:
        try:
            os.unlink(temporary)
        except FileNotFoundError:
            pass


def main() -> int:
    parser = argparse.ArgumentParser(description="Install the approved local machine identity record.")
    parser.add_argument("--hostname", required=True)
    parser.add_argument("--display-name", required=True)
    parser.add_argument("--uuid", required=True)
    parser.add_argument("--asset-tag", required=True)
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--platform", choices=tuple(TARGETS), required=True)
    parser.add_argument("--role", required=True)
    parser.add_argument("--confirm-recovery-tested", action="store_true")
    parser.add_argument("--connection-context", choices=("local-console", "tailscale-ssh"))
    parser.add_argument("--ssh-source-ip")
    parser.add_argument("--apply", action="store_true")
    args = parser.parse_args()

    if not HOSTNAME.fullmatch(args.hostname):
        parser.error("--hostname must use the managed <namespace>-<class>-<NNN> form")
    if not valid_display_name(args.display_name):
        parser.error("--display-name must be 1-64 trimmed ASCII letters, digits, single spaces, dots, underscores, or hyphens and start with a letter or digit")
    if not valid_uuid4(args.uuid):
        parser.error("--uuid must be a canonical UUIDv4")
    if not re.fullmatch(r"[a-z0-9]{2,8}", args.namespace):
        parser.error("--namespace must be 2-8 lowercase letters/digits")
    if not valid_plain_value(args.asset_tag) or not valid_plain_value(args.role):
        parser.error("--asset-tag and --role must be non-empty trimmed printable values")
    if args.hostname.split("-", 1)[0] != args.namespace:
        parser.error("--namespace must match the hostname prefix")
    content = render(args)
    target = TARGETS[args.platform]
    print(f"Identity target: {target}")
    print(content, end="")
    names = current_os_names(args.platform)
    def fmt_name(val: str | None) -> str:
        if val is None:
            return "(unreadable)"
        return val or "(not set)"
    print("Names now: " + ", ".join(f"{key} {fmt_name(value)}" for key, value in names.items()))
    state, old_record = installed_state(target, content)
    show_record_change(target, state, old_record, content, backup_root=BACKUP_ROOTS[args.platform])
    if state in ("kit", "other") and (record_mode := stat.S_IMODE(target.lstat().st_mode)) != 0o644:
        print(f"SET {target} from mode {record_mode:04o} to 0644")
    if refusal := folder_mode_refusal(target.parent):
        print(f"REFUSE {refusal}")
    if state == "other":
        print(
            f"NOTE {target} has content that this script did not write (custom lines omitted). "
            f"The apply keeps a private copy with its mode under {BACKUP_ROOTS[args.platform]}."
        )
    if not args.apply:
        print("PREVIEW only; apply through the documented staged workflow after review.")
        return 0
    if os.geteuid() != 0:
        print("ERROR: apply requires root", file=sys.stderr)
        return 2
    if actual_platform() != args.platform:
        print(f"ERROR: profile platform is {args.platform}, host is {actual_platform()}", file=sys.stderr)
        return 2
    if not args.confirm_recovery_tested or not args.connection_context:
        print("ERROR: apply requires tested recovery and an explicit connection context", file=sys.stderr)
        return 2
    if not connection_context_is_valid(args.connection_context, args.ssh_source_ip):
        print(
            "ERROR: connection context does not match observable console/SSH/Tailscale session evidence",
            file=sys.stderr,
        )
        return 2
    required_commands = ("hostnamectl", "getent", "ip") if args.platform == "linux" else ("scutil",)
    for required_command in required_commands:
        if shutil.which(required_command) is None:
            print(f"ERROR: required command is unavailable: {required_command}", file=sys.stderr)
            return 2
    try:
        old_hostname = linux_hosts_conflicts(args.hostname) if args.platform == "linux" else None
    except OSError as exc:
        print(f"ERROR: cannot inspect /etc/hosts before hostname change: {exc}", file=sys.stderr)
        return 2
    if old_hostname:
        print(
            f"ERROR: /etc/hosts still maps current hostname {old_hostname!r}; replace only that existing alias "
            f"with {args.hostname!r} in a reviewed privileged change, then rerun identity",
            file=sys.stderr,
        )
        return 2
    failed_names = [key for key, value in names.items() if value is None]
    if failed_names:
        print(
            f"ERROR: cannot read current OS name(s): {', '.join(failed_names)}; "
            "refusing to replace OS names before current values can be recorded",
            file=sys.stderr,
        )
        return 1
    verified_names = {key: value for key, value in names.items() if value is not None}
    # The apply may run as root after a preview as another account: compare again.
    state, _ = installed_state(target, content)
    if state in ("unreadable", "link", "nonregular", "hardlink", "unsafe_link"):
        print(
            f"ERROR: refusing to replace {target} (state={state}); inspect and repair it before rerunning",
            file=sys.stderr,
        )
        return 1
    if refusal := folder_mode_refusal(target.parent):
        print(f"ERROR: {refusal}; nothing was changed", file=sys.stderr)
        return 1
    if state in ("same", "access"):
        try:
            verify_trusted_directory(target.parent)
        except OSError as exc:
            print(f"ERROR: identity directory is not trusted: {exc}", file=sys.stderr)
            return 1
    try:
        run_dir = BACKUP_ROOTS[args.platform] / f"{time.strftime('%Y%m%dT%H%M%SZ', time.gmtime())}-{os.getpid()}"
        if target.parent in run_dir.parents:
            # On a Mac the backups lie in the identity folder. Make a missing
            # one first, so it does not get the private mode of the backups.
            mkdir_no_follow(target.parent, 0o755, set_root_owner=True)
        record_snap = keep_old_state(run_dir, target, verified_names, keep_record=state in ("kit", "other", "access"))
    except OSError as exc:
        print(f"ERROR: the names and the record from before this run could not be kept: {exc}", file=sys.stderr)
        print("RECOVERY: nothing was changed; repair the backup folder, then rerun this phase", file=sys.stderr)
        return 1
    if state != "same":
        try:
            atomic_install(
                target,
                content,
                expect_absent=(state == "new"),
                expected_snapshot=record_snap,
            )
        except OSError as exc:
            print(f"ERROR: local identity record was not installed: {exc}", file=sys.stderr)
            print(
                "RECOVERY: keep console access, repair the target directory or filesystem, "
                "then rerun this phase; no OS naming command was attempted",
                file=sys.stderr,
            )
            return 1
    # Recheck current OS names right before applying naming commands so a
    # concurrent change since preflight is not silently overwritten.
    current_names_now = current_os_names(args.platform)
    if current_names_now != verified_names:
        print(
            "ERROR: current OS names changed or became unreadable before naming commit; "
            "refusing to overwrite OS names",
            file=sys.stderr,
        )
        return 1
    journal_path = run_dir / "naming-journal.tsv"
    try:
        # Install desired identity first. If an OS naming command fails, the
        # durable naming journal records completed steps and prior values for
        # safe recovery or resume.
        set_os_names(args, journal_path=journal_path, prior_names=verified_names)
    except (OSError, subprocess.CalledProcessError) as exc:
        print(f"ERROR: local identity was installed but OS naming did not complete: {exc}", file=sys.stderr)
        print(
            "RECOVERY: keep console access, repair the failed naming command, "
            f"rerun this phase, then run audit; record={target}; journal={journal_path}",
            file=sys.stderr,
        )
        return 1
    if args.platform == "linux" and not linux_hostname_resolves_locally(args.hostname):
        print(
            "ERROR: local identity and OS names were installed, but the new hostname does not resolve "
            "through NSS to a local or loopback address",
            file=sys.stderr,
        )
        print(
            f"RECOVERY: keep console access, repair /etc/hosts or approved local DNS for {args.hostname!r}, "
            "then rerun this phase and audit",
            file=sys.stderr,
        )
        return 1
    if state == "same":
        print(f"PASS kept existing {target} unchanged")
    else:
        print(f"PASS installed {target} as root-owned mode 0644")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
