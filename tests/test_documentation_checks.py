#!/usr/bin/env python3

from __future__ import annotations

import importlib.util
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "tests/check_repository.py"
SPEC = importlib.util.spec_from_file_location("check_repository", SCRIPT)
assert SPEC and SPEC.loader
check_repository = importlib.util.module_from_spec(SPEC)
sys.modules[SPEC.name] = check_repository
SPEC.loader.exec_module(check_repository)


class DocumentationCheckTests(unittest.TestCase):
    def test_fenced_comments_are_not_markdown_headings(self) -> None:
        headings = check_repository.markdown_headings(
            "# Visible\n\n```bash\n# not-a-heading\n```\n\n## Also visible\n"
        )
        self.assertEqual({"visible", "also-visible"}, headings)

    def test_documentation_home_requires_a_real_link(self) -> None:
        self.assertIsNone(check_repository.DOCS_HOME_LINK.search("Documentation home"))
        self.assertIsNotNone(
            check_repository.DOCS_HOME_LINK.search(
                "[Documentation home](../README.md)"
            )
        )

    def test_non_neutral_hostname_examples_are_rejected(self) -> None:
        self.assertEqual(
            {"corp"},
            check_repository.non_neutral_hostname_examples("corp" + "-ws-001"),
        )
        self.assertEqual(
            set(),
            check_repository.non_neutral_hostname_examples(
                "acme-ws-001 lab-mac-002 home-srv-003"
            ),
        )

    def test_kvm_model_codes_require_the_full_gl_model(self) -> None:
        self.assertIsNotNone(
            check_repository.BARE_KVM_MODEL.search("buy RM1PE later")
        )
        self.assertIsNone(
            check_repository.BARE_KVM_MODEL.search(
                "GL.iNet Comet PoE (GL-RM1PE)"
            )
        )

    def test_privileged_linux_examples_use_staged_inputs(self) -> None:
        linux_guide = (ROOT / "docs/02-linux-setup.md").read_text(encoding="utf-8")
        self.assertNotIn("/path/to/ac-ws-001.toml", linux_guide)
        self.assertNotIn("run PROFILE", linux_guide)
        self.assertIn("cd /opt/agent-workstation-kit", linux_guide)
        self.assertIn("/opt/agent-workstation-fleet/plans/execution-plan.json", linux_guide)
        self.assertIn("sudo /bin/bash /opt/agent-workstation-kit/scripts/setup-workstation.sh run", linux_guide)

    def test_profile_commit_precedes_staging_archive(self) -> None:
        day_zero = (ROOT / "docs/runbooks/day-zero-linux.md").read_text(
            encoding="utf-8"
        )
        commit = day_zero.index('commit -m "fleet: approve acme-ws-001 baseline"')
        archive = day_zero.index("git archive --format=tar")
        self.assertLess(commit, archive)
        self.assertIn("/opt/.agent-workstation-stage.", day_zero)
        self.assertIn('test ! -e "$kit_target"', day_zero)
        self.assertIn('test ! -L "$kit_target"', day_zero)
        self.assertIn('test ! -e "$fleet_target"', day_zero)
        self.assertIn('test ! -L "$fleet_target"', day_zero)
        self.assertIn('test "$kit_published" -eq 1', day_zero)
        self.assertIn('test "$fleet_published" -eq 1', day_zero)
        self.assertIn("sha256sum --check --strict", day_zero)
        self.assertIn('cmp --silent "$kit_stage/VERSION"', day_zero)

    def test_pilot_sequence_has_one_controlling_path(self) -> None:
        pilot = (ROOT / "docs/runbooks/first-linux-pilot.md").read_text(
            encoding="utf-8"
        )
        self.assertIn("Use this checklist alongside", pilot)
        self.assertIn("## Before power-on", pilot)
        self.assertIn("day-zero setup-agent", pilot)

    def test_macos_has_day_zero_and_cross_platform_operator_paths(self) -> None:
        day_zero = (ROOT / "docs/runbooks/day-zero-macos.md").read_text(
            encoding="utf-8"
        )
        staging = (
            ROOT / "docs/runbooks/stage-approved-macos-snapshots.md"
        ).read_text(encoding="utf-8")
        remote = (ROOT / "docs/08-network-remote-access-and-files.md").read_text(
            encoding="utf-8"
        )
        self.assertIn("scripts/start-macos-pilot.py", day_zero)
        self.assertIn(
            "[macOS staging runbook](stage-approved-macos-snapshots.md)", day_zero
        )
        for invariant in (
            "TOOLKIT_ARCHIVE=",
            "FLEET_ARCHIVE=",
            "PROFILE=",
            "sudo /usr/bin/env -i",
            "shasum -a 256 --check --strict",
            "if test ! -e /opt",
            'find "$kit_stage" ! -type d ! -type f',
            'find "$fleet_stage" ! -type d ! -type f',
            'trap "exit 130" INT',
            "Toolkit VERSION and fleet kit.lock do not match",
            "An existing `/opt/homebrew` is expected",
            "replaces every `REVIEWED_*` value",
            "sudo -K",
        ):
            self.assertIn(invariant, staging)
        self.assertLess(
            day_zero.index("## 3. Complete Setup Assistant"),
            day_zero.index("## 9. Perform the setup-agent handoff"),
        )
        for platform in ("macOS", "Windows", "Linux", "iPadOS", "Android"):
            self.assertIn(platform, remote)

    def test_fleetctl_run_apply_check_rejects_documented_apply_commands(self) -> None:
        self.assertTrue(
            check_repository.has_fleetctl_run_apply(
                "```bash\n./scripts/fleetctl.py run machines/acme-ws-001.toml base --apply\n```\n"
            )
        )
        self.assertTrue(
            check_repository.has_fleetctl_run_apply(
                "```bash\nsudo /usr/bin/python3 -I -B /opt/agent-workstation-kit/scripts/fleetctl.py \\\n"
                "  --fleet-root /opt/agent-workstation-fleet \\\n"
                '  run "$PROFILE" base --apply\n```\n'
            )
        )
        self.assertTrue(
            check_repository.has_fleetctl_run_apply(
                "Run `fleetctl run machines/acme-ws-001.toml accounts --apply`.\n"
            )
        )
        self.assertFalse(
            check_repository.has_fleetctl_run_apply(
                "```bash\n./scripts/fleetctl.py run machines/acme-ws-001.toml base\n```\n"
            )
        )
        self.assertFalse(
            check_repository.has_fleetctl_run_apply(
                "```bash\n./scripts/fleetctl.py run machines/acme-ws-001.toml audit\n```\n"
            )
        )
        self.assertFalse(
            check_repository.has_fleetctl_run_apply(
                "Use `fleetctl.py run` to preview, then `setup-workstation.sh run --apply`.\n"
            )
        )
        self.assertEqual([], check_repository.fleetctl_run_apply_issues(ROOT))

    def test_onboarding_and_macos_identity_docs_use_complete_executor_commands(self) -> None:
        onboarding = (ROOT / "docs/01a-onboarding-profile.md").read_text(encoding="utf-8")
        self.assertIn("--confirm-recovery-tested --connection-context local-console", onboarding)
        self.assertIn("--connection-context tailscale-ssh", onboarding)
        self.assertIn("--ssh-source-ip", onboarding)
        macos_guide = (ROOT / "docs/03-macos-setup.md").read_text(encoding="utf-8")
        self.assertNotIn("install-machine-identity.py", macos_guide)
        self.assertIn("--scope machine --apply", macos_guide)
        self.assertIn("--confirm-recovery-tested --connection-context local-console", macos_guide)


class WayBackToTheEarlierZshrcTests(unittest.TestCase):
    """Runs the command of the runbook in a home folder of its own."""

    EARLIER, PRESENT, UNDO = ".zshrc.v0.2.0-rc.7", ".zshrc", ".zshrc.before-undo"

    def setUp(self) -> None:
        runbook = (ROOT / "docs/runbooks/resumable-setup.md").read_text(encoding="utf-8")
        section = runbook[runbook.index("To go back to the earlier file"):]
        self.command = section.split("```sh\n", 1)[1].split("```", 1)[0]
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.home = Path(folder.name)
        (self.home / self.EARLIER).write_text("earlier\n", encoding="utf-8")
        (self.home / self.PRESENT).write_text("present\n", encoding="utf-8")

    def run_command(self) -> str:
        done = subprocess.run(
            ["/bin/sh", "-c", self.command],
            env={"HOME": str(self.home), "PATH": "/usr/bin:/bin"},
            capture_output=True, text=True, check=False,
        )
        return done.stdout + done.stderr

    def content(self, name: str) -> str:
        return (self.home / name).read_text(encoding="utf-8")

    def test_it_keeps_the_present_file_and_brings_the_earlier_one_back(self) -> None:
        self.assertIn("present", self.run_command())
        self.assertEqual("earlier\n", self.content(self.PRESENT))
        self.assertEqual("present\n", self.content(self.UNDO))
        # A second run does not copy over the kept file.
        self.run_command()
        self.assertEqual("present\n", self.content(self.UNDO))

    def test_it_stops_at_a_link_and_says_so(self) -> None:
        linked = self.home / "dotfiles-zshrc"
        (self.home / self.PRESENT).rename(linked)
        (self.home / self.PRESENT).symlink_to(linked)
        self.assertIn("is a link. Nothing was changed.", self.run_command())
        self.assertEqual("present\n", linked.read_text(encoding="utf-8"))
        self.assertFalse((self.home / self.UNDO).exists())

    def test_it_stops_when_the_name_of_the_kept_file_is_a_link(self) -> None:
        missing = self.home / "somewhere-else"
        (self.home / self.UNDO).symlink_to(missing)
        self.assertIn("is a link. Nothing was changed.", self.run_command())
        self.assertFalse(missing.exists())
        self.assertEqual("present\n", self.content(self.PRESENT))


if __name__ == "__main__":
    unittest.main()
