"""The rehearsal reads the real release workflow and refuses what it cannot run."""

from __future__ import annotations

import contextlib
import io
import shutil
import tempfile
import unittest
from pathlib import Path

import rehearse_release as rehearsal


WORKFLOW = (rehearsal.ROOT / rehearsal.WORKFLOW).read_text(encoding="utf-8")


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
        self.built.mkdir(parents=True)
        lines = []
        for binary in rehearsal.TARGETS:
            (self.built / binary).write_text(binary, encoding="utf-8")
            lines.append(f"{rehearsal.digest(self.built / binary)}  {binary}\n")
        (self.built / "SHA256SUMS").write_text("".join(lines), encoding="utf-8")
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
