"""Unit tests for scripts/os-update-check.py and scripts/apply-os-updates-linux.sh."""
from __future__ import annotations

import importlib.util
import json
import os
from pathlib import Path
import stat
import subprocess
import tempfile
import unittest


REPO_ROOT = Path(__file__).resolve().parent.parent
CHECK_SCRIPT = REPO_ROOT / "scripts" / "os-update-check.py"
APPLY_SCRIPT = REPO_ROOT / "scripts" / "apply-os-updates-linux.sh"


def load_module():
    spec = importlib.util.spec_from_file_location("os_update_check", CHECK_SCRIPT)
    assert spec and spec.loader
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


mod = load_module()


class OsUpdateCheckTests(unittest.TestCase):
    def test_parse_and_classify_phased_security_kernel_regular(self):
        apt_out = "\n".join([
            "Listing... Done",
            "gnupg/resolute-updates 2.4.8-4ubuntu3.2 amd64 [upgradable from: 2.4.8-4ubuntu3.1]",
            "openssl/resolute-security 3.0.13-1ubuntu3.5 amd64 [upgradable from: 3.0.13-1ubuntu3.4]",
            "linux-image-7.0.0-49-generic/resolute-updates 7.0.0-49.1 amd64 [upgradable from: 7.0.0-48.1]",
            "curl/resolute-updates 8.5.0-2ubuntu10.6 amd64 [upgradable from: 8.5.0-2ubuntu10.5]",
        ])
        policy_out = "\n".join([
            "gnupg:",
            "  Installed: 2.4.8-4ubuntu3.1",
            "  Candidate: 2.4.8-4ubuntu3.2",
            "  Version table:",
            "     2.4.8-4ubuntu3.2 500 (phased 90%)",
            "        500 http://archive.ubuntu.com/ubuntu resolute-updates/main amd64 Packages",
            " *** 2.4.8-4ubuntu3.1 100",
            "openssl:",
            "  Installed: 3.0.13-1ubuntu3.4",
            "  Candidate: 3.0.13-1ubuntu3.5",
            "  Version table:",
            "     3.0.13-1ubuntu3.5 500",
            "        500 http://security.ubuntu.com/ubuntu resolute-security/main amd64 Packages",
            "linux-image-7.0.0-49-generic:",
            "  Installed: 7.0.0-48.1",
            "  Candidate: 7.0.0-49.1",
            "  Version table:",
            "     7.0.0-49.1 500",
            "        500 http://archive.ubuntu.com/ubuntu resolute-updates/main amd64 Packages",
            "curl:",
            "  Installed: 8.5.0-2ubuntu10.5",
            "  Candidate: 8.5.0-2ubuntu10.6",
            "  Version table:",
            "     8.5.0-2ubuntu10.6 500",
            "        500 http://archive.ubuntu.com/ubuntu resolute-updates/main amd64 Packages",
        ])
        upgradable = mod.parse_apt_upgradable(apt_out)
        policy = mod.parse_apt_policy(policy_out)
        buckets = mod.classify_apt_packages(upgradable, policy)
        self.assertEqual(["gnupg"], buckets["phased"])
        self.assertEqual(["openssl"], buckets["security"])
        self.assertEqual(["linux-image-7.0.0-49-generic"], buckets["kernel"])
        self.assertEqual(["curl"], buckets["regular"])

    def test_snap_parsing_and_fail_soft(self):
        self.assertEqual(("ok", []), mod.parse_snap_refresh_list("All snaps up to date.\n", 0))
        self.assertEqual(("ok", []), mod.parse_snap_refresh_list("All snaps up to date.\n", 1))
        self.assertEqual(("error", []), mod.parse_snap_refresh_list("error: cannot communicate\n", 1))
        snap_out = "Name      Version   Rev   Size   Publisher  Notes\ncore24    20261201  2322  66MB   canonical  base\nfirefox   133.0     5001  250MB  mozilla    -\n"
        self.assertEqual(("ok", ["core24", "firefox"]), mod.parse_snap_refresh_list(snap_out, 0))

    def test_reboot_and_kernel_detection(self):
        dpkg_out = "\n".join([
            "install ok installed\tlinux-image-7.0.0-44-generic",
            "install ok installed\tlinux-image-7.0.0-48-generic",
            "deinstall ok config-files\tlinux-image-7.0.0-49-generic",
        ])
        kernels = mod.list_installed_kernels(dpkg_out)
        self.assertEqual(["7.0.0-44-generic", "7.0.0-48-generic"], kernels)
        with tempfile.TemporaryDirectory() as tmp:
            flag = Path(tmp) / "reboot-required"
            pkgs = Path(tmp) / "reboot-required.pkgs"
            clean = mod.detect_reboot_status(flag, pkgs, "7.0.0-48-generic", kernels)
            self.assertFalse(clean["reboot_required"])
            self.assertFalse(clean["kernel_mismatch"])
            flag.write_text("*** System restart required ***\n")
            pkgs.write_text("linux-image-7.0.0-48-generic\n")
            dirty = mod.detect_reboot_status(flag, pkgs, "7.0.0-44-generic", kernels)
            self.assertTrue(dirty["reboot_required"])
            self.assertTrue(dirty["kernel_mismatch"])
            self.assertEqual(["linux-image-7.0.0-48-generic"], dirty["reboot_required_pkgs"])

    def test_zero_spam_policy_and_deduplication(self):
        now = 1_800_000_000.0
        # Phased-only is silent.
        phased_only = mod.evaluate_policy(
            packages={"security": [], "kernel": [], "regular": [], "phased": ["gnupg"], "snap": []},
            reboot_required=False,
            reboot_pkgs=[],
            kernel_mismatch=False,
            unattended_last_mtime=now - 3600,
            now_ts=now,
        )
        self.assertFalse(phased_only["action_needed"])
        self.assertEqual("none", phased_only["urgency"])

        # Security update not auto-installed within 24h -> URGENT.
        sec_urgent = mod.evaluate_policy(
            packages={"security": ["openssl"], "kernel": [], "regular": [], "phased": [], "snap": []},
            reboot_required=False,
            reboot_pkgs=[],
            kernel_mismatch=False,
            unattended_last_mtime=now - 25 * 3600,
            now_ts=now,
        )
        self.assertTrue(sec_urgent["action_needed"])
        self.assertEqual("URGENT", sec_urgent["urgency"])

        # Same fingerprint 1 day later is deduplicated.
        deduped = mod.evaluate_policy(
            packages={"security": ["openssl"], "kernel": [], "regular": [], "phased": [], "snap": []},
            reboot_required=False,
            reboot_pkgs=[],
            kernel_mismatch=False,
            unattended_last_mtime=now - 25 * 3600,
            now_ts=now + 86400,
            prior_state=sec_urgent["state"],
        )
        self.assertFalse(deduped["action_needed"])
        self.assertTrue(deduped["deduplicated"])

        # After 7 days, same fingerprint re-alerts.
        realerted = mod.evaluate_policy(
            packages={"security": ["openssl"], "kernel": [], "regular": [], "phased": [], "snap": []},
            reboot_required=False,
            reboot_pkgs=[],
            kernel_mismatch=False,
            unattended_last_mtime=now - 25 * 3600,
            now_ts=now + 8 * 86400,
            prior_state=sec_urgent["state"],
        )
        self.assertTrue(realerted["action_needed"])
        self.assertFalse(realerted["deduplicated"])

        # Kernel reboot required -> IMPORTANT.
        reboot_imp = mod.evaluate_policy(
            packages={"security": [], "kernel": [], "regular": [], "phased": [], "snap": []},
            reboot_required=True,
            reboot_pkgs=["linux-image-7.0.0-49-generic"],
            kernel_mismatch=True,
            unattended_last_mtime=now - 3600,
            now_ts=now,
        )
        self.assertTrue(reboot_imp["action_needed"])
        self.assertEqual("IMPORTANT", reboot_imp["urgency"])

        # >= 15 non-phased apt updates -> normal.
        batch = mod.evaluate_policy(
            packages={"security": [], "kernel": [], "regular": [f"pkg{i}" for i in range(15)], "phased": [], "snap": []},
            reboot_required=False,
            reboot_pkgs=[],
            kernel_mismatch=False,
            unattended_last_mtime=now - 3600,
            now_ts=now,
        )
        self.assertTrue(batch["action_needed"])
        self.assertEqual("normal", batch["urgency"])

    def test_unattended_stamp_resolution_and_unavailable_not_urgent(self):
        self.assertEqual(Path("/var/lib/apt/periodic/unattended-upgrades-stamp"), mod.DEFAULT_UNATTENDED_STAMP)
        now = 1_800_000_000.0
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            primary = tmp_path / "unattended-upgrades-stamp"
            upgrade_fb = tmp_path / "upgrade-stamp"
            log_fb = tmp_path / "unattended-upgrades.log"

            # None exist -> unavailable
            mtime, src = mod.resolve_unattended_upgrade_status(primary, fallback_paths=(upgrade_fb, log_fb))
            self.assertIsNone(mtime)
            self.assertEqual("unavailable", src)

            # Log fallback used when stamps are absent
            log_fb.write_text("run\n", encoding="utf-8")
            os.utime(log_fb, (now - 100, now - 100))
            mtime, src = mod.resolve_unattended_upgrade_status(primary, fallback_paths=(upgrade_fb, log_fb))
            self.assertIsNotNone(mtime)
            self.assertEqual("log-mtime-fallback", src)

            # upgrade-stamp takes precedence over log
            upgrade_fb.write_text("", encoding="utf-8")
            os.utime(upgrade_fb, (now - 50, now - 50))
            mtime, src = mod.resolve_unattended_upgrade_status(primary, fallback_paths=(upgrade_fb, log_fb))
            self.assertEqual("upgrade-stamp-fallback", src)

            # unattended-upgrades-stamp takes precedence over fallbacks
            primary.write_text("", encoding="utf-8")
            os.utime(primary, (now - 10, now - 10))
            mtime, src = mod.resolve_unattended_upgrade_status(primary, fallback_paths=(upgrade_fb, log_fb))
            self.assertEqual("stamp", src)

        # Unavailable stamp with pending security update must NOT falsely escalate to URGENT
        sec_unavail = mod.evaluate_policy(
            packages={"security": ["openssl"], "kernel": [], "regular": [], "phased": [], "snap": []},
            reboot_required=False,
            reboot_pkgs=[],
            kernel_mismatch=False,
            unattended_last_mtime=None,
            now_ts=now,
        )
        self.assertTrue(sec_unavail["action_needed"])
        self.assertEqual("IMPORTANT", sec_unavail["urgency"])
        self.assertIn("stamp unavailable", sec_unavail["reason"])

    def test_atomic_json_write(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "nested" / "status.json"
            mod.write_json_atomic(out, {"schema": mod.SCHEMA_VERSION, "action_needed": False})
            data = json.loads(out.read_text(encoding="utf-8"))
            self.assertEqual(mod.SCHEMA_VERSION, data["schema"])


class ApplyOsUpdatesScriptTests(unittest.TestCase):
    def test_shebang_and_zero_exclamation_marks_in_body(self):
        lines = APPLY_SCRIPT.read_text(encoding="utf-8").splitlines()
        self.assertGreaterEqual(len(lines), 1)
        self.assertEqual("#!/bin/sh", lines[0])
        self.assertNotIn("!", "\n".join(lines[1:]))

    def test_dpkg_conffile_options_and_remv_guard_present(self):
        text = APPLY_SCRIPT.read_text(encoding="utf-8")
        self.assertIn("-o Dpkg::Options::=--force-confdef", text)
        self.assertIn("-o Dpkg::Options::=--force-confold", text)
        self.assertIn("/^Remv /", text)

    def test_dry_run_warns_on_remv_lines(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            stubs = tmp_path / "stubs"
            stubs.mkdir()
            apt_stub = stubs / "apt-get"
            apt_stub.write_text(
                "#!/bin/sh\n"
                "echo 'Inst pkg-a [1.0] (1.1 ubuntu)'\n"
                "echo 'Remv old-pkg [1.0]'\n",
                encoding="utf-8",
            )
            apt_stub.chmod(stat.S_IRWXU)
            snap_stub = stubs / "snap"
            snap_stub.write_text("#!/bin/sh\necho 'All snaps up to date.'\n", encoding="utf-8")
            snap_stub.chmod(stat.S_IRWXU)
            uname_stub = stubs / "uname"
            uname_stub.write_text("#!/bin/sh\necho Linux\n", encoding="utf-8")
            uname_stub.chmod(stat.S_IRWXU)
            env = {
                **os.environ,
                "PATH": f"{stubs}:{os.environ.get('PATH', '')}",
                "AWK_OS_UPDATE_TEST_MODE": "1",
            }
            res = subprocess.run(
                [str(APPLY_SCRIPT), "--dry-run", "--run-id", "remv-check"],
                env=env,
                text=True,
                capture_output=True,
                check=False,
            )
            self.assertEqual(0, res.returncode, res.stderr)
            self.assertIn("Remv old-pkg [1.0]", res.stderr)
            self.assertIn("1 removals", res.stdout)

    def test_a11_refusal_on_agent_env_marker(self):
        env = {**os.environ, "ORCA_SESSION_ID": "test-session"}
        env.pop("AWK_OS_UPDATE_TEST_MODE", None)
        res = subprocess.run(
            ["sh", str(APPLY_SCRIPT), "--dry-run", "--run-id", "test-a11"],
            env=env,
            text=True,
            capture_output=True,
            check=False,
        )
        self.assertEqual(2, res.returncode)
        self.assertIn("REFUSED (A11)", res.stderr)

    def test_test_mode_forbidden_in_apply(self):
        env = {**os.environ, "AWK_OS_UPDATE_TEST_MODE": "1"}
        res = subprocess.run(
            ["sh", str(APPLY_SCRIPT), "--apply", "--run-id", "test-apply-refuse"],
            env=env,
            text=True,
            capture_output=True,
            check=False,
        )
        self.assertEqual(2, res.returncode)
        self.assertIn("REFUSED (A11)", res.stderr)

    def test_dry_run_emits_exit_record(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            stubs = tmp_path / "stubs"
            stubs.mkdir()
            apt_stub = stubs / "apt-get"
            apt_stub.write_text(
                "#!/bin/sh\n"
                "echo 'Inst pkg-a [1.0] (1.1 ubuntu)'\n"
                "echo 'Inst pkg-b [2.0] (2.1 ubuntu)'\n",
                encoding="utf-8",
            )
            apt_stub.chmod(stat.S_IRWXU)
            snap_stub = stubs / "snap"
            snap_stub.write_text(
                "#!/bin/sh\n"
                "echo 'Name   Version  Rev  Size  Publisher  Notes'\n"
                "echo 'core24 2026     123  60MB  canonical  base'\n",
                encoding="utf-8",
            )
            snap_stub.chmod(stat.S_IRWXU)
            uname_stub = stubs / "uname"
            uname_stub.write_text("#!/bin/sh\necho Linux\n", encoding="utf-8")
            uname_stub.chmod(stat.S_IRWXU)
            reboot_flag = tmp_path / "reboot-required"
            reboot_flag.write_text("reboot\n", encoding="utf-8")
            ret_file = tmp_path / "return.log"

            env = {
                **os.environ,
                "PATH": f"{stubs}:{os.environ.get('PATH', '')}",
                "AWK_OS_UPDATE_TEST_MODE": "1",
            }
            res = subprocess.run(
                [
                    "sh",
                    str(APPLY_SCRIPT),
                    "--dry-run",
                    "--run-id",
                    "run-20261213",
                    "--return-file",
                    str(ret_file),
                    "--reboot-flag",
                    str(reboot_flag),
                ],
                env=env,
                text=True,
                capture_output=True,
                check=False,
            )
            self.assertEqual(0, res.returncode, res.stderr)
            expected = "EXIT run-20261213 0 dry-run 2 apt, 1 snap, reboot=yes"
            self.assertIn(expected, res.stdout)
            self.assertIn(expected, ret_file.read_text(encoding="utf-8"))

    def test_refuses_non_linux_host(self):
        with tempfile.TemporaryDirectory() as tmp:
            stubs = Path(tmp) / "stubs"
            stubs.mkdir()
            uname_stub = stubs / "uname"
            uname_stub.write_text("#!/bin/sh\necho Darwin\n", encoding="utf-8")
            uname_stub.chmod(stat.S_IRWXU)
            env = {
                **os.environ,
                "PATH": f"{stubs}:{os.environ.get('PATH', '')}",
                "AWK_OS_UPDATE_TEST_MODE": "1",
            }
            res = subprocess.run(
                ["sh", str(APPLY_SCRIPT), "--dry-run", "--run-id", "darwin-refuse"],
                env=env,
                text=True,
                capture_output=True,
                check=False,
            )
            self.assertEqual(1, res.returncode, res.stderr)
            self.assertIn("This script supports Linux only.", res.stderr)


if __name__ == "__main__":
    unittest.main()
