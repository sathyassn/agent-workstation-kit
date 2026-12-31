"""The versions that the setup scripts install, and the programs that the guide names."""
import contextlib
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import tomllib
import unittest
from unittest import mock

ROOT = Path(__file__).resolve().parents[1]
GUIDE = ROOT / "docs/runbooks/first-mac-mini.md"
EXACT = re.compile(r"\d+\.\d+\.\d+")
CLAUDE = "npm:@anthropic-ai/claude-code"

# The approved versions. The first Node.js version is the default one.
APPROVED = {
    "node": ["24.18.0", "26.4.0"],
    "python": ["3.13.18"],
    "bun": ["1.4.4"],
    "pnpm": ["12.19.0"],
    "gh": ["2.103.3"],
    "glab": ["1.130.0"],
    "herdr": ["0.8.2"],
    "npm:@openai/codex": ["0.179.0"],
    CLAUDE: ["2.1.355"],
}


def configured_tools():
    """Return the entries of each tool as tables, also where the file has only a version."""
    tools = tomllib.loads((ROOT / "config/mise.toml").read_text())["tools"]
    entries = {name: value if isinstance(value, list) else [value] for name, value in tools.items()}
    return {name: [item if isinstance(item, dict) else {"version": item} for item in items] for name, items in entries.items()}


def configured_versions():
    return {name: [item["version"] for item in items] for name, items in configured_tools().items()}


def guide_brew_packages(flag):
    """Return the names in the one `brew install` line of the guide with or without --cask."""
    lines = re.findall(r"^brew install (--cask )?(.+)$", GUIDE.read_text(), re.M)
    found = [names.split() for cask, names in lines if bool(cask) == flag]
    if len(found) != 1:
        raise AssertionError(f"expected one brew line with cask={flag}, found {len(found)}")
    return found[0]


class MiseVersionTests(unittest.TestCase):
    def test_every_tool_has_exact_versions(self):
        for name, versions in configured_versions().items():
            for version in versions:
                with self.subTest(tool=name):
                    self.assertRegex(version, r"\A" + EXACT.pattern + r"\Z")

    def test_each_tool_has_its_approved_version(self):
        configured = configured_versions()
        self.assertEqual(set(APPROVED), set(configured))
        for name, versions in APPROVED.items():
            with self.subTest(tool=name):
                self.assertEqual(versions, configured[name])

    def test_only_claude_code_may_run_an_install_step_and_only_its_own(self):
        extra = {name: {key: value for item in items for key, value in item.items() if key != "version"}
                 for name, items in configured_tools().items()}
        # Nothing but a version in every other entry: no allow_builds, npm_args or bun_args.
        self.assertEqual({CLAUDE: {"allow_builds": ["@anthropic-ai/claude-code"]}},
                         {name: keys for name, keys in extra.items() if keys})
        # No switch for all packages either.
        settings = tomllib.loads((ROOT / "config/mise.toml").read_text())["settings"]
        self.assertEqual({"lockfile", "minimum_release_age"}, set(settings))

    def test_an_older_mise_with_wider_permissions_is_refused(self):
        # Before 2026.10.17 a list in allow_builds let packages on mise's own list run steps too.
        self.assertEqual("2026.10.17", tomllib.loads((ROOT / "config/mise.toml").read_text())["min_version"])

    def test_ubuntu_gets_the_approved_mise_with_its_checksum(self):
        spec = importlib.util.spec_from_file_location("install_mise", ROOT / "scripts/install-mise.py")
        installer = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(installer)
        approved = {
            "x86_64": ("x64", "76af7c63ab8c198f9a3e071839b6b3d1b68697d39e99b9af7d3b3c103abefc1d"),
            "aarch64": ("arm64", "c62afb6a98df20fb9c874c69df6deea0e22390a47e3f5360c1a8977741307740"),
        }
        for machine, (name, checksum) in approved.items():
            with self.subTest(machine=machine), tempfile.TemporaryDirectory() as directory, \
                    mock.patch.object(installer.Path, "home", return_value=Path(directory)), \
                    mock.patch.object(installer.shutil, "which", return_value=None), \
                    mock.patch.object(installer.os, "geteuid", return_value=1000), \
                    mock.patch.object(installer.sys, "platform", "linux"), \
                    mock.patch.object(installer.platform, "system", return_value="Linux"), \
                    mock.patch.object(installer.platform, "machine", return_value=machine), \
                    mock.patch.object(sys, "argv", ["install-mise.py", "--baseline"]), \
                    contextlib.redirect_stdout(io.StringIO()) as output:
                self.assertEqual(0, installer.main())
            self.assertIn("download https://github.com/jdx/mise/releases/download/v2026.12.7/mise-v2026.12.7-linux-" + name + "; verify SHA-256 " + checksum + ";", output.getvalue())

    def test_runtimes_page_names_the_commands_that_install_mise(self):
        page = (ROOT / "docs/runtimes.md").read_text()
        for command in ("python3 scripts/install-mise.py --baseline --apply", "brew install mise"):
            with self.subTest(command=command):
                self.assertTrue(command in page, "docs/runtimes.md does not name it")


class MacPackageTests(unittest.TestCase):
    def test_list_and_guide_take_colima_and_name_the_same_packages(self):
        packages = tomllib.loads((ROOT / "config/packages.toml").read_text())["macos"]
        self.assertLessEqual({"colima", "docker"}, set(packages["formulae"]))
        self.assertNotIn("orbstack", packages["casks"])
        self.assertEqual(packages["formulae"], guide_brew_packages(False))
        self.assertEqual(packages["casks"], guide_brew_packages(True))


@unittest.skipIf(os.geteuid() == 0, "the script refuses root")
class UserToolingTests(unittest.TestCase):
    """The real script, with tests/fixtures/mise-stand-in as mise. Nothing is installed."""

    def setUp(self):
        folder = tempfile.TemporaryDirectory(prefix="user-tooling-")
        self.addCleanup(folder.cleanup)
        self.folder = Path(folder.name).resolve()
        self.home, self.project, binaries = (self.folder / name for name in ("home", "project", "bin"))
        for path in (self.home, self.project, binaries):
            path.mkdir()
        shutil.copyfile(ROOT / "tests/fixtures/mise-stand-in", binaries / "mise")
        (binaries / "mise").chmod(0o755)
        self.config = self.home / ".config/mise/config.toml"
        self.state = self.home / ".local/share/mise/state.json"
        # No variable of the person who runs the tests: only what a case adds itself.
        self.env = {"HOME": str(self.home), "PATH": str(binaries) + ":" + os.environ["PATH"], "AWK_PYTHON": sys.executable, "TMPDIR": str(self.folder)}

    def run_script(self, *arguments, **variables):
        return subprocess.run(["/bin/bash", str(ROOT / "scripts/install-user-tooling.sh"), "--agents", *arguments],
                              cwd=self.project, env={**self.env, **variables}, text=True, capture_output=True, timeout=60)

    def begin_with(self, installed):
        self.state.parent.mkdir(parents=True)
        self.state.write_text(json.dumps({"installed": installed, "steps": [], "calls": []}))

    def installed(self):
        return {name: sorted(versions) for name, versions in json.loads(self.state.read_text())["installed"].items()}

    def test_the_account_gets_the_versions_of_the_list(self):
        for attempt in ("first", "again"):
            with self.subTest(attempt=attempt):
                result = self.run_script("--apply")
                self.assertEqual(0, result.returncode, result.stderr)
                self.assertEqual(APPROVED, self.installed())
                self.assertEqual((ROOT / "config/mise.toml").read_bytes(), self.config.read_bytes())
                self.assertIn("Claude Code 2.1.355", result.stdout)

    def test_a_link_to_the_lock_file_is_no_kept_copy_of_it(self):
        lock = self.config.with_name("mise.lock")
        lock.parent.mkdir(parents=True)
        lock.write_text("# lock of the person\n")
        for kind, make in (("symbolic", Path.symlink_to), ("hard", Path.hardlink_to)):
            with self.subTest(kind=kind):
                for earlier in lock.parent.glob("mise.lock.before-install-*"):
                    earlier.unlink()
                link = lock.with_name("mise.lock.before-install-20260101T000000Z")
                make(link, lock)
                result = self.run_script("--apply")
                self.assertEqual(0, result.returncode, result.stderr)
                copies = set(lock.parent.glob("mise.lock.before-install-*")) - {link}
                self.assertEqual(1, len(copies), result.stdout)
                copy = copies.pop()
                self.assertFalse(copy.is_symlink() or copy.samefile(lock))
                self.assertEqual("# lock of the person\n", copy.read_text())

    def test_a_preview_asks_mise_for_nothing(self):
        result = self.run_script()
        self.assertEqual(0, result.returncode, result.stderr)
        self.assertEqual([], list(self.home.iterdir()))

    def test_settings_from_elsewhere_choose_no_version_and_give_no_permission(self):
        other = '[tools]\nnode = "20.0.0"\n"npm:other" = { version = "1.0.0", allow_builds = ["other"] }\n'
        (self.project / "mise.toml").write_text(other)
        (self.folder / "mise.toml").write_text(other)
        fragments = self.home / ".config/mise/conf.d"
        fragments.mkdir(parents=True)
        (fragments / "own.toml").write_text(other)
        result = self.run_script("--apply", MISE_NODE_VERSION="18.0.0", MISE_TRUSTED_CONFIG_PATHS="/", MISE_CEILING_PATHS="/nowhere",
                                 MISE_GLOBAL_CONFIG_FILE=str(self.project / "mise.toml"), MISE_ENV="own")
        self.assertEqual(0, result.returncode, result.stderr)
        self.assertEqual(APPROVED, self.installed())
        self.assertEqual(["@anthropic-ai/claude-code"], json.loads(self.state.read_text())["steps"])

    def test_no_file_or_variable_of_the_person_reaches_mise(self):
        # Rules that the stand-in does not know, such as ~/.npmrc or ~/.default-npm-packages.
        seen = self.folder / "seen"
        mise = Path(self.env["PATH"].split(":")[0]) / "mise"
        mise.rename(mise.with_name("stand-in"))
        mise.write_text('#!/bin/sh\n{ pwd; ls -A . "$HOME"; env; } >>"' + str(seen) + '"\nexec "${0%/*}/stand-in" "$@"\n')
        mise.chmod(0o755)
        (self.home / ".npmrc").write_text("ignore-scripts=false\n")
        (self.project / ".miserc.toml").write_text("")
        result = self.run_script("--apply", MISE_PARANOID="0", npm_config_ignore_scripts="false", NODE_OPTIONS="--no-warnings",
                                 GITHUB_TOKEN="fixture-value", HTTPS_PROXY="http://proxy.example.com:3128")
        self.assertEqual(0, result.returncode, result.stderr)
        text = seen.read_text()
        for name in (".npmrc", ".miserc.toml", "MISE_PARANOID", "npm_config_", "NODE_OPTIONS", "GITHUB_TOKEN"):
            self.assertNotIn(name, text)
        self.assertNotIn("HOME=" + str(self.home) + "\n", text)
        self.assertIn("HTTPS_PROXY=http://proxy.example.com:3128\n", text)

    def test_a_version_that_differs_from_the_list_is_an_error(self):
        mise = Path(self.env["PATH"].split(":")[0]) / "mise"
        mise.write_text(mise.read_text().replace('print(json.dumps(answer))', 'answer["gh"][0]["version"] = "2.0.0"; print(json.dumps(answer))'))
        result = self.run_script("--apply")
        self.assertNotEqual(0, result.returncode)
        self.assertIn("gh: the list names 2.103.3, installed is 2.0.0", result.stderr)

    def test_claude_code_without_its_program_is_an_error_with_the_way_out(self):
        self.begin_with({CLAUDE: {"2.1.355": False}})
        result = self.run_script("--apply")
        self.assertNotEqual(0, result.returncode)
        self.assertIn("claude native binary not installed", result.stderr)
        self.assertIn("mise uninstall 'npm:@anthropic-ai/claude-code@2.1.355'", result.stderr)
        self.assertNotIn("Installed selection", result.stdout)

    def check(self):
        script = [sys.executable, str(ROOT / "scripts/lib/mise_tools.py"), "check", str(ROOT / "config/mise.toml")]
        return subprocess.run(script, cwd=self.project, env=self.env, text=True, capture_output=True, timeout=60)

    def files(self):
        """The files of the account, without the diary of the stand-in."""
        return {str(path.relative_to(self.home)): path.read_bytes() if path.is_file() else None
                for path in self.home.rglob("*") if path != self.state}

    def test_a_check_installs_nothing_and_changes_no_file(self):
        there = {name: {version: True for version in versions} for name, versions in APPROVED.items() if name != "gh"}
        self.begin_with(there)
        before = self.files()
        result = self.check()
        self.assertEqual(1, result.returncode, result.stderr)
        self.assertEqual("ERROR gh: the list names 2.103.3, installed is nothing\n", result.stderr)
        self.assertEqual({name: sorted(versions) for name, versions in there.items()}, self.installed())
        self.assertEqual(before, self.files())
        # Without this the test would show nothing: Claude Code really was asked.
        self.assertIn(["exec", "--", "claude", "--version"], json.loads(self.state.read_text())["calls"])

    def test_a_check_sees_an_install_that_was_cut_off(self):
        self.begin_with({name: {version: True for version in versions} for name, versions in APPROVED.items()})
        mark = self.home / ".local/state/mise/incomplete-installs/gh/2.103.3/incomplete"
        mark.parent.mkdir(parents=True)
        mark.touch()
        result = self.check()
        self.assertEqual(1, result.returncode, result.stderr)
        self.assertEqual("ERROR gh: the list names 2.103.3, installed is nothing\n", result.stderr)

    def test_a_slow_answer_does_not_say_that_the_program_is_broken(self):
        self.begin_with({name: {version: True for version in versions} for name, versions in APPROVED.items()})
        mise = Path(self.env["PATH"].split(":")[0]) / "mise"
        # Ten seconds and not for ever: the stand-in ends by itself when the limit does not work.
        mise.write_text(mise.read_text().replace('    arguments = [', '    if "exec" in sys.argv:\n        import time\n        time.sleep(10)\n    arguments = [', 1))
        sys.path.insert(0, str(ROOT / "scripts/lib"))
        self.addCleanup(sys.path.remove, str(ROOT / "scripts/lib"))
        import mise_tools
        with mock.patch.object(mise_tools, "LIMIT", 3), mock.patch.dict(os.environ, self.env, clear=True):
            problems = mise_tools.tool_problems(str(mise), ROOT / "config/mise.toml", home=self.home)
        self.assertEqual(["claude: it did not answer in time (3 seconds). The computer may be busy. Run this script again later"], problems)

    def test_a_link_as_settings_file_stops_and_stays(self):
        elsewhere = self.folder / "own.toml"
        self.config.parent.mkdir(parents=True)
        for kind in ("leads nowhere", "leads to the same content"):
            with self.subTest(link=kind):
                if kind != "leads nowhere":
                    shutil.copyfile(ROOT / "config/mise.toml", elsewhere)
                    self.config.unlink()
                self.config.symlink_to(elsewhere)
                result = self.run_script("--apply")
                self.assertNotEqual(0, result.returncode)
                self.assertIn(str(self.config) + " is a link", result.stderr)
                self.assertEqual(str(elsewhere), os.readlink(self.config))
                self.assertFalse(self.state.exists())
                self.assertIn("is a link", self.run_script().stderr)


if __name__ == "__main__":
    unittest.main()
