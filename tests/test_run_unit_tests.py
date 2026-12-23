from __future__ import annotations

import shutil
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
RUNNER = ROOT / "tests" / "run_unit_tests.py"
# The stuck fixtures sleep for 600 seconds. A runner that does not stop them, or
# leaves a child holding its output pipe, is still running at this limit. It
# only ends a hang; how fast the runner reacts is printed, not judged.
HANG_SECONDS = 240


def write_suite(directory: Path, body: str) -> Path:
    tests = directory / "tests"
    tests.mkdir()
    shutil.copyfile(RUNNER, tests / "run_unit_tests.py")
    (tests / "test_fixture.py").write_text(body, encoding="utf-8")
    return tests


class BoundedRunnerTests(unittest.TestCase):
    def run_runner(self, tests: Path, *args: str) -> subprocess.CompletedProcess[str]:
        start = time.monotonic()
        result = subprocess.run(
            [sys.executable, "-B", str(tests / "run_unit_tests.py"), *args],
            cwd=tests.parent,
            capture_output=True,
            text=True,
            timeout=HANG_SECONDS,
            check=False,
        )
        print(f"{self.id().rsplit('.', 1)[1]}: the runner took {time.monotonic() - start:.1f} s")
        return result

    def test_passing_suite_succeeds(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            tests = write_suite(
                Path(directory),
                "import unittest\n"
                "class Fixture(unittest.TestCase):\n"
                "    def test_ok(self):\n"
                "        self.assertTrue(True)\n",
            )
            result = self.run_runner(tests)
        self.assertEqual(0, result.returncode, result.stdout + result.stderr)
        self.assertIn("Ran 1 test", result.stderr)

    def test_a_test_reading_stdin_gets_end_of_input(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            tests = write_suite(
                Path(directory),
                "import subprocess, sys, unittest\n"
                "class Fixture(unittest.TestCase):\n"
                "    def test_stdin_is_closed(self):\n"
                "        self.assertEqual('', sys.stdin.read())\n"
                "        child = subprocess.run(['cat'], capture_output=True, text=True)\n"
                "        self.assertEqual('', child.stdout)\n",
            )
            # Even with an open pipe as the runner's stdin, nothing waits on it.
            with subprocess.Popen(
                [sys.executable, "-B", str(tests / "run_unit_tests.py")],
                cwd=tests.parent,
                stdin=subprocess.PIPE,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
            ) as proc:
                try:
                    _, stderr = proc.communicate(timeout=HANG_SECONDS)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    self.fail("a test waited on the runner's stdin")
        self.assertEqual(0, proc.returncode, stderr)
        self.assertIn("Ran 1 test", stderr)

    def test_a_stuck_test_is_named_and_its_children_stopped(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            tests = write_suite(
                Path(directory),
                "import subprocess, time, unittest\n"
                "class Fixture(unittest.TestCase):\n"
                "    def test_stuck(self):\n"
                "        # A child that keeps the runner's output pipe open.\n"
                "        subprocess.Popen(['sleep', '600'])\n"
                "        time.sleep(600)\n",
            )
            # The run returns at all only when the killed group left no child
            # holding the output pipe.
            result = self.run_runner(tests, "--per-test-seconds", "1")
        self.assertEqual(124, result.returncode, result.stdout + result.stderr)
        self.assertIn("STALL test_fixture.Fixture.test_stuck: still running after 1 seconds", result.stderr)
        self.assertIn("test_stuck", result.stderr.split("STALL", 1)[1])

    def test_a_stuck_class_fixture_is_named(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            tests = write_suite(
                Path(directory),
                "import time, unittest\n"
                "class First(unittest.TestCase):\n"
                "    def test_ok(self):\n"
                "        self.assertTrue(True)\n"
                "class Second(unittest.TestCase):\n"
                "    @classmethod\n"
                "    def setUpClass(cls):\n"
                "        time.sleep(600)\n"
                "    def test_never_reached(self):\n"
                "        self.fail('setUpClass should have stalled')\n",
            )
            result = self.run_runner(tests, "--per-test-seconds", "1")
        self.assertEqual(124, result.returncode, result.stdout + result.stderr)
        self.assertIn(
            "STALL fixtures after test_fixture.First.test_ok: still running after 1 seconds", result.stderr
        )
        self.assertIn("setUpClass", result.stderr.split("STALL", 1)[1])

    def test_a_stuck_import_during_discovery_is_named(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            tests = write_suite(
                Path(directory),
                "import time, unittest\n"
                "time.sleep(600)\n"
                "class Fixture(unittest.TestCase):\n"
                "    def test_never_reached(self):\n"
                "        pass\n",
            )
            result = self.run_runner(tests, "--per-test-seconds", "1")
        self.assertEqual(124, result.returncode, result.stdout + result.stderr)
        self.assertIn("STALL test discovery: still running after 1 seconds", result.stderr)

    def test_the_parent_stops_a_child_whose_watchdog_cannot_run(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            tests = write_suite(
                Path(directory),
                "import os, signal, unittest\n"
                "class Fixture(unittest.TestCase):\n"
                "    def test_stops_itself(self):\n"
                "        # A stopped process runs no watchdog thread either.\n"
                "        os.kill(os.getpid(), signal.SIGSTOP)\n",
            )
            result = self.run_runner(
                tests, "--per-test-seconds", "1", "--supervisor-grace-seconds", "1"
            )
        self.assertEqual(124, result.returncode, result.stdout + result.stderr)
        self.assertIn(
            "STALL test_fixture.Fixture.test_stops_itself: no progress from the test process for 2 seconds",
            result.stderr,
        )


if __name__ == "__main__":
    unittest.main()
