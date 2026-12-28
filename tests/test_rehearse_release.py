"""The rehearsal reads the real release workflow and refuses what it cannot run."""

from __future__ import annotations

import contextlib
import io
import os
import platform
import re
import shutil
import tempfile
import unittest
from pathlib import Path

import rehearse_release as rehearsal


WORKFLOW = (rehearsal.ROOT / rehearsal.WORKFLOW).read_text(encoding="utf-8")
INSTALLER = (rehearsal.ROOT / rehearsal.BOOTSTRAP).read_text(encoding="utf-8")
ASSET = rehearsal.HOST_ASSETS.get((platform.system(), platform.machine()), "")


def write_release(folder: Path, program: str = "") -> None:
    """Write a made-up program for each system and the SHA256SUMS of all three."""
    folder.mkdir(parents=True)
    rows = []
    for binary in rehearsal.TARGETS:
        (folder / binary).write_text(f"{program}# {binary}\n", encoding="utf-8")
        rows.append(f"{rehearsal.digest(folder / binary)}  {binary}\n")
    (folder / "SHA256SUMS").write_text("".join(rows), encoding="utf-8")


class ParseStepsTest(unittest.TestCase):
    def test_reads_every_step_of_the_release_workflow(self) -> None:
        jobs = rehearsal.parse_steps(WORKFLOW)
        build, publish = jobs["build"], jobs["publish"]
        self.assertEqual(len(build) + len(publish), WORKFLOW.count("      - name: "))
        self.assertEqual(
            [step.uses.split("@")[0] for step in build if step.uses],
            list(rehearsal.KNOWN_ACTIONS),
        )
        commands = "".join(step.run for step in build)
        for name in rehearsal.TARGETS:
            self.assertIn(f'-o "$release_dir/{name}" ./cmd/wskit\n', commands)
        self.assertNotIn("wskit_testhome", WORKFLOW)
        self.assertEqual(commands.count(rehearsal.DOWNLOAD), 1)
        self.assertIn(rehearsal.FAULT_CHECK, [step.run for step in build])
        self.assertIn({"CGO_ENABLED": "0"}, [step.env for step in build])
        self.assertEqual(publish[-1].env["GH_REPO"], rehearsal.REPOSITORY)

    def test_refuses_what_it_would_have_to_skip(self) -> None:
        run = "        run: make go-release-check"
        changes = {
            "unknown action": WORKFLOW.replace("actions/upload-artifact@", "someone/publish@"),
            "action in the publish job": WORKFLOW + "      - name: More\n        uses: actions/checkout@0\n",
            "expression in a command": WORKFLOW.replace("go mod verify", "echo ${{ github.sha }}"),
            "unknown step key": WORKFLOW.replace(run, "        if: always()\n" + run),
            "unknown job key": WORKFLOW.replace("    needs: build\n", "    needs: build\n    if: always()\n"),
            "third job": WORKFLOW + "  more:\n    steps:\n      - name: More\n        run: true\n",
        }
        for name, text in changes.items():
            with self.subTest(name):
                self.assertNotEqual(text, WORKFLOW)
                with self.assertRaises(rehearsal.RehearsalError):
                    rehearsal.parse_steps(text)


@unittest.skipUnless(shutil.which("sha256sum"), "the workflow's checksum tool is missing here")
class PublishStepTest(unittest.TestCase):
    def setUp(self) -> None:
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.out = Path(folder.name)
        self.rehearse = rehearsal.Rehearsal(self.out, "HEAD", [], skip_fault_check=True, offline=True)
        self.rehearse.tag, self.rehearse.tagged, self.rehearse.commit = "v1.0.0-alpha.1", "a" * 40, "b" * 40
        self.built = self.rehearse.work / "built"
        write_release(self.built)
        self.step = rehearsal.parse_steps(WORKFLOW)["publish"][0]

    def test_a_fault_never_makes_an_unchecked_release_public(self) -> None:
        with contextlib.redirect_stdout(io.StringIO()) as shown:
            self.rehearse.check_publish(self.step, self.built)
        for case in (
            "leaves nothing: SHA256SUMS has a row twice",
            "leaves a draft: a file arrives damaged",
            "leaves a draft: the runner stops",
            "leaves the public release: the publication is done, but reported as failed",
        ):
            self.assertIn(f"PASS the job fails and {case}\n", shown.getvalue())
        self.assertEqual(len(list((self.out / "release").iterdir())), 4)

    def test_the_short_tag_address_never_publishes(self) -> None:
        """GitHub refuses commits/tags/TAG, so a job that asks there stops."""
        self.step.run = self.step.run.replace("/commits/refs/tags/", "/commits/tags/")
        self.assertIn("/commits/tags/", self.step.run)
        code, release, output = self.rehearse.publish(self.step, self.built)
        self.assertNotEqual(code, 0)
        self.assertEqual(release["draft"], True)
        self.assertIn("gh: No commit found for SHA: tags/v1.0.0-alpha.1 (HTTP 422)\n", output)
        self.assertIn(rehearsal.NO_TAG_ANSWER, output)

    def test_a_call_that_deletes_is_an_error_even_when_hidden(self) -> None:
        commands = self.step.run
        for call in ('gh release delete "$tag" --yes', 'gh api -X DELETE "repos/$GH_REPO/releases/1"'):
            with self.subTest(call):
                self.step.run = f"{commands}{call} || true\n"
                with self.assertRaisesRegex(rehearsal.RehearsalError, "may delete nothing"):
                    self.rehearse.publish(self.step, self.built)

    def test_a_folder_named_delete_is_no_deletion(self) -> None:
        self.rehearse.work = self.out / "delete-after-review"
        code, release, output = self.rehearse.publish(self.step, self.built)
        self.assertEqual(code, 0, output)
        self.assertEqual(release["draft"], False)
        calls = (self.rehearse.work / "publish/store/calls").read_text(encoding="utf-8")
        self.assertIn("delete-after-review", calls)


@unittest.skipUnless(ASSET and os.geteuid() != 0, "the installer refuses this system or this user")
class InstallerTest(unittest.TestCase):
    """The real scripts/bootstrap.sh installs a made-up wskit from the folder of a tester."""

    def setUp(self) -> None:
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.out = Path(folder.name)
        self.rehearse = rehearsal.Rehearsal(self.out, "HEAD", [], skip_fault_check=True, offline=True)
        self.rehearse.work.mkdir()
        pin = re.search(r"^tag=(v\S+)$", INSTALLER, re.MULTILINE)
        assert pin is not None
        self.rehearse.tag = self.tag = pin[1]
        write_release(self.out / "release", f"#!/bin/sh\nprintf '%s\\n' {self.tag}\n")
        self.rehearse.write_installer(rehearsal.ROOT)

    def test_reads_the_version_although_a_hint_follows(self) -> None:
        with contextlib.redirect_stdout(io.StringIO()) as shown:
            self.rehearse.check_install(ASSET)
        for attempt in ("install", "second install"):
            self.assertIn(f"PASS {attempt}: wskit reports {self.tag}\n", shown.getvalue())

    def test_stops_at_a_wrong_version_or_hint(self) -> None:
        end, path_line = "    } >&2\nfi\n", 'export PATH="%s:$PATH"\\n\' "$bin_dir"'
        run = '"$work/wskit" "$@" || status=$?\n'
        version, hint = "as the last line of standard output", "no hint on standard error"
        for name, old, new, reason in (
            ("another version", run, run + "echo v0.0.0\n", version),
            ("the hint on standard output", end, "    }\nfi\n", version),
            ("no hint", end, "    } >/dev/null\nfi\n", hint),
            ("a hint with another folder", path_line, path_line.replace("$bin_dir", "$HOME/bin"), hint),
        ):
            with self.subTest(name):
                self.assertEqual(INSTALLER.count(old), 1)
                shutil.rmtree(self.rehearse.work / "home", ignore_errors=True)
                (self.out / "bootstrap.sh").write_text(INSTALLER.replace(old, new), encoding="utf-8")
                with (
                    contextlib.redirect_stdout(io.StringIO()),
                    self.assertRaisesRegex(rehearsal.RehearsalError, reason) as stopped,
                ):
                    self.rehearse.check_install(ASSET)
                for text in ("standard output:\nVerified ", "standard error:\n"):
                    self.assertIn(text, str(stopped.exception))

    def test_the_installer_refuses_every_broken_release(self) -> None:
        with contextlib.redirect_stdout(io.StringIO()) as shown:
            refused = self.rehearse.check_refusals(ASSET)
        self.assertEqual(shown.getvalue().count("PASS refused by the installer: "), refused)
        self.assertEqual(refused, 9)

    def test_the_readme_says_what_a_tester_sees(self) -> None:
        readme = (self.out / "README.txt").read_text(encoding="utf-8")
        home = {"HOME": str(self.rehearse.work)}
        # A terminal shows both outputs, as run joins them.
        preview = self.rehearse.run("/bin/sh", self.out / "install.sh", env=home).stdout.splitlines()
        self.assertIn("bootstrap.sh --apply", preview[-1])
        self.assertIn("Its last line names bootstrap.sh. Here, do step 3 instead.", readme)
        seen = self.rehearse.run("/bin/sh", self.out / "install.sh", "--apply", env=home).stdout.splitlines()
        self.assertEqual(seen[:2], [f"Verified {ASSET} from {self.tag} at {self.rehearse.work}/.local/bin/wskit.", self.tag])
        self.assertIn("  export PATH=", "\n".join(seen[2:]))
        self.assertIn(f'The line below "Verified ..." must be {self.tag}.', readme)
        self.assertIn('a hint with an "export PATH" line', readme)


class MayDeleteTest(unittest.TestCase):
    def test_reads_the_command_and_the_method(self) -> None:
        api = "repos/o/r/releases/1"
        cases = {
            ("release", "delete", "v1", "--yes"): True,
            ("release", "delete-asset", "v1", "file"): True,
            ("-R", "o/r", "release", "delete", "v1"): True,
            ("api", "-X", "DELETE", api): True,
            ("api", api, "-XDELETE"): True,
            ("api", "-iX", "delete", api): True,
            ("api", "--method=DELETE", api): True,
            ("api", "graphql", "-f", "query=mutation { deleteRef }"): True,
            ("api", api, "--jq", ".delete"): False,
            ("api", "-X", "GET", "repos/o/delete/releases"): False,
            ("release", "download", "v1", "--dir", "/tmp/delete-after-review"): False,
            ("release", "create", "v1", "--notes", "DELETE nothing"): False,
        }
        for args, want in cases.items():
            with self.subTest(args):
                self.assertEqual(rehearsal.may_delete(list(args)), want)


if __name__ == "__main__":
    unittest.main()
