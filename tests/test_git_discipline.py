#!/usr/bin/env python3

from __future__ import annotations

import dataclasses
import importlib.util
import io
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from argparse import Namespace
from pathlib import Path
from unittest import mock


ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts/check_git_discipline.py"
SPEC = importlib.util.spec_from_file_location("check_git_discipline", SCRIPT)
assert SPEC and SPEC.loader
discipline = importlib.util.module_from_spec(SPEC)
sys.modules[SPEC.name] = discipline
SPEC.loader.exec_module(discipline)

CODEFLOW_PREFIXES = ("task/", "plan/")


def with_codeflow_prefixes(policy: discipline.Policy) -> discipline.Policy:
    """Return the policy with CodeFlow's task/ and plan/ prefixes added."""
    extra = tuple(p for p in CODEFLOW_PREFIXES if p not in policy.branch_prefixes)
    return dataclasses.replace(policy, branch_prefixes=policy.branch_prefixes + extra)


class GitDisciplineTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.policy = discipline.load_policy()

    def test_new_git_preparing_stage_preserves_prepared_enforcement(self) -> None:
        args = discipline.build_parser().parse_args(["reference-transaction", "preparing"])
        discipline.run_reference_transaction(args.stage, io.StringIO("0 new HEAD\n"), self.policy)
        with mock.patch.object(discipline, "_protected_sync_head", return_value=None):
            with self.assertRaisesRegex(discipline.DisciplineError, "no configured upstream"):
                discipline.run_reference_transaction("prepared", io.StringIO("old new refs/heads/main\n"), self.policy)

    def test_policy_is_self_contained_and_fail_closed(self) -> None:
        self.assertIn("docs/", self.policy.branch_prefixes)
        self.assertIn("skills/**", self.policy.breaking_watch_paths)
        raw = discipline.json.loads(
            (ROOT / ".codeflow/policy.json").read_text(encoding="utf-8")
        )
        self.assertNotIn("security", raw)
        self.assertNotIn("human_authorization", raw)

    def test_branch_policy_accepts_only_kebab_contribution_branches(self) -> None:
        discipline.validate_branch("docs/clarify-day-zero", self.policy)
        discipline.validate_branch(
            "dependabot/github_actions/actions/checkout-7.0.1", self.policy
        )
        discipline.validate_branch(
            "dependabot/npm_and_yarn/types/Node+DOM-1.0", self.policy
        )
        with self.assertRaisesRegex(discipline.DisciplineError, "protected branch"):
            discipline.validate_branch("main", self.policy)
        with self.assertRaisesRegex(discipline.DisciplineError, "must start"):
            discipline.validate_branch("topic/clarify-day-zero", self.policy)
        with self.assertRaisesRegex(discipline.DisciplineError, "kebab-case"):
            discipline.validate_branch("docs/Clarify_Day_Zero", self.policy)

    def test_policy_lists_task_and_plan_prefixes(self) -> None:
        # Reads the repository file: passes once .codeflow/policy.json lists both.
        self.assertIn("task/", self.policy.branch_prefixes)
        self.assertIn("plan/", self.policy.branch_prefixes)

    def test_branch_policy_accepts_codeflow_task_and_plan_branches(self) -> None:
        policy = with_codeflow_prefixes(self.policy)
        for branch in (
            "task/TSK-1001-branch-names",
            "task/TSK-001-x",
            "plan/kit-tasks",
            "plan/EPC-006-page-viewer",
            "feat/TSK-1001-branch-names",
            "docs/EPC-012-catalog-notes",
        ):
            with self.subTest(branch=branch):
                discipline.validate_branch(branch, policy)

    def test_branch_policy_refuses_malformed_id_tokens(self) -> None:
        policy = with_codeflow_prefixes(self.policy)
        for branch in (
            "task/TSK-1-x",
            "task/tsk-001-x",
            "task/TSK-001X-x",
            "task/TSK-001",
            "task/kit-tasks",
            "task/EPC-001-x",
            "plan/Kit-tasks",
            "feat/TSK-1001-Foo",
            "feat/foo-TSK-1001",
            "feat/TSK-1001",
            "task/TSK-001-TSK-002-x",
            "task/TSK-" + "".join(map(chr, (0x661, 0x662, 0x663))) + "-x",
            "task/TSK-001--x",
            "task/",
            "plan/",
        ):
            with self.subTest(branch=branch):
                with self.assertRaisesRegex(
                    discipline.DisciplineError,
                    "^branch description must be lower-case kebab-case$",
                ):
                    discipline.validate_branch(branch, policy)

    def test_branch_policy_keeps_prefix_and_protected_refusals(self) -> None:
        policy = with_codeflow_prefixes(self.policy)
        with self.assertRaisesRegex(discipline.DisciplineError, "must start with one of"):
            discipline.validate_branch("topic/TSK-001-x", policy)
        with self.assertRaisesRegex(discipline.DisciplineError, "must start with one of"):
            discipline.validate_branch("TSK-001-x", policy)
        with self.assertRaisesRegex(
            discipline.DisciplineError, "^protected branch is not writable: main$"
        ):
            discipline.validate_branch("main", policy)

    def test_commit_policy_accepts_conventional_subject_and_bullets(self) -> None:
        discipline.validate_message(
            "docs: clarify setup order\n\n- align the pilot and day-zero entry paths\n",
            self.policy,
        )

    def test_commit_policy_rejects_legacy_prose_and_attribution(self) -> None:
        for message, expected in (
            ("Prepare release baseline", r"type\(scope\)"),
            ("docs: clarify setup.\n", "must not end"),
            ("docs: clarify setup\n\nThis is prose.\n", "only short"),
            (
                "docs: clarify setup\n\nCo-Authored-By: Codex <bot@example.invalid>\n",
                "AI attribution",
            ),
        ):
            with self.subTest(message=message):
                with self.assertRaisesRegex(discipline.DisciplineError, expected):
                    discipline.validate_message(message, self.policy)

    def test_commit_policy_ignores_discarded_comment_lines(self) -> None:
        discipline.validate_message(
            "docs: clarify setup\n\n# Co-authored-by: Claude <bot@example.invalid>\n",
            self.policy,
        )

    def test_breaking_subject_requires_migration_footer(self) -> None:
        with self.assertRaisesRegex(discipline.DisciplineError, "BREAKING CHANGE"):
            discipline.validate_message("feat!: change profile format\n", self.policy)
        discipline.validate_message(
            "feat!: change profile format\n\nBREAKING CHANGE: migrate profiles first\n",
            self.policy,
        )

    def test_pull_request_sections_depend_on_change_type(self) -> None:
        body = "## Summary\nClear result.\n\n## Changes\n- One change.\n"
        discipline.validate_pr_body(body, self.policy, code_change=False)
        with self.assertRaisesRegex(discipline.DisciplineError, "Testing"):
            discipline.validate_pr_body(body, self.policy, code_change=True)
        discipline.validate_pr_body(
            body + "\n## Testing\n- `make ci-check` passed.\n",
            self.policy,
            code_change=True,
        )

    def test_docs_only_classification_is_conservative(self) -> None:
        self.assertTrue(discipline._is_docs_only(["docs/README.md", "README.md"]))
        self.assertFalse(
            discipline._is_docs_only(["docs/README.md", "scripts/bootstrap.py"])
        )
        self.assertFalse(discipline._is_docs_only(["skills/example/SKILL.md"]))
        self.assertFalse(discipline._is_docs_only(["AGENTS.md"]))
        self.assertFalse(discipline._is_docs_only([]))

    def test_null_object_id_supports_both_git_hash_formats(self) -> None:
        self.assertTrue(discipline._is_zero_oid("0" * 40))
        self.assertTrue(discipline._is_zero_oid("0" * 64))
        self.assertFalse(discipline._is_zero_oid("1" + "0" * 39))

    def test_pre_push_cli_accepts_git_remote_arguments(self) -> None:
        result = subprocess.run(
            [
                sys.executable,
                str(SCRIPT),
                "pre-push",
                "origin",
                "https://github.com/example/project.git",
            ],
            cwd=ROOT,
            input="",
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(result.returncode, 0, result.stderr)


class GitDisciplineIntegrationTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tempdir = tempfile.TemporaryDirectory()
        self.repo = Path(self.tempdir.name)
        self.original_root = discipline.ROOT
        discipline.ROOT = self.repo
        self.policy = discipline.load_policy()
        self._git("init", "-q", "-b", "main")
        self._git("config", "user.name", "Test Operator")
        self._git("config", "user.email", "operator@example.invalid")
        (self.repo / "Makefile").write_text(
            "ci-check:\n\t@true\n", encoding="utf-8"
        )
        (self.repo / "README.md").write_text("# Fixture\n", encoding="utf-8")
        self._git("add", "Makefile", "README.md")
        self._git("commit", "-q", "-m", "chore: initialize fixture")
        self.base = self._git("rev-parse", "HEAD").strip()

    def tearDown(self) -> None:
        discipline.ROOT = self.original_root
        self.tempdir.cleanup()

    def _git(self, *args: str) -> str:
        result = subprocess.run(
            ["git", *args],
            cwd=self.repo,
            check=True,
            capture_output=True,
            text=True,
        )
        return result.stdout

    def _commit(self, path: str, content: str, message: str) -> str:
        target = self.repo / path
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(content, encoding="utf-8")
        self._git("add", path)
        self._git("commit", "-q", "-m", message)
        return self._git("rev-parse", "HEAD").strip()

    def test_staged_secret_validation_uses_the_real_index(self) -> None:
        (self.repo / ".env").write_text("TOKEN=not-a-real-secret\n", encoding="utf-8")
        self._git("add", "-f", ".env")
        with self.assertRaisesRegex(discipline.DisciplineError, "credential-like"):
            discipline.validate_staged_secrets()

    def test_commit_range_and_ci_run_against_a_real_repository(self) -> None:
        self._git("switch", "-q", "-c", "docs/integration-check")
        head = self._commit(
            "docs/guide.md", "# Guide\n", "docs: add integration guide"
        )
        body = "## Summary\nFixture.\n\n## Changes\n- Add a guide.\n"
        with mock.patch.dict(os.environ, {"PR_BODY": body}, clear=False):
            discipline.command_ci(
                Namespace(
                    base=self.base,
                    head=head,
                    branch="docs/integration-check",
                    pr_body_env="PR_BODY",
                ),
                self.policy,
            )

    def test_skill_markdown_requires_testing_in_ci(self) -> None:
        self._git("switch", "-q", "-c", "docs/skill-contract")
        head = self._commit(
            "skills/example/SKILL.md",
            "# Skill\n",
            "docs: add skill contract",
        )
        body = "## Summary\nFixture.\n\n## Changes\n- Add a skill.\n"
        with mock.patch.dict(os.environ, {"PR_BODY": body}, clear=False):
            with self.assertRaisesRegex(discipline.DisciplineError, "Testing"):
                discipline.command_ci(
                    Namespace(
                        base=self.base,
                        head=head,
                        branch="docs/skill-contract",
                        pr_body_env="PR_BODY",
                    ),
                    self.policy,
                )

    def test_fork_default_branch_is_allowed_as_pull_request_head(self) -> None:
        self._git("switch", "-q", "-c", "docs/fork-source")
        head = self._commit(
            "docs/fork.md", "# Fork\n", "docs: add fork fixture"
        )
        body = "## Summary\nFixture.\n\n## Changes\n- Add a guide.\n"
        with mock.patch.dict(os.environ, {"PR_BODY": body}, clear=False):
            discipline.command_ci(
                Namespace(
                    base=self.base,
                    head=head,
                    branch="main",
                    head_repository="contributor/fork",
                    base_repository="owner/project",
                    pr_body_env="PR_BODY",
                ),
                self.policy,
            )

    def test_dependabot_generated_body_is_allowed_only_for_bot_actor(self) -> None:
        self._git("switch", "-q", "-c", "build/dependabot-fixture")
        head = self._commit(
            "dependency.txt", "updated\n", "build(deps): bump fixture"
        )
        arguments = Namespace(
            base=self.base,
            head=head,
            branch="dependabot/pip/fixture-2.0",
            actor="dependabot[bot]",
            pr_body_env="PR_BODY",
        )
        with mock.patch.dict(os.environ, {"PR_BODY": "Generated update."}, clear=False):
            discipline.command_ci(arguments, self.policy)
            arguments.actor = "untrusted-user"
            with self.assertRaisesRegex(discipline.DisciplineError, "Summary"):
                discipline.command_ci(arguments, self.policy)

    def test_dependabot_generated_commit_body_is_bot_only(self) -> None:
        self._git("switch", "-q", "-c", "build/dependabot-commit-fixture")
        head = self._commit(
            "dependency.txt",
            "updated\n",
            (
                "build(deps): bump fixture from 1.0 to 2.0\n\n"
                "Bumps [fixture](https://example.invalid) from 1.0 to 2.0.\n"
                "- Release notes: https://example.invalid/releases\n\n"
                "---\nupdated-dependencies:\n"
                "- dependency-name: fixture\n"
                "  dependency-version: 2.0\n...\n\n"
                "Signed-off-by: dependabot[bot] <support@github.com>"
            ),
        )
        arguments = Namespace(
            base=self.base,
            head=head,
            branch="dependabot/npm_and_yarn/types/Node+DOM-2.0",
            actor="dependabot[bot]",
            pr_body_env="PR_BODY",
        )
        body = (
            "## Summary\nFixture.\n\n## Changes\n- Update a dependency.\n\n"
            "## Testing\n- `make ci-check` passed.\n"
        )
        with mock.patch.dict(os.environ, {"PR_BODY": body}, clear=False):
            discipline.command_ci(arguments, self.policy)
            arguments.actor = "untrusted-user"
            with self.assertRaisesRegex(discipline.DisciplineError, "only short"):
                discipline.command_ci(arguments, self.policy)

    def test_pre_push_runs_gate_and_rejects_non_fast_forward(self) -> None:
        self._git("switch", "-q", "-c", "docs/pre-push-check")
        local_oid = self._commit(
            "docs/push.md", "# Push\n", "docs: add push fixture"
        )
        update = (
            f"refs/heads/docs/pre-push-check {local_oid} "
            f"refs/heads/docs/pre-push-check {'0' * 40}\n"
        )
        discipline.run_pre_push(io.StringIO(update), self.policy)

        with self.assertRaisesRegex(discipline.DisciplineError, "force push"):
            discipline.run_pre_push(
                io.StringIO(
                    f"refs/heads/docs/pre-push-check {self.base} "
                    f"refs/heads/docs/pre-push-check {local_oid}\n"
                ),
                self.policy,
            )

    def test_pre_push_gate_has_a_bounded_runtime(self) -> None:
        update = (
            f"refs/heads/docs/timeout-check {self.base} "
            f"refs/heads/docs/timeout-check {'0' * 40}\n"
        )
        timeout = subprocess.TimeoutExpired(["make", "ci-check"], timeout=600)
        with mock.patch.object(discipline.subprocess, "run", side_effect=timeout):
            with self.assertRaisesRegex(discipline.DisciplineError, "10 minutes"):
                discipline.run_pre_push(io.StringIO(update), self.policy)

    def test_hook_lifecycle_allows_feature_worktree_and_ref_packing(self) -> None:
        # Exercise the actual shims, not just the policy function.
        self._git("switch", "-c", "feat/hook-lifecycle")
        shutil.copytree(ROOT / ".codeflow", self.repo / ".codeflow")
        (self.repo / "scripts").mkdir()
        shutil.copyfile(SCRIPT, self.repo / "scripts/check_git_discipline.py")
        self._git("add", ".codeflow", "scripts")
        self._git("commit", "-qm", "test: install lifecycle fixture")
        self._git("config", "core.hooksPath", ".codeflow/git-hooks")
        worktree = self.repo.parent / (self.repo.name + "-linked")
        try:
            self._git("worktree", "add", "-b", "feat/linked-lifecycle", str(worktree))
            self._git("pack-refs", "--all", "--no-prune")
            main_before = self._git("rev-parse", "main").strip()
            # Pruning and deleting have ambiguous hook input; fail closed.
            for args in (("pack-refs", "--all"), ("update-ref", "-d", "refs/heads/main")):
                blocked = subprocess.run(["git", *args], cwd=self.repo, capture_output=True, text=True)
                self.assertNotEqual(0, blocked.returncode)
                self.assertEqual(main_before, self._git("rev-parse", "main").strip())
            result = subprocess.run(["git", "-C", str(worktree), "commit", "--allow-empty", "-m", "test: linked lifecycle"], capture_output=True, text=True)
            self.assertEqual(0, result.returncode, result.stderr)
        finally:
            if worktree.exists():
                self._git("worktree", "remove", str(worktree))

    def test_pre_push_gate_does_not_inherit_hook_git_context(self) -> None:
        update = (
            f"refs/heads/docs/environment-check {self.base} "
            f"refs/heads/docs/environment-check {'0' * 40}\n"
        )
        completed = subprocess.CompletedProcess(["make", "ci-check"], 0)
        inherited = {
            "GIT_DIR": "/unsafe/git-dir",
            "GIT_WORK_TREE": "/unsafe/work-tree",
            "GIT_INDEX_FILE": "/unsafe/index",
            "PRESERVE_ME": "yes",
        }
        with mock.patch.dict(os.environ, inherited, clear=False):
            with mock.patch.object(
                discipline.subprocess, "run", return_value=completed
            ) as run:
                discipline.run_pre_push(io.StringIO(update), self.policy)
        gate_env = run.call_args.kwargs["env"]
        self.assertNotIn("GIT_DIR", gate_env)
        self.assertNotIn("GIT_WORK_TREE", gate_env)
        self.assertNotIn("GIT_INDEX_FILE", gate_env)
        self.assertEqual(gate_env["PRESERVE_ME"], "yes")

    def test_task_and_plan_branches_pass_every_entry_point(self) -> None:
        zero = "0" * 40
        body = "## Summary\nFixture.\n\n## Changes\n- Add a note.\n\n## Testing\n- Fixture.\n"
        self.policy = with_codeflow_prefixes(self.policy)
        for branch in ("task/TSK-001-fixture", "plan/fixture-plan"):
            with self.subTest(branch=branch):
                self._git("switch", "-q", "-c", branch, self.base)
                (self.repo / "notes.md").write_text(f"# {branch}\n", encoding="utf-8")
                self._git("add", "notes.md")
                discipline.command_pre_commit(Namespace(), self.policy)
                message_file = self.repo / ".git" / "TEST_COMMIT_MSG"
                message_file.write_text("docs: add a fixture note\n", encoding="utf-8")
                discipline.command_commit_msg(
                    Namespace(message_file=str(message_file)), self.policy
                )
                self._git("commit", "-q", "-m", "docs: add a fixture note")
                head = self._git("rev-parse", "HEAD").strip()
                discipline.command_pre_merge(Namespace(), self.policy)
                [cmd] = self._scan_commands(
                    f"refs/heads/{branch} {head} refs/heads/{branch} {zero}\n"
                )
                self.assertIn(head, cmd)
                with mock.patch.dict(os.environ, {"PR_BODY": body}, clear=False):
                    discipline.command_ci(
                        Namespace(
                            base=self.base,
                            head=head,
                            branch=branch,
                            pr_body_env="PR_BODY",
                        ),
                        self.policy,
                    )

    def test_task_branch_commits_through_the_real_hook_shims(self) -> None:
        self._git("switch", "-q", "-c", "chore/install-shims")
        shutil.copytree(ROOT / ".codeflow", self.repo / ".codeflow")
        # The fixture's own policy lists task/ and plan/, whatever the repository file says.
        fixture_policy = self.repo / ".codeflow/policy.json"
        raw = discipline.json.loads(fixture_policy.read_text(encoding="utf-8"))
        prefixes = raw["git"]["branch_prefixes"]
        prefixes.extend(p for p in CODEFLOW_PREFIXES if p not in prefixes)
        fixture_policy.write_text(discipline.json.dumps(raw, indent=2) + "\n", encoding="utf-8")
        (self.repo / "scripts").mkdir()
        shutil.copyfile(SCRIPT, self.repo / "scripts/check_git_discipline.py")
        self._git("add", ".codeflow", "scripts")
        self._git("commit", "-qm", "test: install shim fixture")
        self._git("config", "core.hooksPath", ".codeflow/git-hooks")
        for branch in ("task/TSK-001-shim", "plan/shim-plan"):
            self._git("switch", "-q", "-c", branch, "chore/install-shims")
            result = subprocess.run(
                ["git", "commit", "--allow-empty", "-m", "test: commit on a codeflow branch"],
                cwd=self.repo,
                capture_output=True,
                text=True,
            )
            self.assertEqual(0, result.returncode, f"{branch}: {result.stderr}")
        # A distinct number: refs that differ only in case collide on macOS.
        self._git("switch", "-q", "-c", "task/tsk-002-shim")
        refused = subprocess.run(
            ["git", "commit", "--allow-empty", "-m", "test: commit on a bad branch"],
            cwd=self.repo,
            capture_output=True,
            text=True,
        )
        self.assertNotEqual(0, refused.returncode)
        self.assertIn("kebab-case", refused.stderr)

    def test_pre_push_and_ci_refuse_malformed_task_branches(self) -> None:
        policy = with_codeflow_prefixes(self.policy)
        message = "^branch description must be lower-case kebab-case$"
        for branch in ("task/tsk-001-x", "task/TSK-1-x", "task/TSK-001X-x"):
            with self.subTest(branch=branch):
                update = f"refs/heads/{branch} {self.base} refs/heads/{branch} {'0' * 40}\n"
                with self.assertRaisesRegex(discipline.DisciplineError, message):
                    discipline.run_pre_push(io.StringIO(update), policy)
                with mock.patch.dict(os.environ, {"PR_BODY": "## Summary\nx\n"}, clear=False):
                    with self.assertRaisesRegex(discipline.DisciplineError, message):
                        discipline.command_ci(
                            Namespace(
                                base=self.base,
                                head=self.base,
                                branch=branch,
                                pr_body_env="PR_BODY",
                            ),
                            policy,
                        )

    def _merged_main_fixture(self) -> tuple[str, str, str, str, Path]:
        """Push a branch, land a co-authored commit on main, merge it into the branch.

        Returns (pushed branch tip, main commit, merge commit, new commit, remote path).
        """
        remote_dir = tempfile.TemporaryDirectory()
        self.addCleanup(remote_dir.cleanup)
        remote = Path(remote_dir.name) / "origin.git"
        subprocess.run(
            ["git", "init", "--bare", "-q", str(remote)], check=True, capture_output=True
        )
        empty_hooks = Path(remote_dir.name) / "no-hooks"
        empty_hooks.mkdir()
        self._git("config", "core.hooksPath", str(empty_hooks))
        self._git("remote", "add", "origin", str(remote))
        self._git("push", "-q", "origin", "main")
        self._git("switch", "-q", "-c", "docs/scan-range")
        pushed = self._commit("docs/first.md", "# First\n", "docs: add first note")
        self._git("push", "-q", "origin", "docs/scan-range")
        self._git("switch", "-q", "main")
        trailer = "Co-authored-by: Example Person <" + "".join(
            ("12345+person", "@", "users.noreply", ".github", ".com")
        ) + ">"
        main_commit = self._commit(
            "docs/main.md", "# Main\n", f"docs: land on main (#1)\n\n{trailer}"
        )
        self._git("push", "-q", "origin", "main")
        self._git("switch", "-q", "docs/scan-range")
        self._git("merge", "-q", "--no-ff", "-m", "chore: merge main", "main")
        merge_commit = self._git("rev-parse", "HEAD").strip()
        new_commit = self._commit("docs/next.md", "# Next\n", "docs: add next note")
        return pushed, main_commit, merge_commit, new_commit, remote

    def test_pre_push_skips_commits_already_on_the_destination(self) -> None:
        pushed, main_commit, merge_commit, new_commit, remote = self._merged_main_fixture()
        [cmd] = self._scan_commands(
            f"refs/heads/docs/scan-range {new_commit} refs/heads/docs/scan-range {pushed}\n",
            remote_name="origin",
            remote_location=str(remote),
        )
        scanned = cmd[cmd.index("--commits") + 1 :]
        self.assertIn(new_commit, scanned)
        self.assertIn(merge_commit, scanned)
        self.assertNotIn(main_commit, scanned)
        self.assertNotIn(pushed, scanned)

    def test_pre_push_scans_the_full_range_when_tracking_refs_are_untrusted(self) -> None:
        pushed, main_commit, merge_commit, new_commit, _remote = self._merged_main_fixture()
        [cmd] = self._scan_commands(
            f"refs/heads/docs/scan-range {new_commit} refs/heads/docs/scan-range {pushed}\n",
            remote_name="origin",
            remote_location=str(self.repo / "elsewhere.git"),
        )
        scanned = cmd[cmd.index("--commits") + 1 :]
        self.assertIn(new_commit, scanned)
        self.assertIn(merge_commit, scanned)
        self.assertIn(main_commit, scanned)
        self.assertNotIn(pushed, scanned)

    def _scan_commands(
        self,
        update: str,
        *,
        remote_name: str | None = None,
        remote_location: str | None = None,
    ) -> list[list[str]]:
        (self.repo / "tests").mkdir(exist_ok=True)
        (self.repo / "tests/check_public_release.py").write_text("", encoding="utf-8")
        real_run = subprocess.run
        captured: list[list[str]] = []

        def fake_run(cmd, *args, **kwargs):
            if cmd and cmd[0] == "git":
                return real_run(cmd, *args, **kwargs)
            if any(str(arg).endswith("check_public_release.py") for arg in cmd):
                captured.append([str(arg) for arg in cmd])
            return subprocess.CompletedProcess(cmd, 0)

        with mock.patch.object(discipline.subprocess, "run", side_effect=fake_run):
            discipline.run_pre_push(
                io.StringIO(update),
                self.policy,
                remote_name=remote_name,
                remote_location=remote_location,
            )
        return captured

    def test_pre_push_marks_only_registry_ref_commits_for_the_issuer_allowance(self) -> None:
        zero = "0" * 40
        self._git("switch", "-q", "--orphan", "codeflow/registry")
        registry = self._commit("ids/TSK/001.toml", 'id = "TSK-001"\n', "issue: TSK-001")
        self._git("switch", "-q", "-c", "docs/other", self.base)
        other = self._commit("docs/other.md", "# Other\n", "docs: add other")

        [cmd] = self._scan_commands(
            f"refs/heads/codeflow/registry {registry} refs/heads/codeflow/registry {zero}\n"
        )
        self.assertEqual([registry], cmd[cmd.index("--commits") + 1 : cmd.index("--registry-commits")])
        self.assertEqual([registry], cmd[cmd.index("--registry-commits") + 1 :])

        # The same registry commit pushed to any other ref gets no allowance.
        [cmd] = self._scan_commands(
            f"refs/heads/codeflow/registry {registry} refs/heads/docs/registry-copy {zero}\n"
        )
        self.assertNotIn("--registry-commits", cmd)
        [cmd] = self._scan_commands(
            f"refs/heads/docs/other {other} refs/heads/docs/other {zero}\n"
        )
        self.assertNotIn("--registry-commits", cmd)

        # A commit pushed to the registry ref and another ref at once is scanned in full.
        [cmd] = self._scan_commands(
            f"refs/heads/codeflow/registry {registry} refs/heads/codeflow/registry {zero}\n"
            f"refs/heads/codeflow/registry {registry} refs/heads/docs/registry-copy {zero}\n"
            f"refs/heads/docs/other {other} refs/heads/docs/other {zero}\n"
        )
        self.assertNotIn("--registry-commits", cmd)
        self.assertIn(registry, cmd)
        self.assertIn(other, cmd)

        # Mixed push: only the commit reachable solely through the registry ref is marked.
        [cmd] = self._scan_commands(
            f"refs/heads/codeflow/registry {registry} refs/heads/codeflow/registry {zero}\n"
            f"refs/heads/docs/other {other} refs/heads/docs/other {zero}\n"
        )
        self.assertEqual([registry], cmd[cmd.index("--registry-commits") + 1 :])

        # Fast-forward of the registry ref: only the new commit is scanned and marked.
        self._git("switch", "-q", "codeflow/registry")
        registry_next = self._commit("ids/TSK/002.toml", 'id = "TSK-002"\n', "issue: TSK-002")
        [cmd] = self._scan_commands(
            f"refs/heads/codeflow/registry {registry_next} "
            f"refs/heads/codeflow/registry {registry}\n"
        )
        self.assertEqual(
            [registry_next], cmd[cmd.index("--commits") + 1 : cmd.index("--registry-commits")]
        )
        self.assertEqual([registry_next], cmd[cmd.index("--registry-commits") + 1 :])

        # Deleting the registry ref pushes no commits, so nothing is scanned or marked.
        self.assertEqual(
            [],
            self._scan_commands(
                f"(delete) {zero} refs/heads/codeflow/registry {registry_next}\n"
            ),
        )
        # A deletion alongside a normal push marks nothing.
        [cmd] = self._scan_commands(
            f"(delete) {zero} refs/heads/codeflow/registry {registry_next}\n"
            f"refs/heads/docs/other {other} refs/heads/docs/other {zero}\n"
        )
        self.assertNotIn("--registry-commits", cmd)
        self.assertIn(other, cmd)
        self.assertNotIn(registry_next, cmd)

    def test_protected_ref_allows_only_exact_upstream_sync(self) -> None:
        head = self._commit(
            "README.md", "# Updated fixture\n", "docs: update fixture"
        )
        self._git("remote", "add", "origin", ".")
        self._git("config", "branch.main.remote", "origin")
        self._git("config", "branch.main.merge", "refs/heads/main")
        self._git("update-ref", "refs/remotes/origin/main", self.base)
        with self.assertRaisesRegex(discipline.DisciplineError, "upstream sync"):
            discipline.run_reference_transaction(
                "prepared",
                io.StringIO(f"{self.base} {head} refs/heads/main\n"),
                self.policy,
            )
        self._git("update-ref", "refs/remotes/origin/main", head)
        discipline.run_reference_transaction(
            "prepared",
            io.StringIO(f"{self.base} {head} refs/heads/main\n"),
            self.policy,
        )
        with self.assertRaisesRegex(discipline.DisciplineError, "upstream sync"):
            discipline.run_reference_transaction(
                "prepared",
                io.StringIO(f"{head} {self.base} refs/heads/main\n"),
                self.policy,
            )
        with self.assertRaisesRegex(discipline.DisciplineError, "upstream sync"):
            discipline.run_reference_transaction(
                "prepared",
                io.StringIO(f"{head} {'0' * 40} refs/heads/main\n"),
                self.policy,
            )
        discipline.run_reference_transaction(
            "prepared",
            io.StringIO(f"{'0' * 40} {head} refs/heads/main\n"),
            self.policy,
        )

    def test_protected_ref_requires_a_configured_upstream(self) -> None:
        head = self._commit(
            "README.md", "# No upstream fixture\n", "docs: update fixture"
        )
        self._git("update-ref", "refs/remotes/origin/main", head)
        with self.assertRaisesRegex(
            discipline.DisciplineError, "no configured upstream"
        ):
            discipline.run_reference_transaction(
                "prepared",
                io.StringIO(f"{self.base} {head} refs/heads/main\n"),
                self.policy,
            )

    def test_protected_sync_uses_the_configured_non_origin_upstream(self) -> None:
        head = self._commit(
            "README.md", "# Upstream fixture\n", "docs: update upstream fixture"
        )
        self._git("remote", "add", "upstream", ".")
        self._git("update-ref", "refs/remotes/upstream/main", head)
        self._git("config", "branch.main.remote", "upstream")
        self._git("config", "branch.main.merge", "refs/heads/main")
        discipline.run_reference_transaction(
            "prepared",
            io.StringIO(f"{self.base} {head} refs/heads/main\n"),
            self.policy,
        )


if __name__ == "__main__":
    unittest.main()
