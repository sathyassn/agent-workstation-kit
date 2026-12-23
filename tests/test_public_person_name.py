#!/usr/bin/env python3
"""Unit, integration, and journey tests for the local person-name warning (TSK-050)."""

from __future__ import annotations

import hashlib
import importlib.util
import json
import os
import shlex
import shutil
import stat
import subprocess
import sys
import tempfile
import time
import types
import unittest
import zipfile
from pathlib import Path
from unittest import mock

import scan_deadline


ROOT = Path(__file__).resolve().parents[1]


def _load_module(name: str, rel_path: str):
    tests_dir = str(ROOT / "tests")
    if tests_dir not in sys.path:
        sys.path.insert(0, tests_dir)
    spec = importlib.util.spec_from_file_location(name, ROOT / rel_path)
    assert spec and spec.loader
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


scan = _load_module("check_public_release_person_name_test", "tests/check_public_release.py")
person_name = _load_module("public_scan_person_name_test", "tests/public_scan_person_name.py")
repo_check = _load_module("check_repository_person_name_test", "tests/check_repository.py")


# Synthetic real-looking person names assembled from parts so this test file
# never contains a literal unsplit name.
SAMPLE_NAME_A = "Clar" + "a " + "Vanc" + "e"
SAMPLE_NAME_B = "Henr" + "ik " + "Lindh" + "olm"
SAMPLE_NAME_C = "Mire" + "ille " + "Duro" + "c"
SAMPLE_NAME_ACCENTED = "Ren\u00e9" + "e " + "D\u00e9la" + "croix"


def _git(cwd: Path, *args: str, env: dict[str, str] | None = None) -> subprocess.CompletedProcess[str]:
    run_env = os.environ.copy() if env is None else dict(env)
    run_env.setdefault("GIT_AUTHOR_NAME", "Example Author")
    run_env.setdefault("GIT_AUTHOR_EMAIL", "author@example.com")
    run_env.setdefault("GIT_COMMITTER_NAME", "Example Committer")
    run_env.setdefault("GIT_COMMITTER_EMAIL", "committer@example.com")
    return subprocess.run(
        ["git", *args],
        cwd=cwd,
        env=run_env,
        capture_output=True,
        text=True,
        check=True,
    )


def _clean_local_env(extra: dict[str, str] | None = None) -> dict[str, str]:
    """Return an environment with all CI and host Python leakage variables cleared."""
    env = os.environ.copy()
    for key in person_name.CI_ENV_VARS:
        env.pop(key, None)
    for key in (
        person_name.MODE_ENV_VAR,
        person_name.BUDGET_ENV_VAR,
        person_name.PYTHON_ENV_VAR,
        person_name.PR_BODY_ENV_VAR,
        "PYTHONPATH",
        "PYTHONUSERBASE",
        "PYTHONSTARTUP",
    ):
        env.pop(key, None)
    if extra:
        env.update(extra)
    return env


def _make_isolated_python(tmp_path: Path, name: str = "isolated-python.sh") -> Path:
    """Create a Python launcher using `-S` so host site-packages cannot leak into tests."""
    wrapper = tmp_path / name
    wrapper.write_text(
        "#!/bin/sh\n"
        f"exec {shlex.quote(sys.executable)} -S \"$@\"\n",
        encoding="utf-8",
    )
    os.chmod(wrapper, 0o755)
    return wrapper


def _install_fake_nlp_site(
    site_dir: Path,
    *,
    names_to_detect: tuple[str, ...] = (SAMPLE_NAME_A, SAMPLE_NAME_B, SAMPLE_NAME_C),
    sleep_seconds: float = 0.0,
    crash_mode: str | None = None,
    include_model: bool = True,
    marker_file: Path | None = None,
) -> Path:
    """Create fake presidio_analyzer, spacy, and en_core_web_sm packages on disk."""
    site_dir.mkdir(parents=True, exist_ok=True)

    presidio_pkg = site_dir / "presidio_analyzer"
    presidio_pkg.mkdir(parents=True, exist_ok=True)
    names_json = json.dumps(list(names_to_detect))
    marker_repr = repr(str(marker_file)) if marker_file is not None else "None"

    (presidio_pkg / "nlp_engine.py").write_text(
        "class NlpEngineProvider:\n"
        "    def __init__(self, nlp_configuration=None):\n"
        "        self.nlp_configuration = nlp_configuration\n"
        "    def create_engine(self):\n"
        "        return {'config': self.nlp_configuration}\n",
        encoding="utf-8",
    )

    (presidio_pkg / "__init__.py").write_text(
        "import os, time\n"
        "from pathlib import Path\n"
        f"NAMES = {names_json}\n"
        f"SLEEP_SECONDS = {sleep_seconds!r}\n"
        f"CRASH_MODE = {crash_mode!r}\n"
        f"MARKER = {marker_repr}\n"
        "class RecognizerResult:\n"
        "    def __init__(self, entity_type, start, end, score=0.85):\n"
        "        self.entity_type = entity_type\n"
        "        self.start = start\n"
        "        self.end = end\n"
        "        self.score = score\n"
        "class AnalyzerEngine:\n"
        "    def __init__(self, nlp_engine=None, supported_languages=None):\n"
        "        self.nlp_engine = nlp_engine\n"
        "        self.supported_languages = supported_languages\n"
        "        if MARKER is not None:\n"
        "            with open(MARKER, 'a', encoding='utf-8') as _mf:\n"
        "                _mf.write('ran\\n')\n"
        "    def analyze(self, text, entities=None, language='en'):\n"
        "        if SLEEP_SECONDS:\n"
        "            time.sleep(SLEEP_SECONDS)\n"
        "        if CRASH_MODE == 'exception':\n"
        "            raise RuntimeError('crash leaking text: ' + text)\n"
        "        if CRASH_MODE == 'hard_exit':\n"
        "            os._exit(139)\n"
        "        hits = []\n"
        "        for name in NAMES:\n"
        "            idx = text.find(name)\n"
        "            if idx != -1:\n"
        "                hits.append(RecognizerResult('PERSON', idx, idx + len(name)))\n"
        "        return hits\n",
        encoding="utf-8",
    )

    (site_dir / "spacy.py").write_text("__version__ = '3.8.18'\n", encoding="utf-8")
    if include_model:
        (site_dir / "en_core_web_sm.py").write_text("__version__ = '3.8.0'\n", encoding="utf-8")
    return site_dir


def _build_minimal_wheel(dest_dir: Path, dist_name: str, module_name: str, version: str) -> tuple[Path, str]:
    """Create a minimal pure-Python wheel on disk and return (path, sha256)."""
    wheel_name = f"{dist_name.replace('-', '_')}-{version}-py3-none-any.whl"
    wheel_path = dest_dir / wheel_name
    dist_info = f"{dist_name.replace('-', '_')}-{version}.dist-info"
    with zipfile.ZipFile(wheel_path, "w") as zf:
        zf.writestr(f"{module_name}/__init__.py", f"__version__ = {version!r}\n")
        zf.writestr(
            f"{dist_info}/METADATA",
            f"Metadata-Version: 2.1\nName: {dist_name}\nVersion: {version}\n",
        )
        zf.writestr(
            f"{dist_info}/WHEEL",
            "Wheel-Version: 1.0\nGenerator: test\nRoot-Is-Purelib: true\nTag: py3-none-any\n",
        )
        zf.writestr(f"{dist_info}/RECORD", "")
    digest = hashlib.sha256(wheel_path.read_bytes()).hexdigest()
    return wheel_path, digest


def _init_scan_repo(root: Path, *, modes: dict[str, str] | None = None, exemptions: list[dict[str, str]] | None = None) -> None:
    """Create a minimal git repo with the public-safety scanner and configs."""
    _git(root, "init", "-b", "main")
    _git(root, "config", "user.name", "Example Author")
    _git(root, "config", "user.email", "author@example.com")
    for rel in scan.REQUIRED:
        path = root / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        path.touch()
    for helper in (
        "tests/check_public_release.py",
        "tests/public_scan_identity.py",
        "tests/public_scan_keyed.py",
        "tests/public_scan_person_name.py",
    ):
        shutil.copyfile(ROOT / helper, root / helper)
    (root / "VERSION").write_text("0.2.0-rc.7\n", encoding="utf-8")
    (root / "README.md").write_text("Version 0.2.0-rc.7\n", encoding="utf-8")
    (root / "CHANGELOG.md").write_text(
        "# Changelog\n\n## [Unreleased]\n\nPlanned as release 0.2.0-rc.7.\n",
        encoding="utf-8",
    )
    (root / "templates/private-fleet/kit.lock").write_text("0.2.0-rc.7\n", encoding="utf-8")
    (root / ".github/dependabot.yml").write_text("".join(scan.DEPENDABOT_COMMIT_POLICY), encoding="utf-8")
    (root / "tests/public_scan_modes.json").write_text(
        json.dumps({"schema_version": 1, "modes": dict(scan.DEFAULT_MODES if modes is None else modes)}) + "\n",
        encoding="utf-8",
    )
    (root / "tests/public_scan_exemptions.json").write_text(
        json.dumps({"schema_version": 1, "exemptions": list(exemptions or ())}) + "\n",
        encoding="utf-8",
    )
    (root / "tests/public_scan_binary_exceptions.json").write_text(
        json.dumps({"schema_version": 1, "binary": []}) + "\n",
        encoding="utf-8",
    )
    _git(root, "add", ".")
    _git(root, "commit", "-m", "chore: initial fixture")


class PersonNameRegistryAndInstallTests(unittest.TestCase):
    """AC-2: pinned presidio-analyzer, spacy, en_core_web_sm in registry/tools.toml and install test."""

    def test_registry_pins_presidio_spacy_and_sm_model_never_lg(self) -> None:
        pinned = person_name.load_pinned_tools(ROOT)
        self.assertEqual(set(pinned.keys()), {"presidio-analyzer", "spacy", "en-core-web-sm"})
        self.assertEqual(pinned["presidio-analyzer"].package, "presidio-analyzer")
        self.assertEqual(pinned["spacy"].package, "spacy")
        self.assertEqual(pinned["en-core-web-sm"].package, "en_core_web_sm")
        self.assertEqual(person_name.DEFAULT_SPACY_MODEL, "en_core_web_sm")
        self.assertNotEqual(person_name.DEFAULT_SPACY_MODEL, "en_core_web_lg")
        for tool in pinned.values():
            self.assertRegex(tool.sha256, r"^[0-9a-f]{64}$")
            self.assertTrue(tool.source.startswith("https://"))
            self.assertEqual(tool.licence, "MIT")

    def test_builder_configures_en_core_web_sm_never_lg(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            site = _install_fake_nlp_site(Path(tmp) / "site")
            saved = {
                mod_name: sys.modules.pop(mod_name, None)
                for mod_name in ("presidio_analyzer", "presidio_analyzer.nlp_engine")
            }
            sys.path.insert(0, str(site))
            try:
                engine = person_name.build_presidio_analyzer()
                models = engine.nlp_engine["config"]["models"]
                self.assertEqual(models, [{"lang_code": "en", "model_name": "en_core_web_sm"}])
            finally:
                sys.path.remove(str(site))
                for mod_name, original in saved.items():
                    if original is None:
                        sys.modules.pop(mod_name, None)
                    else:
                        sys.modules[mod_name] = original

    def test_checksum_verified_install_succeeds_and_rejects_tampered_artifact(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            wheels_dir = tmp_path / "wheels"
            wheels_dir.mkdir()
            w_presidio, h_presidio = _build_minimal_wheel(wheels_dir, "presidio-analyzer", "presidio_analyzer", "2.2.366")
            w_spacy, h_spacy = _build_minimal_wheel(wheels_dir, "spacy", "spacy", "3.8.18")
            w_model, h_model = _build_minimal_wheel(wheels_dir, "en_core_web_sm", "en_core_web_sm", "3.8.0")

            fake_root = tmp_path / "repo"
            (fake_root / "registry").mkdir(parents=True)
            (fake_root / "registry/tools.toml").write_text(
                "schema_version = 1\n\n"
                "[[tool]]\n"
                'id = "presidio-analyzer"\nkind = "python-package"\npackage = "presidio-analyzer"\n'
                f'version = "2.2.366"\nsum = "sha256:{h_presidio}"\n'
                'source = "https://example.invalid/presidio.whl"\nlicence = "MIT"\n'
                'last_review = "2026-12-09"\nnext_review = "2027-06-09"\npurpose = "test"\n\n'
                "[[tool]]\n"
                'id = "spacy"\nkind = "python-package"\npackage = "spacy"\n'
                f'version = "3.8.18"\nsum = "sha256:{h_spacy}"\n'
                'source = "https://example.invalid/spacy.whl"\nlicence = "MIT"\n'
                'last_review = "2026-12-09"\nnext_review = "2027-06-09"\npurpose = "test"\n\n'
                "[[tool]]\n"
                'id = "en-core-web-sm"\nkind = "python-package"\npackage = "en_core_web_sm"\n'
                f'version = "3.8.0"\nsum = "sha256:{h_model}"\n'
                'source = "https://example.invalid/en_core_web_sm.whl"\nlicence = "MIT"\n'
                'last_review = "2026-12-09"\nnext_review = "2027-06-09"\npurpose = "test"\n',
                encoding="utf-8",
            )

            artifacts = {
                "presidio-analyzer": w_presidio,
                "spacy": w_spacy,
                "en-core-web-sm": w_model,
            }
            target_dir = tmp_path / "installed"
            installed = person_name.install_pinned_artifacts(fake_root, artifacts, target_dir)
            self.assertEqual(len(installed), 3)
            self.assertTrue((target_dir / "presidio_analyzer/__init__.py").is_file())
            self.assertTrue((target_dir / "spacy/__init__.py").is_file())
            self.assertTrue((target_dir / "en_core_web_sm/__init__.py").is_file())

            # Tampering with one artifact fails closed before pip runs.
            w_model.write_bytes(w_model.read_bytes() + b"tampered")
            with self.assertRaisesRegex(ValueError, "checksum mismatch"):
                person_name.install_pinned_artifacts(fake_root, artifacts, tmp_path / "installed-bad")


class PersonNameChangedProseTests(unittest.TestCase):
    """AC-1: changed prose only (docs, comments, commit message, PR body), redacted, never fails."""

    def test_scans_only_changed_prose_lines_not_unchanged_code_or_data(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            repo.mkdir()
            _init_scan_repo(repo)
            site = _install_fake_nlp_site(tmp_path / "site")

            # Seed pre-existing files with unchanged person names.
            (repo / "docs").mkdir(exist_ok=True)
            (repo / "docs/notes.md").write_text(
                f"Unchanged line mentioning {SAMPLE_NAME_A}.\n"
                "Second clean line.\n"
                "```python\n"
                "# code fence placeholder\n"
                "```\n",
                encoding="utf-8",
            )
            (repo / "docs/plain.txt").write_text(
                f"Unchanged text line for {SAMPLE_NAME_A}.\n",
                encoding="utf-8",
            )
            (repo / "app.py").write_text(
                f"# Unchanged comment mentioning {SAMPLE_NAME_A}\n"
                "value = 1\n",
                encoding="utf-8",
            )
            (repo / "main.go").write_text("package main\n", encoding="utf-8")
            (repo / "data.json").write_text('{"k": "v"}\n', encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "chore: seed baseline files")

            # Now make a new commit changing prose, comments, code, fence, and data.
            (repo / "docs/notes.md").write_text(
                f"Unchanged line mentioning {SAMPLE_NAME_A}.\n"
                f"Changed doc sentence mentioning {SAMPLE_NAME_B}.\n"
                "```python\n"
                f"user = '{SAMPLE_NAME_C}'\n"
                "```\n",
                encoding="utf-8",
            )
            (repo / "docs/plain.txt").write_text(
                f"Unchanged text line for {SAMPLE_NAME_A}.\n"
                f"Added plain prose about {SAMPLE_NAME_B}.\n",
                encoding="utf-8",
            )
            (repo / "app.py").write_text(
                f"# Unchanged comment mentioning {SAMPLE_NAME_A}\n"
                f"code_only = '{SAMPLE_NAME_C}'\n"
                f"x = 2  # Changed comment for {SAMPLE_NAME_B}\n",
                encoding="utf-8",
            )
            (repo / "main.go").write_text(
                "package main\n"
                f"// Go comment about {SAMPLE_NAME_B}\n"
                f'const s = "{SAMPLE_NAME_C}"\n',
                encoding="utf-8",
            )
            (repo / "data.json").write_text(
                json.dumps({"owner": SAMPLE_NAME_C}) + "\n",
                encoding="utf-8",
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", f"docs: update notes with {SAMPLE_NAME_B}")
            head_sha = _git(repo, "rev-parse", "HEAD").stdout.strip()

            pr_body = tmp_path / "pr_body.md"
            pr_body.write_text(
                "## Summary\n\n"
                f"Reviewed with {SAMPLE_NAME_B} before opening.\n"
                "```text\n"
                f"{SAMPLE_NAME_C}\n"
                "```\n",
                encoding="utf-8",
            )

            env = _clean_local_env(
                {
                    "PYTHONPATH": str(site),
                    person_name.PYTHON_ENV_VAR: str(_make_isolated_python(tmp_path)),
                }
            )
            result = person_name.run_person_name_check(
                repo,
                configured_mode="warn",
                commits=[head_sha],
                pr_body_file=pr_body,
                env=env,
            )

            self.assertTrue(result.ran_analyzer)
            warnings = set(result.warnings)
            # Changed prose lines MUST warn:
            self.assertIn("docs/notes.md:2: matched rule 'person-name'", warnings)
            self.assertIn("docs/plain.txt:2: matched rule 'person-name'", warnings)
            self.assertIn("app.py:3: matched rule 'person-name'", warnings)
            self.assertIn("main.go:2: matched rule 'person-name'", warnings)
            self.assertIn(f"commit:{head_sha[:12]}:message:1: matched rule 'person-name'", warnings)
            self.assertIn("pr-body:3: matched rule 'person-name'", warnings)

            # Unchanged lines, code lines, fenced code blocks, and data files MUST NOT warn:
            self.assertNotIn("docs/notes.md:1: matched rule 'person-name'", warnings)
            self.assertNotIn("docs/notes.md:4: matched rule 'person-name'", warnings)
            self.assertNotIn("docs/plain.txt:1: matched rule 'person-name'", warnings)
            self.assertNotIn("app.py:1: matched rule 'person-name'", warnings)
            self.assertNotIn("app.py:2: matched rule 'person-name'", warnings)
            self.assertNotIn("main.go:3: matched rule 'person-name'", warnings)
            self.assertFalse(any("data.json" in w for w in warnings), warnings)
            self.assertNotIn("pr-body:5: matched rule 'person-name'", warnings)

            # Never leak matched names in warnings or notes:
            combined = "\n".join((*result.warnings, *result.notes))
            for name in (SAMPLE_NAME_A, SAMPLE_NAME_B, SAMPLE_NAME_C):
                self.assertNotIn(name, combined)


    def test_markdown_line_starting_with_plus_plus_space_not_mistaken_for_diff_header(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            repo.mkdir()
            _init_scan_repo(repo)
            site = _install_fake_nlp_site(tmp_path / "site")

            (repo / "docs").mkdir(exist_ok=True)
            (repo / "docs/plus.md").write_text(
                f"++ note for {SAMPLE_NAME_A}\n"
                f"Following line mentioning {SAMPLE_NAME_B}.\n",
                encoding="utf-8",
            )
            _git(repo, "add", "docs/plus.md")
            _git(repo, "commit", "-m", "docs: add plus-prefixed markdown lines")
            sha = _git(repo, "rev-parse", "HEAD").stdout.strip()

            env = _clean_local_env(
                {
                    "PYTHONPATH": str(site),
                    person_name.PYTHON_ENV_VAR: str(_make_isolated_python(tmp_path)),
                }
            )
            result = person_name.run_person_name_check(
                repo,
                configured_mode="warn",
                commits=[sha],
                env=env,
            )
            self.assertTrue(result.ran_analyzer)
            warnings = set(result.warnings)
            self.assertIn("docs/plus.md:1: matched rule 'person-name'", warnings)
            self.assertIn("docs/plus.md:2: matched rule 'person-name'", warnings)

    def test_python_multiline_string_with_hash_not_treated_as_comment(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            repo.mkdir()
            _init_scan_repo(repo)
            site = _install_fake_nlp_site(tmp_path / "site")

            (repo / "script.py").write_text(
                'TEMPLATE = """\n'
                f"# Not a comment: {SAMPLE_NAME_C}\n"
                '"""\n'
                f"# Real comment about {SAMPLE_NAME_B}\n",
                encoding="utf-8",
            )
            _git(repo, "add", "script.py")
            _git(repo, "commit", "-m", "chore: add multiline string fixture")
            sha = _git(repo, "rev-parse", "HEAD").stdout.strip()

            env = _clean_local_env(
                {
                    "PYTHONPATH": str(site),
                    person_name.PYTHON_ENV_VAR: str(_make_isolated_python(tmp_path)),
                }
            )
            result = person_name.run_person_name_check(
                repo,
                configured_mode="warn",
                commits=[sha],
                env=env,
            )
            self.assertTrue(result.ran_analyzer)
            warnings = set(result.warnings)
            self.assertNotIn("script.py:2: matched rule 'person-name'", warnings)
            self.assertIn("script.py:4: matched rule 'person-name'", warnings)

    def test_filenames_with_spaces_and_quoted_paths_are_scanned_accurately(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            repo.mkdir()
            _init_scan_repo(repo)
            isolated_py = _make_isolated_python(tmp_path)
            site = _install_fake_nlp_site(tmp_path / "site")

            (repo / "docs").mkdir(exist_ok=True)
            (repo / "docs/team notes.md").write_text(
                f"Meeting summary with {SAMPLE_NAME_A}.\n"
                "```text\n"
                f"Fenced code naming {SAMPLE_NAME_C}.\n"
                "```\n",
                encoding="utf-8",
            )
            (repo / "docs/caf\u00e9 notes.md").write_text(
                f"Follow up with {SAMPLE_NAME_B}.\n",
                encoding="utf-8",
            )
            (repo / "src").mkdir(exist_ok=True)
            (repo / "src/my script.py").write_text(
                f"code_only = '{SAMPLE_NAME_C}'\n"
                f"# Comment naming {SAMPLE_NAME_A}\n",
                encoding="utf-8",
            )
            (repo / "pkg").mkdir(exist_ok=True)
            (repo / "pkg/my file.go").write_text(
                "package pkg\n"
                f"// Go comment naming {SAMPLE_NAME_B}\n"
                f'const codeVal = "{SAMPLE_NAME_C}"\n',
                encoding="utf-8",
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "docs: add files with spaces")
            sha = _git(repo, "rev-parse", "HEAD").stdout.strip()

            env = _clean_local_env(
                {
                    "PYTHONPATH": str(site),
                    person_name.PYTHON_ENV_VAR: str(isolated_py),
                }
            )
            result = person_name.run_person_name_check(
                repo,
                configured_mode="warn",
                commits=[sha],
                env=env,
            )
            self.assertTrue(result.ran_analyzer)
            warnings = set(result.warnings)
            self.assertIn("docs/team notes.md:1: matched rule 'person-name'", warnings)
            self.assertNotIn("docs/team notes.md:3: matched rule 'person-name'", warnings)
            self.assertIn("docs/caf\u00e9 notes.md:1: matched rule 'person-name'", warnings)
            self.assertIn("src/my script.py:2: matched rule 'person-name'", warnings)
            self.assertNotIn("src/my script.py:1: matched rule 'person-name'", warnings)
            self.assertIn("pkg/my file.go:2: matched rule 'person-name'", warnings)
            self.assertNotIn("pkg/my file.go:3: matched rule 'person-name'", warnings)
            self.assertFalse(any("\t" in w for w in warnings), warnings)

    def test_multiline_raw_strings_do_not_leak_code_into_comment_lexer(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            repo.mkdir()
            _init_scan_repo(repo)
            isolated_py = _make_isolated_python(tmp_path)
            site = _install_fake_nlp_site(tmp_path / "site")

            (repo / "raw.go").write_text(
                "package main\n"
                "const tmpl = `\n"
                f"// Fake line comment inside raw string: {SAMPLE_NAME_A}\n"
                f"/* Fake block comment inside raw string: {SAMPLE_NAME_B}\n"
                f"C:\\path\\` // Real comment after Go raw string: {SAMPLE_NAME_C}\n"
                f"const afterCode = \"{SAMPLE_NAME_A}\"\n"
                f"// Real comment on following line: {SAMPLE_NAME_B}\n",
                encoding="utf-8",
            )
            (repo / "tmpl.js").write_text(
                "const msg = `\n"
                f"escaped \\` // Still inside JS template literal: {SAMPLE_NAME_A}\n"
                f"/* Still inside JS template literal: {SAMPLE_NAME_B}\n"
                f"end`; // Real JS comment: {SAMPLE_NAME_C}\n",
                encoding="utf-8",
            )
            _git(repo, "add", "raw.go", "tmpl.js")
            _git(repo, "commit", "-m", "chore: add multiline raw string fixtures")
            sha = _git(repo, "rev-parse", "HEAD").stdout.strip()

            env = _clean_local_env(
                {
                    "PYTHONPATH": str(site),
                    person_name.PYTHON_ENV_VAR: str(isolated_py),
                }
            )
            result = person_name.run_person_name_check(
                repo,
                configured_mode="warn",
                commits=[sha],
                env=env,
            )
            self.assertTrue(result.ran_analyzer)
            warnings = set(result.warnings)
            # Inside Go raw string and regular code lines: MUST NOT warn.
            self.assertNotIn("raw.go:3: matched rule 'person-name'", warnings)
            self.assertNotIn("raw.go:4: matched rule 'person-name'", warnings)
            self.assertNotIn("raw.go:6: matched rule 'person-name'", warnings)
            # Real comments after closing backtick: MUST warn.
            self.assertIn("raw.go:5: matched rule 'person-name'", warnings)
            self.assertIn("raw.go:7: matched rule 'person-name'", warnings)
            # Inside JS template literal (including escaped backtick): MUST NOT warn.
            self.assertNotIn("tmpl.js:2: matched rule 'person-name'", warnings)
            self.assertNotIn("tmpl.js:3: matched rule 'person-name'", warnings)
            # Real JS comment after closing backtick: MUST warn.
            self.assertIn("tmpl.js:4: matched rule 'person-name'", warnings)


class PersonNameBudgetFailureAndCITests(unittest.TestCase):
    """AC-3 & AC-4: time budget, absent tools, crashing analyzer, and CI hard disable."""

    def _make_single_doc_commit(self, repo: Path) -> str:
        _init_scan_repo(repo)
        (repo / "docs").mkdir(exist_ok=True)
        (repo / "docs/story.md").write_text(
            f"Prepared with {SAMPLE_NAME_A} for review.\n",
            encoding="utf-8",
        )
        _git(repo, "add", "docs/story.md")
        _git(repo, "commit", "-m", "docs: add story")
        return _git(repo, "rev-parse", "HEAD").stdout.strip()

    def test_non_finite_budgets_are_rejected_and_return_single_skip_note(self) -> None:
        for bad_value in (float("inf"), float("-inf"), float("nan"), 0.0, -1.0):
            with self.subTest(bad_value=bad_value):
                with self.assertRaises(ValueError):
                    person_name.resolve_budget(cli_budget=bad_value)
        for bad_env in ("inf", "-inf", "nan", "0", "-2.5", "not-a-number"):
            with self.subTest(bad_env=bad_env):
                with self.assertRaises(ValueError):
                    person_name.resolve_budget(env={person_name.BUDGET_ENV_VAR: bad_env})

        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            repo.mkdir()
            sha = self._make_single_doc_commit(repo)
            env = _clean_local_env({person_name.BUDGET_ENV_VAR: "inf"})
            result = person_name.run_person_name_check(
                repo,
                configured_mode="warn",
                commits=[sha],
                env=env,
            )
            self.assertFalse(result.ran_analyzer)
            self.assertEqual(result.warnings, ())
            skip_notes = [n for n in result.notes if n.startswith("Person-name check skipped:")]
            self.assertEqual(len(skip_notes), 1)
            self.assertIn("invalid time budget", skip_notes[0])

    def test_deadline_bounds_prose_extraction_before_worker_launches(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            repo.mkdir()
            sha = self._make_single_doc_commit(repo)
            marker = tmp_path / "analyzer.ran"
            site = _install_fake_nlp_site(tmp_path / "site", marker_file=marker)

            def slow_git(*_args, **_kwargs):
                time.sleep(0.25)
                raise person_name._BudgetExceededError()

            env = _clean_local_env(
                {
                    "PYTHONPATH": str(site),
                    person_name.PYTHON_ENV_VAR: str(_make_isolated_python(tmp_path)),
                }
            )
            original_git_text = person_name._git_text
            person_name._git_text = slow_git
            try:
                start = time.monotonic()
                result = person_name.run_person_name_check(
                    repo,
                    configured_mode="warn",
                    commits=[sha],
                    budget_seconds=0.2,
                    env=env,
                )
                elapsed = time.monotonic() - start
            finally:
                person_name._git_text = original_git_text

            # The missing marker shows that the analyzer never started.
            print(f"budget 0.2 s, slow git: the check took {elapsed:.2f} s", flush=True)
            self.assertFalse(marker.exists())
            skip_notes = [n for n in result.notes if n.startswith("Person-name check skipped:")]
            self.assertEqual(len(skip_notes), 1)
            self.assertIn("time budget", skip_notes[0])

    def test_slow_display_path_exceeding_budget_returns_single_skip_note(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            repo.mkdir()
            sha = self._make_single_doc_commit(repo)

            def fast_worker(items, **_kwargs):
                for idx, item in enumerate(items):
                    if item.path == "docs/story.md":
                        return "ok", [(idx, [person_name.person_name_digest(SAMPLE_NAME_A)])], ""
                return "ok", [], ""

            calls: list[str] = []
            skipped_ahead = [0.0]

            def slow_display_path(path: str) -> str:
                # Move the clock past the budget instead of sleeping, so a slow
                # machine cannot spend the budget before this call.
                calls.append(path)
                skipped_ahead[0] += 120.0
                return path

            clock = types.SimpleNamespace(monotonic=lambda: time.monotonic() + skipped_ahead[0])
            env = _clean_local_env()
            with mock.patch.object(person_name, "time", clock):
                result = person_name.run_person_name_check(
                    repo,
                    configured_mode="warn",
                    commits=[sha],
                    budget_seconds=60.0,
                    env=env,
                    display_path_fn=slow_display_path,
                    worker_runner=fast_worker,
                )
            self.assertEqual(len(calls), 1)
            self.assertEqual(result.warnings, ())
            skip_notes = [n for n in result.notes if n.startswith("Person-name check skipped:")]
            self.assertEqual(len(skip_notes), 1)
            self.assertIn("time budget", skip_notes[0])

    def test_over_budget_slow_analyzer_skips_promptly_with_one_note(self) -> None:
        self.assertEqual(person_name.DEFAULT_TIME_BUDGET_SECONDS, 2.5)
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            repo.mkdir()
            sha = self._make_single_doc_commit(repo)
            site = _install_fake_nlp_site(tmp_path / "site", sleep_seconds=600.0)

            env = _clean_local_env(
                {
                    "PYTHONPATH": str(site),
                    person_name.PYTHON_ENV_VAR: str(_make_isolated_python(tmp_path)),
                }
            )

            def over_budget_check() -> None:
                start = time.monotonic()
                result = person_name.run_person_name_check(
                    repo,
                    configured_mode="warn",
                    commits=[sha],
                    budget_seconds=0.3,
                    env=env,
                )
                elapsed = time.monotonic() - start
                print(f"budget 0.3 s, analyzer sleeps 600 s: the check took {elapsed:.2f} s", flush=True)
                self.assertEqual(result.warnings, ())
                skip_notes = [n for n in result.notes if n.startswith("Person-name check skipped:")]
                self.assertEqual(len(skip_notes), 1)
                self.assertIn("time budget", skip_notes[0])
                self.assertNotIn(SAMPLE_NAME_A, "\n".join(result.notes))

            # A check that waited for the analyzer would still be running here.
            scan_deadline.assert_finishes(self, "over-budget check", over_budget_check, seconds=120.0)

    def test_missing_tools_prints_one_note_and_continues(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            repo.mkdir()
            sha = self._make_single_doc_commit(repo)
            isolated_py = _make_isolated_python(tmp_path)

            # Confirm the isolated launcher excludes host site-packages even if
            # the host Python has presidio_analyzer, spacy, or en_core_web_sm installed.
            probe = subprocess.run(
                [
                    str(isolated_py),
                    "-B",
                    "-c",
                    "import json, sys; print(json.dumps(sys.path))",
                ],
                env=_clean_local_env(),
                capture_output=True,
                text=True,
                check=True,
            )
            isolated_paths = json.loads(probe.stdout)
            self.assertFalse(
                any("site-packages" in entry or "dist-packages" in entry for entry in isolated_paths),
                isolated_paths,
            )

            # Case 1: no presidio/spacy/model installed (isolated interpreter + empty site).
            env = _clean_local_env({"PYTHONPATH": str(tmp_path / "empty-site")})
            result = person_name.run_person_name_check(
                repo,
                configured_mode="warn",
                commits=[sha],
                python_executable=str(isolated_py),
                env=env,
            )
            self.assertEqual(result.warnings, ())
            skip_notes = [n for n in result.notes if n.startswith("Person-name check skipped:")]
            self.assertEqual(len(skip_notes), 1)
            self.assertIn("not installed", skip_notes[0])

            # Case 2: presidio + spacy installed, en_core_web_sm missing (isolated from host model).
            site_no_model = _install_fake_nlp_site(tmp_path / "site-no-model", include_model=False)
            env2 = _clean_local_env({"PYTHONPATH": str(site_no_model)})
            result2 = person_name.run_person_name_check(
                repo,
                configured_mode="warn",
                commits=[sha],
                python_executable=str(isolated_py),
                env=env2,
            )
            self.assertEqual(result2.warnings, ())
            skip_notes2 = [n for n in result2.notes if n.startswith("Person-name check skipped:")]
            self.assertEqual(len(skip_notes2), 1)
            self.assertIn("en_core_web_sm", skip_notes2[0])

    def test_parsers_enforce_explicit_bounds_and_deadlines(self) -> None:
        expired = time.monotonic() - 1.0

        # Python tokenizer bounds and deadline.
        with self.assertRaises(person_name._BudgetExceededError):
            person_name._extract_python_comments_by_line("# comment\n", deadline=expired)
        with self.assertRaises(person_name._ParseLimitExceededError):
            person_name._extract_python_comments_by_line("x = 1\n" * 10, max_bytes=16)
        with self.assertRaises(person_name._ParseLimitExceededError):
            person_name._extract_python_comments_by_line("x = 1\n" * 20, max_tokens=10)

        # Slash-comment lexer bounds and deadline.
        with self.assertRaises(person_name._BudgetExceededError):
            person_name._extract_slash_comments_by_line(["// comment"], deadline=expired)
        with self.assertRaises(person_name._ParseLimitExceededError):
            person_name._extract_slash_comments_by_line(["// a"] * 10, max_lines=5)
        with self.assertRaises(person_name._ParseLimitExceededError):
            person_name._extract_slash_comments_by_line(["// " + "a" * 50], max_chars=20)

        # Diff parser bounds and deadline.
        sample_diff = "+++ b/docs/a.md\n@@ -0,0 +1,1 @@\n+hello\n"
        with self.assertRaises(person_name._BudgetExceededError):
            person_name._parse_added_diff_lines(sample_diff, deadline=expired)
        with self.assertRaises(person_name._ParseLimitExceededError):
            person_name._parse_added_diff_lines(sample_diff, max_bytes=10)
        with self.assertRaises(person_name._ParseLimitExceededError):
            person_name._parse_added_diff_lines(sample_diff, max_lines=2)

        # Oversized PR body skips cleanly with one note and never launches the analyzer.
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            repo.mkdir()
            _init_scan_repo(repo)
            marker = tmp_path / "analyzer.ran"
            isolated_py = _make_isolated_python(tmp_path)
            site = _install_fake_nlp_site(tmp_path / "site", marker_file=marker)
            huge_pr = tmp_path / "huge-pr.md"
            huge_pr.write_text(
                f"Oversized prose mentioning {SAMPLE_NAME_A}.\n"
                + ("x" * (person_name.MAX_PR_BODY_BYTES + 1024)),
                encoding="utf-8",
            )
            env = _clean_local_env(
                {
                    "PYTHONPATH": str(site),
                    person_name.PYTHON_ENV_VAR: str(isolated_py),
                }
            )
            result = person_name.run_person_name_check(
                repo,
                configured_mode="warn",
                pr_body_file=huge_pr,
                env=env,
            )
            self.assertFalse(result.ran_analyzer)
            self.assertFalse(marker.exists())
            self.assertEqual(result.warnings, ())
            skip_notes = [n for n in result.notes if n.startswith("Person-name check skipped:")]
            self.assertEqual(len(skip_notes), 1)
            self.assertIn("parsing", skip_notes[0])
            self.assertNotIn(SAMPLE_NAME_A, "\n".join(result.notes))

    def test_crashing_analyzer_prints_one_note_and_never_leaks_prose(self) -> None:
        for crash_mode, expected_fragment in (
            ("exception", "RuntimeError"),
            ("hard_exit", "status 139"),
        ):
            with self.subTest(crash_mode=crash_mode), tempfile.TemporaryDirectory() as tmp:
                tmp_path = Path(tmp)
                repo = tmp_path / "repo"
                repo.mkdir()
                sha = self._make_single_doc_commit(repo)
                site = _install_fake_nlp_site(tmp_path / "site", crash_mode=crash_mode)

                env = _clean_local_env(
                    {
                        "PYTHONPATH": str(site),
                        person_name.PYTHON_ENV_VAR: str(_make_isolated_python(tmp_path)),
                    }
                )
                result = person_name.run_person_name_check(
                    repo,
                    configured_mode="warn",
                    commits=[sha],
                    env=env,
                )
                self.assertEqual(result.warnings, ())
                skip_notes = [n for n in result.notes if n.startswith("Person-name check skipped:")]
                self.assertEqual(len(skip_notes), 1)
                self.assertIn(expected_fragment, skip_notes[0])
                self.assertNotIn(SAMPLE_NAME_A, "\n".join(result.notes))

    def test_ci_environment_never_runs_analyzer_even_when_enabled_with_tools(self) -> None:
        for ci_var in ("CI", "GITHUB_ACTIONS"):
            with self.subTest(ci_var=ci_var), tempfile.TemporaryDirectory() as tmp:
                tmp_path = Path(tmp)
                repo = tmp_path / "repo"
                repo.mkdir()
                sha = self._make_single_doc_commit(repo)
                marker = tmp_path / "analyzer.ran"
                site = _install_fake_nlp_site(tmp_path / "site", marker_file=marker)

                env = _clean_local_env(
                    {
                        "PYTHONPATH": str(site),
                        person_name.PYTHON_ENV_VAR: str(_make_isolated_python(tmp_path)),
                        ci_var: "true",
                    }
                )
                proc = subprocess.run(
                    [
                        sys.executable,
                        "-I",
                        "-B",
                        str(repo / "tests/check_public_release.py"),
                        "--root",
                        str(repo),
                        "--identity-source",
                        "ci",
                        "--commits",
                        sha,
                        "--person-name-mode",
                        "warn",
                    ],
                    cwd=repo,
                    env=env,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                self.assertIn("Person-name check mode: warn", proc.stdout)
                self.assertIn("Person-name check skipped: disabled in CI.", proc.stdout)
                self.assertNotIn("matched rule 'person-name'", proc.stdout)
                self.assertFalse(marker.exists(), "analyzer must never run in CI")


class PersonNameConfigExemptionAndJourneyTests(unittest.TestCase):
    """AC-5 & AC-7: mode config, mode printing, TSK-007 exemptions, CODEOWNERS, and push journey."""

    def test_modes_config_supports_warn_and_off_and_rejects_block(self) -> None:
        repo_modes = scan.load_modes(ROOT / "tests/public_scan_modes.json")
        self.assertEqual(repo_modes["person-name"], "warn")
        self.assertIn("tests/public_scan_person_name.py", repo_check.CODEOWNERS_REQUIRED_PATHS)

        with tempfile.TemporaryDirectory() as tmp:
            modes_path = Path(tmp) / "modes.json"
            bad = dict(scan.DEFAULT_MODES)
            bad["person-name"] = "block"
            modes_path.write_text(json.dumps({"schema_version": 1, "modes": bad}) + "\n", encoding="utf-8")
            with self.assertRaisesRegex(scan.ScanConfigError, "only supports 'warn' or 'off'"):
                scan.load_modes(modes_path)

    def test_off_mode_prints_mode_and_does_not_run_analyzer(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            repo.mkdir()
            modes_off = dict(scan.DEFAULT_MODES)
            modes_off["person-name"] = "off"
            _init_scan_repo(repo, modes=modes_off)
            (repo / "docs").mkdir(exist_ok=True)
            (repo / "docs/note.md").write_text(f"Talked to {SAMPLE_NAME_A}.\n", encoding="utf-8")
            _git(repo, "add", "docs/note.md")
            _git(repo, "commit", "-m", "docs: add note")
            sha = _git(repo, "rev-parse", "HEAD").stdout.strip()

            marker = tmp_path / "analyzer.ran"
            site = _install_fake_nlp_site(tmp_path / "site", marker_file=marker)
            env = _clean_local_env(
                {
                    "PYTHONPATH": str(site),
                    person_name.PYTHON_ENV_VAR: str(_make_isolated_python(tmp_path)),
                }
            )
            proc = subprocess.run(
                [
                    sys.executable,
                    "-I",
                    "-B",
                    str(repo / "tests/check_public_release.py"),
                    "--root",
                    str(repo),
                    "--identity-source",
                    "ci",
                    "--commits",
                    sha,
                ],
                cwd=repo,
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            self.assertIn("Person-name check mode: off", proc.stdout)
            self.assertNotIn("matched rule 'person-name'", proc.stdout)
            self.assertFalse(marker.exists())

    def test_tracked_exemption_suppresses_warning_and_marks_applied(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            repo.mkdir()

            # Compute digest through the public --exemption-digest CLI.
            digest_proc = subprocess.run(
                [
                    sys.executable,
                    "-I",
                    "-B",
                    str(ROOT / "tests/check_public_release.py"),
                    "--exemption-digest",
                    "person-name",
                ],
                input=f"{SAMPLE_NAME_A}\n",
                capture_output=True,
                text=True,
                check=True,
            )
            digest = digest_proc.stdout.strip()
            self.assertEqual(digest, person_name.person_name_digest(SAMPLE_NAME_A))

            exemption = {
                "path": "docs/note.md",
                "rule": "person-name",
                "digest": digest,
                "reason": "synthetic person-name exemption test",
                "approved_by": "@owner",
                "expires": "2028-06-01",
            }
            _init_scan_repo(repo, exemptions=[exemption])
            (repo / "docs").mkdir(exist_ok=True)
            (repo / "docs/note.md").write_text(f"Documented example by {SAMPLE_NAME_A}.\n", encoding="utf-8")
            _git(repo, "add", "docs/note.md")
            _git(repo, "commit", "-m", "docs: add exempted name")
            sha = _git(repo, "rev-parse", "HEAD").stdout.strip()

            site = _install_fake_nlp_site(tmp_path / "site")
            env = _clean_local_env(
                {
                    "PYTHONPATH": str(site),
                    person_name.PYTHON_ENV_VAR: str(_make_isolated_python(tmp_path)),
                }
            )
            proc = subprocess.run(
                [
                    sys.executable,
                    "-I",
                    "-B",
                    str(repo / "tests/check_public_release.py"),
                    "--root",
                    str(repo),
                    "--identity-source",
                    "ci",
                    "--commits",
                    sha,
                ],
                cwd=repo,
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            self.assertIn("Person-name check mode: warn", proc.stdout)
            self.assertIn(f"- [applied] docs/note.md rule=person-name digest={digest[:12]}", proc.stdout)
            self.assertNotIn("matched rule 'person-name'", proc.stdout)
            self.assertNotIn(SAMPLE_NAME_A, proc.stdout)

    def test_accented_name_cli_exemption_matches_worker_and_suppresses_warning(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            repo.mkdir()

            digest_proc = subprocess.run(
                [
                    sys.executable,
                    "-I",
                    "-B",
                    str(ROOT / "tests/check_public_release.py"),
                    "--exemption-digest",
                    "person-name",
                ],
                input=f"{SAMPLE_NAME_ACCENTED}\n",
                capture_output=True,
                text=True,
                check=True,
            )
            cli_digest = digest_proc.stdout.strip()
            self.assertEqual(cli_digest, person_name.person_name_digest(SAMPLE_NAME_ACCENTED))

            exemption = {
                "path": "docs/accented.md",
                "rule": "person-name",
                "digest": cli_digest,
                "reason": "synthetic accented person-name exemption test",
                "approved_by": "@owner",
                "expires": "2028-06-01",
            }
            _init_scan_repo(repo, exemptions=[exemption])
            (repo / "docs").mkdir(exist_ok=True)
            (repo / "docs/accented.md").write_text(
                f"Documented example by {SAMPLE_NAME_ACCENTED}.\n",
                encoding="utf-8",
            )
            _git(repo, "add", "docs/accented.md")
            _git(repo, "commit", "-m", "docs: add accented name fixture")
            sha = _git(repo, "rev-parse", "HEAD").stdout.strip()

            site = _install_fake_nlp_site(
                tmp_path / "site",
                names_to_detect=(SAMPLE_NAME_ACCENTED,),
            )
            env = _clean_local_env(
                {
                    "PYTHONPATH": str(site),
                    person_name.PYTHON_ENV_VAR: str(_make_isolated_python(tmp_path)),
                }
            )
            proc = subprocess.run(
                [
                    sys.executable,
                    "-I",
                    "-B",
                    str(repo / "tests/check_public_release.py"),
                    "--root",
                    str(repo),
                    "--identity-source",
                    "ci",
                    "--commits",
                    sha,
                ],
                cwd=repo,
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            self.assertIn(f"- [applied] docs/accented.md rule=person-name digest={cli_digest[:12]}", proc.stdout)
            self.assertNotIn("matched rule 'person-name'", proc.stdout)
            self.assertNotIn(SAMPLE_NAME_ACCENTED, proc.stdout)

    def test_ac7_contributor_push_journey_warns_with_file_and_line_and_completes(self) -> None:
        """AC-7: contributor adds a real-looking person name to a doc and pushes; sees one warning and push completes."""
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            remote = tmp_path / "remote.git"
            repo = tmp_path / "work"
            remote.mkdir()
            repo.mkdir()
            _git(remote, "init", "--bare", "-b", "main")
            _init_scan_repo(repo)

            # Copy git discipline policy and hook into the temp repo, plus a minimal Makefile
            # that runs the public-draft check cleanly for `make IDENTITY_SOURCE=local ci-check`.
            (repo / ".codeflow/git-hooks").mkdir(parents=True, exist_ok=True)
            (repo / "scripts").mkdir(parents=True, exist_ok=True)
            shutil.copyfile(ROOT / ".codeflow/policy.json", repo / ".codeflow/policy.json")
            shutil.copyfile(ROOT / ".codeflow/git-hooks/pre-push", repo / ".codeflow/git-hooks/pre-push")
            shutil.copyfile(ROOT / "scripts/check_git_discipline.py", repo / "scripts/check_git_discipline.py")
            os.chmod(repo / ".codeflow/git-hooks/pre-push", 0o755)
            os.chmod(repo / "scripts/check_git_discipline.py", 0o755)
            (repo / "Makefile").write_text(
                "ci-check:\n"
                "\t@python3 -I -B tests/check_public_release.py --allow-missing-license --identity-source ci\n",
                encoding="utf-8",
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "chore: wire pre-push hook")
            _git(repo, "remote", "add", "origin", str(remote))
            _git(repo, "push", "-u", "origin", "main")

            # Enable hooks and switch to a valid contribution branch.
            _git(repo, "config", "core.hooksPath", ".codeflow/git-hooks")
            _git(repo, "checkout", "-b", "docs/add-review-note")

            (repo / "docs").mkdir(exist_ok=True)
            (repo / "docs/guide.md").write_text(
                "# Guide\n\n"
                f"Coordinate rollout questions with {SAMPLE_NAME_A} before Friday.\n",
                encoding="utf-8",
            )
            _git(repo, "add", "docs/guide.md")
            _git(repo, "commit", "-m", "docs: add rollout note")
            pushed_sha = _git(repo, "rev-parse", "HEAD").stdout.strip()

            # Stub every live identity source (account, host, hostnamectl, scutil,
            # tailscale) so the pre-push identity check never reads this host.
            hardening = _load_module("test_public_scan_hardening_ac7", "tests/test_public_scan_hardening.py")
            hook_env = hardening._install_fake_identity_bin(tmp_path, repo=repo)
            isolated_py = _make_isolated_python(tmp_path)

            site = _install_fake_nlp_site(tmp_path / "site")
            env = _clean_local_env(
                {
                    "PYTHONPATH": str(site),
                    person_name.PYTHON_ENV_VAR: str(isolated_py),
                    **hook_env,
                }
            )
            push_proc = subprocess.run(
                ["git", "push", "origin", "docs/add-review-note"],
                cwd=repo,
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            transcript = push_proc.stdout + push_proc.stderr
            self.assertEqual(push_proc.returncode, 0, transcript)
            self.assertIn("Person-name check mode: warn", transcript)
            self.assertIn("docs/guide.md:3: matched rule 'person-name'", transcript)
            self.assertNotIn(SAMPLE_NAME_A, transcript)

            # Confirm the commit actually reached the remote.
            remote_head = _git(remote, "rev-parse", "refs/heads/docs/add-review-note").stdout.strip()
            self.assertEqual(remote_head, pushed_sha)

    def test_env_pr_body_runs_once_per_push_and_not_during_worktree_scan(self) -> None:
        """PUBLIC_SCAN_PR_BODY_FILE runs once on the pushed commit scan, not twice across ci-check + push."""
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            remote = tmp_path / "remote.git"
            repo = tmp_path / "work"
            remote.mkdir()
            repo.mkdir()
            _git(remote, "init", "--bare", "-b", "main")
            _init_scan_repo(repo)

            (repo / ".codeflow/git-hooks").mkdir(parents=True, exist_ok=True)
            (repo / "scripts").mkdir(parents=True, exist_ok=True)
            shutil.copyfile(ROOT / ".codeflow/policy.json", repo / ".codeflow/policy.json")
            shutil.copyfile(ROOT / ".codeflow/git-hooks/pre-push", repo / ".codeflow/git-hooks/pre-push")
            shutil.copyfile(ROOT / "scripts/check_git_discipline.py", repo / "scripts/check_git_discipline.py")
            os.chmod(repo / ".codeflow/git-hooks/pre-push", 0o755)
            os.chmod(repo / "scripts/check_git_discipline.py", 0o755)
            (repo / "Makefile").write_text(
                "ci-check:\n"
                "\t@python3 -I -B tests/check_public_release.py --allow-missing-license --identity-source ci\n",
                encoding="utf-8",
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "chore: wire pre-push hook")
            _git(repo, "remote", "add", "origin", str(remote))
            _git(repo, "push", "-u", "origin", "main")

            _git(repo, "config", "core.hooksPath", ".codeflow/git-hooks")
            _git(repo, "checkout", "-b", "docs/add-pr-body-note")
            (repo / "docs").mkdir(exist_ok=True)
            (repo / "docs/clean.md").write_text("# Clean\n\nNo names here.\n", encoding="utf-8")
            _git(repo, "add", "docs/clean.md")
            _git(repo, "commit", "-m", "docs: add clean note")

            pr_body = tmp_path / "pr-body.md"
            pr_body.write_text(f"Reviewed with {SAMPLE_NAME_A}.\n", encoding="utf-8")

            hardening = _load_module("test_public_scan_hardening_pr_once", "tests/test_public_scan_hardening.py")
            hook_env = hardening._install_fake_identity_bin(tmp_path, repo=repo)
            isolated_py = _make_isolated_python(tmp_path)
            marker = tmp_path / "analyzer.runs"
            site = _install_fake_nlp_site(tmp_path / "site", marker_file=marker)

            # 1. Plain worktree scan ignores PUBLIC_SCAN_PR_BODY_FILE when --pr-body-file is not passed.
            env = _clean_local_env(
                {
                    "PYTHONPATH": str(site),
                    person_name.PYTHON_ENV_VAR: str(isolated_py),
                    person_name.PR_BODY_ENV_VAR: str(pr_body),
                    **hook_env,
                }
            )
            wt_proc = subprocess.run(
                [
                    sys.executable,
                    "-I",
                    "-B",
                    str(repo / "tests/check_public_release.py"),
                    "--root",
                    str(repo),
                    "--allow-missing-license",
                    "--identity-source",
                    "ci",
                ],
                cwd=repo,
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(wt_proc.returncode, 0, wt_proc.stdout + wt_proc.stderr)
            self.assertFalse(marker.exists(), "worktree scan must not run analyzer on env PR body")

            # 2. Explicit --pr-body-file in worktree mode DOES run once.
            explicit_proc = subprocess.run(
                [
                    sys.executable,
                    "-I",
                    "-B",
                    str(repo / "tests/check_public_release.py"),
                    "--root",
                    str(repo),
                    "--allow-missing-license",
                    "--identity-source",
                    "ci",
                    "--pr-body-file",
                    str(pr_body),
                ],
                cwd=repo,
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(explicit_proc.returncode, 0, explicit_proc.stdout + explicit_proc.stderr)
            self.assertIn("pr-body:1: matched rule 'person-name'", explicit_proc.stdout)
            self.assertEqual(len(marker.read_text(encoding="utf-8").splitlines()), 1)
            marker.unlink()

            # 3. Full git push runs ci-check (worktree) + commit scan: analyzer runs ONCE total.
            push_proc = subprocess.run(
                ["git", "push", "origin", "docs/add-pr-body-note"],
                cwd=repo,
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            transcript = push_proc.stdout + push_proc.stderr
            self.assertEqual(push_proc.returncode, 0, transcript)
            self.assertEqual(transcript.count("pr-body:1: matched rule 'person-name'"), 1, transcript)
            self.assertTrue(marker.exists())
            self.assertEqual(
                len(marker.read_text(encoding="utf-8").splitlines()),
                1,
                "pre-push must enforce one analyzer run and one budget for PUBLIC_SCAN_PR_BODY_FILE",
            )


if __name__ == "__main__":
    unittest.main()
