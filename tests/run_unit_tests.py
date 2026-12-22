"""Run the kit's Python unit tests with a bound on every test.

`make unit-non-privacy-check` runs this instead of a bare unittest runner, so
one stuck test can never hold the gate open:

- stdin is replaced with /dev/null, so no test or child process can wait on
  the operator's terminal;
- the tests run in a child process that leads its own process group, so every
  process a test starts is in that group;
- when one test runs longer than --per-test-seconds, the child prints which
  test stalled and every thread's stack, and exits;
- the supervising parent stays in make's process group, so Ctrl-C still
  reaches it. When the child exits for any reason, or the parent is stopped,
  the parent kills whatever is left in the child's group. No leftover process
  then holds the gate's output pipe open, so the gate ends instead of waiting.
"""
from __future__ import annotations

import argparse
import faulthandler
import os
import pathlib
import signal
import sys
import threading
import unittest
from types import FrameType

DEFAULT_PER_TEST_SECONDS = 120
STALL_EXIT_CODE = 124
STALL_MESSAGE = "STALL"


class BoundedResult(unittest.TextTestResult):
    """A text result that arms a stall timer around every test."""

    per_test_seconds: float = DEFAULT_PER_TEST_SECONDS

    def startTest(self, test: unittest.TestCase) -> None:
        self._timer = threading.Timer(self.per_test_seconds, _stall, args=(test.id(), self.per_test_seconds))
        self._timer.daemon = True
        self._timer.start()
        super().startTest(test)

    def stopTest(self, test: unittest.TestCase) -> None:
        super().stopTest(test)
        timer = getattr(self, "_timer", None)
        if timer is not None:
            timer.cancel()


def _stall(test_id: str, seconds: float) -> None:
    """Report the stalled test with every stack, then end the test process."""
    sys.stderr.write(f"\n{STALL_MESSAGE} {test_id}: still running after {seconds:g} seconds; stopping the test run\n")
    faulthandler.dump_traceback(file=sys.stderr, all_threads=True)
    sys.stderr.flush()
    os._exit(STALL_EXIT_CODE)


def _run_suite(start_dir: str, exclude_prefix: str, per_test_seconds: float) -> int:
    tdir = os.path.abspath(start_dir)
    sys.path.insert(0, tdir)
    loader = unittest.TestLoader()
    suite = unittest.TestSuite(
        loader.discover(tdir, pattern=p.name, top_level_dir=tdir)
        for p in sorted(pathlib.Path(tdir).glob("test_*.py"))
        if not p.name.startswith(exclude_prefix)
    )
    BoundedResult.per_test_seconds = per_test_seconds
    result = unittest.TextTestRunner(resultclass=BoundedResult).run(suite)
    return 0 if result.wasSuccessful() and result.testsRun > 0 else 1


def _kill_group(pgid: int) -> None:
    try:
        os.killpg(pgid, signal.SIGKILL)
    except (ProcessLookupError, PermissionError):
        pass


def _close_stdin() -> None:
    devnull = os.open(os.devnull, os.O_RDONLY)
    os.dup2(devnull, 0)
    os.close(devnull)
    sys.stdin = open(0, encoding="utf-8", closefd=False)  # noqa: SIM115 - process-lifetime stream


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--start-dir", default=str(pathlib.Path(__file__).resolve().parent))
    parser.add_argument("--per-test-seconds", type=float, default=DEFAULT_PER_TEST_SECONDS)
    parser.add_argument("--exclude-prefix", default="test_public_")
    args = parser.parse_args(argv)
    if args.per_test_seconds <= 0:
        parser.error("--per-test-seconds must be positive")

    _close_stdin()
    sys.stdout.flush()
    sys.stderr.flush()
    child = os.fork()
    if child == 0:
        code = 1
        try:
            os.setpgid(0, 0)
            code = _run_suite(args.start_dir, args.exclude_prefix, args.per_test_seconds)
        finally:
            sys.stdout.flush()
            sys.stderr.flush()
            os._exit(code)

    try:
        os.setpgid(child, child)
    except OSError:
        pass  # The child already did it, or already exited.

    def stop(signum: int, _frame: FrameType | None) -> None:
        _kill_group(child)
        os._exit(128 + signum)

    for signum in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(signum, stop)
    _, status = os.waitpid(child, 0)
    _kill_group(child)
    return os.waitstatus_to_exitcode(status)


if __name__ == "__main__":
    raise SystemExit(main())
