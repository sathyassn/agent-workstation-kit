"""The `mac-checks` job of each workflow says which Mac checks did not run, and never calls them passed."""

from __future__ import annotations

import json
import os
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
WORKFLOWS = ("ci.yml", "go.yml", "public-scan.yml")
# The fields that count, as GitHub returned them on 24 December 2026 for a Mac
# job that waited 15 minutes and got no machine.
NO_MACHINE = {"status": "completed", "conclusion": "cancelled", "runner_id": 0, "runner_name": "", "steps": []}
PASSED = {"status": "completed", "conclusion": "success", "runner_id": 7, "runner_name": "a Mac", "steps": [{"number": 1}]}


def job_block(workflow: str) -> list[str]:
    """Return the lines of the job `mac-checks`, which is the last job of each file."""
    lines = (ROOT / ".github/workflows" / workflow).read_text(encoding="utf-8").splitlines()
    return lines[lines.index("  mac-checks:") :]


def block_scalar(lines: list[str], key: str) -> str:
    """Return the text of the one `key: |` block, without its indentation."""
    start = next(index for index, line in enumerate(lines) if line.strip() == f"{key}: |")
    indent = len(lines[start]) - len(lines[start].lstrip()) + 2
    text = []
    for line in lines[start + 1 :]:
        if line.strip() and len(line) - len(line.lstrip()) < indent:
            break
        text.append(line[indent:])
    return "\n".join(text)


class MacChecksReportTests(unittest.TestCase):
    def run_step(self, workflow: str, event: str, jobs: list[dict] | None) -> tuple[int, str, str]:
        """Run the step of the workflow file as it is, with a stand-in for `gh`.

        With `jobs` None the stand-in fails, as `gh` does when GitHub does not answer.
        """
        block = job_block(workflow)
        with tempfile.TemporaryDirectory() as directory:
            scratch = Path(directory)
            (scratch / "bin").mkdir()
            (scratch / "answer").write_text("".join(json.dumps(job) + "\n" for job in jobs or []), encoding="utf-8")
            stand_in = scratch / "bin/gh"
            stand_in.write_text(
                "#!/bin/sh\n"
                f'printf "%s\\n" "$*" >> "{scratch}/calls"\n'
                + (f'cat "{scratch}/answer"\n' if jobs is not None else "exit 1\n"),
                encoding="utf-8",
            )
            stand_in.chmod(stand_in.stat().st_mode | stat.S_IXUSR)
            result = subprocess.run(
                ["bash", "-c", block_scalar(block, "run")],
                cwd=ROOT,
                env={
                    "PATH": f"{scratch}/bin:" + os.environ.get("PATH", "/usr/bin:/bin"),
                    "EVENT_NAME": event,
                    "MAC_CHECKS": block_scalar(block, "MAC_CHECKS"),
                    "RUNNER_TEMP": str(scratch),
                    "GITHUB_STEP_SUMMARY": str(scratch / "summary"),
                    "GITHUB_REPOSITORY": "acme/example",
                    "GITHUB_RUN_ID": "12",
                    "GITHUB_RUN_ATTEMPT": "3",
                },
                capture_output=True,
                text=True,
                check=False,
            )
            summary = scratch / "summary"
            calls = scratch / "calls"
            self.calls = calls.read_text(encoding="utf-8") if calls.exists() else ""
            return result.returncode, summary.read_text(encoding="utf-8") if summary.exists() else "", result.stderr

    def names(self, workflow: str) -> list[str]:
        return [line.split(" | ")[0] for line in block_scalar(job_block(workflow), "MAC_CHECKS").splitlines() if line]

    def test_the_night_run_names_every_mac_check_as_not_run(self) -> None:
        for workflow in WORKFLOWS:
            with self.subTest(workflow=workflow):
                code, summary, errors = self.run_step(workflow, "schedule", None)
                self.assertEqual((0, "", ""), (code, errors, self.calls))
                self.assertIn("## Mac checks: not run", summary)
                for name in self.names(workflow):
                    self.assertIn(f"| {name} | not run | ", summary)
                self.assertNotIn("| passed |", summary)
                self.assertIn("full test runs on our own Mac before each release, on the exact version", summary)

    def test_a_manual_run_passes_only_when_every_mac_check_passed(self) -> None:
        for workflow in WORKFLOWS:
            with self.subTest(workflow=workflow):
                names = self.names(workflow)
                linux = {**PASSED, "name": "a Linux job"}
                code, summary, errors = self.run_step(
                    workflow, "workflow_dispatch", [linux, *({**PASSED, "name": name} for name in names)]
                )
                self.assertEqual((0, ""), (code, errors))
                self.assertIn(f"## Mac checks: {len(names)} of {len(names)} passed", summary)
                self.assertNotIn("not run", summary.lower())
                self.assertIn("repos/acme/example/actions/runs/12/attempts/3/jobs", self.calls)

    def test_a_manual_run_without_a_machine_says_not_run_and_does_not_pass(self) -> None:
        for workflow in WORKFLOWS:
            names = self.names(workflow)
            for without in names:
                with self.subTest(workflow=workflow, without=without):
                    jobs = [{**(NO_MACHINE if name == without else PASSED), "name": name} for name in names]
                    code, summary, errors = self.run_step(workflow, "workflow_dispatch", jobs)
                    self.assertEqual(1, code)
                    self.assertIn(f"## Mac checks: {len(names) - 1} of {len(names)} passed", summary)
                    self.assertIn(f"| {without} | not run: it never got a Mac | ", summary)
                    self.assertIn("does not mean that the code has a fault", summary)
                    self.assertIn(f"::error::{without}: not run", errors)

    def test_a_job_that_had_a_machine_is_never_not_run(self) -> None:
        step = [{"number": 1, "conclusion": "cancelled"}]
        for label, job in {
            "failed": {**PASSED, "conclusion": "failure"},
            "failed without a step": {**NO_MACHINE, "conclusion": "failure"},
            "stopped at its time limit": {**PASSED, "conclusion": "cancelled"},
            "timed out": {**PASSED, "conclusion": "timed_out"},
            "cancelled with a step": {**NO_MACHINE, "steps": step},
            "cancelled on a machine before its first step": {**NO_MACHINE, "runner_id": 7},
            "no field for the machine": {key: value for key, value in NO_MACHINE.items() if key != "runner_id"},
            "no field for the steps": {key: value for key, value in NO_MACHINE.items() if key != "steps"},
            "no result": {**NO_MACHINE, "status": "in_progress", "conclusion": None},
            "a result that is not known": {**PASSED, "conclusion": "neutral"},
        }.items():
            with self.subTest(case=label):
                code, summary, errors = self.run_step(
                    "public-scan.yml", "workflow_dispatch", [{**job, "name": "public scan (macos-latest)"}]
                )
                self.assertEqual(1, code)
                self.assertNotIn("not run", (summary + errors).lower())
                self.assertIn("## Mac checks: 0 of 1 passed", summary)

    def test_a_missing_or_unclear_answer_does_not_pass(self) -> None:
        name = "public scan (macos-latest)"
        for label, jobs in {
            "GitHub does not answer": None,
            "no job": [],
            "another job": [{**PASSED, "name": "public scan (ubuntu-24.04)"}],
            "the name twice": [{**PASSED, "name": name}, {**PASSED, "name": name}],
        }.items():
            with self.subTest(case=label):
                code, summary, _ = self.run_step("public-scan.yml", "workflow_dispatch", jobs)
                self.assertEqual(1, code)
                self.assertIn(f"| {name} | unknown: ", summary)

    def test_another_event_and_an_empty_list_are_refused(self) -> None:
        for event, checks in (("push", "a | covered"), ("schedule", ""), ("schedule", "a"), ("schedule", "a | b\na | b")):
            with self.subTest(event=event, checks=checks):
                result = subprocess.run(
                    ["python3", "-I", "-B", "tests/report_mac_checks.py", os.devnull],
                    cwd=ROOT,
                    env={"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "EVENT_NAME": event, "MAC_CHECKS": checks},
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual((2, ""), (result.returncode, result.stdout))


if __name__ == "__main__":
    unittest.main()
