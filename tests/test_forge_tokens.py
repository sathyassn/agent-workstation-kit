"""K6: the doctor finds plain-file forge tokens and warns before expiry."""
from __future__ import annotations

import datetime as dt
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts/lib"))
import forge_tokens as ft  # noqa: E402

# Fake values only, built so the privacy scan sees no token shape.
FAKE = "x" * 8


class PlainTokenTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.env = {"HOME": self.tmp.name}
        self.gh = Path(self.tmp.name, ".config/gh/hosts.yml")
        self.glab = Path(self.tmp.name, ".config/glab-cli/config.yml")
        self.gh.parent.mkdir(parents=True)
        self.glab.parent.mkdir(parents=True)

    def test_no_config_files_is_clean(self):
        self.assertEqual([], ft.plain_token_files(self.env))

    def test_keyring_configs_are_clean(self):
        self.gh.write_text("github.com:\n    users:\n        alice:\n    git_protocol: https\n    user: alice\n")
        self.glab.write_text("hosts:\n    gitlab.com:\n        token: \"\"\n        user: alice\n")
        self.assertEqual([], ft.plain_token_files(self.env))

    def test_empty_keys_never_match_the_next_line(self):
        for empty in ("", " ~", " null", ' ""', " # set by the keyring"):
            with self.subTest(value=empty):
                self.gh.write_text(f"github.com:\n    oauth_token:{empty}\n    user: alice\n")
                self.glab.write_text(f"hosts:\n    gitlab.com:\n        token:{empty}\n        user: alice\n")
                self.assertEqual([], ft.plain_token_files(self.env))

    def test_plain_gh_and_glab_tokens_are_found(self):
        self.gh.write_text(f"github.com:\n    oauth_token: {FAKE}\n    user: alice\n")
        self.glab.write_text(f"hosts:\n    gitlab.com:\n        token: {FAKE}\n")
        self.assertEqual([self.gh, self.glab], ft.plain_token_files(self.env))

    def test_config_dir_overrides_are_followed(self):
        other = Path(self.tmp.name, "elsewhere")
        other.mkdir()
        (other / "hosts.yml").write_text(f"github.com:\n    oauth_token: {FAKE}\n")
        self.assertEqual([other / "hosts.yml"], ft.plain_token_files({**self.env, "GH_CONFIG_DIR": str(other)}))

    def test_result_never_carries_the_token(self):
        self.gh.write_text(f"github.com:\n    oauth_token: {FAKE}\n")
        self.assertNotIn(FAKE, repr(ft.plain_token_files(self.env)))


class ExpiryTests(unittest.TestCase):
    TODAY = dt.date(2026, 11, 28)

    def rows(self, gh_out="", glab_out="", code=0, which=lambda tool: "/usr/bin/" + tool):
        def run(argv, **_):
            return subprocess.CompletedProcess(argv, code, gh_out if argv[0] == "gh" else glab_out, "")
        return dict(ft.expiry_rows(run=run, today=self.TODAY, which=which))

    def test_far_expiry_is_ok(self):
        rows = self.rows("HTTP/2.0 200 OK\ngithub-authentication-token-expiration: 2027-11-28 12:00:00 UTC\n\n{}",
                         '{"expires_at": "2027-11-27"}')
        self.assertTrue(rows["GitHub token"].startswith("ok: expires 2027-11-28 (365 days)"))
        self.assertTrue(rows["GitLab token"].startswith("ok: expires 2027-11-27"))

    def test_expiry_within_14_days_warns(self):
        rows = self.rows("Github-Authentication-Token-Expiration: 2026-12-12 00:00:00 UTC\n",
                         '{"expires_at": "2026-12-01"}')
        self.assertEqual("WARN: renew now: expires 2026-12-12 (14 days)", rows["GitHub token"])
        self.assertEqual("WARN: renew now: expires 2026-12-01 (3 days)", rows["GitLab token"])

    def test_missing_expiry_and_sign_in_are_reported(self):
        self.assertEqual("no expiry reported", self.rows("HTTP/2.0 200 OK\n", "{}")["GitHub token"])
        self.assertIn("not signed in", self.rows(code=1)["GitLab token"])

    def test_malformed_dates_report_no_expiry(self):
        rows = self.rows("github-authentication-token-expiration: 2026-13-45 00:00:00 UTC\n",
                         '{"expires_at": "soon"}')
        self.assertEqual("no expiry reported", rows["GitHub token"])
        self.assertEqual("no expiry reported", rows["GitLab token"])

    def test_tools_not_installed_add_no_rows(self):
        self.assertEqual({}, self.rows(which=lambda tool: None))


if __name__ == "__main__":
    unittest.main()
