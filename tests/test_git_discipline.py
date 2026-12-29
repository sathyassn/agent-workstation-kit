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
TASK_FORM = "^task/ branch must be task/TSK-<three or more digits>-<slug>, "
COMMON_FORM = "^branch description must be lower-case kebab-case "

# Names task/ and plan/ refuse, each with the start of its message.
MALFORMED_CODEFLOW_BRANCHES = (
    ("task/", TASK_FORM),
    ("task/foo", TASK_FORM),
    ("task/kit-tasks", TASK_FORM),
    ("task/TSK-1-x", TASK_FORM),
    ("task/TSK-01-x", TASK_FORM),
    ("task/TSK-1001", TASK_FORM),
    ("task/TSK-1001-", TASK_FORM),
    ("task/TSK-1001-x-", TASK_FORM),
    ("task/TSK-1001--x", TASK_FORM),
    ("task/tsk-1001-x", TASK_FORM),
    ("task/TSK-1001X-x", TASK_FORM),
    ("task/TSK-1001-Foo", TASK_FORM),
    ("task/TSK-1001-a/b", TASK_FORM),
    ("task/TSK-1001-a_b", TASK_FORM),
    ("task/TSK-1001-TSK-1002-x", TASK_FORM),
    ("task/foo-TSK-1001", TASK_FORM),
    ("task/EPC-012-x", TASK_FORM),
    # Arabic-Indic digits: digits to Unicode, not to this rule.
    ("task/TSK-" + "".join(map(chr, (0x661, 0x662, 0x663))) + "-x", TASK_FORM),
    ("plan/", COMMON_FORM),
    ("plan/Kit-tasks", COMMON_FORM),
    ("plan/EPC-012", COMMON_FORM),
    ("plan/EPC-012-", COMMON_FORM),
    ("plan/EPC-012-x-", COMMON_FORM),
    ("plan/EPC-12-x", COMMON_FORM),
    ("plan/EPC-012X-x", COMMON_FORM),
    ("plan/EPC-012-Foo", COMMON_FORM),
    ("plan/EPC-012-a/b", COMMON_FORM),
    ("plan/EPC-012-EPC-013-x", COMMON_FORM),
    ("plan/x-EPC-012", COMMON_FORM),
)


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

    def test_branch_policy_allows_uppercase_tsk_id_token_only(self) -> None:
        # Accepted uppercase TSK-<digits> token.
        for branch in (
            "feat/TSK-1050-pinned-toolchain",
            "fix/TSK-1057-branch-guard",
            "chore/TSK-1055-pin",
            "feat/TSK-1050",
            "docs/plan-TSK-1052-pinned-toolchain",
        ):
            with self.subTest(accepted_uppercase=branch):
                discipline.validate_branch(branch, self.policy)

        # Existing lowercase tsk-<digits> branches remain accepted.
        for branch in (
            "feat/tsk-1050-pinned-toolchain",
            "fix/tsk-1057-branch-guard",
        ):
            with self.subTest(accepted_lowercase=branch):
                discipline.validate_branch(branch, self.policy)

        # Capitals anywhere outside an exact TSK-<digits> token are rejected.
        for branch in (
            "feat/TSK-1050-BadSlug",
            "feat/BadCap-slug",
            "feat/Foo-bar",
            "feat/TSK-abc",
            "feat/TSK-abc-slug",
            "feat/Tsk-1050-slug",
            "feat/TSK-1050a-slug",
            "feat/xTSK-1050-slug",
            "feat/EPC-013-slug",
        ):
            with self.subTest(rejected_description=branch):
                with self.assertRaisesRegex(discipline.DisciplineError, "kebab-case"):
                    discipline.validate_branch(branch, self.policy)

        with self.assertRaisesRegex(discipline.DisciplineError, "must start"):
            discipline.validate_branch("FEAT/TSK-1050-slug", self.policy)

    def test_policy_lists_task_and_plan_prefixes(self) -> None:
        # Reads the repository file: passes once .codeflow/policy.json lists both.
        self.assertIn("task/", self.policy.branch_prefixes)
        self.assertIn("plan/", self.policy.branch_prefixes)

    def test_branch_policy_accepts_codeflow_task_and_plan_branches(self) -> None:
        policy = with_codeflow_prefixes(self.policy)
        for branch in (
            "task/TSK-1001-branch-names",
            "task/TSK-001-x",
            "task/TSK-1001-2",
            "plan/x",
            "plan/kit-tasks",
            "plan/EPC-012-x",
            "plan/EPC-006-page-viewer",
            # After the epic, plan/ keeps the form every other prefix has.
            "plan/TSK-1001-x",
            "plan/EPC-012-TSK-1001-x",
        ):
            with self.subTest(branch=branch):
                discipline.validate_branch(branch, policy)

    def test_branch_policy_refuses_malformed_task_and_plan_branches(self) -> None:
        policy = with_codeflow_prefixes(self.policy)
        for branch, message in MALFORMED_CODEFLOW_BRANCHES:
            with self.subTest(branch=branch):
                with self.assertRaisesRegex(discipline.DisciplineError, message):
                    discipline.validate_branch(branch, policy)

    def test_only_plan_branches_may_start_with_an_epic(self) -> None:
        policy = with_codeflow_prefixes(self.policy)
        for prefix in policy.branch_prefixes:
            if prefix in ("plan/", "task/", "dependabot/"):
                continue
            with self.subTest(prefix=prefix):
                with self.assertRaisesRegex(discipline.DisciplineError, COMMON_FORM):
                    discipline.validate_branch(f"{prefix}EPC-012-x", policy)

    def test_branch_policy_keeps_prefix_and_protected_refusals(self) -> None:
        policy = with_codeflow_prefixes(self.policy)
        for branch in (
            "",
            "TSK-001-x",
            "topic/TSK-001-x",
            "Task/TSK-001-x",
            "tasks/TSK-001-x",
            "integration/EPC-012-x",
            "spike/x",
        ):
            with self.subTest(branch=branch):
                with self.assertRaisesRegex(
                    discipline.DisciplineError, "must start with one of"
                ):
                    discipline.validate_branch(branch, policy)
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


# Variables that point git at another repository, index, object store or
# config. An inherited value (from a hook, a worktree or a sandbox) would
# make a fixture git call act outside the fixture, so the fixture drops them.
GIT_REPOSITORY_SELECTORS = (
    "GIT_DIR",
    "GIT_WORK_TREE",
    "GIT_COMMON_DIR",
    "GIT_INDEX_FILE",
    "GIT_OBJECT_DIRECTORY",
    "GIT_ALTERNATE_OBJECT_DIRECTORIES",
    "GIT_CONFIG",
    "GIT_CONFIG_PARAMETERS",
    "GIT_CONFIG_COUNT",
    "GIT_CONFIG_GLOBAL",
    "GIT_CONFIG_SYSTEM",
    "GIT_NO_REPLACE_OBJECTS",
)


def isolate_git_environment(environ: dict[str, str]) -> None:
    """Drop inherited git selectors from environ and pin fixture git config.

    Also drops the GIT_CONFIG_KEY_<n> and GIT_CONFIG_VALUE_<n> pairs that
    GIT_CONFIG_COUNT selects, then keeps git off the operator's global and
    system config and off any terminal prompt.
    """
    for name in list(environ):
        if name in GIT_REPOSITORY_SELECTORS or name.startswith(("GIT_CONFIG_KEY_", "GIT_CONFIG_VALUE_")):
            del environ[name]
    environ["GIT_CONFIG_GLOBAL"] = os.devnull
    environ["GIT_CONFIG_NOSYSTEM"] = "1"
    environ["GIT_TERMINAL_PROMPT"] = "0"


class GitEnvironmentIsolationTests(unittest.TestCase):
    def test_isolation_drops_every_inherited_selector(self) -> None:
        environ = {name: "/elsewhere" for name in GIT_REPOSITORY_SELECTORS}
        environ.update({"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.bare", "GIT_CONFIG_VALUE_0": "true"})
        environ["PATH"] = "/usr/bin:/bin"
        isolate_git_environment(environ)
        self.assertEqual(
            environ,
            {
                "PATH": "/usr/bin:/bin",
                "GIT_CONFIG_GLOBAL": os.devnull,
                "GIT_CONFIG_NOSYSTEM": "1",
                "GIT_TERMINAL_PROMPT": "0",
            },
        )

    def test_fixture_ignores_an_inherited_repository_selector(self) -> None:
        with tempfile.TemporaryDirectory() as elsewhere:
            inherited = {
                "GIT_DIR": str(Path(elsewhere) / "not-a-repo"),
                "GIT_WORK_TREE": elsewhere,
                "GIT_INDEX_FILE": str(Path(elsewhere) / "index"),
                "GIT_CONFIG_PARAMETERS": "'core.bare'='true'",
            }
            with mock.patch.dict(os.environ, inherited):
                case = GitDisciplineIntegrationTests("test_pre_push_skips_commits_the_destination_already_holds")
                case.setUp()
                try:
                    top = case._git("rev-parse", "--show-toplevel").strip()
                    self.assertEqual(Path(top).resolve(), case.repo.resolve())
                    self.assertEqual(case._git("rev-parse", "HEAD").strip(), case.base)
                finally:
                    case.tearDown()
                    case.doCleanups()
                self.assertEqual(os.environ.get("GIT_DIR"), inherited["GIT_DIR"])
            self.assertEqual(list(Path(elsewhere).iterdir()), [])


class GitDisciplineIntegrationTests(unittest.TestCase):
    def setUp(self) -> None:
        # Real git runs here, with the kit hooks. Keep it off the operator's
        # global and system git config (signing, credential helpers,
        # fsmonitor and the like), off any inherited repository selector and
        # off any terminal prompt, so a fixture commit or push acts only on
        # the fixture and can never wait on a passphrase or a person. The
        # whole environment is restored on cleanup.
        isolated = mock.patch.dict(os.environ)
        isolated.start()
        self.addCleanup(isolated.stop)
        isolate_git_environment(os.environ)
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
            stdin=subprocess.DEVNULL,
            timeout=120,
        )
        return result.stdout

    def _commit(self, path: str, content: str, message: str) -> str:
        target = self.repo / path
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(content, encoding="utf-8")
        self._git("add", path)
        self._git("commit", "-q", "-m", message)
        return self._git("rev-parse", "HEAD").strip()

    def _commit_exact_path(self, path: str, content: str, message: str) -> str:
        """Commit one file under exactly this path case, whatever the file system does.

        On a case-insensitive disk, writing ids/tsk/x into a tree that already holds
        ids/TSK/ lands in the existing folder, and git then records the folder's case.
        Writing the blob and index entry directly keeps the recorded path as given.
        """
        blob = subprocess.run(
            ["git", "hash-object", "-w", "--stdin"],
            cwd=self.repo,
            input=content,
            check=True,
            capture_output=True,
            text=True,
        ).stdout.strip()
        self._git(
            "-c",
            "core.ignorecase=false",
            "update-index",
            "--add",
            "--cacheinfo",
            f"100644,{blob},{path}",
        )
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
        (self.repo / "tests").mkdir(exist_ok=True)
        (self.repo / "tests/check_public_release.py").write_text(
            "import sys\nsys.exit(0)\n", encoding="utf-8"
        )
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
        (self.repo / "tests").mkdir(exist_ok=True)
        (self.repo / "tests/check_public_release.py").write_text("", encoding="utf-8")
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
        (self.repo / "tests").mkdir(exist_ok=True)
        (self.repo / "tests/check_public_release.py").write_text("", encoding="utf-8")
        update = (
            f"refs/heads/docs/environment-check {self.base} "
            f"refs/heads/docs/environment-check {'0' * 40}\n"
        )
        real_run = subprocess.run
        make_envs: list[dict[str, str]] = []
        scan_envs: list[dict[str, str]] = []
        git_calls: list[list[str]] = []

        def fake_run(cmd, *args, **kwargs):
            if cmd and cmd[0] == "git":
                git_calls.append(list(cmd))
                return real_run(cmd, *args, **kwargs)
            if cmd and cmd[0] == "make":
                make_envs.append(dict(kwargs["env"]))
            else:
                scan_envs.append(dict(kwargs["env"]))
            return subprocess.CompletedProcess(cmd, 0, stdout="", stderr="")

        inherited = {
            "GIT_DIR": str(self.repo / ".git"),
            "GIT_WORK_TREE": str(self.repo),
            "GIT_INDEX_FILE": str(self.repo / ".git/index"),
            "PRESERVE_ME": "yes",
        }
        with mock.patch.dict(os.environ, inherited, clear=False):
            with mock.patch.object(
                discipline.subprocess, "run", side_effect=fake_run
            ):
                discipline.run_pre_push(io.StringIO(update), self.policy)
        self.assertTrue(git_calls)
        self.assertEqual(len(make_envs), 1)
        self.assertEqual(len(scan_envs), 1)
        for gate_env in (make_envs[0], scan_envs[0]):
            self.assertNotIn("GIT_DIR", gate_env)
            self.assertNotIn("GIT_WORK_TREE", gate_env)
            self.assertNotIn("GIT_INDEX_FILE", gate_env)
            self.assertEqual(gate_env["PRESERVE_ME"], "yes")
            self.assertEqual(gate_env["GIT_NO_REPLACE_OBJECTS"], "1")

    def test_task_and_plan_branches_pass_every_entry_point(self) -> None:
        zero = "0" * 40
        body = "## Summary\nFixture.\n\n## Changes\n- Add a note.\n\n## Testing\n- Fixture.\n"
        self.policy = with_codeflow_prefixes(self.policy)
        for branch in ("task/TSK-001-fixture", "plan/fixture-plan", "plan/EPC-012-fixture"):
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

    def test_malformed_task_and_plan_branches_fail_every_entry_point(self) -> None:
        policy = with_codeflow_prefixes(self.policy)
        message_file = self.repo / ".git" / "TEST_COMMIT_MSG"
        message_file.write_text("docs: add a fixture note\n", encoding="utf-8")
        body = "## Summary\nFixture.\n\n## Changes\n- None.\n"
        for branch, message in MALFORMED_CODEFLOW_BRANCHES:
            update = f"refs/heads/{branch} {self.base} refs/heads/{branch} {'0' * 40}\n"
            ci_args = Namespace(
                base=self.base, head=self.base, branch=branch, pr_body_env="PR_BODY"
            )
            entry_points = {
                "pre-commit": lambda: discipline.command_pre_commit(Namespace(), policy),
                "commit-msg": lambda: discipline.command_commit_msg(
                    Namespace(message_file=str(message_file)), policy
                ),
                "pre-merge-commit": lambda: discipline.command_pre_merge(Namespace(), policy),
                "pre-push": lambda: discipline.run_pre_push(io.StringIO(update), policy),
                "ci": lambda: discipline.command_ci(ci_args, policy),
            }
            # Git cannot check out some of these names, so the hooks that read
            # the current branch are given it here.
            with (
                mock.patch.object(discipline, "current_branch", return_value=branch),
                mock.patch.dict(os.environ, {"PR_BODY": body}, clear=False),
            ):
                for name, run in entry_points.items():
                    with self.subTest(entry_point=name, branch=branch):
                        with self.assertRaisesRegex(discipline.DisciplineError, message):
                            run()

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

        def commit() -> subprocess.CompletedProcess[str]:
            return subprocess.run(
                ["git", "commit", "--allow-empty", "-m", "test: commit on this branch"],
                cwd=self.repo,
                stdin=subprocess.DEVNULL,
                capture_output=True,
                text=True,
                timeout=120,
            )

        for branch in ("task/TSK-001-shim", "plan/shim-plan", "plan/EPC-012-shim"):
            with self.subTest(accepted=branch):
                self._git("switch", "-q", "-c", branch, "chore/install-shims")
                result = commit()
                self.assertEqual(0, result.returncode, result.stderr)
        # Distinct numbers: refs that differ only in case collide on macOS.
        for branch in ("task/tsk-002-shim", "task/foo", "plan/EPC-013"):
            with self.subTest(refused=branch):
                self._git("switch", "-q", "-c", branch, "chore/install-shims")
                result = commit()
                self.assertNotEqual(0, result.returncode)
                self.assertIn("kebab-case", result.stderr)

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

    def test_pre_push_skips_commits_the_destination_already_holds(self) -> None:
        url = str(self.repo / "origin.git")
        self._git("init", "-q", "--bare", url)
        self._git("remote", "add", "origin", url)
        self._git("switch", "-q", "-c", "docs/merge-main")
        pushed = self._commit("docs/a.md", "# A\n", "docs: add a")
        self._git("push", "-q", url, f"{pushed}:refs/heads/docs/merge-main")
        self._git("update-ref", "refs/remotes/origin/docs/merge-main", pushed)
        self._git("switch", "-q", "main")
        on_main = self._commit("docs/main.md", "# Main\n", "fix: land on main")
        self._git("push", "-q", url, f"{on_main}:refs/heads/main")
        self._git("update-ref", "refs/remotes/origin/main", on_main)
        # A destination tip this repository never fetched is ignored, not an error.
        empty_tree = self._git("--git-dir", url, "mktree").strip()
        # The bare repository has no identity of its own; name one so the
        # test does not depend on a global git config.
        foreign = self._git(
            "-c", "user.name=Test Operator",
            "-c", "user.email=operator@example.invalid",
            "--git-dir", url, "commit-tree", empty_tree, "-m", "chore: foreign tip",
        ).strip()
        self._git("--git-dir", url, "update-ref", "refs/heads/foreign", foreign)
        self._git("switch", "-q", "docs/merge-main")
        self._git("merge", "-q", "--no-ff", "-m", "chore: merge main", "main")
        merge = self._git("rev-parse", "HEAD").strip()
        new = self._commit("docs/b.md", "# B\n", "docs: add b")
        update = (
            f"refs/heads/docs/merge-main {new} refs/heads/docs/merge-main {pushed}\n"
        )

        # The existing remote branch merged the destination's live main: main's
        # commit is not new.
        [cmd] = self._scan_commands(update, remote_name="origin", remote_location=url)
        self.assertEqual([merge, new], cmd[cmd.index("--commits") + 1 :])

        # A destination that cannot be listed, or no destination, bounds nothing
        # extra, whatever the local tracking refs say.
        [cmd] = self._scan_commands(
            update, remote_name="origin", remote_location=str(self.repo / "other.git")
        )
        self.assertEqual([on_main, merge, new], cmd[cmd.index("--commits") + 1 :])
        [cmd] = self._scan_commands(update, remote_name="origin")
        self.assertEqual([on_main, merge, new], cmd[cmd.index("--commits") + 1 :])
        [cmd] = self._scan_commands(update)
        self.assertEqual([on_main, merge, new], cmd[cmd.index("--commits") + 1 :])

        # The destination rewinds main; refs/remotes/origin/main is now stale and
        # still points at on_main, which the destination no longer holds.
        self._git("--git-dir", url, "update-ref", "refs/heads/main", self.base)
        self.assertEqual(on_main, self._git("rev-parse", "refs/remotes/origin/main").strip())
        [cmd] = self._scan_commands(update, remote_name="origin", remote_location=url)
        self.assertEqual([on_main, merge, new], cmd[cmd.index("--commits") + 1 :])

    def test_pre_push_lists_the_destination_without_prompting_and_fails_closed(self) -> None:
        url = str(self.repo / "origin.git")
        self._git("init", "-q", "--bare", url)
        self._git("push", "-q", url, f"{self.base}:refs/heads/main")
        real_run = subprocess.run
        calls: list[tuple[list[str], dict]] = []

        def recording_run(cmd, *args, **kwargs):
            calls.append((list(cmd), kwargs))
            return real_run(cmd, *args, **kwargs)

        with mock.patch.object(discipline.subprocess, "run", side_effect=recording_run):
            self.assertEqual([self.base], discipline._destination_commits(url))
        [(cmd, kwargs)] = [call for call in calls if "ls-remote" in call[0]]
        self.assertEqual(
            ["git", *discipline.REMOTE_GIT_PREFIX, "ls-remote", "--heads", "--tags", url],
            cmd,
        )
        self.assertIn("--no-replace-objects", cmd)
        self.assertEqual("1", kwargs["env"]["GIT_NO_REPLACE_OBJECTS"])
        self.assertEqual("0", kwargs["env"]["GIT_TERMINAL_PROMPT"])
        self.assertEqual(discipline.LS_REMOTE_TIMEOUT_SECONDS, kwargs["timeout"])

        def timing_out_run(cmd, *args, **kwargs):
            if "ls-remote" in cmd:
                raise subprocess.TimeoutExpired(cmd, kwargs.get("timeout", 0))
            return real_run(cmd, *args, **kwargs)

        with mock.patch.object(discipline.subprocess, "run", side_effect=timing_out_run):
            self.assertEqual([], discipline._destination_commits(url))
        for location in (None, "", "--upload-pack=false", str(self.repo / "missing.git")):
            self.assertEqual([], discipline._destination_commits(location))
        empty = str(self.repo / "empty.git")
        self._git("init", "-q", "--bare", empty)
        self.assertEqual([], discipline._destination_commits(empty))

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

    ZERO = "0" * 40
    REGISTRY = "refs/heads/codeflow/registry"

    def _registry_fixture(self) -> dict[str, str]:
        """Build registry history: reg0, reg1 (one record each) and variants off reg0."""
        self._git("switch", "-q", "--orphan", "codeflow/registry")
        reg0 = self._commit("ids/TSK/001.toml", 'id = "TSK-001"\n', "issue: TSK-001")
        reg1 = self._commit("ids/TSK/002.toml", 'id = "TSK-002"\n', "issue: TSK-002")
        shas = {"reg0": reg0, "reg1": reg1}
        # Each variant is one commit on top of reg0 that also changes something else.
        variants = {
            "docs_file": ("docs/notes.md", "# Notes\n"),
            "other_ids_file": ("ids/TSK/notes.txt", "note\n"),
            "lowercase_kind": ("ids/tsk/003.toml", 'id = "TSK-003"\n'),
            "nested": ("ids/TSK/sub/003.toml", 'id = "TSK-003"\n'),
        }
        for name, (path, content) in variants.items():
            self._git("switch", "-q", "-c", f"variant-{name}", reg0)
            # The lowercase kind folder must keep its case on case-insensitive disks.
            commit = self._commit_exact_path if name == "lowercase_kind" else self._commit
            shas[name] = commit(path, content, f"issue: variant {name}")
        self._git("switch", "-q", "-c", "variant-mixed", reg0)
        (self.repo / "docs").mkdir(exist_ok=True)
        (self.repo / "docs/extra.md").write_text("# Extra\n", encoding="utf-8")
        (self.repo / "ids/TSK").mkdir(parents=True, exist_ok=True)
        (self.repo / "ids/TSK/003.toml").write_text('id = "TSK-003"\n', encoding="utf-8")
        self._git("add", "docs/extra.md", "ids/TSK/003.toml")
        self._git("commit", "-q", "-m", "issue: record plus extra file")
        shas["mixed"] = self._git("rev-parse", "HEAD").strip()
        self._git("switch", "-q", "-c", "variant-symlink", reg0)
        (self.repo / "ids/TSK").mkdir(parents=True, exist_ok=True)
        (self.repo / "ids/TSK/004.toml").symlink_to("001.toml")
        self._git("add", "ids/TSK/004.toml")
        self._git("commit", "-q", "-m", "issue: record as symlink")
        shas["symlink"] = self._git("rev-parse", "HEAD").strip()
        # A merge commit whose side parent is a clean record commit.
        self._git("switch", "-q", "-c", "variant-side", reg0)
        side = self._commit("ids/TSK/005.toml", 'id = "TSK-005"\n', "issue: TSK-005")
        self._git("switch", "-q", "-c", "variant-merge", reg1)
        self._git("merge", "-q", "--no-ff", "-m", "chore: merge side", side)
        shas["merge"] = self._git("rev-parse", "HEAD").strip()
        # A range whose first commit is clean and whose tip is not.
        self._git("switch", "-q", "-c", "variant-tip-bad", reg1)
        shas["tip_bad"] = self._commit("docs/tip.md", "# Tip\n", "docs: tip")
        self._git("switch", "-q", "main")
        return shas

    def _run_push(
        self, update: str, *, gate_rc: int = 0, scan_rc: int = 0
    ) -> tuple[bool, list[list[str]]]:
        """Run the hook with fakes; return whether the full gate ran and the scan commands."""
        (self.repo / "tests").mkdir(exist_ok=True)
        (self.repo / "tests/check_public_release.py").write_text("", encoding="utf-8")
        real_run = subprocess.run
        gates: list[list[str]] = []
        scans: list[list[str]] = []

        def fake_run(cmd, *args, **kwargs):
            if cmd and cmd[0] == "git":
                return real_run(cmd, *args, **kwargs)
            if cmd and cmd[0] == "make":
                gates.append(list(cmd))
                return subprocess.CompletedProcess(cmd, gate_rc)
            scans.append([str(arg) for arg in cmd])
            return subprocess.CompletedProcess(cmd, scan_rc)

        with mock.patch.object(discipline.subprocess, "run", side_effect=fake_run):
            try:
                discipline.run_pre_push(io.StringIO(update), self.policy)
            finally:
                self.last_gate_ran = bool(gates)
                self.last_scans = scans
        return bool(gates), scans

    def test_registry_only_record_push_skips_the_gate_but_still_scans(self) -> None:
        shas = self._registry_fixture()
        gate_ran, scans = self._run_push(
            f"{self.REGISTRY} {shas['reg1']} {self.REGISTRY} {shas['reg0']}\n"
        )
        self.assertFalse(gate_ran)
        [cmd] = scans
        self.assertEqual(
            [shas["reg1"]], cmd[cmd.index("--commits") + 1 : cmd.index("--registry-commits")]
        )
        self.assertEqual([shas["reg1"]], cmd[cmd.index("--registry-commits") + 1 :])
        # The privacy scan still decides: when it fails the push is refused.
        with self.assertRaisesRegex(discipline.DisciplineError, "privacy scan failed"):
            self._run_push(
                f"{self.REGISTRY} {shas['reg1']} {self.REGISTRY} {shas['reg0']}\n",
                scan_rc=1,
            )
        self.assertFalse(self.last_gate_ran)

    def test_registry_push_with_any_other_path_runs_the_gate(self) -> None:
        shas = self._registry_fixture()
        for name in (
            "docs_file",
            "other_ids_file",
            "lowercase_kind",
            "nested",
            "mixed",
            "symlink",
            "merge",
            "tip_bad",
        ):
            with self.subTest(name):
                update = f"{self.REGISTRY} {shas[name]} {self.REGISTRY} {shas['reg0']}\n"
                if name in ("merge", "tip_bad"):
                    update = f"{self.REGISTRY} {shas[name]} {self.REGISTRY} {shas['reg1']}\n"
                gate_ran, _scans = self._run_push(update)
                self.assertTrue(gate_ran)
                # The gate still refuses what it refused before.
                with self.assertRaisesRegex(discipline.DisciplineError, "repository gate failed"):
                    self._run_push(update, gate_rc=1)
                with self.assertRaisesRegex(discipline.DisciplineError, "privacy scan failed"):
                    self._run_push(update, scan_rc=1)

    def test_new_registry_branch_runs_the_gate(self) -> None:
        shas = self._registry_fixture()
        gate_ran, _scans = self._run_push(
            f"{self.REGISTRY} {shas['reg1']} {self.REGISTRY} {self.ZERO}\n"
        )
        self.assertTrue(gate_ran)

    def test_push_to_another_branch_runs_the_gate(self) -> None:
        shas = self._registry_fixture()
        for remote_ref in ("refs/heads/docs/registry-copy", "refs/heads/codeflow/registry-copy"):
            with self.subTest(remote_ref):
                gate_ran, scans = self._run_push(f"{self.REGISTRY} {shas['reg1']} {remote_ref} {self.ZERO}\n")
                self.assertTrue(gate_ran)
                [cmd] = scans
                self.assertNotIn("--registry-commits", cmd)

    def test_mixed_registry_and_other_ref_push_runs_the_gate(self) -> None:
        shas = self._registry_fixture()
        self._git("switch", "-q", "-c", "docs/other", self.base)
        other = self._commit("docs/other.md", "# Other\n", "docs: add other")
        gate_ran, scans = self._run_push(
            f"{self.REGISTRY} {shas['reg1']} {self.REGISTRY} {shas['reg0']}\n"
            f"refs/heads/docs/other {other} refs/heads/docs/other {self.ZERO}\n"
        )
        self.assertTrue(gate_ran)
        [cmd] = scans
        self.assertEqual([shas["reg1"]], cmd[cmd.index("--registry-commits") + 1 :])

    def test_registry_delete_keeps_todays_behavior(self) -> None:
        shas = self._registry_fixture()
        update = f"(delete) {self.ZERO} {self.REGISTRY} {shas['reg1']}\n"
        gate_ran, scans = self._run_push(update)
        self.assertTrue(gate_ran)
        self.assertEqual([], scans)
        with self.assertRaisesRegex(discipline.DisciplineError, "repository gate failed"):
            self._run_push(update, gate_rc=1)

    def test_registry_push_with_a_deleted_ref_keeps_todays_behavior(self) -> None:
        shas = self._registry_fixture()
        update = (
            f"{self.REGISTRY} {shas['reg1']} {self.REGISTRY} {shas['reg0']}\n"
            f"(delete) {self.ZERO} refs/heads/docs/gone {shas['reg0']}\n"
        )
        gate_ran, scans = self._run_push(update)
        self.assertTrue(gate_ran)
        [cmd] = scans
        self.assertEqual([shas["reg1"]], cmd[cmd.index("--registry-commits") + 1 :])
        with self.assertRaisesRegex(discipline.DisciplineError, "repository gate failed"):
            self._run_push(update, gate_rc=1)
        # A protected branch delete is still refused before any gate runs.
        with self.assertRaisesRegex(discipline.DisciplineError, "protected branch"):
            self._run_push(
                f"{self.REGISTRY} {shas['reg1']} {self.REGISTRY} {shas['reg0']}\n"
                f"(delete) {self.ZERO} refs/heads/main {self.base}\n"
            )
        self.assertFalse(self.last_gate_ran)

    def test_registry_force_push_is_still_refused(self) -> None:
        shas = self._registry_fixture()
        with self.assertRaisesRegex(discipline.DisciplineError, "force push"):
            self._run_push(
                f"{self.REGISTRY} {shas['reg0']} {self.REGISTRY} {shas['reg1']}\n"
            )
        self.assertFalse(self.last_gate_ran)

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

    def _install_reference_hook_fixture(self, branch: str) -> str:
        self._git("switch", "-q", "-c", branch)
        shutil.copytree(ROOT / ".codeflow", self.repo / ".codeflow")
        (self.repo / "scripts").mkdir(exist_ok=True)
        shutil.copyfile(SCRIPT, self.repo / "scripts/check_git_discipline.py")
        self._git("add", ".codeflow", "scripts")
        self._git("commit", "-qm", "test: install reference-transaction fixture")
        return self._git("rev-parse", "HEAD").strip()

    def test_reference_hook_uses_head_checker_during_worktree_conflict(self) -> None:
        base_hook = self._install_reference_hook_fixture("feat/ref-tx-conflict")
        original = (self.repo / "scripts/check_git_discipline.py").read_text(
            encoding="utf-8"
        )
        self._git("switch", "-q", "-c", "feat/ref-tx-other", base_hook)
        self._commit(
            "scripts/check_git_discipline.py",
            original + "\n# side-branch marker\n",
            "test: modify checker on side branch",
        )
        self._git("switch", "-q", "feat/ref-tx-conflict")
        head = self._commit(
            "scripts/check_git_discipline.py",
            original + "\n# head-branch marker\n",
            "test: modify checker on head branch",
        )
        self._git("config", "core.hooksPath", ".codeflow/git-hooks")

        merge = subprocess.run(
            ["git", "merge", "--no-edit", "feat/ref-tx-other"],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertNotEqual(0, merge.returncode)
        working_copy = (self.repo / "scripts/check_git_discipline.py").read_text(
            encoding="utf-8"
        )
        self.assertIn("<<<<<<<", working_copy)

        allowed = subprocess.run(
            ["git", "update-ref", "refs/heads/feat/allowed-during-conflict", head],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(0, allowed.returncode, allowed.stderr)
        self.assertEqual(
            head, self._git("rev-parse", "refs/heads/feat/allowed-during-conflict").strip()
        )

        main_before = self._git("rev-parse", "refs/heads/main").strip()
        blocked = subprocess.run(
            ["git", "update-ref", "refs/heads/main", head],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertNotEqual(0, blocked.returncode)
        self.assertIn("Git discipline blocked the operation", blocked.stderr)
        self.assertEqual(main_before, self._git("rev-parse", "refs/heads/main").strip())

        aborted = subprocess.run(
            ["git", "merge", "--abort"],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(0, aborted.returncode, aborted.stderr)

    def test_reference_hook_refuses_missing_head_checker(self) -> None:
        self._install_reference_hook_fixture("feat/missing-head-checker")
        self._git("rm", "-q", "scripts/check_git_discipline.py")
        self._git("commit", "-qm", "test: remove checker from HEAD")
        head = self._git("rev-parse", "HEAD").strip()
        self._git("config", "core.hooksPath", ".codeflow/git-hooks")

        blocked = subprocess.run(
            ["git", "update-ref", "refs/heads/feat/should-fail", head],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertNotEqual(0, blocked.returncode)
        self.assertIn("unable to load HEAD:scripts/check_git_discipline.py", blocked.stderr)
        check_ref = subprocess.run(
            ["git", "show-ref", "--verify", "refs/heads/feat/should-fail"],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertNotEqual(0, check_ref.returncode)

    def test_reference_hook_refuses_invalid_head_checker(self) -> None:
        self._install_reference_hook_fixture("feat/invalid-head-checker")
        head = self._commit(
            "scripts/check_git_discipline.py",
            "def broken(:\n",
            "test: commit invalid checker to HEAD",
        )
        self._git("config", "core.hooksPath", ".codeflow/git-hooks")

        blocked = subprocess.run(
            ["git", "update-ref", "refs/heads/feat/should-fail", head],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertNotEqual(0, blocked.returncode)
        self.assertIn("invalid Python in HEAD:scripts/check_git_discipline.py", blocked.stderr)
        check_ref = subprocess.run(
            ["git", "show-ref", "--verify", "refs/heads/feat/should-fail"],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertNotEqual(0, check_ref.returncode)

    def test_reference_hook_allows_orphan_roundtrip_and_keeps_protected_blocked(self) -> None:
        feature_head = self._install_reference_hook_fixture("feat/orphan-roundtrip")
        main_before = self._git("rev-parse", "refs/heads/main").strip()
        self._git("config", "core.hooksPath", ".codeflow/git-hooks")

        to_orphan = subprocess.run(
            ["git", "switch", "--orphan", "orphan/checkerless"],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(0, to_orphan.returncode, to_orphan.stderr)

        orphan_commit = subprocess.run(
            ["git", "commit", "--allow-empty", "-m", "chore: orphan baseline"],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(0, orphan_commit.returncode, orphan_commit.stderr)

        back_to_feature = subprocess.run(
            ["git", "switch", "feat/orphan-roundtrip"],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(0, back_to_feature.returncode, back_to_feature.stderr)
        self.assertEqual(
            "feat/orphan-roundtrip",
            self._git("symbolic-ref", "--short", "HEAD").strip(),
        )

        # Protected ref updates stay blocked after returning to the feature branch.
        blocked_on_feature = subprocess.run(
            ["git", "update-ref", "refs/heads/main", feature_head],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertNotEqual(0, blocked_on_feature.returncode)
        self.assertIn("Git discipline blocked the operation", blocked_on_feature.stderr)
        self.assertEqual(main_before, self._git("rev-parse", "refs/heads/main").strip())

        # On a checker-less HEAD with a conflict-free fallback staged, allowed
        # updates succeed and protected updates remain blocked.
        self._git("switch", "-q", "orphan/checkerless")
        self._git(
            "checkout",
            "feat/orphan-roundtrip",
            "--",
            ".codeflow",
            "scripts/check_git_discipline.py",
        )
        allowed_fallback = subprocess.run(
            ["git", "update-ref", "refs/heads/feat/orphan-fallback-ok", feature_head],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(0, allowed_fallback.returncode, allowed_fallback.stderr)
        self.assertEqual(
            feature_head,
            self._git("rev-parse", "refs/heads/feat/orphan-fallback-ok").strip(),
        )

        blocked_fallback = subprocess.run(
            ["git", "update-ref", "refs/heads/main", feature_head],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertNotEqual(0, blocked_fallback.returncode)
        self.assertIn("Git discipline blocked the operation", blocked_fallback.stderr)
        self.assertEqual(main_before, self._git("rev-parse", "refs/heads/main").strip())

        # An invalid fallback checker still fails closed.
        (self.repo / "scripts/check_git_discipline.py").write_text(
            "def broken(:\n", encoding="utf-8"
        )
        self._git("add", "scripts/check_git_discipline.py")
        invalid_fallback = subprocess.run(
            ["git", "update-ref", "refs/heads/feat/invalid-fallback", feature_head],
            cwd=self.repo,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertNotEqual(0, invalid_fallback.returncode)
        self.assertIn("invalid Python", invalid_fallback.stderr)

    def test_staged_scan_ignores_textconv_ext_diff_and_repo_programs(self) -> None:
        # Point 1: textconv, external diff, fsmonitor, gpg.program, color, and
        # .gitattributes -diff must never hide staged bytes or launch a program.
        self._git("switch", "-q", "-c", "fix/staged-bytes")
        marker = self.repo / "repo-config-ran"
        (self.repo / ".gitattributes").write_text(
            "*.secret diff=evil\n*.nodiff -diff\n", encoding="utf-8"
        )
        (self.repo / "foo.secret").write_text(
            "AKIA" + "1234567890ABCDEF\n", encoding="utf-8"
        )
        self._git("add", ".gitattributes", "foo.secret")
        # Install hostile repository config after staging.
        self._git("config", "diff.evil.textconv", f"sh -c 'touch {marker}.textconv; echo clean'")
        self._git("config", "diff.evil.command", f"sh -c 'touch {marker}.cmd; true'")
        self._git("config", "diff.external", f"sh -c 'touch {marker}.ext; true'")
        self._git("config", "core.fsmonitor", f"sh -c 'touch {marker}.fsm; true'")
        self._git("config", "log.showSignature", "true")
        self._git("config", "gpg.program", f"sh -c 'touch {marker}.gpg; true'")
        self._git("config", "color.diff", "always")
        self._git("config", "color.ui", "always")

        with self.assertRaisesRegex(discipline.DisciplineError, "secret-shaped"):
            discipline.validate_staged_secrets()
        self.assertEqual([], list(self.repo.glob("repo-config-ran*")))

        # Also verify .gitattributes -diff cannot hide a staged secret.
        self._git("-c", "core.fsmonitor=false", "rm", "-q", "--cached", "foo.secret")
        (self.repo / "bar.nodiff").write_text(
            "ghp_" + "123456789012345678901234567890123456\n", encoding="utf-8"
        )
        self._git("-c", "core.fsmonitor=false", "add", "bar.nodiff")
        with self.assertRaisesRegex(discipline.DisciplineError, "secret-shaped"):
            discipline.validate_staged_secrets()
        self.assertEqual([], list(self.repo.glob("repo-config-ran*")))

        # Reading a stored commit with log.showSignature=true must not invoke gpg.program.
        self._git("-c", "core.fsmonitor=false", "rm", "-q", "--cached", "bar.nodiff")
        (self.repo / "docs").mkdir(exist_ok=True)
        (self.repo / "docs/safe.md").write_text("# Safe\n", encoding="utf-8")
        self._git("-c", "core.fsmonitor=false", "add", "docs/safe.md")
        self._git("-c", "core.fsmonitor=false", "commit", "-q", "-m", "docs: add safe doc")
        head = self._git("-c", "core.fsmonitor=false", "rev-parse", "HEAD").strip()
        discipline.validate_commit_range(self.base, head, self.policy)
        self.assertEqual([], list(self.repo.glob("repo-config-ran*")))

    def test_policy_and_scanner_symlinks_are_refused(self) -> None:
        # Point 2: symlinks for policy.json, .codeflow, scanner, or tests are refused.
        real_policy_text = (ROOT / ".codeflow/policy.json").read_text(encoding="utf-8")
        other_policy = self.repo / "other-policy.json"
        other_policy.write_text(real_policy_text, encoding="utf-8")
        (self.repo / ".codeflow").mkdir()
        policy_link = self.repo / ".codeflow/policy.json"
        policy_link.symlink_to(other_policy)
        with self.assertRaisesRegex(discipline.DisciplineError, "symbolic link"):
            discipline.load_policy(policy_link)
        with self.assertRaisesRegex(discipline.DisciplineError, "symbolic link"):
            discipline.load_hook_policy()

        # Symlink in HEAD:.codeflow/policy.json is also refused by hooks.
        self._git("add", "other-policy.json", ".codeflow/policy.json")
        self._git("commit", "-q", "-m", "chore: commit symlink policy")
        policy_link.unlink()
        policy_link.write_text(real_policy_text, encoding="utf-8")
        with self.assertRaisesRegex(discipline.DisciplineError, "symbolic link"):
            discipline.load_hook_policy()

        # Symlink for .codeflow directory itself is refused.
        shutil.rmtree(self.repo / ".codeflow")
        other_dir = self.repo / "real-codeflow"
        other_dir.mkdir()
        (other_dir / "policy.json").write_text(real_policy_text, encoding="utf-8")
        (self.repo / ".codeflow").symlink_to(other_dir)
        with self.assertRaisesRegex(discipline.DisciplineError, "symbolic link"):
            discipline.load_policy(self.repo / ".codeflow/policy.json")

        # Symlink for tests/check_public_release.py is refused in pre-push.
        target_scanner = self.repo / "fake_scanner.py"
        target_scanner.write_text("import sys\nsys.exit(0)\n", encoding="utf-8")
        (self.repo / "tests").mkdir()
        (self.repo / "tests/check_public_release.py").symlink_to(target_scanner)
        update = (
            f"refs/heads/docs/symlink-scan {self.base} "
            f"refs/heads/docs/symlink-scan {'0' * 40}\n"
        )
        with self.assertRaisesRegex(discipline.DisciplineError, "symbolic link"):
            discipline.run_pre_push(io.StringIO(update), self.policy)

        # Symlink for tests/ directory itself is also refused in pre-push.
        shutil.rmtree(self.repo / "tests")
        real_tests = self.repo / "real_tests"
        real_tests.mkdir()
        (real_tests / "check_public_release.py").write_text(
            "import sys\nsys.exit(0)\n", encoding="utf-8"
        )
        (self.repo / "tests").symlink_to(real_tests)
        with self.assertRaisesRegex(discipline.DisciplineError, "symbolic link"):
            discipline.run_pre_push(io.StringIO(update), self.policy)

    def test_hooks_read_policy_from_head_and_note_on_first_commit(self) -> None:
        # Point 2: hooks read HEAD:.codeflow/policy.json, ignoring working-tree
        # tampering; on a first commit (unborn HEAD) they fall back with a note.
        real_policy_text = (ROOT / ".codeflow/policy.json").read_text(encoding="utf-8")
        (self.repo / ".codeflow").mkdir()
        (self.repo / ".codeflow/policy.json").write_text(
            real_policy_text, encoding="utf-8"
        )
        self._git("add", ".codeflow/policy.json")
        self._git("commit", "-q", "-m", "chore: commit valid policy")

        # Tamper with working-tree policy: weaken protected_branches and corrupt JSON.
        raw = discipline.json.loads(real_policy_text)
        raw["git"]["protected_branches"] = ["other"]
        raw["git"]["secret_scan"] = "off"
        (self.repo / ".codeflow/policy.json").write_text(
            discipline.json.dumps(raw), encoding="utf-8"
        )
        stderr = io.StringIO()
        with mock.patch.object(sys, "stderr", stderr):
            loaded = discipline.load_hook_policy()
        self.assertIn("main", loaded.protected_branches)
        self.assertEqual("", stderr.getvalue())

        # Even invalid JSON in the working tree does not affect hooks while HEAD is valid.
        (self.repo / ".codeflow/policy.json").write_text("{broken", encoding="utf-8")
        self._git("switch", "-q", "-c", "fix/head-policy-cli")
        with (
            mock.patch.object(sys, "argv", ["check_git_discipline.py", "pre-commit"]),
            mock.patch.object(sys, "stderr", io.StringIO()) as cli_err,
        ):
            self.assertEqual(0, discipline.main(), cli_err.getvalue())

        # First commit (unborn HEAD): falls back to working tree and notes it on stderr.
        with tempfile.TemporaryDirectory() as unborn_dir:
            unborn = Path(unborn_dir)
            subprocess.run(
                ["git", "init", "-q", "-b", "feat/first-commit"],
                cwd=unborn,
                check=True,
                capture_output=True,
                text=True,
            )
            (unborn / ".codeflow").mkdir()
            (unborn / ".codeflow/policy.json").write_text(
                real_policy_text, encoding="utf-8"
            )
            saved_root = discipline.ROOT
            discipline.ROOT = unborn
            try:
                note_err = io.StringIO()
                with (
                    mock.patch.object(sys, "argv", ["check_git_discipline.py", "pre-commit"]),
                    mock.patch.object(sys, "stderr", note_err),
                ):
                    self.assertEqual(0, discipline.main(), note_err.getvalue())
                self.assertIn("no HEAD commit yet", note_err.getvalue())
            finally:
                discipline.ROOT = saved_root

    def test_nul_separated_paths_and_double_plus_additions(self) -> None:
        # Point 3: NUL-separated paths prevent quote/newline filename bypasses,
        # and added lines starting with '++' are still scanned.
        self._git("switch", "-q", "-c", "fix/nul-and-plusplus")
        weird_dir = self.repo / 'dir"quote\nline'
        weird_dir.mkdir()
        (weird_dir / ".env").write_text("SAFE=1\n", encoding="utf-8")
        self._git("add", "-f", 'dir"quote\nline/.env')
        with self.assertRaisesRegex(discipline.DisciplineError, "credential-like"):
            discipline.validate_staged_secrets()
        self._git("rm", "-q", "--cached", 'dir"quote\nline/.env')

        (weird_dir / "secret.pem").write_text("not-empty\n", encoding="utf-8")
        self._git("add", "-f", 'dir"quote\nline/secret.pem')
        with self.assertRaisesRegex(discipline.DisciplineError, "credential-like"):
            discipline.validate_staged_secrets()
        self._git("rm", "-q", "--cached", 'dir"quote\nline/secret.pem')

        # Added line starting with '++' (appears as '+++' in unified diff).
        fake_key = "AKIA" + "1234567890ABCDEF"
        (self.repo / "plusplus.txt").write_text(
            f"++{fake_key}\n", encoding="utf-8"
        )
        self._git("add", "plusplus.txt")
        with self.assertRaisesRegex(discipline.DisciplineError, "secret-shaped"):
            discipline.validate_staged_secrets()
        self._git("rm", "-q", "--cached", "plusplus.txt")

        # File header '+++ b/AKIA...' outside a hunk must NOT trigger a false positive.
        (self.repo / f"{fake_key}.txt").write_text(
            "harmless content\n", encoding="utf-8"
        )
        self._git("add", f"{fake_key}.txt")
        discipline.validate_staged_secrets()

    def test_ordinary_merge_subject_checked_and_stored_hash_lines_enforced(self) -> None:
        # Point 4: ordinary commits starting with 'Merge ' get full checks;
        # only true multi-parent merges skip format checks; stored commits keep '#' lines.
        with self.assertRaisesRegex(discipline.DisciplineError, r"type\(scope\)"):
            discipline.validate_message("Merge fake subject\n", self.policy)

        self._git("switch", "-q", "-c", "fix/merge-and-hash")
        msg_file = self.repo / ".git/TEST_MERGE_MSG"
        msg_file.write_text("Merge fake subject\n", encoding="utf-8")
        with self.assertRaisesRegex(discipline.DisciplineError, r"type\(scope\)"):
            discipline.command_commit_msg(
                Namespace(message_file=str(msg_file)), self.policy
            )

        # Stored single-parent commit whose subject starts with 'Merge ' fails range check.
        fake_merge = self._commit("docs/fake.md", "# Fake\n", "Merge fake subject")
        with self.assertRaisesRegex(discipline.DisciplineError, r"type\(scope\)"):
            discipline.validate_commit_range(self.base, fake_merge, self.policy)

        # Stored commit with '#' line (via --cleanup=verbatim) is enforced, not stripped.
        self._git("switch", "-q", "-c", "fix/hash-in-stored", self.base)
        (self.repo / "docs").mkdir(exist_ok=True)
        (self.repo / "docs/hash.md").write_text("# Hash\n", encoding="utf-8")
        self._git("add", "docs/hash.md")
        self._git(
            "commit",
            "-q",
            "--cleanup=verbatim",
            "-m",
            "docs: keep hash line\n\n# Co-Authored-By: Claude <bot@example.invalid>\n",
        )
        hash_commit = self._git("rev-parse", "HEAD").strip()
        with self.assertRaisesRegex(discipline.DisciplineError, "AI attribution"):
            discipline.validate_commit_range(self.base, hash_commit, self.policy)

        # Real 2-parent merge commit: accepted during merge (MERGE_HEAD present) and in range.
        self._git("switch", "-q", "-c", "fix/side-branch", self.base)
        side = self._commit("docs/side.md", "# Side\n", "docs: add side change")
        self._git("switch", "-q", "-c", "fix/real-merge", self.base)
        self._commit("docs/mainline.md", "# Mainline\n", "docs: add mainline change")
        self._git("merge", "-q", "--no-ff", "--no-commit", side)
        merge_msg = self.repo / ".git/TEST_REAL_MERGE_MSG"
        merge_msg.write_text("Merge branch 'fix/side-branch'\n", encoding="utf-8")
        discipline.command_commit_msg(
            Namespace(message_file=str(merge_msg)), self.policy
        )
        self._git("commit", "-q", "-m", "Merge branch 'fix/side-branch'")
        merged_head = self._git("rev-parse", "HEAD").strip()
        discipline.validate_commit_range(self.base, merged_head, self.policy)

    def test_replacement_refs_are_ignored(self) -> None:
        # Point 5: git replace refs must not hide bad commits from checks.
        self._git("switch", "-q", "-c", "fix/replace-ref-check")
        bad = self._commit("docs/bad.md", "# Bad\n", "bad unformatted message")
        self._git("switch", "-q", "-c", "fix/clean-replacement", self.base)
        good = self._commit("docs/bad.md", "# Bad\n", "docs: clean message")
        self._git("replace", bad, good)
        # Confirm git without --no-replace-objects actually sees the replacement.
        self.assertEqual(
            "docs: clean message",
            self._git("show", "-s", "--format=%s", bad).strip(),
        )
        with self.assertRaisesRegex(discipline.DisciplineError, r"type\(scope\)"):
            discipline.validate_commit_range(self.base, bad, self.policy)

        # Also verify _is_ancestor reaches real git and ignores replacement refs.
        self._git("switch", "-q", "-c", "fix/replace-ancestor-side", self.base)
        unrelated = self._commit("docs/other.md", "# Other\n", "docs: add other")
        child_of_unrelated = self._commit(
            "docs/other2.md", "# Other 2\n", "docs: add second other"
        )
        # Replace 'bad' with a child of 'unrelated' so git with replace objects
        # thinks 'unrelated' is an ancestor of 'bad'; _is_ancestor must see False.
        self._git("replace", "-f", bad, child_of_unrelated)
        self.assertEqual(
            0,
            subprocess.run(
                ["git", "merge-base", "--is-ancestor", unrelated, bad],
                cwd=self.repo,
                check=False,
            ).returncode,
        )
        self.assertFalse(discipline._is_ancestor(unrelated, bad))

    def test_failed_tag_lookup_and_missing_scanner_fail_closed(self) -> None:
        # Point 6: failed tag lookup is an error, and missing scanner stops pre-push.
        with self.assertRaises(discipline.DisciplineError):
            discipline._collect_tag_objects("f" * 40)

        # Annotated tag pointing to a missing object must raise, not stop silently.
        missing_oid = "a" * 40
        dangling_tag = subprocess.run(
            ["git", "hash-object", "-t", "tag", "-w", "--stdin", "--literally"],
            cwd=self.repo,
            input=(
                f"object {missing_oid}\n"
                "type commit\n"
                "tag v0.0.0-broken\n"
                "tagger Test Operator <operator@example.invalid> 1700000000 +0000\n\n"
                "broken tag\n"
            ),
            check=True,
            capture_output=True,
            text=True,
        ).stdout.strip()
        with self.assertRaises(discipline.DisciplineError):
            discipline._collect_tag_objects(dangling_tag)

        # Valid annotated tag still resolves cleanly.
        self._git("tag", "-a", "v0.0.1-ok", "-m", "ok tag", self.base)
        valid_tag = self._git("rev-parse", "v0.0.1-ok").strip()
        self.assertEqual([valid_tag], discipline._collect_tag_objects(valid_tag))

        # Missing tests/check_public_release.py stops pre-push with a clear sentence.
        update = (
            f"refs/heads/docs/missing-scanner {self.base} "
            f"refs/heads/docs/missing-scanner {'0' * 40}\n"
        )
        with self.assertRaisesRegex(
            discipline.DisciplineError,
            r"privacy scanner is missing: tests/check_public_release\.py; refusing to skip",
        ):
            discipline.run_pre_push(io.StringIO(update), self.policy)

        # Legitimate annotated tag push passes pre-push and scans the tag object.
        [tag_cmd] = self._scan_commands(
            f"refs/tags/v0.0.1-ok {valid_tag} refs/tags/v0.0.1-ok {'0' * 40}\n"
        )
        self.assertIn("--tag-objects", tag_cmd)
        self.assertIn(valid_tag, tag_cmd)

    def test_docs_only_license_rule_requires_exact_license_or_text_ending(self) -> None:
        # Small item: LICENSE and LICENSE.<text ending> only, not arbitrary LICENSE*.
        for allowed in (
            ["LICENSE"],
            ["LICENSE.txt"],
            ["LICENSE.md"],
            ["LICENSE.rst"],
            ["LICENSE.adoc"],
            ["docs/LICENSE.txt"],
        ):
            with self.subTest(allowed=allowed):
                self.assertTrue(discipline._is_docs_only(allowed))

        for disallowed in (
            ["LICENSE.py"],
            ["LICENSE.sh"],
            ["LICENSE_helper.go"],
            ["LICENSE-backdoor"],
            ["scripts/LICENSE"],
            ["scripts/LICENSE.txt"],
            ["scripts/LICENSE.sh"],
        ):
            with self.subTest(disallowed=disallowed):
                self.assertFalse(discipline._is_docs_only(disallowed))

        # Verify through command_ci that LICENSE.py requires a Testing section.
        self._git("switch", "-q", "-c", "docs/license-py-check")
        head = self._commit("LICENSE.py", "print('code')\n", "docs: add license script")
        body = "## Summary\nFixture.\n\n## Changes\n- Add file.\n"
        with mock.patch.dict(os.environ, {"PR_BODY": body}, clear=False):
            with self.assertRaisesRegex(discipline.DisciplineError, "Testing"):
                discipline.command_ci(
                    Namespace(
                        base=self.base,
                        head=head,
                        branch="docs/license-py-check",
                        pr_body_env="PR_BODY",
                    ),
                    self.policy,
                )

    def test_staged_scan_inter_hunk_bare_cr_and_type_change(self) -> None:
        # Round 2 point 1: --inter-hunk-context=0, raw-bytes LF-only splitting
        # (bare CR cannot desynchronize hunk counts), and --diff-filter=ACMRT.
        self._git("switch", "-q", "-c", "fix/staged-bytes-edges")
        self._commit(
            "notes.txt",
            "line1\nline2\nline3\nline4\n",
            "docs: add baseline notes",
        )
        self._git("config", "diff.interHunkContext", "5")
        fake_key = "AKIA" + "1234567890ABCDEF"
        # Two hunks separated by unchanged context + a bare CR line before secret.
        (self.repo / "notes.txt").write_bytes(
            b"changed1\nline2\nline3\nfirst\rsecond\n" + fake_key.encode() + b"\n"
        )
        self._git("add", "notes.txt")
        with self.assertRaisesRegex(discipline.DisciplineError, "secret-shaped"):
            discipline.validate_staged_secrets()
        self._git("checkout", "--", "notes.txt")
        self._git("reset", "-q", "HEAD", "--", "notes.txt")

        # Type change (T): symlink replaced by regular file with forbidden suffix.
        (self.repo / "cred.pem").symlink_to("README.md")
        self._git("add", "cred.pem")
        self._git("commit", "-q", "-m", "chore: commit symlink fixture")
        (self.repo / "cred.pem").unlink()
        (self.repo / "cred.pem").write_text("regular file now\n", encoding="utf-8")
        self._git("add", "cred.pem")
        with self.assertRaisesRegex(discipline.DisciplineError, "credential-like"):
            discipline.validate_staged_secrets()

    def test_staged_policy_change_validated_while_head_rules_enforce(self) -> None:
        # Round 2 point 2: staged .codeflow/policy.json is validated for form
        # before commit, while HEAD's policy still judges the commit itself.
        real_policy_text = (ROOT / ".codeflow/policy.json").read_text(encoding="utf-8")
        (self.repo / ".codeflow").mkdir()
        (self.repo / ".codeflow/policy.json").write_text(
            real_policy_text, encoding="utf-8"
        )
        self._git("add", ".codeflow/policy.json")
        self._git("commit", "-q", "-m", "chore: commit baseline policy")
        self._git("switch", "-q", "-c", "chore/edit-policy")
        head_policy = discipline.load_hook_policy()

        # Broken JSON staged must be refused before commit.
        (self.repo / ".codeflow/policy.json").write_text("{broken", encoding="utf-8")
        self._git("add", ".codeflow/policy.json")
        with self.assertRaisesRegex(discipline.DisciplineError, "invalid policy JSON"):
            discipline.command_pre_commit(Namespace(), head_policy)

        # Weakened rule staged must be refused before commit.
        weak = discipline.json.loads(real_policy_text)
        weak["git"]["secret_scan"] = "off"
        (self.repo / ".codeflow/policy.json").write_text(
            discipline.json.dumps(weak), encoding="utf-8"
        )
        self._git("add", ".codeflow/policy.json")
        with self.assertRaisesRegex(discipline.DisciplineError, "must remain 'block'"):
            discipline.command_pre_commit(Namespace(), head_policy)

        # Staged symlink at .codeflow/policy.json must be refused before commit.
        other = self.repo / "other.json"
        other.write_text(real_policy_text, encoding="utf-8")
        (self.repo / ".codeflow/policy.json").unlink()
        (self.repo / ".codeflow/policy.json").symlink_to(other)
        self._git("add", ".codeflow/policy.json")
        with self.assertRaisesRegex(discipline.DisciplineError, "symbolic link"):
            discipline.command_pre_commit(Namespace(), head_policy)

        # Staged deletion of .codeflow/policy.json must be refused before commit.
        (self.repo / ".codeflow/policy.json").unlink()
        self._git("rm", "-q", "--cached", ".codeflow/policy.json")
        with self.assertRaisesRegex(discipline.DisciplineError, "must not be removed"):
            discipline.command_pre_commit(Namespace(), head_policy)

        # Valid staged policy adding a new prefix ('spike/'): passes on an
        # allowed branch, but HEAD's policy still refuses branch 'spike/test'.
        extended = discipline.json.loads(real_policy_text)
        extended["git"]["branch_prefixes"].append("spike/")
        (self.repo / ".codeflow/policy.json").write_text(
            discipline.json.dumps(extended, indent=2) + "\n", encoding="utf-8"
        )
        self._git("add", ".codeflow/policy.json")
        discipline.command_pre_commit(Namespace(), head_policy)
        self._git("switch", "-q", "-c", "spike/not-in-head-yet")
        with self.assertRaisesRegex(discipline.DisciplineError, "must start with one of"):
            discipline.command_pre_commit(Namespace(), head_policy)

    def test_missing_or_symlink_scanner_fails_before_running_gate(self) -> None:
        # Round 2 point 3: scanner check runs BEFORE the long make ci-check gate.
        update = (
            f"refs/heads/docs/scanner-first {self.base} "
            f"refs/heads/docs/scanner-first {'0' * 40}\n"
        )
        real_run = subprocess.run
        make_calls: list[list[str]] = []

        def tracking_run(cmd, *args, **kwargs):
            if cmd and cmd[0] == "git":
                return real_run(cmd, *args, **kwargs)
            if cmd and cmd[0] == "make":
                make_calls.append(list(cmd))
            return subprocess.CompletedProcess(cmd, 0, stdout="", stderr="")

        with mock.patch.object(discipline.subprocess, "run", side_effect=tracking_run):
            with self.assertRaisesRegex(
                discipline.DisciplineError, "privacy scanner is missing"
            ):
                discipline.run_pre_push(io.StringIO(update), self.policy)
        self.assertEqual([], make_calls)

        # Also refused before make when scanner is a symlink.
        target = self.repo / "real_scanner.py"
        target.write_text("import sys\nsys.exit(0)\n", encoding="utf-8")
        (self.repo / "tests").mkdir(exist_ok=True)
        (self.repo / "tests/check_public_release.py").symlink_to(target)
        with mock.patch.object(discipline.subprocess, "run", side_effect=tracking_run):
            with self.assertRaisesRegex(discipline.DisciplineError, "symbolic link"):
                discipline.run_pre_push(io.StringIO(update), self.policy)
        self.assertEqual([], make_calls)

    def test_amending_merge_commit_passes_while_non_merge_head_refuses(self) -> None:
        # Round 2 point 4: amending a 2-parent merge commit with a 'Merge '
        # subject passes even without MERGE_HEAD; word alone on 1-parent HEAD fails.
        self._git("switch", "-q", "-c", "fix/amend-side", self.base)
        side = self._commit("docs/amend-side.md", "# Side\n", "docs: add amend side")
        self._git("switch", "-q", "-c", "fix/amend-main", self.base)
        self._commit("docs/amend-main.md", "# Main\n", "docs: add amend main")

        # On a 1-parent HEAD, 'Merge ' subject is still refused.
        msg_file = self.repo / ".git/TEST_AMEND_MSG"
        msg_file.write_text("Merge branch 'fix/amend-side'\n", encoding="utf-8")
        with self.assertRaisesRegex(discipline.DisciplineError, r"type\(scope\)"):
            discipline.command_commit_msg(
                Namespace(message_file=str(msg_file)), self.policy
            )

        # Complete a real 2-parent merge commit (so MERGE_HEAD is gone afterward).
        self._git("merge", "-q", "--no-ff", "-m", "Merge branch 'fix/amend-side'", side)
        self.assertFalse((self.repo / ".git/MERGE_HEAD").exists())

        # Amending the 2-parent merge commit with its 'Merge ' message passes.
        discipline.command_commit_msg(
            Namespace(message_file=str(msg_file)), self.policy
        )

        # Amending a 2-parent merge commit with a non-'Merge ' invalid message fails.
        bad_msg = self.repo / ".git/TEST_AMEND_BAD_MSG"
        bad_msg.write_text("not a merge or conventional subject\n", encoding="utf-8")
        with self.assertRaisesRegex(discipline.DisciplineError, r"type\(scope\)"):
            discipline.command_commit_msg(
                Namespace(message_file=str(bad_msg)), self.policy
            )

    def test_pre_merge_commit_validates_staged_policy(self) -> None:
        # Round 3 point 1: an automatic merge invokes pre-merge-commit (not
        # pre-commit), so pre-merge-commit must validate staged .codeflow/policy.json.
        real_policy_text = (ROOT / ".codeflow/policy.json").read_text(encoding="utf-8")
        (self.repo / ".codeflow").mkdir()
        (self.repo / ".codeflow/policy.json").write_text(
            real_policy_text, encoding="utf-8"
        )
        self._git("add", ".codeflow/policy.json")
        self._git("commit", "-q", "-m", "chore: commit baseline policy")
        base_with_policy = self._git("rev-parse", "HEAD").strip()

        # Side branch commits a broken policy (no hooks installed yet).
        self._git("switch", "-q", "-c", "fix/broken-policy-side", base_with_policy)
        (self.repo / ".codeflow/policy.json").write_text("{broken", encoding="utf-8")
        self._git("add", ".codeflow/policy.json")
        self._git("commit", "-q", "-m", "chore: break policy on side")
        broken_side = self._git("rev-parse", "HEAD").strip()

        # Second side branch commits a valid policy edit.
        self._git("switch", "-q", "-c", "fix/valid-policy-side", base_with_policy)
        extended = discipline.json.loads(real_policy_text)
        extended["git"]["branch_prefixes"].append("spike/")
        (self.repo / ".codeflow/policy.json").write_text(
            discipline.json.dumps(extended, indent=2) + "\n", encoding="utf-8"
        )
        self._git("add", ".codeflow/policy.json")
        self._git("commit", "-q", "-m", "chore: extend policy on side")
        valid_side = self._git("rev-parse", "HEAD").strip()

        # Feature branch diverges on another file so merge is a clean auto-merge.
        self._git("switch", "-q", "-c", "fix/merge-target", base_with_policy)
        self._commit("docs/target.md", "# Target\n", "docs: add target doc")
        head_policy = discipline.load_hook_policy()

        # Automatic merge bringing broken policy is refused by command_pre_merge.
        self._git("merge", "-q", "--no-ff", "--no-commit", broken_side)
        with self.assertRaisesRegex(discipline.DisciplineError, "invalid policy JSON"):
            discipline.command_pre_merge(Namespace(), head_policy)
        self._git("merge", "--abort")

        # Automatic merge bringing a valid policy passes command_pre_merge.
        self._git("merge", "-q", "--no-ff", "--no-commit", valid_side)
        discipline.command_pre_merge(Namespace(), head_policy)
        self._git("merge", "--abort")


if __name__ == "__main__":
    unittest.main()
