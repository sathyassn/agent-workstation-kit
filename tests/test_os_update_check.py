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

    def test_output_files_of_somebody_else_are_refused_before_any_write(self):
        # A15: --out and --state-file never replace a file that this script did not write.
        with tempfile.TemporaryDirectory() as tmp:
            notes = Path(tmp) / "notes.json"
            notes.write_text('{"todo": "keep me"}\n', encoding="utf-8")
            text_file = Path(tmp) / "notes.txt"
            text_file.write_text("keep me\n", encoding="utf-8")
            fresh = Path(tmp) / "fresh.json"
            for argv in (["--out", str(notes)], ["--state-file", str(text_file)],
                         ["--state-file", str(fresh), "--out", str(text_file)]):
                with self.subTest(argv=argv):
                    self.assertEqual(2, mod.main(argv))
            self.assertEqual('{"todo": "keep me"}\n', notes.read_text(encoding="utf-8"))
            self.assertEqual("keep me\n", text_file.read_text(encoding="utf-8"))
            self.assertFalse(fresh.exists())

    def _sample_report(self, *, fingerprint: str = "f", action_needed: bool = False) -> dict[str, object]:
        payload: dict[str, object] = {
            "tool": mod.TOOL_NAME,
            "report_version": mod.REPORT_VERSION,
            "schema": mod.SCHEMA_VERSION,
            "generated_at": "2026-12-27T00:00:00Z",
            "apt_status": "ok",
            "snap_status": "ok",
            "running_kernel": "6.8.0-generic",
            "newest_installed_kernel": "6.8.0-generic",
            "kernel_mismatch": False,
            "reboot_required": False,
            "reboot_required_pkgs": [],
            "unattended_upgrades_last_run": None,
            "unattended_upgrades_stamp_source": "unavailable",
            "counts": {"security": 0, "kernel": 0, "regular": 0, "phased": 0, "snap": 0, "non_phased_apt": 0},
            "packages": {"security": [], "kernel": [], "regular": [], "phased": [], "snap": []},
            "fingerprint": fingerprint,
            "action_needed": action_needed,
            "deduplicated": False,
            "urgency": "none",
            "reason": "clean",
        }
        return mod.stamp_provenance(payload)

    def _sample_state(self, *, fingerprint: str = "f") -> dict[str, object]:
        payload: dict[str, object] = {
            "tool": mod.TOOL_NAME,
            "state_version": mod.STATE_VERSION,
            "fingerprint": fingerprint,
            "first_seen_ts": 1.0,
            "last_notified_fingerprint": None,
            "last_notified_ts": None,
            "last_notified_urgency": "none",
        }
        return mod.stamp_provenance(payload)

    def test_own_output_files_and_new_paths_are_accepted(self):
        with tempfile.TemporaryDirectory() as tmp:
            report = Path(tmp) / "status.json"
            mod.write_json_atomic(report, self._sample_report())
            state = Path(tmp) / "state.json"
            mod.write_json_atomic(state, self._sample_state())
            self.assertIsNone(mod.foreign_output(report, mod.REPORT_KEYS))
            self.assertIsNone(mod.foreign_output(state, mod.STATE_KEYS))
            self.assertIsNone(mod.foreign_output(Path(tmp) / "new.json", mod.REPORT_KEYS))
            link = Path(tmp) / "link.json"
            link.symlink_to(report)
            self.assertIsNotNone(mod.foreign_output(link, mod.REPORT_KEYS))

    def test_foreign_json_with_matching_keys_without_tool_version_is_refused(self):
        # Point 16: unrelated JSON matching subset keys without exact schema must be refused.
        with tempfile.TemporaryDirectory() as tmp:
            fake_report = Path(tmp) / "fake-report.json"
            fake_report.write_text(json.dumps({
                "schema": 1, "generated_at": "x", "fingerprint": "f",
                "action_needed": False, "counts": {},
            }), encoding="utf-8")
            self.assertIsNotNone(mod.foreign_output(fake_report, mod.REPORT_KEYS))
            self.assertEqual(2, mod.main(["--out", str(fake_report)]))
            fake_state = Path(tmp) / "fake-state.json"
            fake_state.write_text(json.dumps({
                "fingerprint": "f", "first_seen_ts": 1.0, "last_notified_fingerprint": None,
            }), encoding="utf-8")
            self.assertIsNotNone(mod.foreign_output(fake_state, mod.STATE_KEYS))
            self.assertEqual(2, mod.main(["--state-file", str(fake_state)]))

    def test_edited_versioned_file_is_kept_and_legacy_file_migrates_with_backup(self):
        # Point 2: a versioned file with an extra user field or edited value is
        # refused and preserved; recognized unmarked legacy output from the
        # previous release is backed up and migrated cleanly.
        from unittest import mock

        with tempfile.TemporaryDirectory() as tmp:
            top = Path(tmp)
            # 1. Versioned file with extra user field -> refused.
            edited_extra = top / "edited-extra.json"
            rep = self._sample_report()
            rep["user_note"] = "keep my note"
            edited_extra.write_text(json.dumps(rep, indent=2) + "\n", encoding="utf-8")
            before_extra = edited_extra.read_text(encoding="utf-8")
            self.assertEqual(2, mod.main(["--out", str(edited_extra)]))
            self.assertEqual(before_extra, edited_extra.read_text(encoding="utf-8"))

            # 2. Versioned file with modified value -> refused (content_sha256 mismatch).
            edited_val = top / "edited-val.json"
            rep2 = self._sample_report()
            rep2["reason"] = "hand edited reason"
            edited_val.write_text(json.dumps(rep2, indent=2) + "\n", encoding="utf-8")
            before_val = edited_val.read_text(encoding="utf-8")
            self.assertEqual(2, mod.main(["--out", str(edited_val)]))
            self.assertEqual(before_val, edited_val.read_text(encoding="utf-8"))

            # 3. Unmarked legacy output from previous release -> backed up and migrated.
            legacy_out = top / "legacy-status.json"
            legacy_rep = {k: v for k, v in self._sample_report().items() if k in mod.LEGACY_REPORT_KEYS}
            legacy_out.write_text(json.dumps(legacy_rep, indent=2) + "\n", encoding="utf-8")
            legacy_state = top / "legacy-state.json"
            legacy_st = {k: v for k, v in self._sample_state().items() if k in mod.LEGACY_STATE_KEYS}
            legacy_state.write_text(json.dumps(legacy_st, indent=2) + "\n", encoding="utf-8")

            with mock.patch.object(
                mod,
                "collect_live_status",
                return_value=(self._sample_report(fingerprint="newfp"), self._sample_state(fingerprint="newfp")),
            ):
                rc = mod.main(["--out", str(legacy_out), "--state-file", str(legacy_state)])
            self.assertEqual(0, rc)
            migrated = json.loads(legacy_out.read_text(encoding="utf-8"))
            self.assertEqual(mod.TOOL_NAME, migrated["tool"])
            self.assertEqual(mod.REPORT_VERSION, migrated["report_version"])
            self.assertEqual("newfp", migrated["fingerprint"])
            out_backups = list(top.glob("legacy-status.json.legacy-backup-*"))
            st_backups = list(top.glob("legacy-state.json.legacy-backup-*"))
            self.assertEqual(1, len(out_backups))
            self.assertEqual(1, len(st_backups))
            self.assertEqual(0o600, out_backups[0].stat().st_mode & 0o777)
            self.assertEqual(legacy_rep, json.loads(out_backups[0].read_text(encoding="utf-8")))

            # 4. Owned file edited during collection -> refused at publish snapshot check.
            raced = top / "raced-owned.json"
            mod.write_json_atomic(raced, self._sample_report(fingerprint="old"))
            def edit_during_collect(**_kwargs):
                mod.write_json_atomic(raced, self._sample_report(fingerprint="concurrent"))
                return (self._sample_report(fingerprint="mine"), self._sample_state(fingerprint="mine"))
            with mock.patch.object(mod, "collect_live_status", side_effect=edit_during_collect):
                rc = mod.main(["--out", str(raced)])
            self.assertEqual(1, rc)
            self.assertEqual("concurrent", json.loads(raced.read_text(encoding="utf-8"))["fingerprint"])

    def test_recheck_before_replace_and_report_published_before_state(self):
        # Points 16 & 17: aliased paths are refused; a foreign file appearing
        # during collection aborts report publication before state is written.
        from unittest import mock

        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "status.json"
            state = Path(tmp) / "state.json"
            # Aliased paths rejected before any write.
            self.assertEqual(2, mod.main(["--out", str(out), "--state-file", str(out)]))
            self.assertFalse(out.exists())

            # Foreign file written during collect_live_status stops report write
            # AND leaves state file unwritten (so alert is not suppressed).
            def collect_and_plant(**_kwargs):
                out.write_text('{"personal": "keep"}\n', encoding="utf-8")
                return (
                    self._sample_report(fingerprint="fp1", action_needed=True),
                    self._sample_state(fingerprint="fp1"),
                )

            with mock.patch.object(mod, "collect_live_status", side_effect=collect_and_plant):
                rc = mod.main(["--out", str(out), "--state-file", str(state)])
            self.assertEqual(1, rc)
            self.assertEqual('{"personal": "keep"}\n', out.read_text(encoding="utf-8"))
            self.assertFalse(state.exists())

            # Verify publication order: report is written before state.
            order: list[Path] = []
            orig_write = mod.write_json_atomic
            def tracking_write(path: Path, payload: dict[str, object], **kwargs):
                order.append(path)
                return orig_write(path, payload, **kwargs)

            out2 = Path(tmp) / "status2.json"
            state2 = Path(tmp) / "state2.json"
            with mock.patch.object(mod, "collect_live_status", return_value=(
                self._sample_report(fingerprint="fp2", action_needed=True),
                self._sample_state(fingerprint="fp2"),
            )), mock.patch.object(mod, "write_json_atomic", side_effect=tracking_write):
                rc = mod.main(["--out", str(out2), "--state-file", str(state2)])
            self.assertEqual(0, rc)
            self.assertEqual([out2, state2], order)

    def test_state_stays_when_nobody_reads_the_printed_report(self):
        # The reader of the pipe is gone: the state must not record an alert
        # that nobody saw, or the next run hides it.
        import contextlib
        import io
        from unittest import mock

        with tempfile.TemporaryDirectory() as tmp:
            state = Path(tmp) / "state.json"
            read_end, write_end = os.pipe()
            os.close(read_end)
            closed_pipe = os.fdopen(write_end, "w", encoding="utf-8")
            errors = io.StringIO()
            try:
                with mock.patch.object(mod, "collect_live_status", return_value=(
                    self._sample_report(fingerprint="fp3", action_needed=True),
                    self._sample_state(fingerprint="fp3"),
                )), contextlib.redirect_stdout(closed_pipe), contextlib.redirect_stderr(errors):
                    rc = mod.main(["--state-file", str(state)])
            finally:
                with contextlib.suppress(BrokenPipeError):
                    closed_pipe.close()
            self.assertFalse(state.exists())
            self.assertEqual(1, rc)
            self.assertIn("ERROR: ", errors.getvalue())

    def test_report_preserves_owner_and_mode_and_stops_on_backup_dir_sync_error(self):
        # Final point 8: replacing an existing report preserves its owner and mode,
        # and failing to sync the legacy backup folder stops before replacing.
        from unittest import mock

        with tempfile.TemporaryDirectory() as tmp:
            top = Path(tmp)
            report = top / "status.json"
            mod.write_json_atomic(report, self._sample_report(fingerprint="old"))
            report.chmod(0o640)
            st_before = report.stat()

            # Simulate a differing owner uid/gid via stat so chown is exercised even unprivileged.
            orig_fstat = os.fstat
            fake_uid = st_before.st_uid + 100
            fake_gid = st_before.st_gid + 100
            def fake_fstat(fd):
                st = orig_fstat(fd)
                if st.st_ino == st_before.st_ino and st.st_dev == st_before.st_dev:
                    return os.stat_result((
                        st.st_mode, st.st_ino, st.st_dev, st.st_nlink,
                        fake_uid, fake_gid, st.st_size, st.st_atime, st.st_mtime, st.st_ctime,
                    ))
                return st

            chown_calls: list[tuple[int, int]] = []
            def fake_chown(_path, uid, gid, **_kwargs):
                chown_calls.append((uid, gid))

            with mock.patch.object(mod, "collect_live_status", return_value=(
                self._sample_report(fingerprint="new"),
                self._sample_state(fingerprint="new"),
            )), mock.patch.object(mod.os, "fstat", side_effect=fake_fstat), \
                mock.patch.object(mod.os, "chown", side_effect=fake_chown):
                rc = mod.main(["--out", str(report)])
            self.assertEqual(0, rc)
            self.assertEqual(0o640, report.stat().st_mode & 0o777)
            self.assertEqual([(fake_uid, fake_gid)], chown_calls)

            # Failing to fsync the folder of legacy backups must stop BEFORE replacing.
            legacy_out = top / "legacy.json"
            legacy_rep = {k: v for k, v in self._sample_report().items() if k in mod.LEGACY_REPORT_KEYS}
            legacy_text = json.dumps(legacy_rep, indent=2) + "\n"
            legacy_out.write_text(legacy_text, encoding="utf-8")

            orig_fsync = os.fsync
            def fail_dir_fsync(fd):
                if stat.S_ISDIR(os.fstat(fd).st_mode):
                    raise OSError(5, "simulated dir fsync failure")
                return orig_fsync(fd)

            with mock.patch.object(mod, "collect_live_status", return_value=(
                self._sample_report(fingerprint="migrated"),
                self._sample_state(fingerprint="migrated"),
            )), mock.patch.object(mod.os, "fsync", side_effect=fail_dir_fsync):
                rc2 = mod.main(["--out", str(legacy_out)])
            self.assertEqual(1, rc2)
            self.assertEqual(legacy_text, legacy_out.read_text(encoding="utf-8"))

    def test_final_check_after_rights_retries_once_and_stops_on_second_change(self):
        # KTR112 point 4: live-file check runs last, directly before os.replace
        # after rights and legacy backup. One valid change restarts once from
        # the new content; a foreign edit or a second change stops without writing.
        with tempfile.TemporaryDirectory() as tmp:
            top = Path(tmp)

            # 1. Single valid change (mode 0640 -> 0600 and new owned report) before
            # final check: restarts once and publishes with the new mode 0600.
            one_change = top / "one-change.json"
            mod.write_json_atomic(one_change, self._sample_report(fingerprint="v1"))
            one_change.chmod(0o640)
            status1, snap1, reason1 = mod.inspect_output(one_change, mod.REPORT_KEYS)
            self.assertIsNone(reason1)
            attempts1: list[int] = []

            def mutate_once(attempt: int) -> None:
                attempts1.append(attempt)
                if attempt == 0:
                    mod.write_json_atomic(one_change, self._sample_report(fingerprint="v1b"))
                    one_change.chmod(0o600)

            mod.write_json_atomic(
                one_change,
                self._sample_report(fingerprint="v2"),
                expected_keys=mod.REPORT_KEYS,
                expected_status=status1,
                expected_snapshot=snap1,
                _before_final_check=mutate_once,
            )
            self.assertEqual([0, 1], attempts1)
            self.assertEqual(0o600, one_change.stat().st_mode & 0o777)
            self.assertEqual("v2", json.loads(one_change.read_text(encoding="utf-8"))["fingerprint"])

            # 2. Foreign user edit after rights/backup: stops immediately and writes nothing.
            foreign_change = top / "foreign-change.json"
            mod.write_json_atomic(foreign_change, self._sample_report(fingerprint="v1"))
            status2, snap2, reason2 = mod.inspect_output(foreign_change, mod.REPORT_KEYS)
            self.assertIsNone(reason2)
            attempts2: list[int] = []

            def plant_foreign(attempt: int) -> None:
                attempts2.append(attempt)
                foreign_change.write_text('{"personal": "keep"}\n', encoding="utf-8")

            with self.assertRaises(OSError):
                mod.write_json_atomic(
                    foreign_change,
                    self._sample_report(fingerprint="v2"),
                    expected_keys=mod.REPORT_KEYS,
                    expected_status=status2,
                    expected_snapshot=snap2,
                    _before_final_check=plant_foreign,
                )
            self.assertEqual([0], attempts2)
            self.assertEqual('{"personal": "keep"}\n', foreign_change.read_text(encoding="utf-8"))

            # 3. Valid change on BOTH attempts: stops on the second change and writes nothing.
            two_changes = top / "two-changes.json"
            mod.write_json_atomic(two_changes, self._sample_report(fingerprint="v1"))
            status3, snap3, reason3 = mod.inspect_output(two_changes, mod.REPORT_KEYS)
            self.assertIsNone(reason3)
            attempts3: list[int] = []

            def mutate_twice(attempt: int) -> None:
                attempts3.append(attempt)
                mod.write_json_atomic(two_changes, self._sample_report(fingerprint=f"other-{attempt}"))

            with self.assertRaises(OSError) as ctx:
                mod.write_json_atomic(
                    two_changes,
                    self._sample_report(fingerprint="v2"),
                    expected_keys=mod.REPORT_KEYS,
                    expected_status=status3,
                    expected_snapshot=snap3,
                    _before_final_check=mutate_twice,
                )
            self.assertIn("changed again before rename", str(ctx.exception))
            self.assertEqual([0, 1], attempts3)
            self.assertEqual("other-1", json.loads(two_changes.read_text(encoding="utf-8"))["fingerprint"])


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
