"""Tests for the local warn-only person-name check on changed prose (TSK-050)."""

from __future__ import annotations

import hashlib
import json
import os
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path

TESTS_DIR = Path(__file__).resolve().parent
REPO_ROOT = TESTS_DIR.parent

if str(TESTS_DIR) not in sys.path:
    sys.path.insert(0, str(TESTS_DIR))

import check_public_release as cpr  # noqa: E402
import public_scan_person_names as pn  # noqa: E402


FAKE_ANALYZER_SCRIPT = r"""
import json, re, sys
NAME_RE = re.compile(r"\b([A-Z][a-z]+ [A-Z][a-z]+)\b")
payload = json.load(sys.stdin)
results = []
for item in payload.get("items", []):
    matches = NAME_RE.findall(item.get("text", ""))
    if matches:
        results.append({"id": item["id"], "matches": matches})
json.dump({"results": results}, sys.stdout)
"""


def _git(cwd: Path, *args: str, env: dict[str, str] | None = None) -> subprocess.CompletedProcess[str]:
    run_env = dict(os.environ if env is None else env)
    run_env.setdefault("GIT_AUTHOR_NAME", "Test Contributor")
    run_env.setdefault("GIT_AUTHOR_EMAIL", "dev@example.invalid")
    run_env.setdefault("GIT_COMMITTER_NAME", "Test Contributor")
    run_env.setdefault("GIT_COMMITTER_EMAIL", "dev@example.invalid")
    return subprocess.run(
        ["git", *args],
        cwd=cwd,
        capture_output=True,
        text=True,
        check=True,
        env=run_env,
    )


def _clean_env(extra: dict[str, str] | None = None) -> dict[str, str]:
    drop = set(pn.CI_ENV_VARS) | {"PUBLIC_SCAN_PERSON_NAME_MODE"}
    env = {k: v for k, v in os.environ.items() if k not in drop}
    if extra:
        env.update(extra)
    return env


def _write_script(directory: Path, name: str, body: str) -> Path:
    path = directory / name
    path.write_text(body, encoding="utf-8")
    return path


class TestPersonNameCheck(unittest.TestCase):
    def test_ac1_changed_vs_unchanged_prose_comments_and_never_prints_match(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            repo = Path(td) / "repo"
            repo.mkdir()
            _git(repo, "init", "-b", "main")
            (repo / "docs").mkdir()
            (repo / "src").mkdir()
            (repo / "docs/guide.md").write_text(
                "# Guide\n\nExisting line mentioning Clara Oswald stays unchanged.\n",
                encoding="utf-8",
            )
            (repo / "src/app.py").write_text("x = 1\n", encoding="utf-8")
            (repo / "src/app.go").write_text("package app\n", encoding="utf-8")
            (repo / "data.json").write_text('{"note": "initial"}\n', encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "chore: initial fixture")

            # Second commit adds changed prose, comments, non-comment code, and JSON data.
            (repo / "docs/guide.md").write_text(
                "# Guide\n\nExisting line mentioning Clara Oswald stays unchanged.\n"
                "New note written with Marcus Vance on Tuesday.\n"
                "```text\nFenced Code Should Not Scan Jonas Lind\n```\n",
                encoding="utf-8",
            )
            (repo / "src/app.py").write_text(
                "x = 1\n"
                "person = 'Victor Hugo'\n"
                "# Follow up with Nora Sterling about the timeout.\n",
                encoding="utf-8",
            )
            (repo / "src/app.go").write_text(
                "package app\n"
                "// Confirmed with Owen Mercer in design review.\n",
                encoding="utf-8",
            )
            (repo / "data.json").write_text('{"note": "Arthur Pendelton"}\n', encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "docs: add note with Elena Rostova")
            head_sha = _git(repo, "rev-parse", "HEAD").stdout.strip()

            analyzer = _write_script(Path(td), "fake_analyzer.py", FAKE_ANALYZER_SCRIPT)
            res = pn.run_person_name_check(
                repo,
                mode="warn",
                commits=[head_sha],
                analyzer_cmd=[sys.executable, str(analyzer)],
                env=_clean_env(),
            )
            joined = "\n".join(res.warnings)
            # Changed Markdown line 4, Python comment line 3, Go comment line 2, commit message line 1
            self.assertIn("docs/guide.md:4: person-name", joined)
            self.assertIn("src/app.py:3: person-name", joined)
            self.assertIn("src/app.go:2: person-name", joined)
            self.assertIn(f"commit:{head_sha[:12]}:message:1: person-name", joined)
            # Unchanged doc line, fenced code, non-comment Python code, and JSON data must NOT warn
            self.assertNotIn("docs/guide.md:3:", joined)
            self.assertNotIn("docs/guide.md:6:", joined)
            self.assertNotIn("src/app.py:2:", joined)
            self.assertNotIn("data.json", joined)
            # Matched text must NEVER appear in warnings or notes
            all_out = "\n".join((*res.warnings, *res.notes))
            for secret_name in ("Marcus Vance", "Nora Sterling", "Owen Mercer", "Elena Rostova", "Clara Oswald"):
                self.assertNotIn(secret_name, all_out)

    def test_ac1_quoted_paths_plusplus_lines_existing_fences_and_go_raw_strings(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            repo = Path(td) / "repo"
            repo.mkdir()
            _git(repo, "init", "-b", "main")
            (repo / "docs").mkdir()
            (repo / "src").mkdir()
            # Existing fenced code block and Go raw string in commit 1
            (repo / "docs/café note.md").write_text(
                "# Café\n\n```text\nold fence line\n```\n",
                encoding="utf-8",
            )
            (repo / "src/raw.go").write_text(
                "package raw\n\nconst msg = `\nline one\n`\n",
                encoding="utf-8",
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "chore: base with fence and raw string")

            # Commit 2 edits INSIDE the existing fence and Go raw string (must NOT warn),
            # adds a +++ line followed by a real prose line (line numbers must not shift!),
            # and uses a non-ASCII quoted path.
            (repo / "docs/café note.md").write_text(
                "# Café\n\n```text\nold fence line\nInside Fence Ignore Arthur Pendelton\n```\n"
                "+++\n"
                "Real prose mentioning Simon Vance on line 8.\n",
                encoding="utf-8",
            )
            (repo / "src/raw.go").write_text(
                "package raw\n\nconst msg = `\nline one\n// Inside Go Raw String Ignore Cora Vance\n`\n"
                "// Real Go comment mentioning Maya Lin on line 7.\n",
                encoding="utf-8",
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "docs: update café note")
            head_sha = _git(repo, "rev-parse", "HEAD").stdout.strip()

            analyzer = _write_script(Path(td), "fake_analyzer.py", FAKE_ANALYZER_SCRIPT)
            res = pn.run_person_name_check(
                repo,
                mode="warn",
                commits=[head_sha],
                analyzer_cmd=[sys.executable, str(analyzer)],
                format_path_fn=lambda p: "<redacted-path>" if "note.md" in p else p,
                env=_clean_env(),
            )
            joined = "\n".join(res.warnings)
            # Quoted path redacted via format_path_fn, exact line 8 (not shifted by +++)
            self.assertIn("<redacted-path>:8: person-name", joined)
            self.assertNotIn("café note.md", joined)
            # Real Go comment on line 7 warns; raw string line 5 and fence line 5 do NOT
            self.assertIn("src/raw.go:7: person-name", joined)
            self.assertNotIn(":5: person-name", joined)

    def test_ac5_cli_tracked_exemption_end_to_end(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            repo = root / "repo"
            repo.mkdir()
            _git(repo, "init", "-b", "main")
            (repo / "README.md").write_text("Base\n", encoding="utf-8")
            _git(repo, "add", "README.md")
            _git(repo, "commit", "-m", "chore: base")
            (repo / "README.md").write_text(
                "Base\nExempted with Ada Lovelace.\nUnexempted with Felix Ward.\n",
                encoding="utf-8",
            )
            _git(repo, "add", "README.md")
            _git(repo, "commit", "-m", "docs: add names")
            head_sha = _git(repo, "rev-parse", "HEAD").stdout.strip()

            digest = hashlib.sha256(cpr.normalize_text("Ada Lovelace").encode("utf-8")).hexdigest()
            modes_file = root / "modes.json"
            modes_data = json.loads((REPO_ROOT / "tests/public_scan_modes.json").read_text(encoding="utf-8"))
            modes_data["modes"]["identity"] = "off"
            modes_file.write_text(json.dumps(modes_data), encoding="utf-8")
            exemptions_file = root / "exemptions.json"
            exemptions_file.write_text(
                json.dumps(
                    {
                        "schema_version": 1,
                        "exemptions": [
                            {
                                "path": "README.md",
                                "rule": "person-name",
                                "digest": digest,
                                "reason": "Historical example",
                                "approved_by": "kit-team",
                                "expires": "2027-06-10",
                            }
                        ],
                    }
                ),
                encoding="utf-8",
            )
            analyzer = _write_script(root, "fake_analyzer.py", FAKE_ANALYZER_SCRIPT)
            proc = subprocess.run(
                [
                    sys.executable,
                    str(REPO_ROOT / "tests/check_public_release.py"),
                    "--root",
                    str(repo),
                    "--modes-file",
                    str(modes_file),
                    "--exemptions-file",
                    str(exemptions_file),
                    "--binary-exceptions-file",
                    str(REPO_ROOT / "tests/public_scan_binary_exceptions.json"),
                    "--identity-source",
                    "local",
                    "--commits",
                    head_sha,
                ],
                capture_output=True,
                text=True,
                check=False,
                env=_clean_env({"PUBLIC_SCAN_PERSON_NAME_CMD": f"{sys.executable} {analyzer}"}),
            )
            self.assertEqual(proc.returncode, 0, f"stdout={proc.stdout}\nstderr={proc.stderr}")
            self.assertIn("[applied]", proc.stdout)
            self.assertIn("README.md:3: person-name", proc.stdout)
            self.assertNotIn("README.md:2: person-name", proc.stdout)
            self.assertNotIn("Felix Ward", proc.stdout)
            self.assertNotIn("Ada Lovelace", proc.stdout)

    def test_ac1_pr_body_file_scans_prose_only(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            repo = Path(td) / "repo"
            repo.mkdir()
            _git(repo, "init", "-b", "main")
            pr_body = Path(td) / "pr-body.md"
            pr_body.write_text(
                "## Summary\n\nReviewed with Hannah Abbott before shipping.\n"
                "```bash\necho 'Ignored Code Block Name'\n```\n",
                encoding="utf-8",
            )
            analyzer = _write_script(Path(td), "fake_analyzer.py", FAKE_ANALYZER_SCRIPT)
            res = pn.run_person_name_check(
                repo,
                mode="warn",
                pr_body_file=pr_body,
                analyzer_cmd=[sys.executable, str(analyzer)],
                env=_clean_env(),
            )
            self.assertEqual(len(res.warnings), 1)
            self.assertIn(f"{pr_body}:3: person-name", res.warnings[0])
            self.assertNotIn("Hannah Abbott", res.warnings[0])

    def test_ac2_registry_pins_and_hash_verified_install_requirements(self) -> None:
        tools_toml = REPO_ROOT / "registry/tools.toml"
        pinned = pn.load_pinned_python_tools(tools_toml)
        for pkg in ("presidio-analyzer", "spacy", "en_core_web_sm"):
            self.assertIn(pkg, pinned)
            self.assertTrue(pinned[pkg]["source"].startswith("https://"))
            self.assertRegex(pinned[pkg]["sum"], r"^sha256:[0-9a-f]{64}$")
        self.assertNotIn("en_core_web_lg", pinned)
        reqs = pn.build_pinned_pip_requirements(tools_toml)
        self.assertIn("presidio-analyzer==", reqs)
        self.assertIn("spacy==", reqs)
        self.assertIn("en_core_web_sm @ https://", reqs)
        self.assertNotIn("en_core_web_lg", reqs)
        self.assertEqual(reqs.count("--hash=sha256:"), 3)

    def test_ac3_slow_missing_and_crashing_analyzers_degrade_cleanly(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            repo = Path(td) / "repo"
            repo.mkdir()
            _git(repo, "init", "-b", "main")
            (repo / "README.md").write_text("Hello\n", encoding="utf-8")
            _git(repo, "add", "README.md")
            _git(repo, "commit", "-m", "chore: base")
            (repo / "README.md").write_text("Hello\nMentioning Julian Mercer here.\n", encoding="utf-8")

            # 1. Slow analyzer exceeds budget
            slow = _write_script(Path(td), "slow.py", "import time; time.sleep(5)\n")
            start = time.monotonic()
            res_slow = pn.run_person_name_check(
                repo,
                mode="warn",
                budget_seconds=0.3,
                analyzer_cmd=[sys.executable, str(slow)],
                env=_clean_env(),
            )
            elapsed = time.monotonic() - start
            self.assertLess(elapsed, 2.5)
            self.assertEqual(res_slow.warnings, ())
            self.assertEqual(len(res_slow.notes), 1)
            self.assertIn("time budget", res_slow.notes[0])
            self.assertNotIn("Julian Mercer", res_slow.notes[0])

            # 2. Missing tools (exit 42)
            missing = _write_script(Path(td), "missing.py", "import sys; sys.exit(42)\n")
            res_missing = pn.run_person_name_check(
                repo,
                mode="warn",
                analyzer_cmd=[sys.executable, str(missing)],
                env=_clean_env(),
            )
            self.assertEqual(res_missing.warnings, ())
            self.assertEqual(len(res_missing.notes), 1)
            self.assertIn("not installed", res_missing.notes[0])
            self.assertNotIn("Julian Mercer", res_missing.notes[0])

            # 3. Crashing analyzer that echoes input to stderr must never leak text
            crash = _write_script(
                Path(td),
                "crash.py",
                "import sys; data = sys.stdin.read(); sys.stderr.write(data); sys.exit(7)\n",
            )
            res_crash = pn.run_person_name_check(
                repo,
                mode="warn",
                analyzer_cmd=[sys.executable, str(crash)],
                env=_clean_env(),
            )
            self.assertEqual(res_crash.warnings, ())
            self.assertEqual(len(res_crash.notes), 1)
            self.assertIn("exit 7", res_crash.notes[0])
            self.assertNotIn("Julian Mercer", res_crash.notes[0])

    def test_ac4_ci_environment_never_runs_analyzer(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            repo = Path(td) / "repo"
            repo.mkdir()
            _git(repo, "init", "-b", "main")
            (repo / "README.md").write_text("Initial\n", encoding="utf-8")
            _git(repo, "add", "README.md")
            _git(repo, "commit", "-m", "chore: base")
            (repo / "README.md").write_text("Initial\nAdded with Lydia Vance.\n", encoding="utf-8")

            marker = Path(td) / "ran.marker"
            spy = _write_script(
                Path(td),
                "spy.py",
                f"from pathlib import Path; Path({str(marker)!r}).write_text('RAN'); print('{{\"results\": []}}')\n",
            )
            for ci_var in ("CI", "GITHUB_ACTIONS", "GITLAB_CI"):
                res = pn.run_person_name_check(
                    repo,
                    mode="warn",
                    analyzer_cmd=[sys.executable, str(spy)],
                    env=_clean_env({ci_var: "true"}),
                )
                self.assertEqual(res.warnings, ())
                self.assertEqual(len(res.notes), 1)
                self.assertIn("CI environment detected", res.notes[0])
                self.assertFalse(marker.exists(), f"analyzer ran under {ci_var}=true")

    def test_ac5_modes_and_tracked_exemptions(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            # load_modes rejects person-name=block
            bad_modes = Path(td) / "modes.json"
            modes_data = json.loads((REPO_ROOT / "tests/public_scan_modes.json").read_text(encoding="utf-8"))
            modes_data["modes"]["person-name"] = "block"
            bad_modes.write_text(json.dumps(modes_data), encoding="utf-8")
            with self.assertRaises(cpr.ScanConfigError):
                cpr.load_modes(bad_modes)

            # mode=off prints mode=off note and skips analyzer
            repo = Path(td) / "repo"
            repo.mkdir()
            _git(repo, "init", "-b", "main")
            (repo / "README.md").write_text("Base\n", encoding="utf-8")
            _git(repo, "add", "README.md")
            _git(repo, "commit", "-m", "chore: base")
            (repo / "README.md").write_text(
                "Base\nExempted with Ada Lovelace.\nUnexempted with Felix Ward.\n",
                encoding="utf-8",
            )

            res_off = pn.run_person_name_check(repo, mode="off", env=_clean_env())
            self.assertEqual(res_off.warnings, ())
            self.assertIn("mode=off", res_off.notes[0])

            # Tracked TSK-007 exemption suppresses Ada Lovelace on README.md, keeps Felix Ward
            digest = hashlib.sha256(cpr.normalize_text("Ada Lovelace").encode("utf-8")).hexdigest()
            exemption = cpr.ExemptionRecord(
                path="README.md",
                rule="person-name",
                digest=digest,
                reason="Historical example",
                approved_by="kit-team",
                expires="2027-06-10",
            )
            analyzer = _write_script(Path(td), "fake_analyzer.py", FAKE_ANALYZER_SCRIPT)
            res_warn = pn.run_person_name_check(
                repo,
                mode="warn",
                exemptions=(exemption,),
                normalize_fn=cpr.normalize_text,
                analyzer_cmd=[sys.executable, str(analyzer)],
                env=_clean_env(),
            )
            self.assertEqual(len(res_warn.warnings), 1)
            self.assertIn("README.md:3: person-name", res_warn.warnings[0])
            self.assertIn(("README.md", "person-name", digest), res_warn.applied_exemptions)
            self.assertIn("mode=warn", res_warn.notes[0])

    def test_ac7_journey_pre_push_warns_and_push_completes(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            remote = root / "remote.git"
            repo = root / "repo"
            _git(root, "init", "--bare", str(remote))
            _git(root, "clone", str(remote), str(repo))
            _git(repo, "checkout", "-b", "feat/doc-note")

            # Install the real shipped pre-push hook, policy, discipline script, and scanner.
            for rel in (
                ".codeflow/git-hooks/pre-push",
                ".codeflow/policy.json",
                "scripts/check_git_discipline.py",
                "tests/check_public_release.py",
                "tests/public_scan_identity.py",
                "tests/public_scan_keyed.py",
                "tests/public_scan_person_names.py",
                "tests/public_scan_binary_exceptions.json",
            ):
                src = REPO_ROOT / rel
                dst = repo / rel
                dst.parent.mkdir(parents=True, exist_ok=True)
                dst.write_bytes(src.read_bytes())
                dst.chmod(src.stat().st_mode)

            # Configure modes (identity off for sandbox portability, person-name=warn) and empty exemptions.
            modes_data = json.loads((REPO_ROOT / "tests/public_scan_modes.json").read_text(encoding="utf-8"))
            modes_data["modes"]["identity"] = "off"
            (repo / "tests/public_scan_modes.json").write_text(json.dumps(modes_data), encoding="utf-8")
            (repo / "tests/public_scan_exemptions.json").write_text(
                json.dumps({"schema_version": 1, "exemptions": []}), encoding="utf-8"
            )
            # Minimal Makefile ci-check target that verifies pre-push passes PERSON_NAME_MODE=off
            # as a Make variable without leaking PUBLIC_SCAN_PERSON_NAME_MODE into unit tests.
            (repo / "Makefile").write_text(
                "PERSON_NAME_MODE ?= auto\n"
                "ci-check:\n"
                "\t@test \"$(PERSON_NAME_MODE)\" = \"off\"\n"
                "\t@test -z \"$$PUBLIC_SCAN_PERSON_NAME_MODE\"\n",
                encoding="utf-8",
            )
            (repo / "docs").mkdir()
            (repo / "docs/note.md").write_text("# Note\n\nInitial text.\n", encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "docs: add initial note")
            _git(repo, "push", "-u", "origin", "feat/doc-note")

            # Enable the shipped pre-push hook and add a commit naming a real-looking person.
            _git(repo, "config", "core.hooksPath", ".codeflow/git-hooks")
            (repo / "docs/note.md").write_text(
                "# Note\n\nInitial text.\nPaired with Evelyn Cross on the rollout.\n",
                encoding="utf-8",
            )
            _git(repo, "add", "docs/note.md")
            _git(repo, "commit", "-m", "docs: update rollout note")

            analyzer = _write_script(root, "fake_analyzer.py", FAKE_ANALYZER_SCRIPT)
            env = _clean_env(
                {
                    "PUBLIC_SCAN_PERSON_NAME_CMD": f"{sys.executable} {analyzer}",
                }
            )
            # Run a real git push through the shipped pre-push hook.
            push_res = _git(repo, "push", "origin", "feat/doc-note", env=env)
            combined = push_res.stdout + "\n" + push_res.stderr
            self.assertEqual(push_res.returncode, 0, combined)
            self.assertIn("docs/note.md:4: person-name", combined)
            self.assertNotIn("Evelyn Cross", combined)
            self.assertIn("person-name check (mode=warn", combined)

    def test_r2_regressions_budget_symlink_cquoted_unicode_and_filename_redaction(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)

            # 1. C-quoted Git path (filename containing a tab) + U+2028 LF-only line numbering
            diff_text = (
                'diff --git "a/docs/a\\tb.md" "b/docs/a\\tb.md"\n'
                '--- "a/docs/a\\tb.md"\n'
                '+++ "b/docs/a\\tb.md"\n'
                "@@ -1,0 +2,1 @@\n"
                "+Line two with Clara Vance.\n"
            )
            changed = pn._collect_changed_lines_from_diff(diff_text)
            self.assertEqual(changed, {"docs/a\tb.md": {2}})
            content = "Line one with\u2028unicode sep and Ignore Name.\nLine two with Clara Vance.\n"
            extracted = pn._extract_prose_lines_from_file("docs/a\tb.md", content, {2})
            self.assertEqual(len(extracted), 1)
            self.assertEqual(extracted[0].line, 2)
            self.assertIn("Clara Vance", extracted[0].text)

            # 2. In-process extraction honours deadline on huge Go files (many lines AND single long line)
            big_go = "// comment line\n" * 500_000
            start = time.monotonic()
            with self.assertRaises(pn._BudgetExceededError):
                pn._extract_prose_lines_from_file("big.go", big_go, {1}, deadline=time.monotonic() + 0.02)
            self.assertLess(time.monotonic() - start, 1.0)

            long_single_line = "x := " + ("a" * 4_000_000) + " // trailing comment\n"
            start_single = time.monotonic()
            with self.assertRaises(pn._BudgetExceededError):
                pn._extract_prose_lines_from_file(
                    "long.go", long_single_line, {1}, deadline=time.monotonic() + 0.01
                )
            self.assertLess(time.monotonic() - start_single, 1.0)

            escaped_line = 's := "' + (r'\"' * 2_000_000) + '" // trailing comment\n'
            start_esc = time.monotonic()
            with self.assertRaises(pn._BudgetExceededError):
                pn._extract_prose_lines_from_file(
                    "escaped.go", escaped_line, {1}, deadline=time.monotonic() + 0.01
                )
            self.assertLess(time.monotonic() - start_esc, 1.0)

            # 2b. Bare CR in commit scan does not shift Git line numbers
            cr_repo = root / "cr-repo"
            cr_repo.mkdir()
            _git(cr_repo, "init", "-b", "main")
            (cr_repo / "note.md").write_bytes(b"Unchanged\rwith bare CR and Ignore Name.\nLine two.\n")
            _git(cr_repo, "add", "note.md")
            _git(cr_repo, "commit", "-m", "chore: base with bare cr")
            (cr_repo / "note.md").write_bytes(
                b"Unchanged\rwith bare CR and Ignore Name.\nLine two with Clara Vance.\n"
            )
            _git(cr_repo, "add", "note.md")
            _git(cr_repo, "commit", "-m", "docs: edit line 2")
            cr_head = _git(cr_repo, "rev-parse", "HEAD").stdout.strip()
            cr_items = pn.extract_changed_prose_from_commits(cr_repo, [cr_head], deadline=time.monotonic() + 5.0)
            note_items = [it for it in cr_items if it.path == "note.md"]
            self.assertEqual(len(note_items), 1)
            self.assertEqual(note_items[0].line, 2)
            self.assertIn("Clara Vance", note_items[0].text)

            # 3. Worktree extraction refuses symlinks pointing outside checkout
            outside = root / "outside.md"
            outside.write_text("Secret external prose with Arthur Dent.\n", encoding="utf-8")
            repo = root / "repo"
            repo.mkdir()
            _git(repo, "init", "-b", "main")
            (repo / "README.md").write_text("Base\n", encoding="utf-8")
            _git(repo, "add", "README.md")
            _git(repo, "commit", "-m", "chore: base")
            link = repo / "leak.md"
            link.symlink_to(outside)
            _git(repo, "add", "leak.md")
            analyzer = _write_script(root, "fake_analyzer.py", FAKE_ANALYZER_SCRIPT)
            res_link = pn.run_person_name_check(
                repo,
                mode="warn",
                analyzer_cmd=[sys.executable, str(analyzer)],
                env=_clean_env(),
            )
            self.assertEqual(res_link.warnings, ())

            # 4. Warning path containing a matched person name is redacted across ALL lines of that path
            (repo / "docs").mkdir()
            named_file = repo / "docs/Example Person.md"
            named_file.write_text(
                "Reviewed with Example Person today.\nFollow up with Clara Vance tomorrow.\n",
                encoding="utf-8",
            )
            _git(repo, "add", "docs/Example Person.md")
            res_name = pn.run_person_name_check(
                repo,
                mode="warn",
                format_path_fn=cpr.display_path,
                analyzer_cmd=[sys.executable, str(analyzer)],
                env=_clean_env(),
            )
            self.assertEqual(len(res_name.warnings), 2)
            for w in res_name.warnings:
                self.assertNotIn("Example Person", w)
                self.assertIn("<redacted-", w)


if __name__ == "__main__":
    unittest.main()
