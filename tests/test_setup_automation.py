from __future__ import annotations
import copy
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts/lib"))
import package_setup


def module(name, filename):
    spec = importlib.util.spec_from_file_location(name, ROOT / "scripts" / filename)
    value = importlib.util.module_from_spec(spec)
    sys.modules[name] = value
    spec.loader.exec_module(value)
    return value


execution = module("execute_setup", "execute-setup.py")
remote = module("verify_remote_access", "verify-remote-access.py")
EARLIER_TEMPLATE = (ROOT / "tests/fixtures/shell-baseline/managed-v0.2.0-rc.7.zsh").read_bytes()
CURRENT_TEMPLATE = (ROOT / "dotfiles/zshrc.managed").read_bytes()


class PackageAutomationTests(unittest.TestCase):
    def test_preview_does_not_mutate_and_repeat_run_skips_installed(self):
        packages = {"apt": ["git", "jq"]}
        with mock.patch.object(package_setup.sys, "platform", "linux"), mock.patch.object(package_setup, "inventory", return_value={"apt": {"git": "1.0"}}), mock.patch.object(package_setup, "run") as run, mock.patch("sys.stdout", new=io.StringIO()):
            self.assertEqual(0, package_setup.provision("linux", packages))
            run.assert_not_called()
        with mock.patch.object(package_setup.sys, "platform", "linux"), mock.patch.object(package_setup.os, "geteuid", return_value=0), mock.patch.object(package_setup, "require_staged_root"), mock.patch.object(package_setup, "inventory", side_effect=[{"apt": {"git": "1.0"}}, {"apt": {"git": "1.0", "jq": "2.0"}}]), mock.patch.object(package_setup, "run", return_value=subprocess.CompletedProcess([], 0)) as run, mock.patch("sys.stdout", new=io.StringIO()):
            self.assertEqual(0, package_setup.provision("linux", packages, apply=True))
            self.assertEqual(["apt-get", "install", "-y", "--no-remove", "jq"], run.call_args_list[1].args[0])
        with mock.patch.object(package_setup.sys, "platform", "linux"), mock.patch.object(package_setup.os, "geteuid", return_value=0), mock.patch.object(package_setup, "require_staged_root"), mock.patch.object(package_setup, "inventory", return_value={"apt": {"git": "1.0", "jq": "2.0"}}), mock.patch.object(package_setup, "run") as run, mock.patch("sys.stdout", new=io.StringIO()):
            self.assertEqual(0, package_setup.provision("linux", packages, apply=True))
            run.assert_not_called()

    def test_success_exit_without_installed_package_is_a_failure(self):
        with mock.patch.object(package_setup.sys, "platform", "linux"), mock.patch.object(package_setup.os, "geteuid", return_value=0), mock.patch.object(package_setup, "require_staged_root"), mock.patch.object(package_setup, "inventory", return_value={"apt": {}}), mock.patch.object(package_setup, "run", return_value=subprocess.CompletedProcess([], 0)), mock.patch("sys.stdout", new=io.StringIO()):
            self.assertEqual(1, package_setup.provision("linux", {"apt": ["jq"]}, apply=True))

    def test_pinned_existing_version_conflict_never_upgrades(self):
        with self.assertRaisesRegex(ValueError, "separately"):
            package_setup.missing_packages({"apt": ["git=2.0"]}, {"apt": {"git": "1.0"}})

    def test_macos_casks_only_install_missing_and_never_update(self):
        packages = {"formulae": ["git"], "casks": ["orbstack"]}
        with mock.patch.object(package_setup.sys, "platform", "darwin"), mock.patch.object(package_setup.os, "geteuid", return_value=501), mock.patch.object(package_setup, "inventory", side_effect=[{"formulae": {"git": "2.0"}, "casks": {}}, {"formulae": {"git": "2.0"}, "casks": {"orbstack": "1.0"}}]), mock.patch.object(package_setup, "run", return_value=subprocess.CompletedProcess([], 0)) as run, mock.patch("sys.stdout", new=io.StringIO()):
            self.assertEqual(0, package_setup.provision("macos", packages, apply=True))
            self.assertEqual(["brew", "install", "--cask", "orbstack"], run.call_args.args[0])
            self.assertEqual(1, run.call_count)

    def test_package_names_cannot_inject_options_urls_or_taps(self):
        for value in ("--force", "https://example.invalid/tool", "tap/tools/package", "pkg;id", "pkg\nother"):
            self.assertFalse(package_setup.valid_package(value, "formulae"))
            self.assertFalse(package_setup.valid_package(value, "apt"))


class ExecutionAutomationTests(unittest.TestCase):
    def plan(self):
        return {"profile": {"state": "approved", "machine": {"hostname": "lab-ws-001", "platform": "linux"}, "accounts": {"agent": "agent-01"}}, "user_python": sys.executable,
                "source_files": {"scripts/bootstrap-linux.sh": "one", "scripts/install-user-tooling.sh": "two", "docs/example.md": "three"},
                "phases": [{"name": "base", "owner": "root", "command": ["KIT/scripts/bootstrap-linux.sh", "--apply"]}, {"name": "user-tooling", "owner": "agent", "command": ["KIT/scripts/install-user-tooling.sh", "--agents", "--apply"]}]}

    def test_failure_persists_and_resume_runs_only_incomplete_phase(self):
        plan = self.plan()
        journal = {}
        first_run = mock.Mock(side_effect=[subprocess.CompletedProcess([], 0), subprocess.CompletedProcess([], 0), subprocess.CompletedProcess([], 0), subprocess.CompletedProcess([], 7)])
        verifier = mock.Mock(return_value=True)
        with tempfile.TemporaryDirectory() as directory, mock.patch("sys.stdout", new=io.StringIO()):
            journal_path = Path(directory) / "run.json"
            journal["_journal_path"] = str(journal_path)
            self.assertEqual(1, execution.execute(plan, plan["phases"], journal, runner=first_run, verifier=verifier, binding="host-a"))
            saved = json.loads(journal_path.read_text())
            self.assertEqual("verified", saved["executions"]["base"]["status"])
            self.assertEqual("failed", saved["executions"]["user-tooling"]["status"])
            retry = mock.Mock(return_value=subprocess.CompletedProcess([], 0))
            self.assertEqual(0, execution.execute(plan, plan["phases"], saved, runner=retry, verifier=verifier, binding="host-a"))
            self.assertEqual(2, retry.call_count)  # preview and apply only the incomplete phase
            self.assertTrue(all("install-user-tooling.sh" in call.args[0][1] for call in retry.call_args_list))
            repeat = mock.Mock()
            self.assertEqual(0, execution.execute(plan, plan["phases"], saved, runner=repeat, verifier=verifier, binding="host-a"))
            repeat.assert_not_called()

    def test_phases_inherit_the_held_journal_lock(self):
        plan = self.plan()
        runner = mock.Mock(return_value=subprocess.CompletedProcess([], 0))
        with tempfile.TemporaryDirectory() as directory, mock.patch("sys.stdout", new=io.StringIO()):
            with execution.journal_lock(Path(directory) / "run.json"):
                held = tuple(execution.HELD_LOCKS)
                execution.execute(plan, plan["phases"][:1], {}, runner=runner, verifier=lambda *_: True, binding="host-a")
        self.assertEqual(1, len(held))
        self.assertEqual(2, runner.call_count)  # preview and apply
        self.assertTrue(all(call.kwargs["pass_fds"] == held for call in runner.call_args_list))
        self.assertEqual([], execution.HELD_LOCKS)

    def test_lock_outlives_a_killed_executor_until_its_phase_exits(self):
        # The executor takes the lock, starts a long phase with the inherited
        # descriptor, then dies without cleanup (as with kill -9).
        script = (
            "import importlib.util, os, subprocess, sys\n"
            "from pathlib import Path\n"
            "spec = importlib.util.spec_from_file_location('ex', sys.argv[1])\n"
            "ex = importlib.util.module_from_spec(spec); spec.loader.exec_module(ex)\n"
            "with ex.journal_lock(Path(sys.argv[2])):\n"
            "    phase = subprocess.Popen(['sleep', '30'], pass_fds=tuple(ex.HELD_LOCKS),\n"
            "                             stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)\n"
            "    print(phase.pid, flush=True)\n"
            "    os._exit(0)\n"
        )
        with tempfile.TemporaryDirectory() as directory:
            journal = Path(directory) / "run.json"
            executor = subprocess.run([sys.executable, "-c", script, str(ROOT / "scripts/execute-setup.py"), str(journal)],
                                      capture_output=True, text=True, check=True, timeout=120)
            phase = int(executor.stdout.split()[0])
            try:
                with self.assertRaisesRegex(ValueError, "left running, holds this account's journal; .*lsof .*run.json.lock"):
                    with execution.journal_lock(journal):
                        pass
            finally:
                os.kill(phase, 9)
            for _ in range(50):
                try:
                    os.kill(phase, 0)
                except ProcessLookupError:
                    break
                __import__("time").sleep(0.1)
            with execution.journal_lock(journal):
                pass  # free again once the orphaned phase has exited

    def test_live_drift_invalidates_receipt_even_when_input_matches(self):
        plan = self.plan()
        phase = plan["phases"][0]
        journal = {}
        runner = mock.Mock(return_value=subprocess.CompletedProcess([], 0))
        with mock.patch("sys.stdout", new=io.StringIO()):
            execution.execute(plan, [phase], journal, runner=runner, verifier=lambda *_: True, binding="host-a")
            runner.reset_mock()
            execution.execute(plan, [phase], journal, runner=runner, verifier=mock.Mock(side_effect=[False, True]), binding="host-a")
        self.assertEqual(2, runner.call_count)

    def test_failed_preview_never_applies_or_runs_later_phases(self):
        plan = self.plan()
        runner = mock.Mock(return_value=subprocess.CompletedProcess([], 8))
        with mock.patch("sys.stdout", new=io.StringIO()):
            self.assertEqual(1, execution.execute(plan, plan["phases"], {}, runner=runner, verifier=lambda *_: True, binding="host-a"))
        self.assertEqual(1, runner.call_count)
        self.assertNotIn("--apply", runner.call_args.args[0])

    def test_manual_phase_is_a_gate_not_false_success(self):
        phase = {"name": "resources", "command": None, "note": "human policy"}
        with mock.patch("sys.stdout", new=io.StringIO()):
            self.assertEqual(3, execution.execute(self.plan(), [phase], {}, runner=mock.Mock(), binding="host-a"))

    def test_unrelated_docs_change_preserves_receipt_but_host_change_does_not(self):
        plan = self.plan()
        phase = plan["phases"][0]
        key = execution.phase_input(plan, phase, "host-a", "alice")
        plan["source_files"]["docs/example.md"] = "changed"
        self.assertEqual(key, execution.phase_input(plan, phase, "host-a", "alice"))
        self.assertNotEqual(key, execution.phase_input(plan, phase, "host-b", "alice"))
        plan["source_files"]["scripts/bootstrap-linux.sh"] = "changed"
        self.assertNotEqual(key, execution.phase_input(plan, phase, "host-a", "alice"))

    def test_source_tampering_and_path_escape_are_rejected(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            source = root / "script"
            source.write_text("reviewed")
            plan = {"source_files": {"script": execution.file_digest(source)}}
            execution.verify_source(plan, root)
            source.write_text("changed")
            with self.assertRaisesRegex(ValueError, "source changed"):
                execution.verify_source(plan, root)
            with self.assertRaises(ValueError):
                execution.verify_source({"source_files": {"../outside": "digest"}}, root)
        with self.assertRaisesRegex(ValueError, "approved kit script"):
            execution.command_for({"name": "base", "command": ["/bin/sh", "-c", "arbitrary"]})
        with self.assertRaisesRegex(ValueError, "invalid phase command"):
            execution.command_for({"name": "base", "command": []})

    def test_secure_journal_preserves_existing_file_and_rejects_symlink(self):
        with tempfile.TemporaryDirectory() as directory:
            parent = Path(directory)
            path = parent / "run.json"
            execution.prepare_journal(path)
            execution.write_journal(path, {"executions": {}})
            self.assertEqual(0o600, path.stat().st_mode & 0o777)
            link = parent / "link.json"
            link.symlink_to(path)
            with self.assertRaises(ValueError):
                execution.prepare_journal(link)

    def test_macos_host_lock_uses_application_support_run_dir(self):
        self.assertEqual(
            Path("/Library/Application Support/agent-workstation-kit/run"),
            execution.MACOS_LOCK_ROOT / "agent-workstation-kit" / "run",
        )
        if sys.platform == "darwin":
            # Proves the real macOS parent chain passes secure_root_path, unlike /var/run.
            execution.secure_root_path(execution.MACOS_LOCK_ROOT)

    def _modeled_root_lstat(self, base: Path, *, ancestor_mode: int = 0o755, uid_for=None):
        """Model root-owned ancestors explicitly so /tmp (1777 on Linux) never masks fixture checks."""
        import stat
        original_lstat = Path.lstat
        ancestors = {base, *base.parents}

        def fake_lstat(path: Path, *args, **kwargs):
            result = original_lstat(path, *args, **kwargs)
            uid = uid_for(path) if uid_for else 0
            if path in ancestors:
                mode = stat.S_IFDIR | ancestor_mode
            else:
                mode = result.st_mode
            return os.stat_result((
                mode, result.st_ino, result.st_dev, result.st_nlink,
                uid, 0, result.st_size, result.st_atime, result.st_mtime, result.st_ctime,
            ))

        return fake_lstat

    def test_macos_host_apply_lock_creates_root_owned_run_dir_and_serializes(self):
        original_fstat = os.fstat

        def fake_fstat(fd):
            result = original_fstat(fd)
            return os.stat_result((
                result.st_mode, result.st_ino, result.st_dev, result.st_nlink,
                0, 0, result.st_size, result.st_atime, result.st_mtime, result.st_ctime,
            ))

        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory).resolve()
            fake_lstat = self._modeled_root_lstat(base)

            with mock.patch.object(execution.sys, "platform", "darwin"), \
                 mock.patch.object(execution.os, "geteuid", return_value=0), \
                 mock.patch.object(execution, "MACOS_LOCK_ROOT", base), \
                 mock.patch.object(Path, "lstat", fake_lstat), \
                 mock.patch.object(execution.os, "fstat", fake_fstat):
                with execution.host_apply_lock():
                    top = base / "agent-workstation-kit"
                    run_dir = top / "run"
                    lock_file = run_dir / "privileged-setup.lock"
                    self.assertTrue(top.is_dir())
                    self.assertEqual(0o755, top.lstat().st_mode & 0o777)
                    self.assertTrue(run_dir.is_dir())
                    self.assertEqual(0o700, run_dir.lstat().st_mode & 0o777)
                    self.assertTrue(lock_file.is_file())
                    self.assertEqual(0o600, lock_file.lstat().st_mode & 0o777)
                    with self.assertRaisesRegex(ValueError, "host's privileged setup lock"):
                        with execution.host_apply_lock():
                            self.fail("concurrent macOS host lock must not succeed")

    def test_macos_host_apply_lock_refuses_unsafe_existing_directories(self):
        import re

        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory).resolve()

            # Unsafe ancestor permission (like /var/run 0775 on macOS or /tmp 1777 on Linux) is refused.
            with mock.patch.object(execution.sys, "platform", "darwin"), \
                 mock.patch.object(execution.os, "geteuid", return_value=0), \
                 mock.patch.object(execution, "MACOS_LOCK_ROOT", base), \
                 mock.patch.object(Path, "lstat", self._modeled_root_lstat(base, ancestor_mode=0o775)):
                with self.assertRaisesRegex(ValueError, "root-owned and not group/world writable: " + re.escape(str(base))):
                    with execution.host_apply_lock():
                        pass

            # Group-writable existing parent directory is refused.
            top = base / "agent-workstation-kit"
            top.mkdir(mode=0o775)
            top.chmod(0o775)
            with mock.patch.object(execution.sys, "platform", "darwin"), \
                 mock.patch.object(execution.os, "geteuid", return_value=0), \
                 mock.patch.object(execution, "MACOS_LOCK_ROOT", base), \
                 mock.patch.object(Path, "lstat", self._modeled_root_lstat(base)):
                with self.assertRaisesRegex(ValueError, "root-owned and not group/world writable: " + re.escape(str(top))):
                    with execution.host_apply_lock():
                        pass
            self.assertFalse((top / "run").exists())

            # Non-root-owned existing parent directory is refused.
            top.chmod(0o755)
            with mock.patch.object(execution.sys, "platform", "darwin"), \
                 mock.patch.object(execution.os, "geteuid", return_value=0), \
                 mock.patch.object(execution, "MACOS_LOCK_ROOT", base), \
                 mock.patch.object(Path, "lstat", self._modeled_root_lstat(base, uid_for=lambda p: 501 if p == top else 0)):
                with self.assertRaisesRegex(ValueError, "root-owned and not group/world writable: " + re.escape(str(top))):
                    with execution.host_apply_lock():
                        pass
            self.assertFalse((top / "run").exists())

            # Existing run directory with any other mode looser than 0700 (e.g. 0750) is refused.
            run_dir = top / "run"
            run_dir.mkdir(mode=0o750)
            run_dir.chmod(0o750)
            with mock.patch.object(execution.sys, "platform", "darwin"), \
                 mock.patch.object(execution.os, "geteuid", return_value=0), \
                 mock.patch.object(execution, "MACOS_LOCK_ROOT", base), \
                 mock.patch.object(Path, "lstat", self._modeled_root_lstat(base)):
                with self.assertRaisesRegex(ValueError, "mode 0700.*" + re.escape(str(run_dir))):
                    with execution.host_apply_lock():
                        pass
            self.assertFalse((run_dir / "privileged-setup.lock").exists())
            self.assertEqual(0o750, run_dir.lstat().st_mode & 0o777)
            run_dir.rmdir()

            # Symlinked run directory is refused.
            target = base / "other"
            target.mkdir(mode=0o755)
            run_dir.symlink_to(target)
            with mock.patch.object(execution.sys, "platform", "darwin"), \
                 mock.patch.object(execution.os, "geteuid", return_value=0), \
                 mock.patch.object(execution, "MACOS_LOCK_ROOT", base), \
                 mock.patch.object(Path, "lstat", self._modeled_root_lstat(base)):
                with self.assertRaisesRegex(ValueError, "regular directory: " + re.escape(str(run_dir))):
                    with execution.host_apply_lock():
                        pass
            self.assertFalse((target / "privileged-setup.lock").exists())

    def test_linux_host_apply_lock_creates_and_requires_0700_run_dir(self):
        import re
        original_fstat = os.fstat

        def fake_fstat(fd):
            result = original_fstat(fd)
            return os.stat_result((
                result.st_mode, result.st_ino, result.st_dev, result.st_nlink,
                0, 0, result.st_size, result.st_atime, result.st_mtime, result.st_ctime,
            ))

        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory).resolve()
            with mock.patch.object(execution.sys, "platform", "linux"), \
                 mock.patch.object(execution.os, "geteuid", return_value=0), \
                 mock.patch.object(execution, "LINUX_LOCK_ROOT", base), \
                 mock.patch.object(Path, "lstat", self._modeled_root_lstat(base)), \
                 mock.patch.object(execution.os, "fstat", fake_fstat):
                with execution.host_apply_lock():
                    run_dir = base / "agent-workstation-kit"
                    self.assertEqual(0o700, run_dir.lstat().st_mode & 0o777)
                # Upgrade: an earlier executor left the directory at 0755 with its
                # lock file. It is tightened in place on the same inode and the
                # existing lock file is reused.
                lock_file = run_dir / "privileged-setup.lock"
                lock_inode = lock_file.lstat().st_ino
                run_dir.chmod(0o755)
                dir_inode = run_dir.lstat().st_ino
                with execution.host_apply_lock():
                    self.assertEqual(0o700, run_dir.lstat().st_mode & 0o777)
                    self.assertEqual(dir_inode, run_dir.lstat().st_ino)
                    self.assertEqual(lock_inode, lock_file.lstat().st_ino)
                # Any other loose mode is still refused and left unchanged.
                run_dir.chmod(0o750)
                with self.assertRaisesRegex(ValueError, "mode 0700.*" + re.escape(str(run_dir))):
                    with execution.host_apply_lock():
                        pass
                self.assertEqual(0o750, run_dir.lstat().st_mode & 0o777)
                # A group- or world-writable directory fails the ownership check first.
                run_dir.chmod(0o775)
                with self.assertRaisesRegex(ValueError, "not group/world writable"):
                    with execution.host_apply_lock():
                        pass
                self.assertEqual(0o775, run_dir.lstat().st_mode & 0o777)

    def test_macos_ci_lock_verifier_contend_exit_codes(self):
        spec = importlib.util.spec_from_file_location("verify_macos_host_lock", ROOT / "tests/verify_macos_host_lock.py")
        verifier = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(verifier)
        original_fstat = os.fstat

        def fake_fstat(fd):
            result = original_fstat(fd)
            return os.stat_result((
                result.st_mode, result.st_ino, result.st_dev, result.st_nlink,
                0, 0, result.st_size, result.st_atime, result.st_mtime, result.st_ctime,
            ))

        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory).resolve()
            with mock.patch.object(execution.sys, "platform", "darwin"), \
                 mock.patch.object(execution.os, "geteuid", return_value=0), \
                 mock.patch.object(execution, "MACOS_LOCK_ROOT", base), \
                 mock.patch.object(Path, "lstat", self._modeled_root_lstat(base)), \
                 mock.patch.object(execution.os, "fstat", fake_fstat):
                with execution.host_apply_lock():
                    err = io.StringIO()
                    with mock.patch("sys.stderr", new=err):
                        self.assertEqual(verifier.CONTEND_REFUSED_EXIT, verifier.contend(execution))
                    self.assertIn("host's privileged setup lock", err.getvalue())
                self.assertEqual(0, verifier.contend(execution))


class RemoteAutomationTests(unittest.TestCase):
    def test_tcp_failure_stops_before_any_authentication(self):
        with mock.patch.object(remote.socket, "create_connection", side_effect=OSError("denied")), mock.patch.object(remote, "invoke") as invoke:
            results = remote.check_remote("lab-mac-001", [5900], "alice", transfer=True)
        invoke.assert_not_called()
        self.assertTrue(all(result["status"] == "fail" for result in results))

    def test_authenticated_sftp_roundtrip_and_independent_reconnect(self):
        commands = []
        def invoke(command):
            commands.append(command)
            if command[0] == "sftp":
                batch = Path(command[command.index("-b") + 1]).read_text().splitlines()
                import shlex
                upload = Path(shlex.split(batch[0])[1])
                download = Path(shlex.split(batch[1])[2])
                download.write_bytes(upload.read_bytes())
                return subprocess.CompletedProcess(command, 0, "", "")
            return subprocess.CompletedProcess(command, 0, "alice\n" if command[-1] == "id -un" else "", "")
        with mock.patch.object(remote.socket, "create_connection", return_value=mock.MagicMock()), mock.patch.object(remote, "invoke", side_effect=invoke):
            results = remote.check_remote("lab-mac-001", [5900], "alice", transfer=True)
        self.assertTrue(all(result["status"] == "pass" for result in results))
        self.assertEqual(2, sum(command[-1] == "id -un" for command in commands))
        self.assertTrue(any(command[0] == "sftp" for command in commands))
        self.assertTrue(all("ControlPath=none" in command for command in commands))

    def test_wrong_named_user_does_not_transfer(self):
        with mock.patch.object(remote.socket, "create_connection", return_value=mock.MagicMock()), mock.patch.object(remote, "invoke", return_value=subprocess.CompletedProcess([], 0, "other-user\n", "")) as invoke:
            results = remote.check_remote("lab-mac-001", [], "alice", transfer=True)
        self.assertEqual(1, invoke.call_count)
        self.assertEqual("fail", results[-1]["status"])

    def test_preview_never_connects_or_authenticates(self):
        with mock.patch.object(sys, "argv", ["verify-remote-access.py", "--host", "lab-mac-001", "--ssh-user", "alice", "--sftp-roundtrip"]), mock.patch.object(remote, "check_remote") as check, mock.patch("sys.stdout", new=io.StringIO()):
            self.assertEqual(0, remote.main())
            check.assert_not_called()

    def test_hosts_cannot_embed_credentials_options_or_pairing_links(self):
        for value in ("-oProxyCommand=bad", "orca://pair?secret", "alice@host", "host;command", "host/path"):
            self.assertFalse(remote.valid_host(value))


class MacShellCompatibilityTests(unittest.TestCase):
    def test_shell_baseline_preview_with_system_bash_preserves_home(self):
        with tempfile.TemporaryDirectory() as directory:
            env = os.environ.copy()
            env["HOME"] = directory
            result = subprocess.run(["/bin/bash", str(ROOT / "scripts/install-shell-baseline.sh"), "--antidote-ref", "v1.9.10"], env=env, text=True, capture_output=True)
            self.assertEqual(0, result.returncode, result.stderr)
            self.assertIn("git clone", result.stdout)
            self.assertEqual([], list(Path(directory).iterdir()))

    def test_shell_baseline_exports_autocompact_default_and_preserves_override(self):
        zsh = shutil.which("zsh")
        if zsh is None:
            self.skipTest("zsh is required to source the managed baseline")
        variable = "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"
        with tempfile.TemporaryDirectory() as directory:
            for value, expected in ((None, "40"), ("", "40"), ("35", "35")):
                with self.subTest(value=value):
                    env = {"HOME": directory, "ZDOTDIR": directory, "PATH": os.defpath}
                    if value is not None:
                        env[variable] = value
                    command = (
                        'OSTYPE=linux-gnu\nsource "$1" || exit\n'
                        f"exec printenv {variable}"
                    )
                    result = subprocess.run(
                        [zsh, "-f", "-c", command, "zsh", str(ROOT / "dotfiles/zshrc.managed")],
                        env=env, text=True, capture_output=True,
                    )
                    self.assertEqual(0, result.returncode, result.stderr)
                    self.assertEqual(expected, result.stdout.strip())

    def shell_baseline(self, directory):
        """Prepare a home with a fake Antidote checkout; return the installer command and environment."""
        home = Path(directory)
        (home / ".antidote" / ".git").mkdir(parents=True)
        bin_dir = home / "bin"
        bin_dir.mkdir()
        git = bin_dir / "git"
        git.write_text(
            '#!/bin/sh\n'
            '[ "$1" = -C ] && [ "$2" = "$HOME/.antidote" ] || exit 1\n'
            'shift 2\n'
            'case "$*" in\n'
            '  "rev-parse --verify --quiet v1.9.10^{commit}"|'
            '"rev-parse v1.9.10^{commit}"|"rev-parse HEAD") echo fixture-commit ;;\n'
            '  *) exit 1 ;;\n'
            'esac\n'
        )
        git.chmod(0o755)
        env = {"HOME": directory, "PATH": str(bin_dir) + os.pathsep + os.defpath}
        return ["/bin/bash", str(ROOT / "scripts/install-shell-baseline.sh"), "--antidote-ref", "v1.9.10"], env

    @unittest.skipIf(os.geteuid() == 0, "the shell baseline installer requires a non-root account")
    def test_shell_baseline_replaces_the_unchanged_earlier_template(self):
        with tempfile.TemporaryDirectory() as directory:
            command, env = self.shell_baseline(directory)
            installed = Path(directory) / ".zshrc"
            backup = Path(directory) / ".zshrc.v0.2.0-rc.7"
            installed.write_bytes(EARLIER_TEMPLATE)
            decided = [*command, "--replace-earlier-zshrc"]
            preview = subprocess.run(decided, env=env, text=True, capture_output=True)
            self.assertEqual(0, preview.returncode, preview.stderr)
            self.assertIn("unchanged template of v0.2.0-rc.7", preview.stdout)
            self.assertIn("RUN: cp -p -- " + str(installed) + " " + str(backup) + ".tmp.REVIEW", preview.stdout)
            self.assertIn("RUN: ln -n -- " + str(backup) + ".tmp.REVIEW " + str(backup), preview.stdout)
            self.assertNotIn("apply will stop", preview.stderr)
            self.assertEqual(EARLIER_TEMPLATE, installed.read_bytes())
            self.assertFalse(backup.exists())

            for arguments in (decided, command):
                result = subprocess.run([*arguments, "--apply"], env=env, text=True, capture_output=True)
                self.assertEqual(0, result.returncode, result.stderr)
                self.assertEqual(CURRENT_TEMPLATE, installed.read_bytes())
                self.assertEqual(EARLIER_TEMPLATE, backup.read_bytes())
            self.assertNotIn("RUN: cp", result.stdout)

    @unittest.skipIf(os.geteuid() == 0, "the shell baseline installer requires a non-root account")
    def test_shell_baseline_never_replaces_what_appears_during_setup(self):
        """A person saves something at the name between the check and the last step."""
        decided = ["--replace-earlier-zshrc"]
        write, folder = "printf 'mine\\n' > \"$HOME/%s\"", "rm -rf \"$HOME/%s\"; mkdir \"$HOME/%s\""
        cases = {
            "the copy": (".zshrc.v0.2.0-rc.7", "cp", write, EARLIER_TEMPLATE, decided),
            "a folder for the copy": (".zshrc.v0.2.0-rc.7", "cp", folder, EARLIER_TEMPLATE, decided),
            "the shell file": (".zshrc", "install", write, None, []),
            "the earlier shell file": (".zshrc", "install", write, EARLIER_TEMPLATE, decided),
            "the plugin list": (".zsh_plugins.txt", "install", write, CURRENT_TEMPLATE, []),
        }
        for name, (target, tool, action, content, arguments) in cases.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as directory:
                command, env = self.shell_baseline(directory)
                home = Path(directory)
                if content is not None:
                    (home / ".zshrc").write_bytes(content)
                stand_in = home / "bin" / tool
                stand_in.write_text(f'#!/bin/sh\n{shutil.which(tool)} "$@" || exit\n{action.replace("%s", target)}\n')
                stand_in.chmod(0o755)
                result = subprocess.run([*command, *arguments, "--apply"], env=env, text=True, capture_output=True)
                if action == folder:
                    self.assertEqual([], list((home / target).iterdir()), result.stderr)
                else:
                    self.assertEqual(b"mine\n", (home / target).read_bytes(), result.stderr)
                self.assertNotEqual(0, result.returncode, result.stdout)
                self.assertIn(target, result.stderr)
                self.assertIn("review again" if target == ".zshrc" and content else "Nothing was replaced", result.stderr)
                if target != ".zshrc":
                    self.assertEqual(content, (home / ".zshrc").read_bytes())
                self.assertEqual([], [path.name for path in home.iterdir() if ".tmp." in path.name])

    @unittest.skipIf(os.geteuid() == 0, "the shell baseline installer requires a non-root account")
    def test_shell_baseline_leaves_the_current_template_alone(self):
        with tempfile.TemporaryDirectory() as directory:
            command, env = self.shell_baseline(directory)
            installed = Path(directory) / ".zshrc"
            installed.write_bytes(CURRENT_TEMPLATE)
            for arguments in ([], ["--apply"]):
                result = subprocess.run([*command, *arguments], env=env, text=True, capture_output=True)
                self.assertEqual(0, result.returncode, result.stderr)
                self.assertNotIn(str(installed), result.stdout + result.stderr)
            self.assertEqual(CURRENT_TEMPLATE, installed.read_bytes())
            self.assertFalse((Path(directory) / ".zshrc.v0.2.0-rc.7").exists())

    @unittest.skipIf(os.geteuid() == 0, "the shell baseline installer requires a non-root account")
    def test_shell_baseline_refuses_a_changed_or_linked_file(self):
        for name in ("changed earlier", "changed current", "link to earlier", "other backup"):
            with self.subTest(name), tempfile.TemporaryDirectory() as directory:
                command, env = self.shell_baseline(directory)
                installed = Path(directory) / ".zshrc"
                backup = Path(directory) / ".zshrc.v0.2.0-rc.7"
                content = EARLIER_TEMPLATE
                if name == "link to earlier":
                    (Path(directory) / "own-file").write_bytes(content)
                    installed.symlink_to("own-file")
                else:
                    if name != "other backup":
                        content = (EARLIER_TEMPLATE if name == "changed earlier" else CURRENT_TEMPLATE) + b"alias mine=ls\n"
                    installed.write_bytes(content)
                if name == "other backup":
                    backup.write_bytes(b"mine\n")
                preview = subprocess.run(command, env=env, text=True, capture_output=True)
                self.assertEqual(0, preview.returncode, preview.stderr)
                self.assertIn("apply will stop", preview.stderr)
                result = subprocess.run([*command, "--apply"], env=env, text=True, capture_output=True)
                self.assertNotEqual(0, result.returncode)
                self.assertIn("differs", result.stderr)
                self.assertEqual(content, installed.read_bytes())
                self.assertEqual(name == "link to earlier", installed.is_symlink())
                self.assertEqual(name == "other backup", backup.exists())

    @unittest.skipIf(os.geteuid() == 0, "the shell baseline installer requires a non-root account")
    def test_shell_baseline_refuses_a_linked_backup(self):
        from phase_verification import earlier_zshrc_notice
        for name in ("same bytes", "missing file"):
            with self.subTest(name), tempfile.TemporaryDirectory() as directory:
                command, env = self.shell_baseline(directory)
                home = Path(directory)
                installed, backup, target = home / ".zshrc", home / ".zshrc.v0.2.0-rc.7", home / "own-file"
                installed.write_bytes(EARLIER_TEMPLATE)
                self.assertIsNotNone(earlier_zshrc_notice(home))  # without a backup, the replacement is offered
                if name == "same bytes":
                    target.write_bytes(EARLIER_TEMPLATE)
                backup.symlink_to("own-file")
                before = {path.name for path in home.iterdir()}
                self.assertIsNone(earlier_zshrc_notice(home))
                for decided, message in (([], "differs"), (["--replace-earlier-zshrc"], "is not the unchanged template")):
                    result = subprocess.run([*command, *decided, "--apply"], env=env, text=True, capture_output=True)
                    self.assertNotEqual(0, result.returncode, result.stdout)
                    self.assertIn(message, result.stderr)
                    self.assertEqual(before, {path.name for path in home.iterdir()})
                    self.assertEqual("own-file", os.readlink(backup))
                    self.assertFalse(installed.is_symlink())
                    self.assertEqual(EARLIER_TEMPLATE, installed.read_bytes())
                    if name == "same bytes":
                        self.assertEqual(EARLIER_TEMPLATE, target.read_bytes())

    def test_approval_preview_names_the_replacement(self):
        platform = "macos" if sys.platform == "darwin" else "linux"
        phases = [{"name": name, "owner": execution.expected_owner(name, platform), "note": "fixture",
                   "command": ["KIT/scripts/" + sorted(execution.SCRIPTS[name])[0], "--apply"]}
                  for name in execution.SCOPES[platform]["agent"]]
        cases = {"earlier": (EARLIER_TEMPLATE, "agent-01", True), "current": (CURRENT_TEMPLATE, "agent-01", False),
                 "changed": (EARLIER_TEMPLATE + b"alias mine=ls\n", "agent-01", False), "absent": (None, "agent-01", False),
                 "another account": (EARLIER_TEMPLATE, "other-account", False)}
        for name, (content, account, offered) in cases.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as directory:
                if content is not None:
                    (Path(directory) / ".zshrc").write_bytes(content)
                plan = {"schema": 1, "phases": phases, "source_files": {},
                        "profile": {"state": "approved", "machine": {"hostname": "test-host", "platform": platform}, "accounts": {"agent": "agent-01"}}}
                plan_file = Path(directory) / "plan.json"
                plan_file.write_text(json.dumps(plan))
                with mock.patch.object(execution, "verify_source"), mock.patch.object(execution, "host_binding", return_value="host-a"), \
                        mock.patch.object(execution.pwd, "getpwuid", return_value=mock.Mock(pw_name=account, pw_dir=directory)), \
                        mock.patch.object(sys, "argv", ["run", "--plan-file", str(plan_file), "--scope", "agent"]), \
                        mock.patch("sys.stdout", new=io.StringIO()) as output:
                    self.assertEqual(0, execution.main())
                    shown = execution.approval_id(plan, "agent", execution.shell_replacement(plan, "agent"))
                    without_replacement = execution.approval_id(plan, "agent")
                self.assertEqual(offered, "REPLACE shell: " in output.getvalue(), output.getvalue())
                self.assertIn("PREVIEW ONLY", output.getvalue())
                self.assertIn("Execution plan ID: " + shown, output.getvalue())
                self.assertEqual(offered, shown != without_replacement)

    def run_agent_scope(self, directory, *arguments, notices):
        """Run main() for the agent scope; each read of the shell file gives the next notice."""
        import phase_verification
        import readiness
        platform = "macos" if sys.platform == "darwin" else "linux"
        phases = [{"name": name, "owner": execution.expected_owner(name, platform), "note": "fixture",
                   "command": ["KIT/scripts/" + sorted(execution.SCRIPTS[name])[0], "--apply"]}
                  for name in execution.SCOPES[platform]["agent"]]
        plan = {"schema": 1, "phases": phases, "source_files": {},
                "profile": {"state": "approved", "machine": {"hostname": "test-host", "platform": platform}, "accounts": {"agent": "agent-01"}}}
        plan_file = Path(directory) / "plan.json"
        plan_file.write_text(json.dumps(plan))
        with mock.patch.object(execution, "verify_source"), mock.patch.object(execution, "host_binding", return_value="host-a"), \
                mock.patch.object(execution, "require_supported_linux"), \
                mock.patch.object(readiness, "execution_evidence", return_value=("PASS", "fixture")), \
                mock.patch.object(execution.pwd, "getpwuid", return_value=mock.Mock(pw_name="agent-01", pw_dir=directory)), \
                mock.patch.object(phase_verification, "earlier_zshrc_notice", side_effect=notices) as read, \
                mock.patch.object(execution, "execute", return_value=0) as execute, \
                mock.patch.object(sys, "argv", ["run", "--plan-file", str(plan_file), "--scope", "agent", *arguments]), \
                mock.patch("sys.stdout", new=io.StringIO()) as output, mock.patch("sys.stderr", new=io.StringIO()) as errors:
            code = execution.main()
        return code, output.getvalue(), errors.getvalue(), read, execute

    @unittest.skipIf(os.geteuid() == 0, "the agent scope requires a non-root account")
    def test_one_read_decides_the_plan_id_the_notice_and_the_apply(self):
        def plan_id(output):
            return next(line.partition(": ")[2] for line in output.splitlines() if line.startswith("Execution plan ID: "))

        with tempfile.TemporaryDirectory() as directory:
            code, output, _, read, _ = self.run_agent_scope(directory, notices=["old file", None])
            self.assertEqual((0, 1), (code, read.call_count))
            self.assertIn("REPLACE shell: old file", output)
            self.assertIn("--replace-earlier-zshrc", output)
            shown = plan_id(output)
            without = plan_id(self.run_agent_scope(directory, notices=[None, "old file"])[1])
            self.assertNotEqual(shown, without)
            apply = ["--apply", "--confirm-target", "test-host", "--journal", directory + "/run.json", "--approve-plan"]
            code, _, errors, read, execute = self.run_agent_scope(directory, *apply, shown, notices=["old file", None])
            self.assertEqual((0, 1), (code, read.call_count), errors)
            self.assertEqual("old file", execute.call_args.kwargs["replacement"])
            for approved, notice in ((shown, None), (without, "old file")):
                code, _, errors, _, execute = self.run_agent_scope(directory, *apply, approved, notices=[notice])
                self.assertEqual(2, code)
                self.assertIn("exact reviewed plan ID", errors)
                execute.assert_not_called()
            # The walkthrough passes the ID it computed; a preview of another state stops.
            code, output, errors, _, _ = self.run_agent_scope(directory, "--approve-plan", shown, notices=[None])
            self.assertEqual(2, code)
            self.assertIn("preview again", errors)

    def test_agent_status_shows_receipts_without_reading_the_shell_file(self):
        with tempfile.TemporaryDirectory() as directory:
            journal = Path(directory) / "run.json"
            journal.write_text('{"executions": {}}')
            code, output, errors, read, _ = self.run_agent_scope(
                directory, "--status", "--journal", str(journal), notices=PermissionError("fixture"))
            self.assertEqual(0, code, errors)
            read.assert_not_called()
            self.assertIn("Next candidate: shell", output)
            self.assertNotIn("Execution plan ID", output)

    def test_executor_passes_the_decision_to_the_shell_installer(self):
        plan = {"profile": {"accounts": {"agent": "agent-01"}}, "source_files": {},
                "phases": [{"name": "shell", "owner": "agent", "command": ["KIT/scripts/install-shell-baseline.sh", "--apply"]},
                           {"name": "user-tooling", "owner": "agent", "command": ["KIT/scripts/install-user-tooling.sh", "--apply"]}]}
        for replacement, expected in (("old file", [True, True, False, False]), (None, [False] * 4)):
            with self.subTest(replacement), mock.patch("sys.stdout", new=io.StringIO()):
                runner = mock.Mock(return_value=subprocess.CompletedProcess([], 0))
                self.assertEqual(0, execution.execute(plan, plan["phases"], {}, runner=runner, verifier=lambda *_: True,
                                                      binding="host-a", replacement=replacement))
                self.assertEqual(expected, ["--replace-earlier-zshrc" in call.args[0] for call in runner.call_args_list])

    @unittest.skipIf(os.geteuid() == 0, "the shell baseline installer requires a non-root account")
    def test_shell_baseline_refuses_a_file_that_does_not_match_the_decision(self):
        cases = {"earlier, not decided": (EARLIER_TEMPLATE, []), "current, decided": (CURRENT_TEMPLATE, ["--replace-earlier-zshrc"]),
                 "changed, decided": (b"alias mine=ls\n", ["--replace-earlier-zshrc"]), "absent, decided": (None, ["--replace-earlier-zshrc"])}
        for name, (content, arguments) in cases.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as directory:
                command, env = self.shell_baseline(directory)
                home = Path(directory)
                if content is not None:
                    (home / ".zshrc").write_bytes(content)
                before = {path.name for path in home.iterdir()}
                result = subprocess.run([*command, *arguments, "--apply"], env=env, text=True, capture_output=True)
                self.assertNotEqual(0, result.returncode, result.stdout)
                self.assertNotIn("Unknown option", result.stderr)
                self.assertEqual(before, {path.name for path in home.iterdir()})
                if content is not None:
                    self.assertEqual(content, (home / ".zshrc").read_bytes())

    @unittest.skipIf(os.geteuid() == 0, "the shell baseline installer requires a non-root account")
    def test_shell_baseline_refuses_a_dangling_link(self):
        for name in (".zshrc", ".zsh_plugins.txt"):
            with self.subTest(name), tempfile.TemporaryDirectory() as directory:
                command, env = self.shell_baseline(directory)
                home = Path(directory)
                (home / name).symlink_to("not-there")
                before = {path.name for path in home.iterdir()}
                preview = subprocess.run(command, env=env, text=True, capture_output=True)
                self.assertIn("apply will stop", preview.stderr)
                result = subprocess.run([*command, "--apply"], env=env, text=True, capture_output=True)
                self.assertNotEqual(0, result.returncode, result.stdout)
                self.assertIn("differs", result.stderr)
                self.assertEqual("not-there", os.readlink(home / name))
                self.assertEqual(before, {path.name for path in home.iterdir()})

    def test_shell_phase_runs_in_the_home_that_the_preview_read(self):
        plan = {"profile": {"accounts": {"agent": "agent-01"}}, "source_files": {},
                "phases": [{"name": "shell", "owner": "agent", "command": ["KIT/scripts/install-shell-baseline.sh", "--apply"]}]}
        runner = mock.Mock(return_value=subprocess.CompletedProcess([], 0))
        with mock.patch.object(execution.pwd, "getpwuid", return_value=mock.Mock(pw_name="agent-01", pw_dir="/account-home")), \
                mock.patch.object(execution.os, "geteuid", return_value=501), mock.patch.dict(os.environ, {"HOME": "/other-home"}), \
                mock.patch("sys.stdout", new=io.StringIO()):
            self.assertEqual(0, execution.execute(plan, plan["phases"], {}, runner=runner, verifier=lambda *_: True, binding="host-a"))
        self.assertEqual(["/account-home"] * 2, [call.kwargs["env"]["HOME"] for call in runner.call_args_list])

    @unittest.skipIf(os.geteuid() == 0, "the shell baseline installer requires a non-root account")
    def test_shell_baseline_refuses_a_pipe_without_waiting_for_it(self):
        for name in (".zshrc", ".zshrc.v0.2.0-rc.7"):
            with self.subTest(name), tempfile.TemporaryDirectory() as directory:
                command, env = self.shell_baseline(directory)
                (Path(directory) / ".zshrc").write_bytes(EARLIER_TEMPLATE)
                (Path(directory) / name).unlink(missing_ok=True)
                os.mkfifo(Path(directory) / name)
                result = subprocess.run([*command, "--apply"], env=env, text=True, capture_output=True, timeout=120)
                self.assertNotEqual(0, result.returncode)
                self.assertIn("differs", result.stderr)

    @unittest.skipIf(os.geteuid() == 0, "the shell baseline installer requires a non-root account")
    def test_shell_baseline_retries_after_an_interrupted_copy_or_install(self):
        for tool in ("cp", "install"):
            with self.subTest(tool), tempfile.TemporaryDirectory() as directory:
                command, env = self.shell_baseline(directory)
                command.append("--replace-earlier-zshrc")
                home = Path(directory)
                (home / ".zshrc").write_bytes(EARLIER_TEMPLATE)
                broken = home / "bin" / tool
                broken.write_text('#!/bin/sh\nfor target; do :; done\nprintf partial > "$target"\nexit 1\n')
                broken.chmod(0o755)
                self.assertNotEqual(0, subprocess.run([*command, "--apply"], env=env, capture_output=True).returncode)
                self.assertEqual(EARLIER_TEMPLATE, (home / ".zshrc").read_bytes())
                broken.unlink()
                retry = subprocess.run([*command, "--apply"], env=env, text=True, capture_output=True)
                self.assertEqual(0, retry.returncode, retry.stderr)
                self.assertEqual(CURRENT_TEMPLATE, (home / ".zshrc").read_bytes())
                self.assertEqual(EARLIER_TEMPLATE, (home / ".zshrc.v0.2.0-rc.7").read_bytes())
                self.assertEqual([], [path.name for path in home.iterdir() if ".tmp." in path.name])

    @unittest.skipIf(os.geteuid() == 0, "the shell baseline installer requires a non-root account")
    def test_shell_baseline_refuses_before_it_installs_anything(self):
        with tempfile.TemporaryDirectory() as directory:
            command, env = self.shell_baseline(directory)
            home = Path(directory)
            shutil.rmtree(home / ".antidote")
            (home / "bin/git").write_text('#!/bin/sh\n: > "$HOME/git-was-called"\nexit 1\n')
            (home / ".zshrc").write_bytes(b"alias mine=ls\n")
            result = subprocess.run([*command, "--apply"], env=env, text=True, capture_output=True)
            self.assertNotEqual(0, result.returncode)
            self.assertIn("differs", result.stderr)
            self.assertEqual({".zshrc", "bin"}, {path.name for path in home.iterdir()})

    @unittest.skipIf(os.geteuid() == 0, "the shell baseline installer requires a non-root account")
    def test_shell_baseline_repeat_install_keeps_one_autocompact_default(self):
        with tempfile.TemporaryDirectory() as directory:
            command, env = self.shell_baseline(directory)
            installed = Path(directory) / ".zshrc"
            preview = subprocess.run(command, env=env, text=True, capture_output=True)
            self.assertEqual(0, preview.returncode, preview.stderr)
            self.assertFalse(installed.exists())

            for _ in range(2):
                result = subprocess.run([*command, "--apply"], env=env, text=True, capture_output=True)
                self.assertEqual(0, result.returncode, result.stderr)
            lines = installed.read_text().splitlines()
            self.assertEqual(1, lines.count(': "${CLAUDE_AUTOCOMPACT_PCT_OVERRIDE:=40}"'))
            self.assertEqual(1, lines.count("export CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"))

    def test_local_accounts_preview_and_managed_gate_use_no_vendor_auth(self):
        with tempfile.TemporaryDirectory() as directory:
            folder = Path(directory)
            for name, script in {"uname": "echo Darwin", "dscl": "exit 1", "dseditgroup": "exit 1"}.items():
                path = folder / name
                path.write_text("#!/bin/sh\n" + script + "\n")
                path.chmod(0o755)
            env = os.environ.copy()
            env["PATH"] = str(folder) + ":" + env["PATH"]
            command = ["/bin/bash", str(ROOT / "scripts/setup-accounts-macos.sh"), "--agent", "agent-01", "--human", "alice", "--admin", "admin-01"]
            local = subprocess.run([*command, "--management", "local"], env=env, capture_output=True, text=True)
            self.assertEqual(0, local.returncode, local.stderr)
            self.assertIn("sysadminctl", local.stdout)
            self.assertIn("-password -", local.stdout)
            managed = subprocess.run([*command, "--management", "managed"], env=env, capture_output=True, text=True)
            self.assertNotEqual(0, managed.returncode)
            self.assertNotIn("RUN:", managed.stdout)


mise_installer = module("install_mise", "install-mise.py")


class MiseInstallerTests(unittest.TestCase):
    def test_os_and_architecture_are_explicit(self):
        self.assertEqual("mise-v2026.10.4-linux-arm64", mise_installer.asset_name("2026.10.4", "Linux", "aarch64"))
        self.assertEqual("mise-v2026.10.4-macos-x64", mise_installer.asset_name("2026.10.4", "Darwin", "x86_64"))
        with self.assertRaises(ValueError):
            mise_installer.asset_name("latest", "Linux", "x86_64")

    def test_preview_never_downloads(self):
        with tempfile.TemporaryDirectory() as directory, mock.patch.object(mise_installer.Path, "home", return_value=Path(directory)), mock.patch.object(mise_installer.shutil, "which", return_value=None), mock.patch.object(mise_installer.urllib.request, "urlopen") as download, mock.patch("sys.stdout", new=io.StringIO()):
            self.assertEqual(0, mise_installer.install("2026.10.4", "0" * 64))
            download.assert_not_called()
            self.assertEqual([], list(Path(directory).iterdir()))

    def test_checksum_failure_never_executes_or_installs_download(self):
        with tempfile.TemporaryDirectory() as directory, mock.patch.object(mise_installer.Path, "home", return_value=Path(directory)), mock.patch.object(mise_installer.shutil, "which", return_value=None), mock.patch.object(mise_installer.urllib.request, "urlopen") as download, mock.patch.object(mise_installer.subprocess, "run") as run, mock.patch.object(mise_installer.platform, "system", return_value="Linux"), mock.patch("sys.stdout", new=io.StringIO()):
            download.return_value.__enter__.return_value.read.side_effect = [b"not approved", b""]
            with self.assertRaisesRegex(ValueError, "checksum mismatch"):
                mise_installer.install("2026.10.4", "0" * 64, apply=True)
            run.assert_not_called()
            self.assertFalse((Path(directory) / ".local/bin/mise").exists())

    def test_existing_different_binary_is_preserved(self):
        with tempfile.TemporaryDirectory() as directory, mock.patch.object(mise_installer.Path, "home", return_value=Path(directory)):
            target = Path(directory) / ".local/bin/mise"
            target.parent.mkdir(parents=True)
            target.write_bytes(b"user-owned original")
            with self.assertRaisesRegex(ValueError, "no automatic replacement"):
                mise_installer.install("2026.10.4", "0" * 64, apply=True)
            self.assertEqual(b"user-owned original", target.read_bytes())

    def test_right_binary_without_the_right_to_run_names_the_command(self):
        program = b"approved"
        with tempfile.TemporaryDirectory() as directory, mock.patch.object(mise_installer.Path, "home", return_value=Path(directory)), mock.patch("sys.stdout", new=io.StringIO()) as output:
            target = Path(directory) / ".local/bin/mise"
            target.parent.mkdir(parents=True)
            target.write_bytes(program)
            target.chmod(0o644)
            for apply in (False, True):
                with self.subTest(apply=apply), self.assertRaises(ValueError) as refusal:
                    mise_installer.install("2026.12.7", hashlib.sha256(program).hexdigest(), apply=apply)
                self.assertTrue(str(refusal.exception).endswith("run: chmod u+x ~/.local/bin/mise"), refusal.exception)
            self.assertNotIn("NO-OP", output.getvalue())
            self.assertEqual(0o644, target.stat().st_mode & 0o777)
            target.chmod(0o755)
            self.assertEqual(0, mise_installer.install("2026.12.7", hashlib.sha256(program).hexdigest(), apply=True))
            self.assertIn("NO-OP", output.getvalue())

    def test_checked_download_starts_under_the_name_mise(self):
        # mise takes itself for a shim, and stops, when its file has another name.
        program = b'#!/bin/sh\ncase "${0##*/}" in mise) echo "2026.12.7 linux-x64" ;; *) echo "${0##*/} is not a valid shim" >&2; exit 1 ;; esac\n'
        with tempfile.TemporaryDirectory() as directory, mock.patch.object(mise_installer.Path, "home", return_value=Path(directory)), mock.patch.object(mise_installer.shutil, "which", return_value=None), mock.patch.object(mise_installer.urllib.request, "urlopen") as download, mock.patch("sys.stdout", new=io.StringIO()):
            binaries = Path(directory) / ".local/bin"
            binaries.mkdir(mode=0o755, parents=True)
            binaries.chmod(0o755)
            download.return_value.__enter__.return_value.read.side_effect = [program, b""]
            self.assertEqual(0, mise_installer.install("2026.12.7", hashlib.sha256(program).hexdigest(), apply=True))
            self.assertEqual(program, (binaries / "mise").read_bytes())
            self.assertEqual(["mise"], [item.name for item in binaries.iterdir()])

    def test_group_writable_folder_is_refused_with_the_command_that_fixes_it(self):
        with tempfile.TemporaryDirectory() as directory, mock.patch.object(mise_installer.Path, "home", return_value=Path(directory)), mock.patch.object(mise_installer.shutil, "which", return_value=None), mock.patch.object(mise_installer.urllib.request, "urlopen") as download, mock.patch("sys.stdout", new=io.StringIO()):
            binaries = Path(directory) / ".local/bin"
            binaries.mkdir(parents=True)
            binaries.parent.chmod(0o755)
            for mode, command in ((0o775, "chmod g-w ~/.local/bin"), (0o777, "chmod go-w ~/.local/bin")):
                for apply in (False, True):
                    with self.subTest(mode=oct(mode), apply=apply):
                        binaries.chmod(mode)
                        with self.assertRaises(ValueError) as refusal:
                            mise_installer.install("2026.12.7", "0" * 64, apply=apply)
                        self.assertTrue(str(refusal.exception).endswith("run: " + command), refusal.exception)
                        self.assertEqual(mode, binaries.stat().st_mode & 0o777)
            download.assert_not_called()
            self.assertEqual([], list(binaries.iterdir()))
            self.assertEqual(["bin"], [item.name for item in binaries.parent.iterdir()])

    def test_group_writable_state_folder_is_refused_before_any_change(self):
        with tempfile.TemporaryDirectory() as directory, mock.patch.object(mise_installer.Path, "home", return_value=Path(directory)), mock.patch.object(mise_installer.shutil, "which", return_value=None), mock.patch.object(mise_installer.urllib.request, "urlopen") as download, mock.patch("sys.stdout", new=io.StringIO()):
            state = Path(directory) / ".local/state"
            state.mkdir(parents=True)
            state.parent.chmod(0o775)
            state.chmod(0o777)
            with self.assertRaises(ValueError) as refusal:
                mise_installer.install("2026.12.7", "0" * 64, apply=True)
            self.assertTrue(str(refusal.exception).endswith("run: chmod g-w ~/.local && chmod go-w ~/.local/state"), refusal.exception)
            download.assert_not_called()
            self.assertEqual(["state"], [item.name for item in state.parent.iterdir()])
            self.assertEqual((0o775, 0o777), (state.parent.stat().st_mode & 0o777, state.stat().st_mode & 0o777))

    def test_new_account_whose_group_may_write_gets_private_folders_before_mise_runs(self):
        # The stand-in makes ~/.local/state as mise does, with the umask of the account.
        with tempfile.TemporaryDirectory() as directory, mock.patch.object(mise_installer.Path, "home", return_value=Path(directory)), mock.patch.object(mise_installer.shutil, "which", return_value=None), mock.patch.object(mise_installer.urllib.request, "urlopen") as download, mock.patch("sys.stdout", new=io.StringIO()) as output:
            local = Path(directory) / ".local"
            program = ('#!/bin/sh\numask 0002\nmkdir -p "' + str(local) + '/state/mise"\necho "2026.12.7 linux-x64"\n').encode()
            download.return_value.__enter__.return_value.read.side_effect = [program, b""]
            before = os.umask(0o002)
            try:
                self.assertEqual(0, mise_installer.install("2026.12.7", hashlib.sha256(program).hexdigest()))
                self.assertFalse(local.exists())
                self.assertEqual(0, mise_installer.install("2026.12.7", hashlib.sha256(program).hexdigest(), apply=True))
            finally:
                os.umask(before)
            self.assertTrue((local / "state/mise").is_dir())
            for folder in (local, local / "bin", local / "state"):
                self.assertEqual(0o755, folder.stat().st_mode & 0o777, folder)
                self.assertIn(str(folder), output.getvalue())


class ExecutionJourneyTests(unittest.TestCase):
    def test_real_process_preview_apply_resume_and_drift_in_disposable_kit(self):
        if os.geteuid() == 0 or sys.platform != "darwin":
            self.skipTest("fixture exercises the native Mac non-root package-owner path; Linux root gates use isolated unit tests")
        import shutil
        import pwd
        with tempfile.TemporaryDirectory(prefix="setup-journey-") as directory:
            folder = Path(directory)
            kit = folder / "kit"
            scripts = kit / "scripts"
            (scripts / "lib").mkdir(parents=True)
            shutil.copyfile(ROOT / "scripts/execute-setup.py", scripts / "execute-setup.py")
            shutil.copyfile(ROOT / "scripts/lib/readiness.py", scripts / "lib/readiness.py")
            shutil.copyfile(ROOT / "scripts/lib/terminal_ui.py", scripts / "lib/terminal_ui.py")
            shutil.copyfile(ROOT / "scripts/lib/setup_scopes.py", scripts / "lib/setup_scopes.py")
            shutil.copyfile(ROOT / "scripts/lib/path_safety.py", scripts / "lib/path_safety.py")
            # The executed fixture installer writes only inside this disposable kit.
            install = scripts / "bootstrap-macos.sh"
            install.write_text('#!/bin/bash\nroot=$(cd "$(dirname "$0")/.." && pwd)\nif [[ "${1:-}" == --apply ]]; then printf "applied\\n" >> "$root/actions.txt"; touch "$root/installed"; else echo fixture-preview; fi\n')
            (scripts / "lib/phase_verification.py").write_text('def verify_phase(plan, name, root):\n    return (root / "installed").is_file()\ndef resource_values(profile, total):\n    return {}\n')
            source_files = {str(path.relative_to(kit)): execution.file_digest(path) for path in kit.rglob("*") if path.is_file()}
            platform = "macos" if sys.platform == "darwin" else "linux"
            phase = {"name": "base", "owner": "package-owner", "command": ["KIT/scripts/bootstrap-macos.sh", "--apply"], "note": "disposable fixture only"}
            plan = {"schema": 1, "profile": {"state": "approved", "machine": {"hostname": "lab-mac-001", "platform": platform}, "accounts": {"agent": pwd.getpwuid(os.geteuid()).pw_name}}, "phases": [phase], "source_files": source_files, "user_python": sys.executable}
            plan_file = folder / "plan.json"
            plan_file.write_text(json.dumps(plan))
            state_dir = folder / "state"
            state_dir.mkdir(mode=0o700)
            journal = state_dir / "run.json"
            command = [sys.executable, str(scripts / "execute-setup.py"), "--plan-file", str(plan_file), "--scope", "packages", "--journal", str(journal)]
            env = os.environ.copy()
            for key in ("CODEX_SANDBOX", "SANDBOX_EXECUTION_ID", "container"):
                env.pop(key, None)
            preview = subprocess.run(command, env=env, text=True, capture_output=True)
            self.assertEqual(0, preview.returncode, preview.stderr)
            self.assertFalse(journal.exists())
            self.assertFalse((kit / "installed").exists())
            approval = next(line.partition(": ")[2] for line in preview.stdout.splitlines() if line.startswith("Execution plan ID:"))
            apply = [*command, "--apply", "--approve-plan", approval, "--confirm-target", "lab-mac-001", "--execution-context", "host"]
            rejected = subprocess.run([*command, "--apply", "--approve-plan", "wrong", "--confirm-target", "lab-mac-001", "--execution-context", "host"], env=env, text=True, capture_output=True)
            self.assertNotEqual(0, rejected.returncode)
            self.assertFalse((kit / "installed").exists())
            first = subprocess.run(apply, env=env, text=True, capture_output=True)
            self.assertEqual(0, first.returncode, first.stderr)
            self.assertEqual("applied\n", (kit / "actions.txt").read_text())
            self.assertEqual("verified", json.loads(journal.read_text())["executions"]["base"]["status"])
            again = subprocess.run(apply, env=env, text=True, capture_output=True)
            self.assertEqual(0, again.returncode, again.stderr)
            self.assertIn("SKIP base", again.stdout)
            self.assertEqual("applied\n", (kit / "actions.txt").read_text())
            (kit / "installed").unlink()
            repaired = subprocess.run(apply, env=env, text=True, capture_output=True)
            self.assertEqual(0, repaired.returncode, repaired.stderr)
            self.assertIn("DRIFT base", repaired.stdout)
            self.assertEqual("applied\napplied\n", (kit / "actions.txt").read_text())
            install.write_text(install.read_text() + "# changed after approval\n")
            changed = subprocess.run(apply, env=env, text=True, capture_output=True)
            self.assertNotEqual(0, changed.returncode)
            self.assertEqual("applied\napplied\n", (kit / "actions.txt").read_text())


class SSHInstallGuardTests(unittest.TestCase):
    def test_fresh_openssh_is_guarded_before_apt_and_checked_after(self):
        events = []
        def run(command, **kwargs):
            events.append(command)
            return subprocess.CompletedProcess(command, 0)
        def guard(**kwargs):
            events.append(["guard", kwargs["apply"]])
        with mock.patch.object(package_setup.sys, "platform", "linux"), mock.patch.object(package_setup.os, "geteuid", return_value=0), mock.patch.object(package_setup, "require_staged_root"), mock.patch.object(package_setup, "inventory", side_effect=[{"apt": {}}, {"apt": {"openssh-server": "1.0"}}]), mock.patch.object(package_setup, "guard_new_ssh_install", side_effect=guard), mock.patch.object(package_setup, "run", side_effect=run), mock.patch("sys.stdout", new=io.StringIO()):
            self.assertEqual(0, package_setup.provision("linux", {"apt": ["openssh-server"]}, apply=True))
        self.assertEqual(["guard", True], events[0])
        self.assertEqual("apt-get", events[1][0])

    def test_active_or_managed_ssh_is_not_masked_implicitly(self):
        guard = mock.Mock()
        guard.exists.return_value = False
        guard.is_symlink.return_value = False
        with mock.patch.object(package_setup, "SSH_GUARD", guard), mock.patch.object(package_setup, "run", return_value=subprocess.CompletedProcess([], 0)) as run:
            with self.assertRaisesRegex(ValueError, "active SSH"):
                package_setup.guard_new_ssh_install(apply=True)
            self.assertTrue(all(not call.kwargs.get("mutate") for call in run.call_args_list))

    def test_guard_release_requires_active_deny_by_default_firewall(self):
        guard = mock.Mock()
        guard.exists.return_value = True
        defaults = mock.Mock()
        defaults.read_text.return_value = 'DEFAULT_INPUT_POLICY="ACCEPT"\nDEFAULT_FORWARD_POLICY="DROP"\n'
        with mock.patch.object(package_setup, "SSH_GUARD", guard), mock.patch.object(package_setup, "_guard_record"), mock.patch.object(package_setup.os, "geteuid", return_value=0), mock.patch.object(package_setup, "require_staged_root"), mock.patch.object(package_setup, "Path", return_value=defaults), mock.patch.object(package_setup, "run", return_value=subprocess.CompletedProcess([], 0, "Status: active\n", "")) as run:
            with self.assertRaisesRegex(ValueError, "deny-by-default"):
                package_setup.release_ssh_guard(apply=True)
            self.assertEqual(1, run.call_count)
            guard.unlink.assert_not_called()


class MacWorkloadJourneyTests(unittest.TestCase):
    def test_native_shell_workload_commands_are_previewed_then_run_in_fixture(self):
        if os.geteuid() == 0:
            self.skipTest("workload helper intentionally rejects root")
        import shutil
        with tempfile.TemporaryDirectory(prefix="mac-workload-") as directory:
            folder = Path(directory)
            scripts = folder / "kit/scripts"
            (scripts / "lib").mkdir(parents=True)
            shutil.copyfile(ROOT / "scripts/lib/common.sh", scripts / "lib/common.sh")
            helper = scripts / "check-project-workloads.sh"
            shutil.copyfile(ROOT / "scripts/check-project-workloads.sh", helper)
            binaries = folder / "bin"
            binaries.mkdir()
            events = folder / "events.txt"
            for name, body in {
                "uname": "echo Darwin",
                "id": 'if [ "${1:-}" = -un ]; then echo agent-01; else echo 501; fi',
                "stat": "echo agent-01",
                "colima": 'echo "colima $*" >> "$EVENTS"',
                "docker": 'echo "docker $*" >> "$EVENTS"',
                "node": 'echo "node $*" >> "$EVENTS"',
            }.items():
                file = binaries / name
                file.write_text("#!/bin/sh\n" + body + "\n")
                file.chmod(0o755)
            project = folder / "project"
            (project / "node_modules/.bin").mkdir(parents=True)
            playwright = project / "node_modules/.bin/playwright"
            playwright.write_text('#!/bin/sh\necho "playwright $*" >> "$EVENTS"\n')
            playwright.chmod(0o755)
            (project / "package-lock.json").write_text("{}\n")
            env = os.environ.copy()
            env.update(PATH=str(binaries) + ":" + env["PATH"], EVENTS=str(events))
            command = ["/bin/bash", str(helper), "--agent", "agent-01", "--project", str(project), "--container-image", "example.invalid/test@sha256:" + "0" * 64]
            preview = subprocess.run(command, env=env, text=True, capture_output=True)
            self.assertEqual(0, preview.returncode, preview.stderr)
            self.assertFalse(events.exists())
            for timeout in ("-1", "301", "999999999999999999999999"):
                invalid = subprocess.run([*command, "--engine-timeout", timeout], env=env, text=True, capture_output=True)
                self.assertNotEqual(0, invalid.returncode)
                self.assertIn("Engine timeout must be", invalid.stderr)
            leading_zero = subprocess.run([*command, "--engine-timeout", "008"], env=env, text=True, capture_output=True)
            self.assertEqual(0, leading_zero.returncode, leading_zero.stderr)
            self.assertFalse(events.exists())
            applied = subprocess.run([*command, "--apply"], env=env, text=True, capture_output=True)
            self.assertEqual(0, applied.returncode, applied.stderr)
            ran = events.read_text()
            self.assertIn("docker --context colima info", ran)
            self.assertNotIn("colima start", ran)
            self.assertIn("playwright install chromium", ran)
            self.assertIn("node -e", ran)
            self.assertIn("--network none --read-only --cap-drop ALL", ran)
            self.assertNotIn("context use", ran)
            events.unlink()
            # The command of the workloads phase. It leaves the active Docker context alone.
            started = subprocess.run([*command[:4], "--start-colima", "--apply"], env=env, text=True, capture_output=True)
            self.assertEqual(0, started.returncode, started.stderr)
            self.assertEqual(["colima start --activate=false", "docker --context colima info"], events.read_text().splitlines())
            # The time to start and the time until docker answers are two different numbers.
            self.assertRegex(started.stdout, r"Colima started after \d+ seconds\.")
            self.assertRegex(started.stdout, r"docker answered \d+ seconds after that\.")
            events.unlink()
            # A docker that never answers: each question ends by itself, so the wait does too.
            answering = (binaries / "docker").read_text()
            (binaries / "docker").write_text("#!/bin/sh\nexec sleep 60\n")
            silent = subprocess.run([*command[:4], "--start-colima", "--engine-timeout", "1", "--apply"], env=env, text=True, capture_output=True, timeout=20)
            self.assertNotEqual(0, silent.returncode)
            self.assertIn("Colima does not answer", silent.stderr)
            (binaries / "docker").write_text(answering)
            events.unlink()
            (project / "package-lock.json").unlink()
            unlocked = subprocess.run([*command, "--apply"], env=env, text=True, capture_output=True)
            self.assertNotEqual(0, unlocked.returncode)
            self.assertFalse(events.exists())


class HomebrewInventoryRegressionTests(unittest.TestCase):
    def test_unrelated_removed_cask_does_not_block_selected_packages(self):
        calls = []
        def run(command, **kwargs):
            calls.append(command)
            if command == ["brew", "list", "--formula"]:
                return subprocess.CompletedProcess(command, 0, "git\n", "")
            if command == ["brew", "list", "--formula", "--versions", "git"]:
                return subprocess.CompletedProcess(command, 0, "git 2.0\n", "")
            if command == ["brew", "list", "--cask"]:
                return subprocess.CompletedProcess(command, 0, "powershell\ngoogle-chrome\n", "")
            if command == ["brew", "list", "--cask", "--versions", "google-chrome"]:
                return subprocess.CompletedProcess(command, 0, "google-chrome 1.0\n", "")
            return subprocess.CompletedProcess(command, 1, "", "unrelated removed cask")
        with mock.patch.object(package_setup, "run", side_effect=run):
            installed = package_setup.inventory("macos", {"formulae": ["git"], "casks": ["google-chrome", "orbstack"]})
        self.assertEqual({"git": "2.0"}, installed["formulae"])
        self.assertEqual({"google-chrome": "1.0"}, installed["casks"])
        self.assertFalse(any("powershell" in command for command in calls))


class ResumeEdgeCaseTests(unittest.TestCase):
    def test_interrupted_apply_never_records_success_or_starts_later_phase(self):
        base = ExecutionAutomationTests()
        plan = base.plan()
        journal = {}
        runner = mock.Mock(side_effect=[subprocess.CompletedProcess([], 0), KeyboardInterrupt])
        with mock.patch("sys.stdout", new=io.StringIO()):
            with self.assertRaises(KeyboardInterrupt):
                execution.execute(plan, plan["phases"], journal, runner=runner, verifier=lambda *_: True, binding="fixture-host")
        self.assertEqual(2, runner.call_count)
        self.assertEqual({}, journal["executions"])

    def test_duplicate_execution_lock_has_actionable_error(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "run.json"
            with mock.patch.object(execution.fcntl, "flock", side_effect=BlockingIOError):
                with self.assertRaisesRegex(ValueError, "another setup process"):
                    with execution.journal_lock(path):
                        self.fail("lock must not be acquired")

    def test_service_identity_is_never_silently_omitted_from_linux_account_plan(self):
        import importlib.util
        spec = importlib.util.spec_from_file_location("service_fleetctl", ROOT / "scripts/fleetctl.py")
        fleet = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = fleet
        spec.loader.exec_module(fleet)
        profile = fleet.load_profile(ROOT / "config/profiles/work.example.toml")
        profile["accounts"]["services"] = ["svc-backup"]
        phase = fleet.phase_for(profile, "accounts", apply=False, recovery=False)
        self.assertIn("--service", phase.command)
        self.assertIn("svc-backup", phase.command)
        profile["accounts"]["humans"].append("svc-backup")
        self.assertIn("accounts.services", {issue.path for issue in fleet.validate_profile(profile, ready=False)})


class ScriptArgumentSafetyTests(unittest.TestCase):
    def test_plugin_ref_cannot_be_treated_as_a_git_option(self):
        with tempfile.TemporaryDirectory() as directory:
            env = os.environ.copy()
            env["HOME"] = directory
            result = subprocess.run(["/bin/bash", str(ROOT / "scripts/install-shell-baseline.sh"), "--antidote-ref", "--all"], env=env, text=True, capture_output=True)
            self.assertNotEqual(0, result.returncode)
            self.assertNotIn("RUN:", result.stdout)
            self.assertEqual([], list(Path(directory).iterdir()))


class SupportedImageTests(unittest.TestCase):
    def test_non_ubuntu_or_unqualified_release_stops_before_apply(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "os-release"
            for text, accepted in (('ID=ubuntu\nVERSION_ID="24.04"\n', True), ('ID=ubuntu\nVERSION_ID="26.04"\n', True), ('ID=fedora\nVERSION_ID="44"\n', False), ('ID=ubuntu\nVERSION_ID="22.04"\n', False)):
                path.write_text(text)
                if accepted:
                    execution.require_supported_linux(path)
                else:
                    with self.assertRaisesRegex(ValueError, "qualification"):
                        execution.require_supported_linux(path)


class LinuxProjectWorkloadTests(unittest.TestCase):
    def test_same_entry_helper_checks_rootless_podman_and_rejects_rootful_engine(self):
        if os.geteuid() == 0:
            self.skipTest("project workloads intentionally reject root")
        import shutil
        with tempfile.TemporaryDirectory(prefix="linux-project-workload-") as directory:
            folder = Path(directory)
            scripts = folder / "scripts"
            (scripts / "lib").mkdir(parents=True)
            shutil.copyfile(ROOT / "scripts/lib/common.sh", scripts / "lib/common.sh")
            shutil.copyfile(ROOT / "scripts/check-project-workloads.sh", scripts / "check-project-workloads.sh")
            binaries = folder / "bin"
            binaries.mkdir()
            events = folder / "events.txt"
            for name, content in {
                "uname": "echo Linux",
                "id": 'if [ "${1:-}" = -un ]; then echo agent-01; else echo 1000; fi',
                "podman": 'echo "podman $*" >> "$EVENTS"; if [ "${1:-}" = --remote=false ]; then shift; fi; if [ "${1:-}" = info ]; then echo "$ROOTLESS_MODE"; fi',
            }.items():
                path = binaries / name
                path.write_text("#!/bin/sh\n" + content + "\n")
                path.chmod(0o755)
            env = os.environ.copy()
            env.update(PATH=str(binaries) + ":" + env["PATH"], EVENTS=str(events), ROOTLESS_MODE="true")
            command = ["/bin/bash", str(scripts / "check-project-workloads.sh"), "--agent", "agent-01", "--container-image", "example.invalid/test@sha256:" + "0" * 64]
            preview = subprocess.run(command, env=env, text=True, capture_output=True)
            self.assertEqual(0, preview.returncode, preview.stderr)
            self.assertFalse(events.exists())
            for timeout in ("-1", "301", "999999999999999999999999"):
                invalid = subprocess.run([*command, "--engine-timeout", timeout], env=env, text=True, capture_output=True)
                self.assertNotEqual(0, invalid.returncode)
                self.assertIn("Engine timeout must be", invalid.stderr)
            leading_zero = subprocess.run([*command, "--engine-timeout", "008"], env=env, text=True, capture_output=True)
            self.assertEqual(0, leading_zero.returncode, leading_zero.stderr)
            self.assertFalse(events.exists())
            applied = subprocess.run([*command, "--apply"], env=env, text=True, capture_output=True)
            self.assertEqual(0, applied.returncode, applied.stderr)
            self.assertIn("podman --remote=false run --pull=missing", events.read_text())
            self.assertIn("--network none --read-only --cap-drop ALL", events.read_text())
            events.unlink()
            env["ROOTLESS_MODE"] = "false"
            rejected = subprocess.run([*command, "--apply"], env=env, text=True, capture_output=True)
            self.assertNotEqual(0, rejected.returncode)
            self.assertNotIn("podman --remote=false run", events.read_text())
