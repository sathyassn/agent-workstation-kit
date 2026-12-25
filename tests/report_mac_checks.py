#!/usr/bin/env python3
"""Say what became of the Mac checks of one workflow run, for its summary.

The job `mac-checks` of each workflow with a Mac job runs this on Linux:

    report_mac_checks.py JOBS_FILE

- `EVENT_NAME` is the event of the run. At night (`schedule`) no Mac job starts,
  so every check is "not run" and the exit code is 0. In a manual run
  (`workflow_dispatch`) the exit code is 0 only when every Mac check passed.
- `MAC_CHECKS` has one line for each Mac check: the name of its job, ` | `, and
  what the full test on our own Mac shows of it.
- JOBS_FILE holds GitHub's jobs of the run, one JSON object on each line. It is
  read only in a manual run.

A job got no machine when GitHub cancelled it with no runner and no step. Only
that, and a skipped job, counts as "not run". Every other result that is not
`success` is shown as it is, also when GitHub's answer is missing or unclear.
"""

from __future__ import annotations

import json
import os
import sys
from pathlib import Path

PASSED = "passed"
NOT_RUN = "not run"
NO_MACHINE = NOT_RUN + ": it never got a Mac"
SKIPPED = NOT_RUN + ": GitHub skipped it"
RULES = 'docs/standards/engineering.md, "Mac checks"'


def read_checks(text: str) -> dict[str, str]:
    """Return the Mac checks by job name, each with its coverage by the full test."""
    checks: dict[str, str] = {}
    for line in filter(None, map(str.strip, text.splitlines())):
        name, separator, coverage = line.partition(" | ")
        if not separator or not name or not coverage or name in checks:
            raise ValueError(f"MAC_CHECKS needs lines of the form 'job name | coverage', each name once: {line!r}")
        checks[name] = coverage
    if not checks:
        raise ValueError("MAC_CHECKS names no Mac check")
    return checks


def read_jobs(path: Path) -> list[dict]:
    """Return GitHub's jobs, or none when the answer cannot be read."""
    try:
        jobs = [json.loads(line) for line in path.read_text(encoding="utf-8").splitlines() if line.strip()]
    except (OSError, ValueError):
        return []
    return jobs if all(isinstance(job, dict) for job in jobs) else []


def result_of(name: str, jobs: list[dict]) -> str:
    """Return in words what became of the Mac job with this name."""
    found = [job for job in jobs if job.get("name") == name]
    if len(found) != 1:
        return f"unknown: GitHub's answer names it {len(found)} times"
    job = found[0]
    if job.get("status") != "completed":
        return "unknown: it has no result yet"
    conclusion = job.get("conclusion")
    if conclusion == "success":
        return PASSED
    if conclusion == "skipped":
        return SKIPPED
    # Missing fields are no proof that a job had no machine, so they must be there.
    if conclusion == "cancelled" and job.get("runner_id", "missing") in (0, None) and job.get("steps") == []:
        return NO_MACHINE
    if conclusion == "failure":
        return "failed"
    return f"did not finish: {conclusion}"


def report(event: str, checks: dict[str, str], jobs: list[dict]) -> tuple[list[str], list[str]]:
    """Return the lines of the summary, and one line for each check that keeps a manual run from passing."""
    by_night = event == "schedule"
    results = {name: NOT_RUN if by_night else result_of(name, jobs) for name in checks}
    passed = sum(result == PASSED for result in results.values())
    if by_night:
        lines = ["## Mac checks: not run", "", "No Mac check starts at night, because GitHub often has no free Mac."]
    else:
        lines = [f"## Mac checks: {passed} of {len(checks)} passed"]
    if any(result.startswith(NOT_RUN) for result in results.values()):
        lines += ["", '"Not run" is not a pass, and it does not mean that the code has a fault.']
    lines += ["", "| Mac check | Result | Full test on our own Mac |", "|---|---|---|"]
    lines += [f"| {name} | {results[name]} | {coverage} |" for name, coverage in checks.items()]
    lines += [
        "",
        "The full test runs on our own Mac before each release, on the exact version. "
        "What it does not cover is shown only by a manual run in which the Mac check passed. "
        f"How to start one: {RULES}.",
    ]
    if by_night:
        return lines, []
    return lines, [f"{name}: {result}" for name, result in results.items() if result != PASSED]


def main() -> int:
    event = os.environ.get("EVENT_NAME", "")
    if len(sys.argv) != 2 or event not in ("schedule", "workflow_dispatch"):
        print("usage: EVENT_NAME=schedule|workflow_dispatch MAC_CHECKS=... report_mac_checks.py JOBS_FILE", file=sys.stderr)
        return 2
    try:
        checks = read_checks(os.environ.get("MAC_CHECKS", ""))
    except ValueError as error:
        print(f"::error::{error}", file=sys.stderr)
        return 2
    lines, open_checks = report(event, checks, read_jobs(Path(sys.argv[1])) if event == "workflow_dispatch" else [])
    print("\n".join(lines))
    for line in open_checks:
        print(f"::error::{line}", file=sys.stderr)
    return 1 if open_checks else 0


if __name__ == "__main__":
    raise SystemExit(main())
