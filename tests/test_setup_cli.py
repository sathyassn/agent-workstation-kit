from __future__ import annotations
import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts/lib"))
import setup_cli
from terminal_ui import UI, clean


class SetupCLIUXTests(unittest.TestCase):
    def test_noninteractive_default_is_help_not_a_prompt_or_apply(self):
        with mock.patch.object(sys.stdin, "isatty", return_value=False), mock.patch("sys.stdout", new=io.StringIO()) as output, mock.patch.object(setup_cli, "call") as call:
            self.assertEqual(0, setup_cli.main([]))
            self.assertIn("one setup command", output.getvalue())
            call.assert_not_called()

    def test_verbs_route_to_fixed_helpers_with_no_shell_evaluation(self):
        for verb, helper in (("plan", "setup-workstation.py"), ("run", "execute-setup.py"), ("resume", "execute-setup.py"), ("status", "execute-setup.py"), ("check-access", "verify-remote-access.py")):
            with self.subTest(verb=verb), mock.patch.object(setup_cli, "call", return_value=0) as call:
                self.assertEqual(0, setup_cli.main([verb, "--help"]))
                self.assertEqual(helper, call.call_args.args[0])
                if verb == "status":
                    self.assertIn("--status", call.call_args.args[1])

    def test_invalid_action_explains_valid_choices(self):
        with mock.patch("sys.stdout", new=io.StringIO()) as output:
            self.assertEqual(2, setup_cli.main(["does-not-exist"]))
            self.assertIn("Unknown action", output.getvalue())
            self.assertIn("check-access", output.getvalue())

    def test_guide_refuses_pipe_and_handles_cancel_without_traceback(self):
        with mock.patch.object(sys.stdin, "isatty", return_value=False), mock.patch("sys.stdout", new=io.StringIO()) as output:
            self.assertEqual(2, setup_cli.main(["guide"]))
            self.assertIn("interactive terminal", output.getvalue())
        with mock.patch.object(setup_cli, "guide", side_effect=KeyboardInterrupt), mock.patch("sys.stdout", new=io.StringIO()) as output:
            self.assertEqual(130, setup_cli.main(["guide"]))
            self.assertIn("receipts are retained", output.getvalue())
        # End of input (Ctrl-D or a closed pipe) is a cancellation, not success.
        with mock.patch.object(setup_cli, "guide", side_effect=EOFError), mock.patch("sys.stdout", new=io.StringIO()) as output:
            self.assertEqual(130, setup_cli.main(["guide"]))
            self.assertIn("Cancelled", output.getvalue())

    def test_choice_retries_invalid_input_and_blank_uses_safe_default(self):
        output = io.StringIO()
        ui = UI(plain=True, stream=output)
        with mock.patch("builtins.input", side_effect=["invalid", ""]):
            self.assertEqual("no", ui.choice("Apply?", ("yes", "no"), "no"))
        self.assertIn("Choose one of", output.getvalue())

    def test_existing_private_output_and_control_characters_are_rejected(self):
        with tempfile.TemporaryDirectory() as directory:
            existing = Path(directory) / "plan.json"
            existing.write_text("preserved")
            new = Path(directory) / "new.json"
            ui = UI(plain=True, stream=io.StringIO())
            with mock.patch("builtins.input", side_effect=["bad\x1bpath", str(existing), str(new)]):
                self.assertEqual(new, setup_cli.path_input(ui, "output", new=True))
            self.assertEqual("preserved", existing.read_text())

    def test_rich_is_optional_and_plain_output_has_no_escape_codes(self):
        output = io.StringIO()
        ui = UI(plain=True, stream=output)
        ui.heading("Title")
        ui.table(("Phase", "Status"), [("base", "pending")])
        ui.say("\x1b[31muntrusted\x00value")
        text = output.getvalue()
        self.assertNotIn("\x1b", text)
        self.assertNotIn("\x00", text)
        self.assertIn("base | pending", text)

    @unittest.skipIf(os.geteuid() == 0, "needs a real non-root account for pwd lookups")
    def test_blank_guided_approval_does_not_apply_or_create_a_journal(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "plan.json"
            plan = {"profile": {"machine": {"hostname": "lab-mac-001", "platform": "macos"}, "accounts": {"agent": "agent-01"}}, "phases": [{"name": "base", "owner": "package-owner"}]}
            path.write_text(json.dumps(plan))
            journal = Path(directory) / "state/run.json"
            engine = mock.Mock()
            engine.SCOPES = {"macos": {"packages": ["base"]}}
            engine.approval_id.return_value = "reviewed"
            ui = UI(plain=True, stream=io.StringIO())
            with mock.patch.object(setup_cli, "path_input", side_effect=[path, journal]), mock.patch.object(ui, "choice", return_value="packages"), mock.patch.object(ui, "ask", return_value=""), mock.patch.object(setup_cli, "load", return_value=engine), mock.patch.object(setup_cli, "call", return_value=0) as call, mock.patch.object(setup_cli.os, "geteuid", return_value=os.geteuid()):
                self.assertEqual(0, setup_cli.run_guide(ui))
                self.assertEqual(1, call.call_count)
                self.assertNotIn("--apply", call.call_args.args[1])
                self.assertFalse(journal.exists())

    def test_guided_status_never_reads_target_facts(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "plan.json"
            path.write_text("{}")
            engine = mock.Mock()
            engine.shell_replacement.side_effect = engine.approval_id.side_effect = PermissionError("fixture")
            ui = UI(plain=True, stream=io.StringIO())
            with mock.patch.object(setup_cli, "path_input", side_effect=[path, Path(directory) / "run.json"]), mock.patch.object(ui, "choice", return_value="agent"), mock.patch.object(setup_cli, "load", return_value=engine), mock.patch.object(setup_cli, "call", return_value=0) as call:
                self.assertEqual(0, setup_cli.run_guide(ui, status=True))
            self.assertIn("--status", call.call_args.args[1])

    def test_guided_preview_is_bound_to_the_id_that_apply_will_use(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "plan.json"
            path.write_text("{}")
            engine = mock.Mock()
            engine.approval_id.return_value = "reviewed"
            ui = UI(plain=True, stream=io.StringIO())
            with mock.patch.object(setup_cli, "path_input", side_effect=[path, Path(directory) / "run.json"]), mock.patch.object(ui, "choice", return_value="agent"), mock.patch.object(setup_cli, "load", return_value=engine), mock.patch.object(setup_cli, "call", return_value=2) as call:
                self.assertEqual(2, setup_cli.run_guide(ui))
            self.assertEqual(["--approve-plan", "reviewed"], call.call_args.args[1][-2:])

    def test_bundle_changed_during_preview_never_reaches_approval(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "plan.json"
            path.write_text(json.dumps({"profile": {}, "phases": []}))
            engine = mock.Mock()
            engine.approval_id.return_value = "reviewed"
            def preview(*_):
                path.write_text("{}")
                return 0
            ui = UI(plain=True, stream=io.StringIO())
            with mock.patch.object(setup_cli, "path_input", side_effect=[path, Path(directory) / "run.json"]), mock.patch.object(ui, "choice", return_value="packages"), mock.patch.object(ui, "ask") as ask, mock.patch.object(setup_cli, "load", return_value=engine), mock.patch.object(setup_cli, "call", side_effect=preview):
                self.assertEqual(2, setup_cli.run_guide(ui))
                ask.assert_not_called()

    def test_system_python_can_show_native_help_without_tomllib_or_rich(self):
        if not Path("/usr/bin/python3").exists():
            self.skipTest("OS-owned Python not installed on this test host")
        result = subprocess.run(["/usr/bin/python3", str(ROOT / "scripts/lib/setup_cli.py"), "--help", "--plain"], text=True, capture_output=True)
        self.assertEqual(0, result.returncode, result.stderr)
        self.assertIn("one setup command", result.stdout)


class TerminalRenderingTests(unittest.TestCase):
    def tty_stream(self):
        class Terminal(io.StringIO):
            def isatty(self):
                return True
        return Terminal()

    def test_missing_rich_keeps_the_full_walkthrough_available(self):
        output = self.tty_stream()
        with mock.patch.dict(sys.modules, {"rich.console": None}):
            ui = UI(stream=output)
            self.assertIsNone(ui.console)
            setup_cli.help_text(ui)
        self.assertIn("one setup command", output.getvalue())
        self.assertIn("resume", output.getvalue())

    def test_rich_table_folds_long_fields_at_narrow_terminal_width(self):
        output = self.tty_stream()
        ui = UI(stream=output)
        if ui.console is None:
            self.skipTest("optional Rich not installed; plain fallback covered separately")
        ui.console.width = 48
        ui.console.height = 25
        ui.table(("Phase", "Action"), [("remote-hardening", "Verify policy, apply the approved configuration, then check reconnect")])
        lines = clean(output.getvalue()).splitlines()
        self.assertTrue(lines)
        self.assertTrue(all(len(line) <= 48 for line in lines))
        self.assertIn("reconnect", " ".join(lines))


class DraftProfileCLITests(unittest.TestCase):
    def test_draft_preview_creates_no_profile_or_uuid(self):
        with tempfile.TemporaryDirectory() as directory, mock.patch("sys.stdout", new=io.StringIO()) as output, mock.patch.object(setup_cli, "call") as call:
            args = ["init", "machines/lab-ws-001.toml", "--fleet-root", directory, "--context", "personal", "--namespace", "lab"]
            self.assertEqual(0, setup_cli.main(args))
            self.assertIn("No profile/UUID was allocated", output.getvalue())
            call.assert_not_called()
            self.assertEqual([], list(Path(directory).iterdir()))

    def test_write_delegates_existing_atomic_initializer_and_preserves_existing_profile(self):
        with tempfile.TemporaryDirectory() as directory, mock.patch.object(setup_cli, "call", return_value=0) as call:
            args = ["init", "machines/lab-ws-001.toml", "--fleet-root=" + directory, "--context", "personal", "--write"]
            self.assertEqual(0, setup_cli.main(args))
            self.assertEqual("fleetctl.py", call.call_args.args[0])
            self.assertEqual(["--fleet-root", str(Path(directory).resolve()), "init", "machines/lab-ws-001.toml", "--context", "personal"], call.call_args.args[1])
            folder = Path(directory) / "machines"
            folder.mkdir()
            profile = folder / "lab-ws-001.toml"
            profile.write_text("preserve")
            call.reset_mock()
            with mock.patch("sys.stdout", new=io.StringIO()):
                self.assertEqual(2, setup_cli.main(args))
            call.assert_not_called()
            self.assertEqual("preserve", profile.read_text())


class PrivateStorageBoundaryTests(unittest.TestCase):
    def test_private_outputs_cannot_land_in_another_public_worktree(self):
        import path_safety
        with tempfile.TemporaryDirectory() as directory:
            parent = Path(directory)
            current = parent / "feature"
            main = parent / "main checkout"
            current.mkdir()
            (current / ".git").write_text("gitdir: fixture")
            data = "worktree " + str(main) + "\0HEAD fixture\0\0worktree " + str(current) + "\0HEAD fixture\0\0"
            with mock.patch.object(path_safety.subprocess, "run", return_value=subprocess.CompletedProcess([], 0, data, "")):
                self.assertFalse(path_safety.outside_kit(main / "private-plan.json", current))
                self.assertFalse(path_safety.outside_kit(current / "private-plan.json", current))
                self.assertTrue(path_safety.outside_kit(parent / "private-data/plan.json", current))


class NoWritesWithoutApplyTests(unittest.TestCase):
    def test_plan_refuses_a_fleet_root_inside_the_public_kit(self):
        result = subprocess.run(
            [sys.executable, str(ROOT / "scripts/setup-workstation.py"),
             "--fleet-root", str(ROOT / "templates/private-fleet"),
             "--profile", "machines/acme-ws-001.toml"],
            capture_output=True, text=True)
        self.assertEqual(2, result.returncode)
        self.assertIn("outside every public toolkit worktree", result.stderr)

    @unittest.skipIf(os.geteuid() == 0, "the walkthrough refuses root before asking")
    def test_guided_plan_export_creates_no_folders(self):
        with tempfile.TemporaryDirectory() as directory:
            fleet = Path(directory) / "fleet"
            (fleet / "machines").mkdir(parents=True)
            profile = fleet / "machines/acme-ws-001.toml"
            profile.write_text("")
            output = Path(directory) / "missing/plan.json"
            ui = UI(plain=True, stream=io.StringIO())
            with mock.patch.object(setup_cli, "path_input", side_effect=[fleet, profile, output]), \
                    mock.patch.object(ui, "choice", return_value="local-console"), \
                    mock.patch.object(setup_cli, "call") as call:
                self.assertEqual(2, setup_cli.plan_guide(ui))
            call.assert_not_called()
            self.assertFalse(output.parent.exists())

    def test_help_and_doctor_leave_no_bytecode_in_the_kit(self):
        import shutil
        with tempfile.TemporaryDirectory() as directory:
            kit = Path(directory) / "kit"
            shutil.copytree(ROOT / "scripts", kit / "scripts", ignore=shutil.ignore_patterns("__pycache__"))
            home = Path(directory) / "home"
            home.mkdir()
            stub_bin = Path(directory) / "bin"
            stub_bin.mkdir()
            for tool in ("gh", "glab"):
                shim = stub_bin / tool
                shim.write_text("#!/bin/sh\nexit 1\n")
                shim.chmod(0o755)
            # Isolated HOME/XDG and stub forge CLIs keep doctor off the host's
            # sign-ins, keyring/D-Bus daemons, and update notifiers during cleanup.
            env = {key: value for key, value in os.environ.items()
                   if key not in {"GH_TOKEN", "GITHUB_TOKEN", "GITLAB_TOKEN", "GH_CONFIG_DIR",
                                  "GLAB_CONFIG_DIR", "XDG_CONFIG_HOME", "XDG_STATE_HOME",
                                  "XDG_CACHE_HOME", "XDG_DATA_HOME", "DBUS_SESSION_BUS_ADDRESS"}}
            env["HOME"] = str(home)
            env["XDG_CONFIG_HOME"] = str(home / ".config")
            env["XDG_STATE_HOME"] = str(home / ".local/state")
            env["XDG_CACHE_HOME"] = str(home / ".cache")
            env["XDG_DATA_HOME"] = str(home / ".local/share")
            env["PATH"] = str(stub_bin) + os.pathsep + env.get("PATH", "")
            for action in ("help", "doctor"):
                result = subprocess.run(["bash", str(kit / "scripts/setup-workstation.sh"), action],
                                        capture_output=True, text=True, timeout=120, env=env)
                if action == "doctor" and result.returncode == 1 and "ALARM:" in result.stdout:
                    # The live host's /var/crash may contain pre-existing *.crash reports.
                    pass
                else:
                    self.assertEqual(0, result.returncode, action + ": " + result.stderr)
            self.assertEqual([], [str(path) for path in kit.rglob("__pycache__")])

    def test_doctor_fails_on_a_plain_file_token_without_printing_it(self):
        fake = "y" * 8
        with tempfile.TemporaryDirectory() as home:
            hosts = Path(home, ".config/gh/hosts.yml")
            hosts.parent.mkdir(parents=True)
            hosts.write_text("github.com:\n    oauth_token: " + fake + "\n")
            ui = mock.Mock()
            with mock.patch.dict(os.environ, {"HOME": home}, clear=False), \
                    mock.patch.object(setup_cli.forge_tokens, "expiry_rows", return_value=[]):
                for key in ("GH_CONFIG_DIR", "XDG_CONFIG_HOME"):
                    os.environ.pop(key, None)
                self.assertEqual(1, setup_cli.doctor(ui))
            rows = ui.table.call_args[0][1]
            self.assertIn(("Forge token", "FAIL: token in a plain file: " + str(hosts) + "; sign in again with the keyring"), rows)
            self.assertNotIn(fake, repr(ui.mock_calls))

    def test_doctor_alarms_on_var_crash_reports(self):
        with tempfile.TemporaryDirectory() as crash_dir:
            root = Path(crash_dir)
            for name in ("_usr_bin_a.1000.crash", "_usr_bin_b.1000.crash", "comma, name.crash", "line1\nline2.crash"):
                (root / name).write_text("ProblemType: Crash\n")
            os.mkfifo(root / "pipe.crash")
            target = root / "target.txt"
            target.write_text("not a crash\n")
            (root / "link.crash").symlink_to(target)
            (root / "subdir.crash").mkdir()

            ui = mock.Mock()
            with mock.patch.object(setup_cli.sys, "platform", "linux"), \
                    mock.patch.object(setup_cli.forge_tokens, "plain_token_files", return_value=[]), \
                    mock.patch.object(setup_cli.forge_tokens, "expiry_rows", return_value=[]), \
                    mock.patch.object(setup_cli, "CRASH_DIR", root):
                rc = setup_cli.doctor(ui)
            self.assertEqual(1, rc)
            rows = ui.table.call_args[0][1]
            crash_rows = [val for label, val in rows if "crash" in label.lower()]
            self.assertEqual(1, len(crash_rows))
            detail = crash_rows[0]
            self.assertIn("ALARM:", detail)
            self.assertNotIn("\n", detail)
            self.assertNotIn("pipe.crash", detail)
            self.assertNotIn("link.crash", detail)
            self.assertNotIn("subdir.crash", detail)
            for name in ("_usr_bin_a.1000.crash", "_usr_bin_b.1000.crash", "comma, name.crash", "line1\nline2.crash"):
                self.assertIn(setup_cli.json.dumps(name, ensure_ascii=True), detail)

        # Empty and missing crash directories pass with exit 0 on Linux.
        with tempfile.TemporaryDirectory() as empty_dir:
            for candidate in (Path(empty_dir), Path(empty_dir) / "missing"):
                ui = mock.Mock()
                with mock.patch.object(setup_cli.sys, "platform", "linux"), \
                        mock.patch.object(setup_cli.forge_tokens, "plain_token_files", return_value=[]), \
                        mock.patch.object(setup_cli.forge_tokens, "expiry_rows", return_value=[]), \
                        mock.patch.object(setup_cli, "CRASH_DIR", candidate):
                    self.assertEqual(0, setup_cli.doctor(ui))

    def test_doctor_skips_var_crash_on_macos(self):
        with tempfile.TemporaryDirectory() as crash_dir:
            root = Path(crash_dir)
            for name in ("_usr_bin_a.1000.crash", "_usr_bin_b.1000.crash"):
                (root / name).write_text("ProblemType: Crash\n")
            ui = mock.Mock()
            with mock.patch.object(setup_cli.sys, "platform", "darwin"), \
                    mock.patch.object(setup_cli.forge_tokens, "plain_token_files", return_value=[]), \
                    mock.patch.object(setup_cli.forge_tokens, "expiry_rows", return_value=[]), \
                    mock.patch.object(setup_cli, "CRASH_DIR", root):
                rc = setup_cli.doctor(ui)
            self.assertEqual(0, rc)
            rows = ui.table.call_args[0][1]
            crash_rows = [val for label, val in rows if "crash" in label.lower()]
            self.assertEqual(1, len(crash_rows))
            self.assertIn("skipped on macos", crash_rows[0])
            self.assertNotIn("ALARM:", crash_rows[0])

    def test_root_paths_use_isolated_python_without_bytecode(self):
        # Root cannot run in tests; -I alone ignores PYTHONDONTWRITEBYTECODE, so -B is required.
        wrapper = (ROOT / "scripts/setup-workstation.sh").read_text()
        self.assertIn("/usr/bin/python3 -I -B \"$script_dir/lib/setup_cli.py\"", wrapper)
        common = (ROOT / "scripts/lib/common.sh").read_text()
        self.assertIn("KIT_PYTHON=(/usr/bin/python3 -I -B)", common)
        self.assertIn("exec /usr/bin/env -i PATH=/usr/bin:/bin:/usr/sbin:/sbin", common)
        bootstrap = (ROOT / "scripts/bootstrap-macos.sh").read_text()
        self.assertIn("never root", bootstrap)
