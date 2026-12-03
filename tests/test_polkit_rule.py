"""K1: the polkit rule refuses system actions to agent-* accounts only."""
from __future__ import annotations

import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts/lib"))
import phase_verification as pv  # noqa: E402

RULE = ROOT / pv.POLKIT_RULE

# polkit runs rules in its own JavaScript engine; node runs the same file with
# a stand-in `polkit` object so the decision table is checked without polkitd.
HARNESS = """
const fs = require("fs");
const rules = [];
const polkit = {Result: {YES: "yes", NO: "no", NOT_HANDLED: null}, addRule: (f) => rules.push(f)};
new Function("polkit", fs.readFileSync(process.argv[1], "utf8"))(polkit);
const cases = JSON.parse(process.argv[2]);
console.log(JSON.stringify(cases.map(([user, id]) => rules[0]({id}, {user}))));
"""

CASES = [
    ("agent-alice", "org.freedesktop.NetworkManager.settings.modify.system", "no"),
    ("agent-alice", "org.freedesktop.network1.set-dns-servers", "no"),
    ("agent-alice", "org.freedesktop.resolve1.set-dns-servers", "no"),
    ("agent-alice", "org.freedesktop.systemd1.manage-units", "no"),
    ("agent-alice", "org.freedesktop.packagekit.package-install", "no"),
    ("agent-alice", "io.snapcraft.snapd.manage", "no"),
    ("agent-alice", "org.freedesktop.accounts.user-administration", "no"),
    ("agent-alice", "org.freedesktop.udisks2.filesystem-mount-system", "no"),
    ("agent-alice", "org.freedesktop.login1.power-off", "no"),
    ("agent-alice", "org.freedesktop.timedate1.set-time", "no"),
    ("agent-01", "org.freedesktop.login1.reboot", "no"),
    ("agent-alice", "org.freedesktop.color-manager.create-device", None),
    ("alice", "org.freedesktop.NetworkManager.settings.modify.system", None),
    ("admin-01", "org.freedesktop.systemd1.manage-units", None),
    ("xagent-alice", "org.freedesktop.login1.power-off", None),
]


class PolkitRuleTests(unittest.TestCase):
    @unittest.skipUnless(shutil.which("node"), "node is needed to run the polkit rule")
    def test_rule_denies_agent_system_actions_and_passes_everyone_else(self):
        cases = [[user, action] for user, action, _ in CASES]
        result = subprocess.run(["node", "-e", HARNESS, str(RULE), json.dumps(cases)],
                                capture_output=True, text=True, check=True)
        got = json.loads(result.stdout)
        for (user, action, expected), actual in zip(CASES, got):
            with self.subTest(user=user, action=action):
                self.assertEqual(expected, actual)

    def test_missing_rules_directory_is_not_a_problem(self):
        with tempfile.TemporaryDirectory() as tmp:
            self.assertEqual([], pv.polkit_rule_problems(ROOT, Path(tmp) / "absent"))

    def test_missing_rule_is_reported(self):
        with tempfile.TemporaryDirectory() as tmp:
            self.assertIn("is missing or a symlink", pv.polkit_rule_problems(ROOT, Path(tmp))[0])

    def test_symlinked_rule_is_reported(self):
        with tempfile.TemporaryDirectory() as tmp:
            os.symlink(RULE, Path(tmp) / RULE.name)
            self.assertIn("is missing or a symlink", pv.polkit_rule_problems(ROOT, Path(tmp))[0])

    def test_rule_not_owned_by_root_is_reported(self):
        if os.geteuid() == 0:
            self.skipTest("runs as root")
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp) / RULE.name
            target.write_bytes(RULE.read_bytes())
            target.chmod(0o644)
            self.assertIn("is not root-owned mode 0644", pv.polkit_rule_problems(ROOT, Path(tmp))[0])


if __name__ == "__main__":
    unittest.main()
