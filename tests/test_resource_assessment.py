"""Exercise both probe branches with a PATH containing only stubs and text tools.

The stubs run the system cat by its absolute path, under its own name: a
multicall coreutils (uutils on Ubuntu 25.10) refuses a renamed symlink.
"""

import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


SCRIPT = Path(__file__).resolve().parents[1] / "scripts/resource-assessment.sh"
FIXTURES = Path(__file__).resolve().parent / "fixtures/resource-assessment"
ACCOUNT_KEYS = ("account_process_count", "account_rss_kib", "account_cpu_percent")
SWAP_KEYS = ("swap_total", "swap_used", "swap_free")

STUB = r"""#!/bin/sh
deny() {
  printf '%s: Operation not permitted\n' "${0##*/}" >&2
  exit 1
}

case "${0##*/}:$*" in
  'date:-u +%Y-%m-%dT%H:%M:%SZ') echo '2000-01-01T00:00:00Z' ;;
  'uname:-s') echo "$PROBE_PLATFORM" ;;
  'free:-h') echo 'Fixture memory' ;;
  'cat:/proc/pressure/'*) echo 'some avg10=0.00' ;;
  'memory_pressure:')
    [ "${PROBE_DENY_PRESSURE:-0}" = 0 ] || deny
    echo 'Fixture memory pressure'
    ;;
  'uptime:') echo 'Fixture load' ;;
  'df:-h /') echo 'Fixture filesystem' ;;
  'sysctl:-n hw.memsize')
    [ "${PROBE_DENY_RAM:-0}" = 0 ] || deny
    echo 17179869184
    ;;
  'sysctl:vm.swapusage')
    case "${PROBE_SWAP:-sample}" in
      denied) deny ;;
      partial) echo 'vm.swapusage: total = 2048.00M  used = -  free = 2048.00M' ;;
      sample) exec "$PROBE_CAT" "$PROBE_FIXTURES/darwin-swap.txt" ;;
    esac
    ;;
  'id:-u agent-01') echo 1001 ;;
  'id:-u agent-03') echo 1003 ;;
  'id:-u agent-99') exit 1 ;;
  'ps:-A -o uid= -o rss= -o %cpu=')
    case "$PROBE_PLATFORM" in
      Darwin) sample=darwin-ps.txt ;;
      Linux) sample=linux-ps.txt ;;
    esac
    "$PROBE_CAT" "$PROBE_FIXTURES/$sample"
    [ "${PROBE_DENY_ACCOUNT_PS:-0}" = 0 ] || deny
    ;;
  'ps:-eo user,pid,ppid,%cpu,%mem,rss,etime,comm --sort=-rss'|\
  'ps:-axo user,pid,ppid,%cpu,%mem,rss,etime,comm -r')
    [ "${PROBE_DENY_TOP_PS:-0}" = 0 ] || deny
    echo 'Fixture top processes'
    ;;
  'ps:-u agent-01 -o pid,ppid,%cpu,%mem,rss,etime,comm --sort=-rss')
    echo 'Fixture account process list'
    ;;
  'systemctl:show user-1001.slice -p CPUUsageNSec -p MemoryCurrent -p MemoryHigh -p MemoryMax -p TasksCurrent -p TasksMax')
    echo 'TasksCurrent=3'
    ;;
  *)
    printf '%s %s\n' "${0##*/}" "$*" >> "$PROBE_UNEXPECTED"
    exit 1
    ;;
esac
"""


# A multicall coreutils (uutils, busybox) picks the utility from the name it
# was run under, and refuses a name it does not know.
MULTICALL_CAT = r"""#!/bin/sh
case "${0##*/}" in
  cat) exec "$REAL_CAT" "$@" ;;
  *)
    printf 'Requested utility %s does not match executable name\n' "${0##*/}" >&2
    exit 1
    ;;
esac
"""


def system_cat():
    path = shutil.which("cat", path=os.defpath)
    if path is None:
        raise unittest.SkipTest("cat is not on the default PATH")
    return path


class ResourceAssessmentTest(unittest.TestCase):
    def run_probe(self, platform, *args, expected_status=0, cat=None, **overrides):
        # The stubs run cat by its absolute path, under its own name.
        cat = cat or system_cat()
        with tempfile.TemporaryDirectory() as temp_dir:
            stub_dir = Path(temp_dir)
            stub = stub_dir / "probe-stub"
            stub.write_text(STUB, encoding="utf-8")
            stub.chmod(0o755)
            for name in ("date", "uname", "free", "cat", "memory_pressure", "uptime",
                         "df", "sysctl", "id", "ps", "systemctl"):
                (stub_dir / name).symlink_to(stub.name)
            for name in ("awk", "sed", "tr"):
                path = shutil.which(name, path=os.defpath)
                self.assertIsNotNone(path, name)
                (stub_dir / name).symlink_to(path)

            unexpected = stub_dir / "unexpected"
            result = subprocess.run(
                ["/bin/bash", str(SCRIPT), *args],
                env={
                    "PATH": temp_dir,
                    "PROBE_CAT": cat,
                    "PROBE_FIXTURES": str(FIXTURES),
                    "PROBE_PLATFORM": platform,
                    "PROBE_UNEXPECTED": str(unexpected),
                    **overrides,
                },
                text=True,
                capture_output=True,
                timeout=10,
            )
            if unexpected.exists():
                self.fail(f"Unexpected stub calls:\n{unexpected.read_text()}")

        self.assertEqual(result.returncode, expected_status, result.stdout + result.stderr)
        if expected_status == 0:
            self.assertEqual(result.stderr, "")
            self.assertIn("This assessment is read-only.", result.stdout)
        return result.stdout.splitlines()

    def assert_readings(self, lines, keys, values):
        readings = [line for line in lines if line.partition("=")[0] in keys]
        self.assertEqual(readings, [f"{key}={value}" for key, value in zip(keys, values)])

    def test_darwin_ram_swap_and_account(self):
        lines = self.run_probe("Darwin", "--account", "agent-01")
        self.assertIn("ram_total_bytes=17179869184", lines)
        self.assert_readings(lines, SWAP_KEYS, ("2048.00M", "542.25M", "1505.75M"))
        self.assert_readings(lines, ACCOUNT_KEYS, ("2", "12288", "12.00"))

    def test_linux_account(self):
        lines = self.run_probe("Linux", "--account", "agent-01")
        self.assertIn("Fixture memory", lines)
        self.assertNotIn("ram_total_bytes=17179869184", lines)
        self.assert_readings(lines, ACCOUNT_KEYS, ("3", "35000", "6.30"))

    def test_default_output_has_no_account_result(self):
        for platform in ("Darwin", "Linux"):
            with self.subTest(platform=platform):
                lines = self.run_probe(platform)
                self.assertIn("Fixture top processes", lines)
                self.assert_readings(lines, ACCOUNT_KEYS, ())

    def test_linux_positional_account_keeps_detail(self):
        lines = self.run_probe("Linux", "agent-01")
        self.assertIn("Fixture account process list", lines)
        self.assertIn("TasksCurrent=3", lines)

    def test_account_with_no_visible_processes(self):
        lines = self.run_probe("Linux", "--account", "agent-03")
        self.assert_readings(lines, ACCOUNT_KEYS, ("0", "0", "0.00"))

    def test_unknown_account(self):
        lines = self.run_probe("Linux", "--account", "agent-99")
        self.assert_readings(lines, ACCOUNT_KEYS, ("unavailable",) * 3)

    def test_account_flag_requires_a_name(self):
        for args in (("--account",), ("--account", ""), ("--account", "--help")):
            with self.subTest(args=args):
                self.assertEqual(self.run_probe("Darwin", *args, expected_status=2), [])

    def test_positional_account_rejects_extra_arguments(self):
        args = ("agent-01", "--account", "agent-01")
        self.assertEqual(self.run_probe("Linux", *args, expected_status=2), [])

    def test_denied_mac_readings_do_not_stop_later_sections(self):
        lines = self.run_probe(
            "Darwin", "--account", "agent-01",
            PROBE_DENY_RAM="1", PROBE_SWAP="denied", PROBE_DENY_PRESSURE="1",
        )
        self.assertIn("memory_pressure=unavailable", lines)
        self.assertIn("ram_total_bytes=unavailable", lines)
        self.assert_readings(lines, SWAP_KEYS, ("unavailable",) * 3)
        self.assertIn("Fixture filesystem", lines)
        self.assert_readings(lines, ACCOUNT_KEYS, ("2", "12288", "12.00"))

    def test_unparseable_swap_field_keeps_other_fields(self):
        lines = self.run_probe("Darwin", PROBE_SWAP="partial")
        self.assert_readings(lines, SWAP_KEYS, ("2048.00M", "unavailable", "2048.00M"))

    def test_fixtures_read_with_multicall_cat(self):
        real_cat = system_cat()
        with tempfile.TemporaryDirectory() as temp_dir:
            tools = Path(temp_dir)
            multicall = tools / "coreutils"
            multicall.write_text(MULTICALL_CAT, encoding="utf-8")
            multicall.chmod(0o755)
            cat = tools / "cat"
            cat.symlink_to(multicall.name)
            renamed = tools / "fixture_cat"
            renamed.symlink_to(multicall.name)

            # The fake refuses a renamed link, as uutils coreutils does.
            refused = subprocess.run(
                [str(renamed), str(FIXTURES / "linux-ps.txt")],
                env={"REAL_CAT": real_cat}, capture_output=True, timeout=10,
            )
            self.assertEqual(refused.returncode, 1)

            mac = self.run_probe("Darwin", "--account", "agent-01",
                                 cat=str(cat), REAL_CAT=real_cat)
            linux = self.run_probe("Linux", "--account", "agent-01",
                                   cat=str(cat), REAL_CAT=real_cat)
        self.assert_readings(mac, SWAP_KEYS, ("2048.00M", "542.25M", "1505.75M"))
        self.assert_readings(mac, ACCOUNT_KEYS, ("2", "12288", "12.00"))
        self.assert_readings(linux, ACCOUNT_KEYS, ("3", "35000", "6.30"))

    def test_denied_ps_discards_partial_account_output(self):
        for platform in ("Darwin", "Linux"):
            with self.subTest(platform=platform):
                lines = self.run_probe(
                    platform, "--account", "agent-01",
                    PROBE_DENY_ACCOUNT_PS="1", PROBE_DENY_TOP_PS="1",
                )
                self.assertIn("top_processes=unavailable", lines)
                self.assert_readings(lines, ACCOUNT_KEYS, ("unavailable",) * 3)
