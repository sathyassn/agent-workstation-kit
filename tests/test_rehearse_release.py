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
    def test_a_fault_never_makes_an_unchecked_release_public(self) -> None:
        with tempfile.TemporaryDirectory() as name:
            out = Path(name)
            rehearse = rehearsal.Rehearsal(out, "HEAD", [], skip_fault_check=True, offline=True)
            rehearse.tag, rehearse.tagged, rehearse.commit = "v1.0.0-alpha.1", "a" * 40, "b" * 40
            built = rehearse.work / "built"
            built.mkdir(parents=True)
            lines = []
            for binary in rehearsal.TARGETS:
                (built / binary).write_text(binary, encoding="utf-8")
                lines.append(f"{rehearsal.digest(built / binary)}  {binary}\n")
            (built / "SHA256SUMS").write_text("".join(lines), encoding="utf-8")
            with contextlib.redirect_stdout(io.StringIO()) as shown:
                rehearse.check_publish(rehearsal.parse_steps(WORKFLOW)["publish"][0], built)
            for case in (
                "leaves nothing: a file arrives damaged",
                "leaves nothing: SHA256SUMS has a row twice",
                "leaves a draft: the runner stops",
                "leaves the public release: the publication is done, but reported as failed",
            ):
                self.assertIn(f"PASS the job fails and {case}\n", shown.getvalue())
            self.assertEqual(len(list((out / "release").iterdir())), 4)


if __name__ == "__main__":
    unittest.main()
