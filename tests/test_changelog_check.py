"""The changelog-entry check, run against temporary Git repositories."""
from __future__ import annotations
import contextlib
import importlib.util
import io
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

ROOT = Path(__file__).resolve().parents[1]
SPEC = importlib.util.spec_from_file_location("check_repository", ROOT / "tests/check_repository.py")
check = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(check)
TOOL_SPEC = importlib.util.spec_from_file_location("assemble_changelog", ROOT / "scripts/assemble_changelog.py")
tool = importlib.util.module_from_spec(TOOL_SPEC)
sys.modules[TOOL_SPEC.name] = tool
TOOL_SPEC.loader.exec_module(tool)

BASE_LOG = "# Changelog\n\n## [Unreleased]\n\n### Added\n\n- Earlier entry. ([#1])\n\n## [0.1.0] - 2026-01-01\n"


class ChangelogEntryTests(unittest.TestCase):
    def setUp(self):
        self.folder = tempfile.TemporaryDirectory()
        self.addCleanup(self.folder.cleanup)
        self.root = Path(self.folder.name)
        self.git("init", "-q", "-b", "main")
        (self.root / "scripts").mkdir()
        (self.root / "scripts/tool.sh").write_text("echo one\n")
        (self.root / "docs").mkdir()
        (self.root / "docs/guide.md").write_text("guide\n")
        (self.root / "CHANGELOG.md").write_text(BASE_LOG)
        self.fragment("README.md", "# Fragments\n\n- Not an entry.\n")
        self.fragment("TSK-100.md", "### Added\n\n- Pending entry (TSK-100).\n")
        self.commit("base")

    def git(self, *arguments):
        return subprocess.run(["git", "-C", str(self.root), *arguments], capture_output=True, text=True, check=True)

    def commit(self, message):
        self.git("add", "-A")
        self.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", message)
        self.base = self.git("rev-parse", "HEAD").stdout.strip()

    def fragment(self, name, text):
        (self.root / "changelog.d").mkdir(exist_ok=True)
        (self.root / "changelog.d" / name).write_text(text)

    def issue(self):
        return check.changelog_entry_issue(self.root, self.base)

    def test_script_change_without_entry_fails(self):
        (self.root / "scripts/tool.sh").write_text("echo two\n")
        self.assertIn("adds no changelog entry", self.issue())

    def test_script_change_with_a_new_fragment_passes(self):
        (self.root / "scripts/tool.sh").write_text("echo two\n")
        self.fragment("TSK-101.md", "### Changed\n\n- Tool prints two (TSK-101).\n")
        self.assertIsNone(self.issue())

    def test_a_new_entry_in_an_existing_fragment_passes(self):
        (self.root / "scripts/tool.sh").write_text("echo two\n")
        self.fragment("TSK-100.md", "### Added\n\n- Pending entry (TSK-100).\n- Second entry (TSK-100).\n")
        self.assertIsNone(self.issue())

    def test_renamed_or_copied_fragments_and_the_readme_do_not_count(self):
        (self.root / "scripts/tool.sh").write_text("echo two\n")
        self.git("mv", "changelog.d/TSK-100.md", "changelog.d/TSK-101.md")
        self.fragment("TSK-102.md", "### Added\n\n-  Earlier entry.  ([#1])\n")
        self.fragment("README.md", "# Fragments\n\n- A new line in the guide.\n")
        self.assertIn("adds no changelog entry", self.issue())

    def test_new_untracked_template_without_entry_fails(self):
        (self.root / "templates").mkdir()
        (self.root / "templates/new.toml").write_text("x = 1\n")
        self.assertIsNotNone(self.issue())

    def test_an_entry_added_to_the_changelog_fails_even_with_a_fragment(self):
        edited = BASE_LOG.replace("- Earlier entry. ([#1])", "- Earlier entry. ([#1])\n- Tool prints two. ([#2])")
        (self.root / "CHANGELOG.md").write_text(edited)
        self.assertIn("move it to its own file", self.issue())
        (self.root / "scripts/tool.sh").write_text("echo two\n")
        self.fragment("TSK-101.md", "### Changed\n\n- Tool prints two (TSK-101).\n")
        self.assertIn("move it to its own file", self.issue())

    def test_a_changelog_edit_outside_the_entries_passes(self):
        (self.root / "CHANGELOG.md").write_text(BASE_LOG.replace("# Changelog\n", "# Changelog\n\nNew introduction.\n"))
        self.assertIsNone(self.issue())

    def test_an_entry_added_to_a_past_section_fails(self):
        self.fragment("TSK-101.md", "### Changed\n\n- Tool prints two (TSK-101).\n")
        cases = {
            BASE_LOG + "\n- Misplaced entry.\n": "'0.1.0' section",
            BASE_LOG + "\n* Misplaced entry.\n": "'0.1.0' section",
            BASE_LOG + "\n- Earlier entry. ([#1])\n": "'0.1.0' section",
            BASE_LOG + "\n## [0.0.9] - 2000-01-01\n\n- Misplaced entry.\n": "'0.0.9' section",
            BASE_LOG.replace("# Changelog\n", "# Changelog\n\n- Misplaced entry.\n"): "the introduction",
        }
        for text, place in cases.items():
            with self.subTest(place=place, text=text):
                (self.root / "CHANGELOG.md").write_text(text)
                self.assertIn(f"adds an entry to {'the ' if 'section' in place else ''}{place}", self.issue())

    def test_a_past_entry_can_be_corrected(self):
        (self.root / "CHANGELOG.md").write_text(BASE_LOG + "\n- Relased fix.\n")
        self.commit("released section")
        (self.root / "CHANGELOG.md").write_text(BASE_LOG + "\n- Released fix.\n")
        self.assertIsNone(self.issue())

    def test_a_changed_heading_is_not_a_release(self):
        (self.root / "changelog.d/TSK-100.md").unlink()
        released = BASE_LOG.replace("- Earlier entry. ([#1])", "").replace("### Added\n", "") + "\n- Released fix.\n"
        (self.root / "CHANGELOG.md").write_text(released)
        self.commit("released section")
        (self.root / "scripts/tool.sh").write_text("echo two\n")
        (self.root / "CHANGELOG.md").write_text(released.replace("2026-01-01", "2026-01-02"))
        self.assertIn("adds no changelog entry", self.issue())
        (self.root / "CHANGELOG.md").write_text(released.replace("2026-01-01", "2026-01-02") + "- New entry.\n")
        self.assertIn("adds an entry to the '0.1.0' section", self.issue())
        (self.root / "CHANGELOG.md").write_text(released.replace("[0.1.0] - 2026-01-01", "[0.2.0] - 2026-02-01"))
        self.assertIn("adds an entry to the '0.2.0' section", self.issue())

    def test_docs_only_change_needs_no_entry(self):
        (self.root / "docs/guide.md").write_text("better guide\n")
        self.assertIsNone(self.issue())

    def test_release_with_new_dated_heading_must_consume_every_fragment(self):
        (self.root / "scripts/tool.sh").write_text("echo two\n")
        released = BASE_LOG.replace("## [Unreleased]\n\n### Added\n\n- Earlier entry. ([#1])\n",
                                    "## [Unreleased]\n\n## [0.2.0] - 2026-02-01\n\n### Added\n\n- Earlier entry. ([#1])\n")
        (self.root / "CHANGELOG.md").write_text(released)
        self.assertIn("leaves fragments in changelog.d/: TSK-100.md", self.issue())
        (self.root / "changelog.d/TSK-100.md").unlink()
        self.assertIsNone(self.issue())
        (self.root / "CHANGELOG.md").write_text(released + "\n- Entry added to an old release.\n")
        self.assertIn("adds an entry to the '0.1.0' section", self.issue())

    def test_a_new_heading_needs_a_valid_version_a_valid_date_and_an_entry(self):
        (self.root / "changelog.d/TSK-100.md").unlink()
        (self.root / "scripts/tool.sh").write_text("echo two\n")
        entry = "\n### Added\n\n- Earlier entry. ([#1])\n"
        cases = [(f"## [{version}] - {date}", entry) for version, date in (
            ("next", "2026-02-01"), ("0.2", "2026-02-01"), ("v0.2.0", "2026-02-01"), ("0.02.0", "2026-02-01"),
            ("0.2.0-rc.01", "2026-02-01"), ("0.2.0-rc..1", "2026-02-01"),
            ("0.2.0", "2026-02-30"), ("0.2.0", "2026-2-1"), ("0.2.0", "soon"))]
        cases += [("## [0.2.0]", entry), ("## 0.2.0 - 2026-02-01", entry)]
        cases += [("## [0.2.0] - 2026-02-01", body) for body in ("", "\n### Added\n", "\n### Added\n\n- \n", "\nProse.\n")]
        for heading, body in cases:
            with self.subTest(heading=heading, body=body):
                (self.root / "CHANGELOG.md").write_text(BASE_LOG.replace(
                    "## [Unreleased]\n\n### Added\n\n- Earlier entry. ([#1])\n", f"## [Unreleased]\n\n{heading}\n{body}"))
                self.assertIn(f"the new heading {heading!r} in CHANGELOG.md is not a release", self.issue())
        for version in ("0.2.0", "1.0.0-alpha.1", "1.0.0-rc.1+build.5"):
            with self.subTest(version=version):
                (self.root / "CHANGELOG.md").write_text(BASE_LOG.replace(
                    "## [Unreleased]\n", f"## [Unreleased]\n\n## [{version}] - 2026-02-01\n"))
                self.assertIsNone(self.issue())

    def test_a_release_is_assembled_again_after_main_moves(self):
        def assemble():
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(0, tool.main(["--version", "0.2.0", "--date", "2026-02-01", "--apply"], root=self.root))

        self.git("switch", "-qc", "release")
        assemble()
        self.assertIsNone(self.issue())
        self.commit("release")
        self.git("switch", "-q", "main")
        self.fragment("TSK-099.md", "### Added\n\n- Late entry (TSK-099).\n")
        self.commit("late change")
        self.git("switch", "-q", "release")
        self.git("-c", "user.name=Test", "-c", "user.email=test@example.com", "merge", "-q", "--no-edit", "main")
        self.assertIn("leaves fragments in changelog.d/: TSK-099.md", self.issue())
        # The steps in docs/maintenance/releasing.md.
        self.git("restore", "--source=main", "--", "CHANGELOG.md", "changelog.d")
        assemble()
        self.assertIsNone(self.issue())
        self.assertIn("## [Unreleased]\n\n## [0.2.0] - 2026-02-01\n\n### Added\n\n- Earlier entry. ([#1])\n"
                      "- Late entry (TSK-099).\n- Pending entry (TSK-100).\n\n## [0.1.0]",
                      (self.root / "CHANGELOG.md").read_text())

    def test_moved_or_respaced_bullets_do_not_count(self):
        (self.root / "scripts/tool.sh").write_text("echo two\n")
        base = BASE_LOG + "\n### Fixed\n\n- Released fix. ([#0])\n"
        (self.root / "CHANGELOG.md").write_text(base)
        self.commit("released section")
        (self.root / "scripts/tool.sh").write_text("echo three\n")
        moved = base.replace("- Earlier entry. ([#1])", "- Earlier entry. ([#1])\n- Released fix. ([#0])")
        (self.root / "CHANGELOG.md").write_text(moved)
        self.assertIsNotNone(self.issue())
        (self.root / "CHANGELOG.md").write_text(base.replace("- Earlier entry. ([#1])", "- Earlier  entry.  ([#1])"))
        self.assertIsNotNone(self.issue())

    def test_moving_a_script_out_of_scripts_still_needs_an_entry(self):
        self.git("mv", "scripts/tool.sh", "docs/tool.sh")
        self.assertIsNotNone(self.issue())

    def test_dated_heading_must_sit_directly_under_unreleased(self):
        (self.root / "scripts/tool.sh").write_text("echo two\n")
        (self.root / "CHANGELOG.md").write_text(BASE_LOG + "\n## [0.0.9] - 2000-01-01\n")
        self.assertIsNotNone(self.issue())

    def test_no_base_skips_and_explicit_base_wins(self):
        self.assertIsNone(check.changelog_entry_issue(self.root, None))
        with mock.patch.dict(os.environ, {"CHANGELOG_BASE": "abc123"}):
            self.assertEqual("abc123", check.changelog_base(self.root))

    def test_unknown_base_fails_closed(self):
        (self.root / "scripts/tool.sh").write_text("echo two\n")
        self.assertIn("cannot compare", check.changelog_entry_issue(self.root, "0" * 40))



class AgentsManualTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        import shutil
        cls.folder = tempfile.TemporaryDirectory()
        cls.root = Path(cls.folder.name) / "kit"
        shutil.copytree(ROOT, cls.root, ignore=shutil.ignore_patterns(".git", "__pycache__", ".worktrees"))

    @classmethod
    def tearDownClass(cls):
        cls.folder.cleanup()

    def manual(self, text):
        (self.root / "AGENTS.md").write_text(text)
        return check.agents_manual_issues(self.root)

    def test_the_real_manual_is_consistent(self):
        self.assertEqual([], check.agents_manual_issues(ROOT))

    def test_missing_path_and_unknown_action(self):
        issues = self.manual("Run `scripts/no-such-tool.sh` first.\nThen `scripts/setup-workstation.sh frobnicate`.\n")
        self.assertIn("AGENTS.md names a path that does not exist: scripts/no-such-tool.sh", issues)
        self.assertIn("AGENTS.md names an unknown setup-workstation.sh action: frobnicate", issues)

    def test_flags_are_checked_per_action(self):
        # --scope belongs to run, not plan; --ready belongs to fleetctl validate, not run.
        issues = self.manual("`scripts/setup-workstation.sh plan --scope agent`\n`scripts/setup-workstation.sh run --ready`\n"
                             "`scripts/setup-workstation.sh run --plan-file P --scope agent`\n")
        self.assertIn("AGENTS.md uses --scope with setup-workstation.sh plan, which does not define it", issues)
        self.assertIn("AGENTS.md uses --ready with setup-workstation.sh run, which does not define it", issues)
        self.assertEqual(2, len(issues), issues)

    def test_continuation_lines_and_fleetctl_subcommands_are_checked(self):
        issues = self.manual("```bash\nscripts/setup-workstation.sh run \\\n  --plan-file P --bogus-flag\n```\n"
                             "`python3 scripts/fleetctl.py --fleet-root F frob`\n"
                             "`python3 scripts/fleetctl.py --fleet-root F validate machines/H.toml --ready --nope`\n")
        self.assertIn("AGENTS.md uses --bogus-flag with setup-workstation.sh run, which does not define it", issues)
        self.assertIn("AGENTS.md names an unknown fleetctl.py subcommand: frob", issues)
        self.assertIn("AGENTS.md uses --nope with fleetctl.py validate, which does not define it", issues)
        self.assertNotIn("AGENTS.md uses --ready with fleetctl.py validate, which does not define it", issues)

    def test_planned_lines_skip_commands_but_not_paths(self):
        issues = self.manual("Planned: EPC-023 adds `scripts/setup-workstation.sh user --dry-run`.\n"
                             "Planned: EPC-027 reads `scripts/not-yet.sh`.\n"
                             "See PR 20: `scripts/setup-workstation.sh run --aply`.\n"
                             "Planned: issue #5, step 2 adds `scripts/setup-workstation.sh admin`.\n")
        self.assertIn("AGENTS.md names a path that does not exist: scripts/not-yet.sh", issues)
        self.assertIn("AGENTS.md uses --aply with setup-workstation.sh run, which does not define it", issues)
        self.assertFalse([issue for issue in issues if "user" in issue], issues)
        # The old issue #5 numbering is retired, so it no longer marks a line as planned.
        self.assertIn("AGENTS.md names an unknown setup-workstation.sh action: admin", issues)


if __name__ == "__main__":
    unittest.main()
