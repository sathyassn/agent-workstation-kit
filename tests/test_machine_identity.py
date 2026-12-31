#!/usr/bin/env python3

from __future__ import annotations

import importlib.util
import io
import subprocess
import sys
import tempfile
import unittest
from collections.abc import Iterator
from contextlib import contextmanager, redirect_stderr, redirect_stdout
from pathlib import Path
from unittest import mock


ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts/install-machine-identity.py"
SPEC = importlib.util.spec_from_file_location("machine_identity", SCRIPT)
assert SPEC and SPEC.loader
machine_identity = importlib.util.module_from_spec(SPEC)
sys.modules["machine_identity"] = machine_identity
SPEC.loader.exec_module(machine_identity)


@contextmanager
def local_console() -> Iterator[None]:
    """Stand in for a local console, whatever session really runs the tests."""
    with mock.patch.dict(machine_identity.os.environ, {}, clear=True), \
         mock.patch.object(machine_identity, "remote_login_ancestor_detected", return_value=False):
        yield


def owner_only_chain(folder: Path) -> bool:
    """Say whether no folder from / down to folder may be written by group or others."""
    return not any(part.stat().st_mode & 0o022 for part in (folder, *folder.parents))


def private_temporary_directory() -> tempfile.TemporaryDirectory[str]:
    """Make a temporary folder below folders that only their owners may write.

    The install refuses an identity folder below a folder that group or others may
    write. On Linux the system's temporary folder is /tmp (mode 1777), so the tests
    then use target/test-tmp in the checkout, which git ignores.
    """
    base = Path(tempfile.gettempdir())
    if not owner_only_chain(base):
        base = ROOT / "target" / "test-tmp"
        for folder in (base.parent, base):
            if folder.is_symlink():
                raise RuntimeError(f"refusing a link as the test folder: {folder}")
        made_here = not base.exists()
        base.mkdir(mode=0o700, parents=True, exist_ok=True)
        if base.is_symlink() or not base.is_dir():
            raise RuntimeError(f"the test folder is not a real folder: {base}")
        if made_here:
            base.chmod(0o700)
        if not owner_only_chain(base):
            raise RuntimeError(f"no folder for the test that only its owners may write: {base}")
    return tempfile.TemporaryDirectory(dir=base)


@contextmanager
def trusted_test_owner() -> Iterator[None]:
    """Accept both root and the current test user's uid for TemporaryDirectory fixtures."""
    uid = machine_identity.os.getuid()
    with mock.patch.object(machine_identity, "is_trusted_owner", side_effect=lambda owner: owner in (0, uid)):
        yield


@contextmanager
def ancestors_owned_by_root(folder: Path) -> Iterator[None]:
    """Report root as the owner of the folders above folder, and of nothing else."""
    ancestors = {str(parent) for parent in folder.parents}
    real_lstat = machine_identity.os.lstat

    def lstat(path: object, *args: object, **kwargs: object) -> object:
        result = real_lstat(path, *args, **kwargs)
        if machine_identity.os.fspath(path) in ancestors:
            fields = list(result[:10])
            fields[4] = 0
            return machine_identity.os.stat_result(fields)
        return result

    with mock.patch.object(machine_identity.os, "lstat", side_effect=lstat):
        yield


class MachineIdentityTests(unittest.TestCase):
    def command(self, display_name: str) -> list[str]:
        return [
            str(SCRIPT),
            "--hostname", "ac-ws-001",
            "--display-name", display_name,
            "--uuid", "11111111-1111-4111-8111-111111111111",
            "--asset-tag", "AC-1",
            "--namespace", "ac",
            "--platform", "linux",
            "--role", "agent-workstation",
        ]

    def apply_command(self, display_name: str = "Atlas") -> list[str]:
        return [
            "install-machine-identity.py",
            *self.command(display_name)[1:],
            "--confirm-recovery-tested",
            "--connection-context", "local-console",
            "--apply",
        ]

    def test_existing_test_folder_keeps_its_mode(self) -> None:
        with private_temporary_directory() as directory:
            top = Path(directory)
            shared = top / "shared"
            shared.mkdir()
            shared.chmod(0o777)
            kept = top / "target" / "test-tmp"
            kept.mkdir(parents=True)
            kept.chmod(0o755)
            with mock.patch.dict(globals(), {"ROOT": top}), \
                 mock.patch.object(tempfile, "gettempdir", return_value=str(shared)):
                private_temporary_directory().cleanup()
                self.assertEqual(0o755, kept.stat().st_mode & 0o777)
                kept.rmdir()
                private_temporary_directory().cleanup()
                self.assertEqual(0o700, kept.stat().st_mode & 0o777)

    def test_preview_renders_non_secret_identity_without_mutation(self) -> None:
        result = subprocess.run(self.command("Atlas"), check=True, capture_output=True, text=True)
        self.assertIn('display_name = "Atlas"', result.stdout)
        self.assertIn("PREVIEW only", result.stdout)

    def test_control_character_in_display_name_is_rejected(self) -> None:
        result = subprocess.run(self.command("Atlas\n"), check=False, capture_output=True, text=True)
        self.assertEqual(2, result.returncode)
        self.assertIn("--display-name", result.stderr)

    def test_non_v4_uuid_is_rejected(self) -> None:
        command = self.command("Atlas")
        command[command.index("--uuid") + 1] = "not-a-uuid"
        result = subprocess.run(command, check=False, capture_output=True, text=True)
        self.assertEqual(2, result.returncode)
        self.assertIn("--uuid", result.stderr)

    def test_deceptive_and_noncanonical_display_names_are_rejected(self) -> None:
        for value in ("-Atlas", "Atlas ", "Atlas  North", "At\u200blas", "At\u202elas", "Cafe\u0301", "Аtlas"):
            with self.subTest(value=value):
                result = subprocess.run(self.command(value), check=False, capture_output=True, text=True)
                self.assertEqual(2, result.returncode)

    def test_plain_identity_values_cannot_be_parsed_as_options(self) -> None:
        argv = ["install-machine-identity.py", *self.command("Atlas")[1:]]
        index = argv.index("--asset-tag")
        argv[index:index + 2] = ["--asset-tag=--apply"]
        with mock.patch.object(sys, "argv", argv), self.assertRaises(SystemExit) as raised:
            machine_identity.main()
        self.assertEqual(2, raised.exception.code)

    def test_namespace_must_match_hostname(self) -> None:
        command = self.command("Atlas")
        command[command.index("--namespace") + 1] = "zz"
        result = subprocess.run(command, check=False, capture_output=True, text=True)
        self.assertEqual(2, result.returncode)
        self.assertIn("hostname prefix", result.stderr)

    def test_apply_root_and_platform_gates_precede_mutation(self) -> None:
        argv = self.apply_command()
        with mock.patch.object(sys, "argv", argv), \
             mock.patch.object(machine_identity.os, "geteuid", return_value=501), \
             mock.patch.object(machine_identity, "atomic_install") as install:
            self.assertEqual(2, machine_identity.main())
            install.assert_not_called()
        with mock.patch.object(sys, "argv", argv), \
             mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
             mock.patch.object(machine_identity, "actual_platform", return_value="macos"), \
             mock.patch.object(machine_identity, "atomic_install") as install:
            self.assertEqual(2, machine_identity.main())
            install.assert_not_called()

    def test_apply_requires_recovery_and_connection_context_in_installer(self) -> None:
        argv = ["install-machine-identity.py", *self.command("Atlas")[1:], "--apply"]
        with mock.patch.object(sys, "argv", argv), \
             mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
             mock.patch.object(machine_identity, "actual_platform", return_value="linux"), \
             mock.patch.object(machine_identity, "atomic_install") as install:
            self.assertEqual(2, machine_identity.main())
            install.assert_not_called()

    def test_tailscale_connection_context_verifies_reported_peer(self) -> None:
        success = subprocess.CompletedProcess([], 0, "user@example.com\n", "")
        with mock.patch.dict(machine_identity.os.environ, {"SSH_CONNECTION": "100.64.0.10 50000 100.64.0.20 22"}, clear=True), \
             mock.patch.object(machine_identity.subprocess, "run", return_value=success) as run:
            self.assertTrue(machine_identity.connection_context_is_valid("tailscale-ssh", "100.64.0.10"))
            run.assert_called_once_with(
                ["tailscale", "whois", "100.64.0.10"],
                check=False,
                text=True,
                capture_output=True,
            )
            self.assertFalse(machine_identity.connection_context_is_valid("tailscale-ssh", "100.64.0.11"))

    def test_local_console_context_rejects_observable_ssh_session(self) -> None:
        with mock.patch.dict(machine_identity.os.environ, {"SSH_CONNECTION": "100.64.0.10 50000 100.64.0.20 22"}, clear=True):
            self.assertFalse(machine_identity.connection_context_is_valid("local-console", None))

    def test_local_console_rejects_remote_ancestor_after_sudo_strips_environment(self) -> None:
        with mock.patch.dict(machine_identity.os.environ, {}, clear=True), \
             mock.patch.object(machine_identity, "remote_login_ancestor_detected", return_value=True):
            self.assertFalse(machine_identity.connection_context_is_valid("local-console", None))

    def test_local_console_fails_closed_when_ancestry_cannot_be_inspected(self) -> None:
        with mock.patch.dict(machine_identity.os.environ, {}, clear=True), \
             mock.patch.object(machine_identity, "remote_login_ancestor_detected", return_value=None):
            self.assertFalse(machine_identity.connection_context_is_valid("local-console", None))

    def test_local_console_accepts_inspected_non_remote_ancestry(self) -> None:
        with mock.patch.dict(machine_identity.os.environ, {}, clear=True), \
             mock.patch.object(machine_identity, "remote_login_ancestor_detected", return_value=False):
            self.assertTrue(machine_identity.connection_context_is_valid("local-console", None))

    def test_atomic_install_hardens_directory_and_file(self) -> None:
        with self.subTest("permissions"):
            with private_temporary_directory() as directory:
                target = Path(directory) / "identity" / "identity.toml"
                with trusted_test_owner(), mock.patch.object(machine_identity.os, "chown") as chown:
                    machine_identity.atomic_install(target, "schema_version = 1\n")
                self.assertEqual(0o755, target.parent.stat().st_mode & 0o777)
                self.assertEqual(0o644, target.stat().st_mode & 0o777)
                self.assertEqual("schema_version = 1\n", target.read_text())
                self.assertGreaterEqual(chown.call_count, 2)
                self.assertIn(mock.call(target.parent, 0, 0), chown.call_args_list)
                self.assertTrue(any(call.args[1:] == (0, 0) and Path(call.args[0]).parent == target.parent for call in chown.call_args_list))

    def test_missing_platform_command_fails_before_install(self) -> None:
        argv = self.apply_command()
        stderr = io.StringIO()
        with local_console(), \
             mock.patch.object(sys, "argv", argv), \
             mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
             mock.patch.object(machine_identity, "actual_platform", return_value="linux"), \
             mock.patch.object(machine_identity.shutil, "which", return_value=None), \
             mock.patch.object(machine_identity, "atomic_install") as install, redirect_stderr(stderr):
            self.assertEqual(2, machine_identity.main())
            install.assert_not_called()
        self.assertIn("required command is unavailable: hostnamectl", stderr.getvalue())

    def test_manifest_survives_os_naming_failure(self) -> None:
        argv = self.apply_command()
        names = {"static hostname": "old-host", "transient hostname": "old-host", "pretty name": ""}
        with private_temporary_directory() as directory:
            target = Path(directory) / "identity" / "identity.toml"
            with local_console(), trusted_test_owner(), \
                 mock.patch.object(sys, "argv", argv), \
                 mock.patch.dict(machine_identity.TARGETS, {"linux": target}), \
                 mock.patch.dict(machine_identity.BACKUP_ROOTS, {"linux": Path(directory) / "backups"}), \
                 mock.patch.object(machine_identity, "current_os_names", return_value=names), \
                 mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
                 mock.patch.object(machine_identity.os, "chown"), \
                 mock.patch.object(machine_identity, "actual_platform", return_value="linux"), \
                 mock.patch.object(machine_identity.shutil, "which", return_value="/usr/bin/hostnamectl"), \
                 mock.patch.object(machine_identity, "linux_hosts_conflicts", return_value=None), \
                 mock.patch.object(machine_identity, "set_os_names", side_effect=subprocess.CalledProcessError(1, ["hostnamectl"])), \
                 redirect_stderr(io.StringIO()) as stderr:
                self.assertEqual(1, machine_identity.main())
            self.assertIn("local identity was installed but OS naming did not complete", stderr.getvalue())
            self.assertIn("RECOVERY: keep console access, repair the failed naming command", stderr.getvalue())
            self.assertTrue(target.is_file())
            self.assertIn('display_name = "Atlas"', target.read_text(encoding="utf-8"))

    def test_install_failure_does_not_claim_a_record_exists(self) -> None:
        argv = self.apply_command()
        names = {"static hostname": "old-host", "transient hostname": "old-host", "pretty name": ""}
        stderr = io.StringIO()
        with private_temporary_directory() as directory, local_console(), \
             mock.patch.object(sys, "argv", argv), \
             mock.patch.dict(machine_identity.TARGETS, {"linux": Path(directory) / "identity" / "identity.toml"}), \
             mock.patch.dict(machine_identity.BACKUP_ROOTS, {"linux": Path(directory) / "backups"}), \
             mock.patch.object(machine_identity, "current_os_names", return_value=names), \
             mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
             mock.patch.object(machine_identity, "actual_platform", return_value="linux"), \
             mock.patch.object(machine_identity.shutil, "which", return_value="/usr/bin/hostnamectl"), \
             mock.patch.object(machine_identity, "linux_hosts_conflicts", return_value=None), \
             mock.patch.object(machine_identity, "atomic_install", side_effect=OSError("read-only filesystem")), \
             mock.patch.object(machine_identity, "set_os_names") as set_names, redirect_stderr(stderr):
            self.assertEqual(1, machine_identity.main())
            set_names.assert_not_called()
        self.assertIn("record was not installed", stderr.getvalue())
        self.assertIn("no OS naming command was attempted", stderr.getvalue())

    def test_linux_hosts_conflict_is_detected(self) -> None:
        with private_temporary_directory() as directory:
            hosts = Path(directory) / "hosts"
            hosts.write_text("127.0.1.1 old-host old-host.local\n", encoding="utf-8")
            with mock.patch.object(machine_identity.socket, "gethostname", return_value="old-host"):
                self.assertEqual("old-host", machine_identity.linux_hosts_conflicts("ac-ws-001", hosts))

    def test_linux_hosts_conflict_blocks_apply_before_install(self) -> None:
        argv = self.apply_command()
        stderr = io.StringIO()
        with local_console(), \
             mock.patch.object(sys, "argv", argv), \
             mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
             mock.patch.object(machine_identity, "actual_platform", return_value="linux"), \
             mock.patch.object(machine_identity.shutil, "which", return_value="/usr/bin/hostnamectl"), \
             mock.patch.object(machine_identity, "linux_hosts_conflicts", return_value="old-host"), \
             mock.patch.object(machine_identity, "atomic_install") as install, redirect_stderr(stderr):
            self.assertEqual(2, machine_identity.main())
            install.assert_not_called()
        self.assertIn("old-host", stderr.getvalue())

    def test_linux_sets_static_transient_and_pretty_names(self) -> None:
        args = mock.Mock(platform="linux", hostname="ac-ws-001", display_name="Atlas")
        with mock.patch.object(
            machine_identity.subprocess,
            "run",
            return_value=subprocess.CompletedProcess([], 0, "old-host\n", ""),
        ) as run:
            machine_identity.set_os_names(args)
        self.assertEqual(
            [
                mock.call(["hostnamectl", "hostname", "--static"], check=False, text=True, capture_output=True),
                mock.call(["hostnamectl", "set-hostname", "ac-ws-001", "--static"], check=True),
                mock.call(["hostnamectl", "hostname", "--transient"], check=False, text=True, capture_output=True),
                mock.call(["hostnamectl", "set-hostname", "ac-ws-001", "--transient"], check=True),
                mock.call(["hostnamectl", "hostname", "--pretty"], check=False, text=True, capture_output=True),
                mock.call(["hostnamectl", "set-hostname", "Atlas", "--pretty"], check=True),
            ],
            run.call_args_list,
        )

    def test_linux_resolution_accepts_local_and_rejects_foreign_addresses(self) -> None:
        local = subprocess.CompletedProcess([], 0, "192.0.2.10 ac-ws-001\n", "")
        foreign = subprocess.CompletedProcess([], 0, "203.0.113.77 ac-ws-001.example\n", "")
        interfaces = subprocess.CompletedProcess(
            [], 0, "2: eth0    inet 192.0.2.10/24 brd 192.0.2.255 scope global eth0\n", ""
        )
        with mock.patch.object(machine_identity.subprocess, "run", side_effect=(local, interfaces)):
            self.assertTrue(machine_identity.linux_hostname_resolves_locally("ac-ws-001"))
        with mock.patch.object(machine_identity.subprocess, "run", side_effect=(foreign, interfaces)):
            self.assertFalse(machine_identity.linux_hostname_resolves_locally("ac-ws-001"))

    def test_post_rename_resolution_failure_returns_recovery_status(self) -> None:
        argv = self.apply_command()
        names = {"static hostname": "old-host", "transient hostname": "old-host", "pretty name": ""}
        with private_temporary_directory() as directory:
            target = Path(directory) / "identity" / "identity.toml"
            with local_console(), trusted_test_owner(), \
                 mock.patch.object(sys, "argv", argv), \
                 mock.patch.dict(machine_identity.TARGETS, {"linux": target}), \
                 mock.patch.dict(machine_identity.BACKUP_ROOTS, {"linux": Path(directory) / "backups"}), \
                 mock.patch.object(machine_identity, "current_os_names", return_value=names), \
                 mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
                 mock.patch.object(machine_identity.os, "chown"), \
                 mock.patch.object(machine_identity, "actual_platform", return_value="linux"), \
                 mock.patch.object(machine_identity.shutil, "which", return_value="/usr/bin/tool"), \
                 mock.patch.object(machine_identity, "linux_hosts_conflicts", return_value=None), \
                 mock.patch.object(machine_identity, "set_os_names"), \
                 mock.patch.object(machine_identity, "linux_hostname_resolves_locally", return_value=False), \
                 redirect_stderr(io.StringIO()) as stderr:
                self.assertEqual(1, machine_identity.main())
            self.assertIn("the new hostname does not resolve", stderr.getvalue())
            self.assertIn("RECOVERY: keep console access, repair /etc/hosts", stderr.getvalue())
            self.assertTrue(target.is_file())

    # A10: the old names and the old record are shown and kept; an edited
    # record is kept with its mode and replaced, without a stop.

    def record(self, display_name: str) -> str:
        args = mock.Mock(
            hostname="ac-ws-001", display_name=display_name, uuid="11111111-1111-4111-8111-111111111111",
            asset_tag="AC-1", namespace="ac", platform="linux", role="agent-workstation",
        )
        return machine_identity.render(args)

    def test_kit_record_is_recognised_and_an_edit_is_not(self) -> None:
        text = self.record("Atlas")
        self.assertEqual("Atlas", machine_identity.kit_record_values(text)["display_name"])
        self.assertIsNone(machine_identity.kit_record_values(text + "# a note of a person\n"))
        self.assertIsNone(machine_identity.kit_record_values(text.replace("schema_version = 1", "schema_version = 2")))
        quoted = self.record('At"las')
        self.assertEqual('At"las', machine_identity.kit_record_values(quoted)["display_name"])

    def test_record_state_tells_new_same_kit_and_other(self) -> None:
        with private_temporary_directory() as directory:
            target = Path(directory) / "identity.toml"
            content = self.record("Atlas")
            self.assertEqual("new", machine_identity.record_state(target, content)[0])
            target.write_text(content, encoding="utf-8")
            self.assertEqual("same", machine_identity.record_state(target, content)[0])
            target.write_text(self.record("Borealis"), encoding="utf-8")
            self.assertEqual("kit", machine_identity.record_state(target, content)[0])
            target.write_text(self.record("Borealis") + "# kept for the audit\n", encoding="utf-8")
            self.assertEqual("other", machine_identity.record_state(target, content)[0])

    def snapshot(self, top: Path) -> dict[str, tuple[int, bytes]]:
        seen = {}
        for path in sorted(top.rglob("*")):
            status = path.lstat()
            seen[str(path)] = (status.st_mode, path.read_bytes() if path.is_file() else b"")
        return seen

    def test_preview_shows_old_names_and_difference_and_changes_nothing(self) -> None:
        argv = ["install-machine-identity.py", *self.command("Atlas")[1:]]
        names = {"static hostname": "old-host", "transient hostname": "old-host", "pretty name": "Old"}
        stdout = io.StringIO()
        with private_temporary_directory() as directory:
            top = Path(directory)
            target = top / "identity" / "identity.toml"
            target.parent.mkdir(mode=0o750)
            target.write_text(self.record("Borealis") + "# kept for the audit\n", encoding="utf-8")
            target.chmod(0o640)
            before = self.snapshot(top)
            with mock.patch.object(sys, "argv", argv), \
                 mock.patch.dict(machine_identity.TARGETS, {"linux": target}), \
                 mock.patch.dict(machine_identity.BACKUP_ROOTS, {"linux": top / "backups"}), \
                 mock.patch.object(machine_identity, "current_os_names", return_value=names), \
                 redirect_stdout(stdout):
                self.assertEqual(0, machine_identity.main())
            self.assertEqual(before, self.snapshot(top))
        text = stdout.getvalue()
        self.assertIn("Names now: static hostname old-host, transient hostname old-host, pretty name Old", text)
        self.assertNotIn("Borealis", text)
        self.assertIn('+display_name = "Atlas"', text)
        self.assertIn("NOTE", text)
        self.assertIn("identity.toml from mode 0640 to 0644", text)
        self.assertRegex(text, "REFUSE .*/identity has mode 0750")
        self.assertIn("PREVIEW only", text)

    def test_apply_keeps_old_names_and_edited_record_with_its_mode(self) -> None:
        argv = self.apply_command()
        names = {"static hostname": "old-host", "transient hostname": "old-host", "pretty name": "Old"}
        edited = self.record("Borealis") + "# kept for the audit\n"
        with private_temporary_directory() as directory:
            top = Path(directory)
            target = top / "identity" / "identity.toml"
            target.parent.mkdir()
            target.parent.chmod(0o755)
            target.write_text(edited, encoding="utf-8")
            target.chmod(0o640)
            with local_console(), trusted_test_owner(), \
                 mock.patch.object(sys, "argv", argv), \
                 mock.patch.dict(machine_identity.TARGETS, {"linux": target}), \
                 mock.patch.dict(machine_identity.BACKUP_ROOTS, {"linux": top / "backups"}), \
                 mock.patch.object(machine_identity, "current_os_names", return_value=names), \
                 mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
                 mock.patch.object(machine_identity.os, "chown") as chown, \
                 mock.patch.object(machine_identity, "actual_platform", return_value="linux"), \
                 mock.patch.object(machine_identity.shutil, "which", return_value="/usr/bin/tool"), \
                 mock.patch.object(machine_identity, "linux_hosts_conflicts", return_value=None), \
                 mock.patch.object(machine_identity, "set_os_names"), \
                 mock.patch.object(machine_identity, "linux_hostname_resolves_locally", return_value=True), \
                 redirect_stderr(io.StringIO()):
                self.assertEqual(0, machine_identity.main())
            self.assertIn('display_name = "Atlas"', target.read_text(encoding="utf-8"))
            self.assertEqual(0o755, target.parent.stat().st_mode & 0o777)
            self.assertNotIn(mock.call(target.parent, 0, 0), chown.call_args_list)
            runs = list((top / "backups").iterdir())
            self.assertEqual(1, len(runs))
            copy = runs[0] / target.relative_to(target.anchor)
            self.assertEqual(edited, copy.read_text(encoding="utf-8"))
            self.assertEqual(0o640, copy.stat().st_mode & 0o777)
            self.assertIn("static hostname: old-host", (runs[0] / "os-names.txt").read_text(encoding="utf-8"))

    def test_atomic_install_refuses_a_folder_that_others_can_write(self) -> None:
        with private_temporary_directory() as directory:
            target = Path(directory) / "identity" / "identity.toml"
            target.parent.mkdir()
            target.parent.chmod(0o777)
            with trusted_test_owner(), mock.patch.object(machine_identity.os, "chown"), \
                 self.assertRaisesRegex(OSError, "identity directory can be written by group or others"):
                machine_identity.atomic_install(target, "schema_version = 1\n")
            self.assertFalse(target.exists())
            self.assertEqual(0o777, target.parent.stat().st_mode & 0o777)

    # Point 10: unreadable record is refused without replacing; equal record is
    # left alone without replacing; CRLF is not treated as equal.
    def test_apply_refuses_unreadable_record_without_replacing(self) -> None:
        argv = self.apply_command()
        names = {"static hostname": "old-host", "transient hostname": "old-host", "pretty name": "Old"}
        with private_temporary_directory() as directory:
            top = Path(directory)
            target = top / "identity" / "identity.toml"
            target.parent.mkdir(mode=0o750)
            target.write_text("original-unreadable\n", encoding="utf-8")
            with local_console(), trusted_test_owner(), \
                 mock.patch.object(sys, "argv", argv), \
                 mock.patch.dict(machine_identity.TARGETS, {"linux": target}), \
                 mock.patch.dict(machine_identity.BACKUP_ROOTS, {"linux": top / "backups"}), \
                 mock.patch.object(machine_identity, "current_os_names", return_value=names), \
                 mock.patch.object(machine_identity, "record_state", return_value=("unreadable", None)), \
                 mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
                 mock.patch.object(machine_identity, "actual_platform", return_value="linux"), \
                 mock.patch.object(machine_identity.shutil, "which", return_value="/usr/bin/tool"), \
                 mock.patch.object(machine_identity, "linux_hosts_conflicts", return_value=None), \
                 mock.patch.object(machine_identity, "atomic_install") as install, \
                 mock.patch.object(machine_identity, "set_os_names") as set_names, \
                 redirect_stderr(io.StringIO()) as stderr:
                self.assertEqual(1, machine_identity.main())
            self.assertIn("(state=unreadable)", stderr.getvalue())
            install.assert_not_called()
            set_names.assert_not_called()
            self.assertEqual("original-unreadable\n", target.read_text(encoding="utf-8"))

    def test_apply_leaves_exact_matching_record_alone_and_treats_crlf_as_different(self) -> None:
        content = self.record("Atlas")
        with private_temporary_directory() as directory:
            top = Path(directory)
            target = top / "identity" / "identity.toml"
            target.parent.mkdir(mode=0o750)
            target.write_bytes(content.replace("\n", "\r\n").encode("utf-8"))
            self.assertEqual("other", machine_identity.record_state(target, content)[0])

            target.write_bytes(content.encode("utf-8"))
            target.chmod(0o644)
            target.parent.chmod(0o755)
            orig_ino = target.stat().st_ino
            argv = self.apply_command()
            names = {"static hostname": "old-host", "transient hostname": "old-host", "pretty name": "Old"}
            with local_console(), trusted_test_owner(), \
                 mock.patch.object(sys, "argv", argv), \
                 mock.patch.dict(machine_identity.TARGETS, {"linux": target}), \
                 mock.patch.dict(machine_identity.BACKUP_ROOTS, {"linux": top / "backups"}), \
                 mock.patch.object(machine_identity, "current_os_names", return_value=names), \
                 mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
                 mock.patch.object(machine_identity, "actual_platform", return_value="linux"), \
                 mock.patch.object(machine_identity.shutil, "which", return_value="/usr/bin/tool"), \
                 mock.patch.object(machine_identity, "linux_hosts_conflicts", return_value=None), \
                 mock.patch.object(machine_identity, "set_os_names"), \
                 mock.patch.object(machine_identity, "linux_hostname_resolves_locally", return_value=True):
                self.assertEqual(0, machine_identity.main())
            self.assertEqual(orig_ino, target.stat().st_ino)
            self.assertEqual(0o644, target.stat().st_mode & 0o777)

    def test_apply_never_changes_the_mode_of_an_existing_folder(self) -> None:
        names = {"static hostname": "old-host", "transient hostname": "old-host", "pretty name": "Old"}
        for folder_mode in (0o700, 0o750):
            for old_record in (None, self.record("Atlas"), self.record("Borealis")):
                with self.subTest(folder=oct(folder_mode), old_record=old_record), \
                     private_temporary_directory() as directory:
                    top = Path(directory)
                    target = top / "identity" / "identity.toml"
                    target.parent.mkdir()
                    (target.parent / "private.txt").write_text("of a person\n", encoding="utf-8")
                    if old_record is not None:
                        target.write_text(old_record, encoding="utf-8")
                        target.chmod(0o644)
                    target.parent.chmod(folder_mode)
                    before = self.snapshot(top)
                    with local_console(), trusted_test_owner(), \
                         mock.patch.object(sys, "argv", self.apply_command()), \
                         mock.patch.dict(machine_identity.TARGETS, {"linux": target}), \
                         mock.patch.dict(machine_identity.BACKUP_ROOTS, {"linux": top / "backups"}), \
                         mock.patch.object(machine_identity, "current_os_names", return_value=names), \
                         mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
                         mock.patch.object(machine_identity.os, "chown"), \
                         mock.patch.object(machine_identity, "actual_platform", return_value="linux"), \
                         mock.patch.object(machine_identity.shutil, "which", return_value="/usr/bin/tool"), \
                         mock.patch.object(machine_identity, "linux_hosts_conflicts", return_value=None), \
                         mock.patch.object(machine_identity, "set_os_names") as set_names, \
                         mock.patch.object(machine_identity, "linux_hostname_resolves_locally", return_value=True), \
                         redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()) as stderr:
                        self.assertEqual(1, machine_identity.main())
                    set_names.assert_not_called()
                    self.assertEqual(before, self.snapshot(top))
                    self.assertIn(f"ERROR: {target.parent} has mode {folder_mode:04o}", stderr.getvalue())

    def test_new_folder_that_also_holds_the_backups_gets_its_own_mode(self) -> None:
        # On a Mac the backups lie in the identity folder.
        names = {"static hostname": "old-host", "transient hostname": "old-host", "pretty name": "Old"}
        with private_temporary_directory() as directory:
            target = Path(directory) / "identity" / "identity.toml"
            backups = target.parent / "backups"
            with local_console(), trusted_test_owner(), \
                 mock.patch.object(sys, "argv", self.apply_command()), \
                 mock.patch.dict(machine_identity.TARGETS, {"linux": target}), \
                 mock.patch.dict(machine_identity.BACKUP_ROOTS, {"linux": backups}), \
                 mock.patch.object(machine_identity, "current_os_names", return_value=names), \
                 mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
                 mock.patch.object(machine_identity.os, "chown"), \
                 mock.patch.object(machine_identity, "actual_platform", return_value="linux"), \
                 mock.patch.object(machine_identity.shutil, "which", return_value="/usr/bin/tool"), \
                 mock.patch.object(machine_identity, "linux_hosts_conflicts", return_value=None), \
                 mock.patch.object(machine_identity, "set_os_names"), \
                 mock.patch.object(machine_identity, "linux_hostname_resolves_locally", return_value=True), \
                 redirect_stdout(io.StringIO()):
                self.assertEqual(0, machine_identity.main())
            self.assertEqual(0o755, target.parent.stat().st_mode & 0o777)
            self.assertEqual(0o700, backups.stat().st_mode & 0o777)

    def test_apply_repairs_owner_and_mode_of_a_matching_record(self) -> None:
        content = self.record("Atlas")
        names = {"static hostname": "old-host", "transient hostname": "old-host", "pretty name": "Old"}
        for record_mode in (0o600, 0o666):
            with self.subTest(record=oct(record_mode)), private_temporary_directory() as directory:
                top = Path(directory)
                target = top / "identity" / "identity.toml"
                target.parent.mkdir()
                target.write_text(content, encoding="utf-8")
                target.chmod(record_mode)
                target.parent.chmod(0o755)
                with local_console(), trusted_test_owner(), \
                     mock.patch.object(sys, "argv", self.apply_command()), \
                     mock.patch.dict(machine_identity.TARGETS, {"linux": target}), \
                     mock.patch.dict(machine_identity.BACKUP_ROOTS, {"linux": top / "backups"}), \
                     mock.patch.object(machine_identity, "current_os_names", return_value=names), \
                     mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
                     mock.patch.object(machine_identity.os, "chown") as chown, \
                     mock.patch.object(machine_identity, "actual_platform", return_value="linux"), \
                     mock.patch.object(machine_identity.shutil, "which", return_value="/usr/bin/tool"), \
                     mock.patch.object(machine_identity, "linux_hosts_conflicts", return_value=None), \
                     mock.patch.object(machine_identity, "set_os_names"), \
                     mock.patch.object(machine_identity, "linux_hostname_resolves_locally", return_value=True), \
                     redirect_stdout(io.StringIO()) as stdout:
                    self.assertEqual(0, machine_identity.main())
                self.assertEqual(0o644, target.stat().st_mode & 0o777)
                self.assertEqual(0o755, target.parent.stat().st_mode & 0o777)
                self.assertTrue(any(call.args[1:] == (0, 0) for call in chown.call_args_list))
                self.assertIn(f"REPLACE {target}: the content is the same", stdout.getvalue())

    def test_matching_record_of_another_owner_is_not_the_same(self) -> None:
        if machine_identity.os.getuid() == 0:
            self.skipTest("requires a non-root runner to own the record")
        with private_temporary_directory() as directory:
            target = Path(directory) / "identity" / "identity.toml"
            target.parent.mkdir()
            target.parent.chmod(0o755)
            target.write_text(self.record("Atlas"), encoding="utf-8")
            target.chmod(0o644)
            self.assertEqual("access", machine_identity.installed_state(target, self.record("Atlas"))[0])
            with trusted_test_owner():
                self.assertEqual("same", machine_identity.installed_state(target, self.record("Atlas"))[0])

    # Point 11: directory must belong to root (even if mode 0700), and links are
    # never followed when inspecting, backing up, or installing.
    def test_atomic_install_refuses_non_root_owned_0700_directory(self) -> None:
        if machine_identity.os.getuid() == 0:
            self.skipTest("requires non-root runner to create a non-root directory")
        with private_temporary_directory() as directory:
            target = Path(directory) / "identity" / "identity.toml"
            target.parent.mkdir(mode=0o700)
            target.parent.chmod(0o700)
            with ancestors_owned_by_root(target.parent), \
                 self.assertRaisesRegex(OSError, "identity directory must be owned by root"):
                machine_identity.atomic_install(target, "schema_version = 1\n")
            self.assertFalse(target.exists())

    def test_no_link_followed_in_record_state_backup_or_install(self) -> None:
        with private_temporary_directory() as directory:
            top = Path(directory)
            secret = top / "secret.txt"
            secret.write_text("PRIVATE_DATA\n", encoding="utf-8")
            linked_record = top / "identity.toml"
            linked_record.symlink_to(secret)
            self.assertEqual(("link", None), machine_identity.record_state(linked_record, self.record("Atlas")))
            with self.assertRaisesRegex(OSError, "symbolic link"):
                machine_identity.keep_old_state(top / "backups" / "run1", linked_record, {"HostName": "a"}, keep_record=True)
            with trusted_test_owner(), mock.patch.object(machine_identity.os, "chown"), \
                 self.assertRaisesRegex(OSError, "refusing to replace non-plain identity record"):
                machine_identity.atomic_install(linked_record, self.record("Atlas"))
            self.assertEqual("PRIVATE_DATA\n", secret.read_text(encoding="utf-8"))

            real_dir = top / "real"
            real_dir.mkdir(mode=0o750)
            linked_dir = top / "linked-dir"
            linked_dir.symlink_to(real_dir)
            self.assertEqual(("unsafe_link", None), machine_identity.record_state(linked_dir / "identity.toml", self.record("Atlas")))
            with trusted_test_owner(), mock.patch.object(machine_identity.os, "chown"), \
                 self.assertRaisesRegex(OSError, "symbolic link|Not a directory"):
                machine_identity.atomic_install(linked_dir / "identity.toml", self.record("Atlas"))

    # Point 12: name only the known identity fields that differ, never an old
    # value or a custom line of a record that the kit did not write.
    def test_preview_omits_custom_user_lines_and_shows_only_known_fields(self) -> None:
        argv = ["install-machine-identity.py", *self.command("Atlas")[1:]]
        names = {"static hostname": "old-host", "transient hostname": "old-host", "pretty name": "Old"}
        stdout = io.StringIO()
        with private_temporary_directory() as directory:
            top = Path(directory)
            target = top / "identity" / "identity.toml"
            target.parent.mkdir(mode=0o750)
            target.write_text(
                self.record("Borealis") + '# SECRET_OWNER_NOTE=do-not-print\ncustom_secret = "xyz"\n',
                encoding="utf-8",
            )
            with mock.patch.object(sys, "argv", argv), \
                 mock.patch.dict(machine_identity.TARGETS, {"linux": target}), \
                 mock.patch.dict(machine_identity.BACKUP_ROOTS, {"linux": top / "backups"}), \
                 mock.patch.object(machine_identity, "current_os_names", return_value=names), \
                 redirect_stdout(stdout):
                self.assertEqual(0, machine_identity.main())
        text = stdout.getvalue()
        self.assertNotIn("Borealis", text)
        self.assertIn('+display_name = "Atlas"', text)
        self.assertNotIn("SECRET_OWNER_NOTE", text)
        self.assertNotIn("custom_secret", text)
        self.assertIn("backups", text)

    # Point 13: failed OS name query is distinguished from unset and stops apply.
    def test_current_os_names_distinguishes_unset_from_query_failure(self) -> None:
        with mock.patch.object(
            machine_identity.subprocess,
            "run",
            side_effect=[
                subprocess.CompletedProcess([], 0, "my-host\n", ""),
                subprocess.CompletedProcess([], 0, "", ""),
                subprocess.CompletedProcess([], 1, "", "dbus error\n"),
            ],
        ):
            res = machine_identity.current_os_names("linux")
        self.assertEqual({"static hostname": "my-host", "transient hostname": "", "pretty name": None}, res)

        with mock.patch.object(
            machine_identity.subprocess,
            "run",
            side_effect=[
                subprocess.CompletedProcess([], 1, "", "HostName: not set\n"),
                subprocess.CompletedProcess([], 0, "mac-local\n", ""),
                subprocess.CompletedProcess([], 1, "", "scutil error\n"),
            ],
        ):
            res_mac = machine_identity.current_os_names("macos")
        self.assertEqual({"HostName": "", "LocalHostName": "mac-local", "ComputerName": None}, res_mac)

    def test_apply_stops_when_current_os_name_query_fails(self) -> None:
        argv = self.apply_command()
        stderr = io.StringIO()
        stdout = io.StringIO()
        failed_names = {"static hostname": "old-host", "transient hostname": None, "pretty name": ""}
        with private_temporary_directory() as directory:
            top = Path(directory)
            target = top / "identity" / "identity.toml"
            with local_console(), trusted_test_owner(), \
                 mock.patch.object(sys, "argv", argv), \
                 mock.patch.dict(machine_identity.TARGETS, {"linux": target}), \
                 mock.patch.dict(machine_identity.BACKUP_ROOTS, {"linux": top / "backups"}), \
                 mock.patch.object(machine_identity, "current_os_names", return_value=failed_names), \
                 mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
                 mock.patch.object(machine_identity, "actual_platform", return_value="linux"), \
                 mock.patch.object(machine_identity.shutil, "which", return_value="/usr/bin/tool"), \
                 mock.patch.object(machine_identity, "linux_hosts_conflicts", return_value=None), \
                 mock.patch.object(machine_identity, "atomic_install") as install, \
                 mock.patch.object(machine_identity, "set_os_names") as set_names, \
                 redirect_stdout(stdout), redirect_stderr(stderr):
                self.assertEqual(1, machine_identity.main())
            install.assert_not_called()
            set_names.assert_not_called()
        self.assertIn("(unreadable)", stdout.getvalue())
        self.assertIn("transient hostname", stderr.getvalue())

    # Point 7c: recheck backed-up record and prior names at commit, publish new
    # record no-clobber, and journal each naming step.
    def test_atomic_install_refuses_record_changed_after_backup_and_appeared_new_file(self) -> None:
        with private_temporary_directory() as directory:
            top = Path(directory)
            target = top / "identity" / "identity.toml"
            target.parent.mkdir(mode=0o750)
            target.write_text(self.record("Borealis"), encoding="utf-8")
            snap = machine_identity.keep_old_state(top / "backups" / "r1", target, {"HostName": "a"}, keep_record=True)
            assert snap is not None
            # Edit record after backup -> atomic_install must refuse without overwriting.
            edited = self.record("Borealis") + "# edited after backup\n"
            target.write_text(edited, encoding="utf-8")
            with trusted_test_owner(), mock.patch.object(machine_identity.os, "chown"), \
                 self.assertRaisesRegex(OSError, "identity record changed after backup"):
                machine_identity.atomic_install(target, self.record("Atlas"), expected_snapshot=snap)
            self.assertEqual(edited, target.read_text(encoding="utf-8"))

            # Absent target appearing before publication -> no-clobber link refuses.
            new_target = top / "identity" / "fresh.toml"
            new_target.write_text("# appeared concurrently\n", encoding="utf-8")
            with trusted_test_owner(), mock.patch.object(machine_identity.os, "chown"), \
                 self.assertRaisesRegex(OSError, "identity record appeared before publication"):
                machine_identity.atomic_install(new_target, self.record("Atlas"), expect_absent=True)
            self.assertEqual("# appeared concurrently\n", new_target.read_text(encoding="utf-8"))

    def test_keep_old_state_syncs_folders_and_keeps_extended_attributes(self) -> None:
        with private_temporary_directory() as directory:
            top = Path(directory)
            target = top / "identity" / "identity.toml"
            target.parent.mkdir(mode=0o750)
            target.write_text(self.record("Borealis"), encoding="utf-8")
            run_dir = top / "backups" / "r1"
            copy = run_dir / target.relative_to(target.anchor)
            synced: list[Path] = []
            real_sync = machine_identity.fsync_dir

            def record_sync(path: Path) -> None:
                synced.append(Path(path))
                real_sync(path)

            with mock.patch.object(machine_identity, "fsync_dir", side_effect=record_sync):
                machine_identity.keep_old_state(run_dir, target, {"HostName": "a"}, keep_record=True)
            for folder in (top, top / "backups", run_dir, copy.parent):
                self.assertIn(folder, synced)

            marked = top / "identity" / "marked.toml"
            marked.write_text(self.record("Borealis"), encoding="utf-8")
            if hasattr(machine_identity.os, "setxattr"):
                try:
                    machine_identity.os.setxattr(marked, "user.kit-test", b"kept")
                except OSError:
                    self.skipTest("this file system keeps no user attributes")
                machine_identity.keep_old_state(top / "backups" / "r2", marked, {"HostName": "a"}, keep_record=True)
                kept = top / "backups" / "r2" / marked.relative_to(marked.anchor)
                self.assertEqual(b"kept", machine_identity.os.getxattr(kept, "user.kit-test"))
            else:
                subprocess.run(["/usr/bin/xattr", "-w", "user.kit-test", "kept", str(marked)], check=True)
                machine_identity.keep_old_state(top / "backups" / "r2", marked, {"HostName": "a"}, keep_record=True)
                kept = top / "backups" / "r2" / marked.relative_to(marked.anchor)
                read = subprocess.run(
                    ["/usr/bin/xattr", "-p", "user.kit-test", str(kept)], capture_output=True, text=True, check=False
                )
                self.assertEqual("kept", read.stdout.strip())
                # An ACL cannot go over: the run stops before it writes anything.
                subprocess.run(["/bin/chmod", "+a", "everyone deny delete", str(marked)], check=True)
                try:
                    r3 = top / "backups" / "r3"
                    with self.assertRaisesRegex(OSError, "ACL"):
                        machine_identity.keep_old_state(r3, marked, {"HostName": "a"}, keep_record=True)
                    self.assertFalse(r3.exists())
                finally:
                    subprocess.run(["/bin/chmod", "-N", str(marked)], check=True)

    def test_apply_rechecks_prior_names_and_journals_each_naming_step(self) -> None:
        argv = self.apply_command()
        old_names = {"static hostname": "old-host", "transient hostname": "old-host", "pretty name": "Old"}
        changed_names = {"static hostname": "other-host", "transient hostname": "old-host", "pretty name": "Old"}
        # If OS names changed between preflight and naming commit, stop before set_os_names.
        with private_temporary_directory() as directory:
            top = Path(directory)
            target = top / "identity" / "identity.toml"
            with local_console(), trusted_test_owner(), \
                 mock.patch.object(sys, "argv", argv), \
                 mock.patch.dict(machine_identity.TARGETS, {"linux": target}), \
                 mock.patch.dict(machine_identity.BACKUP_ROOTS, {"linux": top / "backups"}), \
                 mock.patch.object(machine_identity, "current_os_names", side_effect=[old_names, changed_names]), \
                 mock.patch.object(machine_identity.os, "geteuid", return_value=0), \
                 mock.patch.object(machine_identity.os, "chown"), \
                 mock.patch.object(machine_identity, "actual_platform", return_value="linux"), \
                 mock.patch.object(machine_identity.shutil, "which", return_value="/usr/bin/tool"), \
                 mock.patch.object(machine_identity, "linux_hosts_conflicts", return_value=None), \
                 mock.patch.object(machine_identity, "set_os_names") as set_names, \
                 redirect_stderr(io.StringIO()) as stderr:
                self.assertEqual(1, machine_identity.main())
            self.assertIn("current OS names changed or became unreadable before naming commit", stderr.getvalue())
            set_names.assert_not_called()

        # Naming journal records begin/done per step and survives failure at step 2.
        with private_temporary_directory() as directory:
            top = Path(directory)
            journal = top / "naming-journal.tsv"
            args = mock.Mock(platform="linux", hostname="ac-ws-001", display_name="Atlas")
            with mock.patch.object(
                machine_identity,
                "read_single_os_name",
                side_effect=lambda _plat, key: old_names[key],
            ), mock.patch.object(
                machine_identity.subprocess,
                "run",
                side_effect=[None, subprocess.CalledProcessError(1, ["hostnamectl"])],
            ), self.assertRaises(subprocess.CalledProcessError):
                machine_identity.set_os_names(args, journal_path=journal, prior_names=old_names)
            lines = journal.read_text(encoding="utf-8").splitlines()
            self.assertEqual(
                [
                    "begin\tstatic hostname\told-host" + "\t" + "ac-ws-001",
                    "done\tstatic hostname\told-host" + "\t" + "ac-ws-001",
                    "begin\ttransient hostname\told-host" + "\t" + "ac-ws-001",
                ],
                lines,
            )

    def test_set_os_names_accepts_the_transient_name_that_its_static_step_set(self) -> None:
        # hostnamectl set-hostname --static also sets the transient name.
        old_names = {"static hostname": "old-host", "transient hostname": "old-host", "pretty name": "Old"}
        args = mock.Mock(platform="linux", hostname="ac-ws-001", display_name="Atlas")
        live = {"--static": "old-host", "--transient": "old-host", "--pretty": "Old"}

        def fake_hostnamectl(cmd, **_kwargs):
            if cmd[:2] == ["hostnamectl", "hostname"]:
                return subprocess.CompletedProcess(cmd, 0, live[cmd[2]] + "\n", "")
            self.assertEqual(["hostnamectl", "set-hostname"], cmd[:2])
            live[cmd[3]] = cmd[2]
            if cmd[3] == "--static":
                live["--transient"] = cmd[2]
            return subprocess.CompletedProcess(cmd, 0, "", "")

        with mock.patch.object(machine_identity.subprocess, "run", side_effect=fake_hostnamectl):
            machine_identity.set_os_names(args, prior_names=old_names)
        self.assertEqual({"--static": "ac-ws-001", "--transient": "ac-ws-001", "--pretty": "Atlas"}, live)

    def test_set_os_names_stops_on_edit_between_commands(self) -> None:
        # Final point 6: check and save each name right before changing it; an
        # edit to transient hostname between step 1 and step 2 stops before step 2.
        old_names = {"static hostname": "old-host", "transient hostname": "old-host", "pretty name": "Old"}
        args = mock.Mock(platform="linux", hostname="ac-ws-001", display_name="Atlas")
        live = dict(old_names)
        set_calls: list[list[str]] = []

        def fake_run(cmd, **_kwargs):
            if cmd[:2] == ["hostnamectl", "hostname"]:
                flag = cmd[2]
                key_map = {"--static": "static hostname", "--transient": "transient hostname", "--pretty": "pretty name"}
                return subprocess.CompletedProcess(cmd, 0, live[key_map[flag]] + "\n", "")
            if cmd[:2] == ["hostnamectl", "set-hostname"]:
                set_calls.append(list(cmd))
                if "--static" in cmd:
                    # Simulate another operator changing transient hostname right after step 1.
                    live["transient hostname"] = "edited-by-operator"
                return subprocess.CompletedProcess(cmd, 0, "", "")
            raise AssertionError(f"unexpected command: {cmd}")

        with private_temporary_directory() as directory:
            journal = Path(directory) / "naming-journal.tsv"
            with mock.patch.object(machine_identity.subprocess, "run", side_effect=fake_run):
                with self.assertRaisesRegex(OSError, "changed from .* right before changing it"):
                    machine_identity.set_os_names(args, journal_path=journal, prior_names=old_names)
            self.assertEqual(
                [["hostnamectl", "set-hostname", "ac-ws-001", "--static"]],
                set_calls,
            )
            lines = journal.read_text(encoding="utf-8").splitlines()
            self.assertIn("done\tstatic hostname\told-host" + "\t" + "ac-ws-001", lines)
            self.assertTrue(
                any(line.startswith("changed\ttransient hostname\told-host\tedited-by-operator") for line in lines),
                lines,
            )


if __name__ == "__main__":
    unittest.main()
