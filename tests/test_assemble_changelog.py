"""The changelog fragment check and the release assembly, run on temporary folders."""
from __future__ import annotations
import contextlib
import importlib.util
import io
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

ROOT = Path(__file__).resolve().parents[1]
SPEC = importlib.util.spec_from_file_location("assemble_changelog", ROOT / "scripts/assemble_changelog.py")
tool = importlib.util.module_from_spec(SPEC)
sys.modules[SPEC.name] = tool
SPEC.loader.exec_module(tool)

LOG = """# Changelog

Introduction.

## [Unreleased]

Planned as release 0.2.0.

### Fixed

- Old fix.

### Added

- Old entry
  on two lines.

## [0.1.0] - 2026-01-01

### Added

- First release.

[#1]: https://example.com/pull/1
"""

RELEASED = """# Changelog

Introduction.

## [Unreleased]

## [0.2.0] - 2026-02-03

### Added

- Old entry
  on two lines.
- Ninth task (TSK-999).
- Tenth task
  wraps here (TSK-1000).

### Fixed

- Old fix.
- Fix without a task (https://example.com/pull/7).

### Security

- Tenth task closes a gap (TSK-1000).

## [0.1.0] - 2026-01-01

### Added

- First release.

[#1]: https://example.com/pull/1
"""

RELEASE = ("--version", "0.2.0", "--date", "2026-02-03")


class AssembleTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        self.log = self.root / "CHANGELOG.md"
        self.log.write_text(LOG, encoding="utf-8")
        (self.root / "changelog.d").mkdir()
        self.fragment("README.md", "# Guide\n\nNot a fragment.\n")

    def fragment(self, name, text):
        path = self.root / "changelog.d" / name
        path.write_text(text, encoding="utf-8")
        return path

    def three_fragments(self):
        self.fragment("bump-action.md", "### Fixed\n\n- Fix without a task (https://example.com/pull/7).\n")
        self.fragment("TSK-1000.md", "### Security\n\n- Tenth task closes a gap (TSK-1000).\n\n"
                                     "### Added\n\n- Tenth task\n  wraps here (TSK-1000).\n")
        self.fragment("TSK-999.md", "### Added\n- Ninth task (TSK-999).\n")

    def restore_sources(self):
        """Put back what main holds, as the release guide says to do before a second assembly."""
        self.log.write_text(LOG, encoding="utf-8")
        self.three_fragments()

    def run_tool(self, *arguments):
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            try:
                code = tool.main(list(arguments), root=self.root)
            except SystemExit as exc:
                code = exc.code
        return code, out.getvalue(), err.getvalue()

    def snapshot(self):
        return {path.relative_to(self.root).as_posix(): path.read_bytes()
                for path in self.root.rglob("*") if path.is_file()}

    def pending(self):
        return sorted(path.name for path in (self.root / "changelog.d").iterdir())

    def test_preview_prints_the_section_and_writes_nothing(self):
        self.three_fragments()
        before = self.snapshot()
        code, out, err = self.run_tool(*RELEASE)
        self.assertEqual((0, ""), (code, err))
        self.assertIn("## [0.2.0] - 2026-02-03\n\n### Added\n\n- Old entry\n  on two lines.\n- Ninth task (TSK-999).\n", out)
        self.assertIn("PREVIEW only, nothing written", out)
        self.assertEqual(before, self.snapshot())

    def test_apply_moves_every_entry_in_order_and_deletes_the_fragments(self):
        self.three_fragments()
        self.log.chmod(0o640)
        code, _, err = self.run_tool(*RELEASE, "--apply")
        self.assertEqual((0, ""), (code, err))
        self.assertEqual(RELEASED, self.log.read_text(encoding="utf-8"))
        self.assertEqual(["README.md"], self.pending())
        self.assertEqual(0o640, self.log.stat().st_mode & 0o777)
        self.assertEqual({"CHANGELOG.md", "changelog.d/README.md"}, set(self.snapshot()))

    def test_a_repeat_apply_changes_nothing(self):
        self.three_fragments()
        self.run_tool(*RELEASE, "--apply")
        code, out, err = self.run_tool(*RELEASE, "--apply")
        self.assertEqual((0, ""), (code, err))
        self.assertIn("- Tenth task closes a gap (TSK-1000).", out)
        self.assertNotIn("- First release.", out)
        self.assertEqual(RELEASED, self.log.read_text(encoding="utf-8"))

    def test_equal_entries_are_all_kept(self):
        self.log.write_text(LOG.replace("- Old fix.\n", "- Same text (TSK-100).\n- Same text (TSK-100).\n"),
                            encoding="utf-8")
        self.fragment("TSK-100.md", "### Fixed\n\n- Same text (TSK-100).\n- Same text (TSK-100).\n")
        self.fragment("TSK-100-again.md", "### Fixed\n\n- Same text (TSK-100).\n")
        self.assertEqual(0, self.run_tool(*RELEASE, "--apply")[0])
        self.assertEqual(5, self.log.read_text(encoding="utf-8").count("- Same text (TSK-100).\n"))

    def test_a_run_stopped_before_the_deletes_is_refused_until_the_sources_are_restored(self):
        self.three_fragments()
        with mock.patch.object(Path, "unlink", side_effect=OSError("stopped")):
            code, _, err = self.run_tool(*RELEASE, "--apply")
        self.assertEqual(1, code)
        self.assertIn("stopped", err)
        before = self.snapshot()
        code, _, err = self.run_tool(*RELEASE, "--apply")
        self.assertEqual(1, code)
        self.assertIn("first restore CHANGELOG.md and changelog.d/ from main", err)
        self.assertEqual(before, self.snapshot())
        self.restore_sources()
        self.assertEqual(0, self.run_tool(*RELEASE, "--apply")[0])
        self.assertEqual(RELEASED, self.log.read_text(encoding="utf-8"))
        self.assertEqual(["README.md"], self.pending())

    def test_a_late_lower_numbered_task_keeps_the_task_order(self):
        self.three_fragments()
        self.run_tool(*RELEASE, "--apply")
        late = "### Added\n\n- Late entry (TSK-998).\n"
        self.fragment("TSK-998.md", late)
        before = self.snapshot()
        code, _, err = self.run_tool(*RELEASE, "--apply")
        self.assertEqual(1, code)
        self.assertIn("already has release 0.2.0", err)
        self.assertEqual(before, self.snapshot())
        self.restore_sources()
        self.fragment("TSK-998.md", late)
        self.assertEqual(0, self.run_tool(*RELEASE, "--apply")[0])
        self.assertEqual(RELEASED.replace("- Ninth", "- Late entry (TSK-998).\n- Ninth"),
                         self.log.read_text(encoding="utf-8"))

    def test_an_existing_version_is_refused_at_any_date_or_position(self):
        self.three_fragments()
        self.run_tool(*RELEASE, "--apply")
        before = self.snapshot()
        for version, date in (("0.2.0", "2026-02-04"), ("0.1.0", "2026-01-01"), ("0.1.0", "2026-02-03")):
            with self.subTest(version=version, date=date):
                code, _, err = self.run_tool("--version", version, "--date", date, "--apply")
                self.assertEqual(1, code)
                self.assertIn(f"already has release {version} dated", err)
                self.assertEqual(before, self.snapshot())

    def test_a_symlinked_changelog_is_refused(self):
        self.three_fragments()
        target = self.root / "elsewhere.md"
        self.log.rename(target)
        self.log.symlink_to(target)
        before = self.snapshot()
        for arguments in (RELEASE, (*RELEASE, "--apply")):
            with self.subTest(arguments=arguments):
                code, out, err = self.run_tool(*arguments)
                self.assertEqual((1, ""), (code, out))
                self.assertIn("CHANGELOG.md is a symbolic link", err)
        self.assertTrue(self.log.is_symlink())
        self.assertEqual(before, self.snapshot())

    def test_a_release_without_entries_is_refused(self):
        self.log.write_text("# Changelog\n\n## [Unreleased]\n", encoding="utf-8")
        code, _, err = self.run_tool(*RELEASE)
        self.assertEqual(1, code)
        self.assertIn("there is no entry to release", err)

    def test_the_changelog_must_start_with_unreleased_and_known_groups(self):
        self.fragment("TSK-100.md", "### Added\n\n- Entry (TSK-100).\n")
        for text, reason in ((LOG.replace("## [Unreleased]\n", ""), "first version heading"),
                             (LOG.replace("### Fixed", "### Fixes"), "unknown group 'Fixes'")):
            with self.subTest(reason=reason):
                self.log.write_text(text, encoding="utf-8")
                code, _, err = self.run_tool(*RELEASE, "--apply")
                self.assertEqual(1, code)
                self.assertIn(reason, err)
                self.assertEqual(text, self.log.read_text(encoding="utf-8"))

    def test_prose_and_link_definitions_of_unreleased_move_with_it(self):
        self.log.write_text("# Changelog\n\n## [Unreleased]\n\nA note.\n\n### Added\n\n- Entry. ([#2])\n\n"
                            "[#2]: https://example.com/pull/2\n", encoding="utf-8")
        self.assertEqual(0, self.run_tool(*RELEASE, "--apply")[0])
        self.assertEqual("# Changelog\n\n## [Unreleased]\n\n## [0.2.0] - 2026-02-03\n\nA note.\n\n### Added\n\n"
                         "- Entry. ([#2])\n\n[#2]: https://example.com/pull/2\n", self.log.read_text(encoding="utf-8"))

    def test_check_accepts_valid_fragments_and_writes_nothing(self):
        self.three_fragments()
        self.fragment("TSK-1000-second-part.md",
                      "### Upgrade notes\n\n"
                      "- See [the guide](https://example.com/guide) and `[a](b.md)` (TSK-1000).\n"
                      "- Code may wrap: `http://localhost\n  [label]` and ``a ` [b]`` (TSK-998, TSK-1000)\n"
                      "- Linked. ([#12](https://example.com/pull/12))\n"
                      "- Autolinked <https://example.com/pull/12>.\n"
                      "- See [the guide](<https://example.com/guide (new)>) and `<user@example.com>` (TSK-1000).\n"
                      "- Linked in brackets ([#12](<https://example.com/pull/12>)).\n")
        before = self.snapshot()
        code, out, err = self.run_tool("--check")
        self.assertEqual((0, ""), (code, err))
        self.assertIn("passed (4 pending)", out)
        self.assertEqual(before, self.snapshot())

    def test_check_refuses_undefined_labels_insecure_addresses_and_missing_references(self):
        label, address, reference = "has no definition here", "use a full https:// address, not", "must end with"
        cases = {
            "Entry. ([#12])": label,
            "See [the guide][guide] (TSK-100).": label,
            "See [guide][] (TSK-100).": label,
            "See [guide] (TSK-100).": label,
            "See <http://example.com/a> (TSK-100).": address,
            "See http://example.com/a (TSK-100).": address,
            "See HTTP://example.com/a (TSK-100).": address,
            "See www.example.com (TSK-100).": address,
            "See <mailto:someone> (TSK-100).": address,
            "Ask <user@example.com> (TSK-100).": address,
            "See [the guide](<http://example.com/a>) (TSK-100).": address,
            "See [the guide](<docs/README.md>) (TSK-100).": "link target 'docs/README.md' would break",
            "See [the guide](<https://example.com/a (TSK-100).": "would break",
            "See [the guide](<>) (TSK-100).": "link target '' would break",
            "See [the guide](http://example.com/a) (TSK-100).": address,
            "No reference.": reference,
            "TSK-100 is named at the start only.": reference,
            "In code only `TSK-100`": reference,
            "Another page (https://example.com/guide).": reference,
        }
        for text, reason in cases.items():
            with self.subTest(text=text):
                self.fragment("TSK-100.md", f"### Added\n\n- {text}\n")
                code, _, err = self.run_tool("--check")
                self.assertEqual(1, code)
                self.assertIn(f"changelog.d/TSK-100.md: entry '- {text}': ", err)
                self.assertIn(reason, err)

    def test_read_errors_are_reported_without_a_traceback(self):
        with mock.patch.object(Path, "iterdir", side_effect=PermissionError(13, "Permission denied")):
            code, _, err = self.run_tool("--check")
        self.assertEqual(1, code)
        self.assertIn("- changelog.d/ cannot be read: Permission denied", err)
        self.fragment("TSK-100.md", "### Added\n\n- Entry (TSK-100).\n")
        with mock.patch.object(Path, "read_text", side_effect=PermissionError(13, "Permission denied")):
            code, _, err = self.run_tool("--check")
        self.assertEqual(1, code)
        self.assertIn("- changelog.d/TSK-100.md: cannot be read: Permission denied", err)
        (self.root / "changelog.d/TSK-100.md").write_bytes(b"### Added\n\n- \xff (TSK-100).\n")
        code, _, err = self.run_tool("--check")
        self.assertEqual(1, code)
        self.assertIn("- changelog.d/TSK-100.md: is not UTF-8 text", err)

    def test_check_refuses_a_malformed_fragment(self):
        cases = {
            "": "the fragment has no entry",
            "- Entry.\n": "must follow a group heading",
            "### Improved\n\n- Entry.\n": "unknown group 'Improved'",
            "### Added\n\n### Fixed\n\n- Entry.\n": "group 'Added' has no entry",
            "### Added\n\n- One.\n\n### Added\n\n- Two.\n": "appears twice",
            "### Added\n\nEntry without a dash.\n": "line 3: expected",
            "### Added\n\n- \n": "line 3: expected",
            "### Added\n\n- One.\n\n  Second paragraph.\n": "line 5: expected",
            "## [0.2.0] - 2026-02-03\n": "line 1: expected",
            "### Added\n\n- See [guide](docs/README.md).\n": "would break when the entry moves",
        }
        for text, reason in cases.items():
            with self.subTest(reason=reason, text=text):
                self.fragment("TSK-100.md", text)
                code, _, err = self.run_tool("--check")
                self.assertEqual(1, code)
                self.assertIn("changelog.d/TSK-100.md: ", err)
                self.assertIn(reason, err)

    def test_check_refuses_unexpected_files(self):
        for name in ("tsk-100.md", "TSK-1.md", "TSK-100.txt", "Notes.md", ".hidden.md"):
            with self.subTest(name=name):
                path = self.fragment(name, "### Added\n\n- Entry.\n")
                code, _, err = self.run_tool("--check")
                self.assertEqual(1, code)
                self.assertIn(f"changelog.d/{name}: name it", err)
                path.unlink()
        (self.root / "changelog.d/TSK-100.md").symlink_to(self.log)
        (self.root / "changelog.d/nested").mkdir()
        code, _, err = self.run_tool("--check")
        self.assertEqual(1, code)
        self.assertIn("changelog.d/TSK-100.md: a fragment must be a regular file", err)
        self.assertIn("changelog.d/nested: a fragment must be a regular file", err)

    def test_check_needs_the_folder_and_its_guide(self):
        (self.root / "changelog.d/README.md").unlink()
        self.assertIn("changelog.d/README.md is missing", self.run_tool("--check")[2])
        (self.root / "changelog.d").rmdir()
        code, _, err = self.run_tool("--check")
        self.assertEqual(1, code)
        self.assertIn("changelog.d/ is missing", err)

    def test_an_invalid_fragment_stops_an_apply(self):
        self.three_fragments()
        self.fragment("TSK-100.md", "Not an entry.\n")
        before = self.snapshot()
        self.assertEqual(1, self.run_tool(*RELEASE, "--apply")[0])
        self.assertEqual(before, self.snapshot())

    def test_usage_errors_exit_2(self):
        for arguments in ((), ("--apply",), ("--version", "0.2.0"), ("--check", "--apply"), ("--check", *RELEASE),
                          ("--version", "v0.2.0", "--date", "2026-02-03"),
                          ("--version", "0.2.0-rc.01", "--date", "2026-02-03"),
                          ("--version", "0.2.0", "--date", "2026-02-30"),
                          ("--version", "0.2.0", "--date", "20260203")):
            with self.subTest(arguments=arguments):
                self.assertEqual(2, self.run_tool(*arguments)[0])


class RepositoryChangelogTests(unittest.TestCase):
    def test_the_real_changelog_assembles_without_losing_a_line(self):
        current = (ROOT / "CHANGELOG.md").read_text(encoding="utf-8")
        fragments, issues = tool.load_fragments(ROOT)
        self.assertEqual([], issues)
        # Right after a release nothing is pending, so add one entry.
        fragments.append(tool.Fragment(Path("example.md"), {"Fixed": ["- Example entry."]}))
        updated, section = tool.assemble(current, fragments, "999.0.0", "2999-01-01")
        kept = {line for line in current.splitlines() if not tool.PLANNED_LINE.fullmatch(line)}
        self.assertEqual(set(), kept - set(updated.splitlines()))
        for fragment in fragments:
            for entries in fragment.entries.values():
                for entry in entries:
                    self.assertIn(entry, section)


if __name__ == "__main__":
    unittest.main()
