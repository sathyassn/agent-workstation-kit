"""Run the kit's Python unit tests with a bound on every phase of the run.

`make unit-non-privacy-check` runs this instead of a bare unittest runner, so
nothing stuck can hold the gate open:

- stdin is replaced with /dev/null, so no test or child process can wait on
  the operator's terminal;
- the tests run in a child process that leads its own process group, so every
  process a test starts is in that group;
- a watchdog in the child is armed for the whole run: test discovery, each
  test, and the gaps between tests where class and module fixtures run. When
  one phase runs longer than --per-test-seconds, the child prints which phase
  stalled and every thread's stack, and exits;
- the child reports each phase to the parent over a pipe. If the parent hears
  nothing for --per-test-seconds plus --supervisor-grace-seconds (a child that
  is stopped, or stuck where its own watchdog cannot run), the parent asks the
  child for its stacks, stops it and fails the run;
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
import select
import signal
import sys
import threading
import time
import unittest
from types import FrameType

DEFAULT_PER_TEST_SECONDS = 120
DEFAULT_SUPERVISOR_GRACE_SECONDS = 30
STACK_DUMP_WAIT_SECONDS = 2
STALL_EXIT_CODE = 124
STALL_MESSAGE = "STALL"
PHASE_DISCOVERY = "test discovery"
PHASE_FIRST_FIXTURES = "fixtures before the first test"


class Watchdog:
    """One stall timer, re-armed at every phase, that reports each phase."""

    def __init__(self, seconds: float, beat_fd: int | None) -> None:
        self.seconds = seconds
        self.beat_fd = beat_fd
        self._timer: threading.Timer | None = None

    def arm(self, phase: str) -> None:
        self.cancel()
        self._timer = threading.Timer(self.seconds, _stall, args=(phase, self.seconds))
        self._timer.daemon = True
        self._timer.start()
        self._beat(phase)

    def cancel(self) -> None:
        if self._timer is not None:
            self._timer.cancel()
            self._timer = None

    def _beat(self, phase: str) -> None:
        if self.beat_fd is None:
            return
        line = phase.replace("\n", " ").encode("utf-8", "replace") + b"\n"
        try:
            os.write(self.beat_fd, line)
        except OSError:
            pass  # A full or closed pipe never blocks or fails a test.


class BoundedResult(unittest.TextTestResult):
    """A text result that keeps the watchdog armed around and between tests."""

    watchdog: Watchdog | None = None

    def startTest(self, test: unittest.TestCase) -> None:
        if self.watchdog is not None:
            self.watchdog.arm(test.id())
        super().startTest(test)

    def stopTest(self, test: unittest.TestCase) -> None:
        super().stopTest(test)
        if self.watchdog is not None:
            # Tear-down of the class or module, and set-up of the next one,
            # run before the next startTest.
            self.watchdog.arm(f"fixtures after {test.id()}")


def _stall(phase: str, seconds: float) -> None:
    """Report the stalled phase with every stack, then end the test process."""
    sys.stderr.write(f"\n{STALL_MESSAGE} {phase}: still running after {seconds:g} seconds; stopping the test run\n")
    faulthandler.dump_traceback(file=sys.stderr, all_threads=True)
    sys.stderr.flush()
    os._exit(STALL_EXIT_CODE)


def _run_suite(start_dir: str, exclude_prefix: str, watchdog: Watchdog) -> int:
    tdir = os.path.abspath(start_dir)
    sys.path.insert(0, tdir)
    loader = unittest.TestLoader()
    watchdog.arm(PHASE_DISCOVERY)
    suite = unittest.TestSuite(
        loader.discover(tdir, pattern=p.name, top_level_dir=tdir)
        for p in sorted(pathlib.Path(tdir).glob("test_*.py"))
        if not p.name.startswith(exclude_prefix)
    )
    watchdog.arm(PHASE_FIRST_FIXTURES)
    BoundedResult.watchdog = watchdog
    result = unittest.TextTestRunner(resultclass=BoundedResult).run(suite)
    watchdog.cancel()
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


def _supervise(child: int, beat_fd: int, limit: float) -> int:
    """Wait for the child, failing the run when it reports no phase for limit seconds."""
    last_phase = "start of the test process"
    deadline = time.monotonic() + limit
    pending = b""
    reading = True
    while True:
        pid, status = os.waitpid(child, os.WNOHANG)
        if pid == child:
            return os.waitstatus_to_exitcode(status)
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            break
        wait = min(remaining, 1.0)
        if not reading:
            time.sleep(wait)
            continue
        ready, _, _ = select.select([beat_fd], [], [], wait)
        if not ready:
            continue
        data = os.read(beat_fd, 4096)
        if not data:
            reading = False  # The child closed its end; it is exiting.
            continue
        pending += data
        *lines, pending = pending.split(b"\n")
        if lines:
            last_phase = lines[-1].decode("utf-8", "replace")
            deadline = time.monotonic() + limit

    sys.stderr.write(
        f"\n{STALL_MESSAGE} {last_phase}: no progress from the test process for {limit:g} seconds;"
        " stopping the test run\n"
    )
    sys.stderr.flush()
    try:
        os.kill(child, signal.SIGUSR1)  # The child dumps every thread's stack.
    except ProcessLookupError:
        pass
    time.sleep(STACK_DUMP_WAIT_SECONDS)
    _kill_group(child)
    for _ in range(50):
        pid, _ = os.waitpid(child, os.WNOHANG)
        if pid == child:
            break
        time.sleep(0.1)
    return STALL_EXIT_CODE


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--start-dir", default=str(pathlib.Path(__file__).resolve().parent))
    parser.add_argument("--per-test-seconds", type=float, default=DEFAULT_PER_TEST_SECONDS)
    parser.add_argument("--supervisor-grace-seconds", type=float, default=DEFAULT_SUPERVISOR_GRACE_SECONDS)
    parser.add_argument("--exclude-prefix", default="test_public_")
    args = parser.parse_args(argv)
    if args.per_test_seconds <= 0:
        parser.error("--per-test-seconds must be positive")
    if args.supervisor_grace_seconds <= 0:
        parser.error("--supervisor-grace-seconds must be positive")

    _close_stdin()
    sys.stdout.flush()
    sys.stderr.flush()
    beat_read, beat_write = os.pipe()
    child = os.fork()
    if child == 0:
        code = 1
        try:
            os.setpgid(0, 0)
            os.close(beat_read)
            os.set_blocking(beat_write, False)
            faulthandler.register(signal.SIGUSR1, file=sys.stderr, all_threads=True)
            code = _run_suite(args.start_dir, args.exclude_prefix, Watchdog(args.per_test_seconds, beat_write))
        finally:
            sys.stdout.flush()
            sys.stderr.flush()
            os._exit(code)

    os.close(beat_write)
    try:
        os.setpgid(child, child)
    except OSError:
        pass  # The child already did it, or already exited.

    def stop(signum: int, _frame: FrameType | None) -> None:
        _kill_group(child)
        os._exit(128 + signum)

    for signum in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(signum, stop)
    code = _supervise(child, beat_read, args.per_test_seconds + args.supervisor_grace_seconds)
    os.close(beat_read)
    _kill_group(child)
    return code


if __name__ == "__main__":
    raise SystemExit(main())
