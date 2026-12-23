#!/usr/bin/env python3
"""Optional local person-name warning on changed prose before push (TSK-050).

Runs locally only, warn-only, never in CI, and never blocks or fails a push.
Reads only changed prose lines (Markdown/text docs outside fenced code blocks,
code comments in source files, commit messages, and an optional PR body file),
runs Presidio AnalyzerEngine backed by spaCy's small English model
(`en_core_web_sm`, never `en_core_web_lg` by default) in an isolated child
process bounded by a short wall-clock time budget (default 2.5 seconds), and
applies tracked SHA-256 exemption records from `tests/public_scan_exemptions.json`.

Warnings print only the file, line, and rule name (`person-name`), never the
matched text or surrounding prose. Over budget, when tools are absent, or when
the analyzer crashes, prints one concise note naming the reason and continues.
"""

from __future__ import annotations

import argparse
import hashlib
import importlib.util
import io
import json
import math
import os
import re
import selectors
import stat
import subprocess
import sys
import time
import tokenize
import tomllib
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass
from pathlib import Path


PERSON_NAME_RULE_ID = "person-name"
ALLOWED_MODES = frozenset({"warn", "off"})
DEFAULT_MODE = "warn"
DEFAULT_TIME_BUDGET_SECONDS = 2.5
DEFAULT_SPACY_MODEL = "en_core_web_sm"
DISALLOWED_DEFAULT_MODEL = "en_core_web_lg"
REQUIRED_TOOL_IDS = ("presidio-analyzer", "spacy", "en-core-web-sm")
TOOLS_REGISTRY_PATH = Path("registry/tools.toml")
MAX_KILL_REAP_SECONDS = 0.2
MAX_GIT_OUTPUT_BYTES = 4 * 1024 * 1024
MAX_DIFF_BYTES = 4 * 1024 * 1024
MAX_DIFF_LINES = 100_000
MAX_BLOB_BYTES = 2 * 1024 * 1024
MAX_PARSE_LINES = 50_000
MAX_LINE_CHARS = 65_536
MAX_PYTHON_TOKENS = 200_000
MAX_PR_BODY_BYTES = 512 * 1024
MAX_PROSE_ITEMS = 5_000
MAX_PROSE_BYTES = 1 * 1024 * 1024
MAX_WORKER_INPUT_BYTES = 2 * 1024 * 1024

MODE_ENV_VAR = "PUBLIC_SCAN_PERSON_NAME_MODE"
BUDGET_ENV_VAR = "PUBLIC_SCAN_PERSON_NAME_BUDGET"
PYTHON_ENV_VAR = "PUBLIC_SCAN_PERSON_NAME_PYTHON"
PR_BODY_ENV_VAR = "PUBLIC_SCAN_PR_BODY_FILE"

CI_ENV_VARS = (
    "CI",
    "GITHUB_ACTIONS",
    "GITLAB_CI",
    "BUILDKITE",
    "CIRCLECI",
    "TRAVIS",
    "JENKINS_URL",
    "TF_BUILD",
    "TEAMCITY_VERSION",
    "BITBUCKET_BUILD_NUMBER",
    "CODEBUILD_BUILD_ID",
)
FALSY_ENV_VALUES = frozenset({"", "0", "false", "no", "off"})

# Exact documented placeholder names from AGENTS.md and docs/13-public-release-checklist.md.
PLACEHOLDER_PERSON_NAMES = frozenset({"alice", "bob", "acme", "lab"})

PROSE_EXTENSIONS = frozenset({".md", ".markdown", ".txt", ".rst", ".adoc"})
MARKDOWN_EXTENSIONS = frozenset({".md", ".markdown"})
PYTHON_EXTENSIONS = frozenset({".py"})
HASH_COMMENT_EXTENSIONS = frozenset({".sh", ".bash", ".zsh", ".rb", ".pl", ".r"})
SLASH_COMMENT_EXTENSIONS = frozenset(
    {
        ".go",
        ".js",
        ".ts",
        ".jsx",
        ".tsx",
        ".c",
        ".h",
        ".cc",
        ".cpp",
        ".rs",
        ".java",
        ".swift",
        ".kt",
        ".css",
        ".scss",
        ".rules",
    }
)

BACKTICK_RAW_STRING_EXTENSIONS = frozenset({".go", ".js", ".ts", ".jsx", ".tsx"})
BACKTICK_ESCAPE_EXTENSIONS = frozenset({".js", ".ts", ".jsx", ".tsx"})

HUNK_HEADER_RE = re.compile(r"^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@")
FENCE_RE = re.compile(r"^\s{0,3}(`{3,}|~{3,})")
SHA256_SUM_RE = re.compile(r"^sha256:([0-9a-f]{64})$")
EXACT_PY_VERSION_RE = re.compile(r"^\d+\.\d+\.\d+(?:(?:a|b|rc)\d+|\.post\d+|\.dev\d+)?$")

_SHARED_FOLD_FN: Callable[[str, str], str] | None = None


class _BudgetExceededError(Exception):
    """Internal signal that the overall wall-clock budget has been exhausted."""


class _ParseLimitExceededError(Exception):
    """Internal signal that an explicit parsing size or count bound was exceeded."""


@dataclass(frozen=True)
class ProseLine:
    """One changed prose line to analyze."""

    path: str
    line_no: int
    text: str
    is_synthetic_path: bool = False


@dataclass(frozen=True)
class PinnedPythonTool:
    """One pinned Python package entry from registry/tools.toml."""

    id: str
    package: str
    version: str
    sha256: str
    source: str
    licence: str


@dataclass(frozen=True)
class PersonNameCheckResult:
    """Outcome of a local person-name check (always warn-only, never blocking)."""

    mode: str
    warnings: tuple[str, ...]
    notes: tuple[str, ...]
    applied_exemptions: frozenset[tuple[str, str, str]]
    ran_analyzer: bool


def _load_shared_fold_fn() -> Callable[[str, str], str]:
    """Load check_public_release.fold_value_for_rule as the single folding source of truth."""
    global _SHARED_FOLD_FN
    if _SHARED_FOLD_FN is not None:
        return _SHARED_FOLD_FN
    sibling = Path(__file__).resolve().parent / "check_public_release.py"
    if sibling.is_symlink():
        raise RuntimeError("check_public_release.py must not be a symlink")
    st = os.lstat(sibling)
    if not stat.S_ISREG(st.st_mode):
        raise RuntimeError("check_public_release.py must be a regular file")
    mod_name = "_shared_check_public_release"
    existing = sys.modules.get(mod_name)
    if existing is None:
        spec = importlib.util.spec_from_file_location(mod_name, sibling)
        if spec is None or spec.loader is None:
            raise RuntimeError("could not load check_public_release.py")
        existing = importlib.util.module_from_spec(spec)
        sys.modules[mod_name] = existing
        spec.loader.exec_module(existing)
    fn = getattr(existing, "fold_value_for_rule")
    _SHARED_FOLD_FN = fn
    return fn


def fold_person_name(
    value: str,
    *,
    fold_fn: Callable[[str, str], str] | None = None,
) -> str:
    """Fold a matched person name using the shared TSK-007 normalization."""
    helper = _load_shared_fold_fn() if fold_fn is None else fold_fn
    return helper(PERSON_NAME_RULE_ID, value)


def person_name_digest(
    value: str,
    *,
    fold_fn: Callable[[str, str], str] | None = None,
) -> str:
    """Return the unkeyed SHA-256 hex digest of a folded person name."""
    folded = fold_person_name(value, fold_fn=fold_fn)
    return hashlib.sha256(folded.encode("utf-8")).hexdigest()


def is_ci_environment(env: Mapping[str, str] | None = None) -> bool:
    """Return True when any standard CI environment variable is active."""
    source = os.environ if env is None else env
    for key in CI_ENV_VARS:
        raw = source.get(key)
        if raw is not None and raw.strip().lower() not in FALSY_ENV_VALUES:
            return True
    return False


def resolve_mode(
    configured_mode: str,
    *,
    cli_mode: str | None = None,
    env: Mapping[str, str] | None = None,
) -> str:
    """Resolve effective mode (`warn` or `off`) from CLI, env, and config."""
    source = os.environ if env is None else env
    candidate = cli_mode
    if candidate is None:
        env_val = source.get(MODE_ENV_VAR)
        if env_val is not None and env_val.strip():
            candidate = env_val.strip().lower()
    if candidate is None:
        candidate = configured_mode
    if candidate not in ALLOWED_MODES:
        raise ValueError(f"person-name mode must be one of {sorted(ALLOWED_MODES)}")
    return candidate


def resolve_budget(
    *,
    cli_budget: float | None = None,
    env: Mapping[str, str] | None = None,
) -> float:
    """Resolve the finite positive wall-clock time budget in seconds (defaults to 2.5s)."""
    if cli_budget is not None:
        if isinstance(cli_budget, bool):
            raise ValueError("person-name time budget must be a finite positive number")
        try:
            parsed_cli = float(cli_budget)
        except (TypeError, ValueError) as exc:
            raise ValueError("person-name time budget must be a finite positive number") from exc
        if not math.isfinite(parsed_cli) or parsed_cli <= 0:
            raise ValueError("person-name time budget must be a finite positive number")
        return parsed_cli
    source = os.environ if env is None else env
    raw = source.get(BUDGET_ENV_VAR)
    if raw is not None and raw.strip():
        try:
            parsed = float(raw.strip())
        except ValueError as exc:
            raise ValueError("person-name time budget must be a finite positive number") from exc
        if not math.isfinite(parsed) or parsed <= 0:
            raise ValueError("person-name time budget must be a finite positive number")
        return parsed
    return DEFAULT_TIME_BUDGET_SECONDS


def _remaining_budget(deadline: float | None) -> float | None:
    """Return seconds remaining before deadline, or raise _BudgetExceededError."""
    if deadline is None:
        return None
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise _BudgetExceededError()
    return remaining


def load_pinned_tools(root: Path) -> dict[str, PinnedPythonTool]:
    """Load and validate the pinned NLP Python packages from registry/tools.toml."""
    registry_path = root / TOOLS_REGISTRY_PATH
    raw = tomllib.loads(registry_path.read_text(encoding="utf-8"))
    entries = raw.get("tool")
    if not isinstance(entries, list):
        raise ValueError("registry/tools.toml has no [[tool]] entries")

    found: dict[str, PinnedPythonTool] = {}
    for entry in entries:
        if not isinstance(entry, dict) or entry.get("kind") != "python-package":
            continue
        entry_id = entry.get("id")
        package = entry.get("package")
        version = entry.get("version")
        raw_sum = entry.get("sum")
        source = entry.get("source")
        licence = entry.get("licence")
        if not all(isinstance(v, str) and v for v in (entry_id, package, version, raw_sum, source, licence)):
            raise ValueError(f"python-package registry entry {entry_id!r} is incomplete")
        if not EXACT_PY_VERSION_RE.fullmatch(version):
            raise ValueError(f"python-package {entry_id!r} version {version!r} is not exact")
        sum_match = SHA256_SUM_RE.fullmatch(raw_sum)
        if not sum_match:
            raise ValueError(f"python-package {entry_id!r} sum must be sha256:<64-hex>")
        if not source.startswith("https://"):
            raise ValueError(f"python-package {entry_id!r} source must use https://")
        found[entry_id] = PinnedPythonTool(
            id=entry_id,
            package=package,
            version=version,
            sha256=sum_match.group(1),
            source=source,
            licence=licence,
        )

    missing = [tid for tid in REQUIRED_TOOL_IDS if tid not in found]
    if missing:
        raise ValueError(f"registry/tools.toml is missing pinned tools: {', '.join(missing)}")
    if found["en-core-web-sm"].package != DEFAULT_SPACY_MODEL:
        raise ValueError("registry/tools.toml must pin en_core_web_sm, not another model")
    return {tid: found[tid] for tid in REQUIRED_TOOL_IDS}


def verify_artifact_checksum(artifact_path: Path, expected_sha256: str) -> None:
    """Verify a local wheel/tarball matches its pinned SHA-256 digest."""
    digest = hashlib.sha256()
    with artifact_path.open("rb") as handle:
        while chunk := handle.read(65536):
            digest.update(chunk)
    actual = digest.hexdigest()
    if actual != expected_sha256:
        raise ValueError(
            f"checksum mismatch for {artifact_path.name}: expected {expected_sha256}, got {actual}"
        )


def install_pinned_artifacts(
    root: Path,
    artifact_paths: Mapping[str, Path],
    target_dir: Path,
    *,
    python_executable: str | None = None,
) -> list[str]:
    """Verify checksums of pinned artifacts and install them without network deps.

    Used by local install verification and tests (AC-2) to prove checksum
    enforcement against `registry/tools.toml` before any package is unpacked.
    """
    pinned = load_pinned_tools(root)
    verified: list[Path] = []
    for tool_id in REQUIRED_TOOL_IDS:
        if tool_id not in artifact_paths:
            raise ValueError(f"missing local artifact for pinned tool {tool_id}")
        artifact = artifact_paths[tool_id]
        verify_artifact_checksum(artifact, pinned[tool_id].sha256)
        verified.append(artifact)

    py = python_executable or sys.executable
    target_dir.mkdir(parents=True, exist_ok=True)
    cmd = [
        py,
        "-m",
        "pip",
        "install",
        "--no-deps",
        "--no-index",
        "--target",
        str(target_dir),
        *(str(p) for p in verified),
    ]
    result = subprocess.run(cmd, capture_output=True, text=True, check=False)
    if result.returncode != 0:
        raise RuntimeError(f"pip install failed with exit code {result.returncode}")
    return [p.name for p in verified]


# --- changed prose extraction -----------------------------------------------


def _unquote_git_path(raw_path: str) -> str:
    """Unquote a C-escaped git diff path when quoted."""
    if len(raw_path) >= 2 and raw_path[0] == '"' and raw_path[-1] == '"':
        inner = raw_path[1:-1]
        raw_bytes = inner.encode("utf-8").decode("unicode_escape").encode("latin-1")
        return raw_bytes.decode("utf-8", errors="replace")
    return raw_path


def _markdown_fenced_lines(
    lines: Sequence[str],
    *,
    deadline: float | None = None,
    max_lines: int = MAX_PARSE_LINES,
) -> set[int]:
    """Return 1-based line numbers that lie on or inside Markdown code fences."""
    _remaining_budget(deadline)
    if len(lines) > max_lines:
        raise _ParseLimitExceededError("Markdown file exceeds parsing line bound")
    fenced: set[int] = set()
    active_char = ""
    active_len = 0
    for idx, line in enumerate(lines, start=1):
        if idx % 256 == 0:
            _remaining_budget(deadline)
        match = FENCE_RE.match(line)
        if match:
            marker = match.group(1)
            fenced.add(idx)
            if not active_char:
                active_char = marker[0]
                active_len = len(marker)
            elif marker[0] == active_char and len(marker) >= active_len and not line[match.end():].strip():
                active_char = ""
                active_len = 0
        elif active_char:
            fenced.add(idx)
    return fenced


def _extract_python_comments_by_line(
    source: str,
    *,
    deadline: float | None = None,
    max_bytes: int = MAX_BLOB_BYTES,
    max_tokens: int = MAX_PYTHON_TOKENS,
) -> dict[int, str]:
    """Return 1-based line_no -> comment text for Python using the real tokenizer.

    Ignores `#` inside single-line and multiline strings (including triple-quoted
    strings) and skips line-1 shebangs.
    """
    _remaining_budget(deadline)
    if len(source) > max_bytes:
        raise _ParseLimitExceededError("Python file exceeds parsing size bound")
    comments: dict[int, str] = {}
    try:
        for tok_idx, tok in enumerate(tokenize.generate_tokens(io.StringIO(source).readline), start=1):
            if tok_idx > max_tokens:
                raise _ParseLimitExceededError("Python file exceeds parsing token bound")
            if tok_idx % 256 == 0:
                _remaining_budget(deadline)
            if tok.type != tokenize.COMMENT:
                continue
            line_no = tok.start[0]
            if line_no == 1 and tok.start[1] == 0 and tok.string.startswith("#!"):
                continue
            text = tok.string[1:].strip()
            if text:
                comments[line_no] = text
    except (tokenize.TokenError, IndentationError):
        pass
    return comments


def _extract_hash_comment(
    line: str,
    *,
    deadline: float | None = None,
    max_line_chars: int = MAX_LINE_CHARS,
) -> str:
    """Return the `#` comment text on a single shell/script line, ignoring `#` in quotes."""
    _remaining_budget(deadline)
    if len(line) > max_line_chars:
        raise _ParseLimitExceededError("source line exceeds parsing length bound")
    in_single = False
    in_double = False
    escaped = False
    for idx, ch in enumerate(line):
        if idx and idx % 4096 == 0:
            _remaining_budget(deadline)
        if escaped:
            escaped = False
            continue
        if ch == "\\" and (in_single or in_double):
            escaped = True
            continue
        if ch == "'" and not in_double:
            in_single = not in_single
        elif ch == '"' and not in_single:
            in_double = not in_double
        elif ch == "#" and not in_single and not in_double:
            if idx == 0 and line.startswith("#!"):
                return ""
            return line[idx + 1 :].strip()
    return ""


def _extract_slash_comments_by_line(
    lines: Sequence[str],
    *,
    deadline: float | None = None,
    max_lines: int = MAX_PARSE_LINES,
    max_chars: int = MAX_BLOB_BYTES,
    allow_backtick: bool = True,
    allow_backtick_escape: bool = False,
) -> dict[int, str]:
    """Return 1-based line_no -> comment text for `//` and `/* ... */` comments."""
    _remaining_budget(deadline)
    if len(lines) > max_lines:
        raise _ParseLimitExceededError("source file exceeds parsing line bound")
    comments: dict[int, str] = {}
    in_block = False
    in_backtick = False
    total_chars = 0
    for line_no, line in enumerate(lines, start=1):
        if line_no % 256 == 0:
            _remaining_budget(deadline)
        n = len(line)
        total_chars += n
        if total_chars > max_chars:
            raise _ParseLimitExceededError("source file exceeds parsing size bound")
        parts: list[str] = []
        i = 0
        steps = 0
        in_single = False
        in_double = False
        escaped = False
        while i < n:
            steps += 1
            if steps % 4096 == 0:
                _remaining_budget(deadline)
            if in_block:
                end = line.find("*/", i)
                if end == -1:
                    chunk = line[i:].lstrip("* ").strip()
                    if chunk:
                        parts.append(chunk)
                    i = n
                else:
                    chunk = line[i:end].lstrip("* ").strip()
                    if chunk:
                        parts.append(chunk)
                    in_block = False
                    i = end + 2
                continue
            if in_backtick:
                if not allow_backtick_escape:
                    end = line.find("`", i)
                    if end == -1:
                        i = n
                    else:
                        in_backtick = False
                        i = end + 1
                    continue
                ch = line[i]
                if escaped:
                    escaped = False
                    i += 1
                    continue
                if ch == "\\":
                    escaped = True
                    i += 1
                    continue
                if ch == "`":
                    in_backtick = False
                i += 1
                continue
            ch = line[i]
            if escaped:
                escaped = False
                i += 1
                continue
            if ch == "\\" and (in_single or in_double):
                escaped = True
                i += 1
                continue
            if ch == "'" and not in_double:
                in_single = not in_single
                i += 1
                continue
            if ch == '"' and not in_single:
                in_double = not in_double
                i += 1
                continue
            if allow_backtick and ch == "`" and not in_single and not in_double:
                in_backtick = True
                i += 1
                continue
            if not in_single and not in_double:
                if line[i : i + 2] == "//":
                    chunk = line[i + 2 :].strip()
                    if chunk:
                        parts.append(chunk)
                    break
                if line[i : i + 2] == "/*":
                    in_block = True
                    i += 2
                    continue
            i += 1
        if parts:
            comments[line_no] = " ".join(parts)
    return comments


def _file_kind(path: str) -> str | None:
    suffix = Path(path).suffix.lower()
    if suffix in PROSE_EXTENSIONS:
        return "markdown" if suffix in MARKDOWN_EXTENSIONS else "prose"
    if suffix in PYTHON_EXTENSIONS:
        return "python-comment"
    if suffix in HASH_COMMENT_EXTENSIONS:
        return "hash-comment"
    if suffix in SLASH_COMMENT_EXTENSIONS:
        return "slash-comment"
    return None


def _parse_added_diff_lines(
    diff_text: str,
    *,
    deadline: float | None = None,
    max_bytes: int = MAX_DIFF_BYTES,
    max_lines: int = MAX_DIFF_LINES,
) -> dict[str, list[tuple[int, str]]]:
    """Parse `git diff -U0` output into {rel_path: [(new_line_no, line_text), ...]}.

    Tracks exact hunk line counts so added content lines starting with `++ `,
    `-- `, `@@ `, or `diff --git ` are never mistaken for patch headers.
    """
    _remaining_budget(deadline)
    if len(diff_text) > max_bytes:
        raise _ParseLimitExceededError("commit diff exceeds parsing size bound")
    added: dict[str, list[tuple[int, str]]] = {}
    current_path: str | None = None
    current_line = 0
    old_remaining = 0
    new_remaining = 0

    for line_idx, raw_line in enumerate(diff_text.splitlines(), start=1):
        if line_idx > max_lines:
            raise _ParseLimitExceededError("commit diff exceeds parsing line bound")
        if line_idx % 256 == 0:
            _remaining_budget(deadline)
        if old_remaining > 0 or new_remaining > 0:
            if raw_line.startswith("+") and new_remaining > 0:
                if current_path is not None and current_line > 0:
                    added.setdefault(current_path, []).append((current_line, raw_line[1:]))
                current_line += 1
                new_remaining -= 1
            elif raw_line.startswith("-") and old_remaining > 0:
                old_remaining -= 1
            elif raw_line.startswith(" "):
                if old_remaining > 0:
                    old_remaining -= 1
                if new_remaining > 0:
                    current_line += 1
                    new_remaining -= 1
            elif raw_line.startswith("\\"):
                continue
            else:
                # Defensive reset if a truncated/malformed hunk ends early.
                old_remaining = 0
                new_remaining = 0
            continue

        if raw_line.startswith("+++ "):
            # Git appends a literal tab separator on unified diff headers (for
            # example when a path contains spaces); strip that delimiter before
            # unquoting so spaces in filenames are preserved without a trailing tab.
            target = raw_line[4:].split("\t", 1)[0]
            if target == "/dev/null":
                current_path = None
            else:
                unquoted = _unquote_git_path(target)
                if unquoted.startswith("b/"):
                    unquoted = unquoted[2:]
                current_path = unquoted
            current_line = 0
            continue
        if raw_line.startswith("--- ") or raw_line.startswith("diff --git "):
            continue
        hunk = HUNK_HEADER_RE.match(raw_line)
        if hunk:
            old_remaining = 1 if hunk.group(2) is None else int(hunk.group(2))
            current_line = int(hunk.group(3))
            new_remaining = 1 if hunk.group(4) is None else int(hunk.group(4))
            continue
    return added


def _git_text(
    root: Path,
    args: Sequence[str],
    *,
    deadline: float | None = None,
    max_bytes: int = MAX_GIT_OUTPUT_BYTES,
) -> str | None:
    _remaining_budget(deadline)
    try:
        proc = subprocess.Popen(
            ["git", "--no-optional-locks", *args],
            cwd=root,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
        )
    except OSError:
        return None
    assert proc.stdout is not None
    chunks: list[bytes] = []
    total = 0
    sel = selectors.DefaultSelector()
    try:
        sel.register(proc.stdout, selectors.EVENT_READ)
        fd = proc.stdout.fileno()
        while True:
            timeout = _remaining_budget(deadline)
            events = sel.select(timeout)
            if not events:
                raise _BudgetExceededError()
            chunk = os.read(fd, 65536)
            if not chunk:
                break
            if b"\x00" in chunk:
                proc.kill()
                try:
                    proc.wait(timeout=MAX_KILL_REAP_SECONDS)
                except subprocess.TimeoutExpired:
                    pass
                return None
            total += len(chunk)
            if total > max_bytes:
                raise _ParseLimitExceededError("git output exceeds parsing size bound")
            chunks.append(chunk)
        wait_timeout = _remaining_budget(deadline)
        try:
            proc.wait(timeout=wait_timeout)
        except subprocess.TimeoutExpired as exc:
            raise _BudgetExceededError() from exc
    except (_BudgetExceededError, _ParseLimitExceededError):
        proc.kill()
        try:
            proc.wait(timeout=MAX_KILL_REAP_SECONDS)
        except subprocess.TimeoutExpired:
            pass
        raise
    finally:
        sel.close()
        proc.stdout.close()
    if proc.returncode != 0:
        return None
    return b"".join(chunks).decode("utf-8", errors="replace")


def _append_prose_item(
    prose: list[ProseLine],
    item: ProseLine,
    *,
    total_bytes: list[int],
    max_items: int = MAX_PROSE_ITEMS,
    max_bytes: int = MAX_PROSE_BYTES,
) -> None:
    if len(prose) >= max_items:
        raise _ParseLimitExceededError("changed prose exceeds parsing line bound")
    total_bytes[0] += len(item.text)
    if total_bytes[0] > max_bytes:
        raise _ParseLimitExceededError("changed prose exceeds parsing size bound")
    prose.append(item)


def extract_prose_from_commit(
    root: Path,
    commit: str,
    *,
    deadline: float | None = None,
    max_items: int = MAX_PROSE_ITEMS,
    max_bytes: int = MAX_PROSE_BYTES,
) -> list[ProseLine]:
    """Return only changed prose lines (docs, code comments, commit message) for one commit."""
    _remaining_budget(deadline)
    prose: list[ProseLine] = []
    total_bytes = [0]

    msg = _git_text(root, ["show", "-s", "--format=%B", commit], deadline=deadline, max_bytes=MAX_PR_BODY_BYTES)
    if msg:
        msg_path = f"commit:{commit[:12]}:message"
        for line_no, line in enumerate(msg.splitlines(), start=1):
            if line_no % 256 == 0:
                _remaining_budget(deadline)
            stripped = line.strip()
            if stripped:
                _append_prose_item(
                    prose,
                    ProseLine(msg_path, line_no, stripped, is_synthetic_path=True),
                    total_bytes=total_bytes,
                    max_items=max_items,
                    max_bytes=max_bytes,
                )

    diff = _git_text(
        root,
        [
            "-c",
            "diff.noprefix=false",
            "diff-tree",
            "--no-commit-id",
            "--root",
            "-m",
            "--first-parent",
            "-p",
            "-U0",
            "--no-ext-diff",
            "--no-color",
            commit,
        ],
        deadline=deadline,
        max_bytes=MAX_DIFF_BYTES,
    )
    if not diff:
        return prose

    added_by_file = _parse_added_diff_lines(diff, deadline=deadline)
    for rel_path, changed_lines in added_by_file.items():
        _remaining_budget(deadline)
        kind = _file_kind(rel_path)
        if kind is None:
            continue
        if kind == "prose":
            for idx, (line_no, line) in enumerate(changed_lines, start=1):
                if idx % 256 == 0:
                    _remaining_budget(deadline)
                stripped = line.strip()
                if stripped:
                    _append_prose_item(
                        prose,
                        ProseLine(rel_path, line_no, stripped),
                        total_bytes=total_bytes,
                        max_items=max_items,
                        max_bytes=max_bytes,
                    )
        elif kind == "markdown":
            blob = _git_text(root, ["show", f"{commit}:{rel_path}"], deadline=deadline, max_bytes=MAX_BLOB_BYTES)
            fenced = _markdown_fenced_lines(blob.splitlines(), deadline=deadline) if blob is not None else set()
            for idx, (line_no, line) in enumerate(changed_lines, start=1):
                if idx % 256 == 0:
                    _remaining_budget(deadline)
                if line_no in fenced:
                    continue
                stripped = line.strip()
                if stripped:
                    _append_prose_item(
                        prose,
                        ProseLine(rel_path, line_no, stripped),
                        total_bytes=total_bytes,
                        max_items=max_items,
                        max_bytes=max_bytes,
                    )
        elif kind == "python-comment":
            blob = _git_text(root, ["show", f"{commit}:{rel_path}"], deadline=deadline, max_bytes=MAX_BLOB_BYTES)
            if blob is not None:
                comment_map = _extract_python_comments_by_line(blob, deadline=deadline)
                for idx, (line_no, _line) in enumerate(changed_lines, start=1):
                    if idx % 256 == 0:
                        _remaining_budget(deadline)
                    comment = comment_map.get(line_no, "")
                    if comment:
                        _append_prose_item(
                            prose,
                            ProseLine(rel_path, line_no, comment),
                            total_bytes=total_bytes,
                            max_items=max_items,
                            max_bytes=max_bytes,
                        )
            else:
                for idx, (line_no, line) in enumerate(changed_lines, start=1):
                    if idx % 256 == 0:
                        _remaining_budget(deadline)
                    comment = _extract_hash_comment(line, deadline=deadline)
                    if comment:
                        _append_prose_item(
                            prose,
                            ProseLine(rel_path, line_no, comment),
                            total_bytes=total_bytes,
                            max_items=max_items,
                            max_bytes=max_bytes,
                        )
        elif kind == "hash-comment":
            for idx, (line_no, line) in enumerate(changed_lines, start=1):
                if idx % 256 == 0:
                    _remaining_budget(deadline)
                comment = _extract_hash_comment(line, deadline=deadline)
                if comment:
                    _append_prose_item(
                        prose,
                        ProseLine(rel_path, line_no, comment),
                        total_bytes=total_bytes,
                        max_items=max_items,
                        max_bytes=max_bytes,
                    )
        elif kind == "slash-comment":
            suffix = Path(rel_path).suffix.lower()
            allow_bt = suffix in BACKTICK_RAW_STRING_EXTENSIONS
            allow_bt_esc = suffix in BACKTICK_ESCAPE_EXTENSIONS
            blob = _git_text(root, ["show", f"{commit}:{rel_path}"], deadline=deadline, max_bytes=MAX_BLOB_BYTES)
            if blob is not None:
                comment_map = _extract_slash_comments_by_line(
                    blob.splitlines(),
                    deadline=deadline,
                    allow_backtick=allow_bt,
                    allow_backtick_escape=allow_bt_esc,
                )
                for idx, (line_no, _line) in enumerate(changed_lines, start=1):
                    if idx % 256 == 0:
                        _remaining_budget(deadline)
                    comment = comment_map.get(line_no, "")
                    if comment:
                        _append_prose_item(
                            prose,
                            ProseLine(rel_path, line_no, comment),
                            total_bytes=total_bytes,
                            max_items=max_items,
                            max_bytes=max_bytes,
                        )
            else:
                for idx, (line_no, line) in enumerate(changed_lines, start=1):
                    if idx % 256 == 0:
                        _remaining_budget(deadline)
                    comment = _extract_slash_comments_by_line(
                        [line],
                        deadline=deadline,
                        allow_backtick=allow_bt,
                        allow_backtick_escape=allow_bt_esc,
                    ).get(1, "")
                    if comment:
                        _append_prose_item(
                            prose,
                            ProseLine(rel_path, line_no, comment),
                            total_bytes=total_bytes,
                            max_items=max_items,
                            max_bytes=max_bytes,
                        )
    return prose


def extract_prose_from_pr_body(
    pr_body_file: Path,
    *,
    root: Path | None = None,
    deadline: float | None = None,
    max_bytes: int = MAX_PR_BODY_BYTES,
    max_lines: int = MAX_PARSE_LINES,
    max_items: int = MAX_PROSE_ITEMS,
) -> list[ProseLine]:
    """Return prose lines from a PR body file (skipping Markdown code fences)."""
    _remaining_budget(deadline)
    chunks: list[bytes] = []
    total_read = 0
    with pr_body_file.open("rb") as handle:
        while True:
            _remaining_budget(deadline)
            chunk = handle.read(65536)
            if not chunk:
                break
            if b"\x00" in chunk:
                return []
            total_read += len(chunk)
            if total_read > max_bytes:
                raise _ParseLimitExceededError("PR body exceeds parsing size bound")
            chunks.append(chunk)
    _remaining_budget(deadline)
    raw = b"".join(chunks)
    text = raw.decode("utf-8", errors="replace")
    lines = text.splitlines()
    if len(lines) > max_lines:
        raise _ParseLimitExceededError("PR body exceeds parsing line bound")
    _remaining_budget(deadline)
    fenced = _markdown_fenced_lines(lines, deadline=deadline, max_lines=max_lines)
    label = "pr-body"
    is_synthetic = True
    if root is not None:
        try:
            label = pr_body_file.resolve().relative_to(root.resolve()).as_posix()
            is_synthetic = False
        except ValueError:
            label = "pr-body"
            is_synthetic = True
    prose: list[ProseLine] = []
    total_bytes = [0]
    for line_no, line in enumerate(lines, start=1):
        if line_no % 256 == 0:
            _remaining_budget(deadline)
        if line_no in fenced:
            continue
        stripped = line.strip()
        if stripped:
            _append_prose_item(
                prose,
                ProseLine(label, line_no, stripped, is_synthetic_path=is_synthetic),
                total_bytes=total_bytes,
                max_items=max_items,
                max_bytes=max_bytes,
            )
    _remaining_budget(deadline)
    return prose


# --- Presidio + spaCy worker ------------------------------------------------


def build_presidio_analyzer(model_name: str = DEFAULT_SPACY_MODEL):
    """Build Presidio AnalyzerEngine explicitly configured with en_core_web_sm."""
    from presidio_analyzer import AnalyzerEngine
    from presidio_analyzer.nlp_engine import NlpEngineProvider

    configuration = {
        "nlp_engine_name": "spacy",
        "models": [{"lang_code": "en", "model_name": model_name}],
    }
    provider = NlpEngineProvider(nlp_configuration=configuration)
    nlp_engine = provider.create_engine()
    return AnalyzerEngine(nlp_engine=nlp_engine, supported_languages=["en"])


def _check_tools_available(model_name: str = DEFAULT_SPACY_MODEL) -> str | None:
    """Return a concise missing-tool reason if any required package is absent."""
    if importlib.util.find_spec("presidio_analyzer") is None:
        return "presidio-analyzer is not installed"
    if importlib.util.find_spec("spacy") is None:
        return "spacy is not installed"
    if importlib.util.find_spec(model_name) is None:
        return f"spaCy model {model_name} is not installed"
    return None


def _worker_analyze_payload(payload: dict[str, object], *, model_name: str = DEFAULT_SPACY_MODEL) -> dict[str, object]:
    """Run Presidio PERSON detection on items and return only digests (never prose)."""
    missing = _check_tools_available(model_name)
    if missing is not None:
        return {"status": "missing", "reason": missing}

    items = payload.get("items")
    if not isinstance(items, list):
        return {"status": "error", "reason": "ValueError"}

    try:
        fold_fn = _load_shared_fold_fn()
        analyzer = build_presidio_analyzer(model_name=model_name)
    except Exception as exc:  # noqa: BLE001 - never emit prose or traceback details
        return {"status": "error", "reason": type(exc).__name__}

    findings: list[dict[str, object]] = []
    for item in items:
        if not isinstance(item, dict):
            continue
        idx = item.get("index")
        text = item.get("text")
        if not isinstance(idx, int) or not isinstance(text, str):
            continue
        try:
            results = analyzer.analyze(text=text, entities=["PERSON"], language="en")
        except Exception as exc:  # noqa: BLE001 - never emit prose
            return {"status": "error", "reason": type(exc).__name__}
        digests: list[str] = []
        seen: set[str] = set()
        for res in results:
            if getattr(res, "entity_type", None) != "PERSON":
                continue
            start = getattr(res, "start", None)
            end = getattr(res, "end", None)
            if not isinstance(start, int) or not isinstance(end, int) or start < 0 or end <= start or end > len(text):
                continue
            span = text[start:end]
            try:
                folded = fold_person_name(span, fold_fn=fold_fn)
            except Exception:  # noqa: BLE001
                continue
            if not folded or folded in PLACEHOLDER_PERSON_NAMES:
                continue
            digest = hashlib.sha256(folded.encode("utf-8")).hexdigest()
            if digest not in seen:
                seen.add(digest)
                digests.append(digest)
        if digests:
            findings.append({"index": idx, "digests": digests})
    return {"status": "ok", "findings": findings}


def _invoke_worker_subprocess(
    items: Sequence[ProseLine],
    *,
    budget_seconds: float,
    deadline: float | None = None,
    model_name: str = DEFAULT_SPACY_MODEL,
    python_executable: str | None = None,
    env: Mapping[str, str] | None = None,
) -> tuple[str, list[tuple[int, list[str]]], str]:
    """Run the worker subprocess bounded by the shared wall-clock deadline.

    Returns (status, findings, reason) where status is one of:
    'ok', 'missing', 'timeout', 'error'. Never returns or logs input prose.
    """
    effective_deadline = (time.monotonic() + budget_seconds) if deadline is None else deadline
    try:
        _remaining_budget(effective_deadline)
    except _BudgetExceededError:
        return "timeout", [], f"exceeded {budget_seconds:g}s time budget"

    worker_script = Path(__file__).resolve()
    py = python_executable
    if not py:
        source_env = os.environ if env is None else env
        py = source_env.get(PYTHON_ENV_VAR, "").strip() or sys.executable
    payload = json.dumps(
        {"items": [{"index": i, "text": item.text} for i, item in enumerate(items)]}
    ).encode("utf-8")

    try:
        remaining = _remaining_budget(effective_deadline)
    except _BudgetExceededError:
        return "timeout", [], f"exceeded {budget_seconds:g}s time budget"

    child_env = dict(os.environ if env is None else env)
    try:
        proc = subprocess.Popen(
            [py, "-B", str(worker_script), "--worker", "--model", model_name],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            env=child_env,
        )
    except OSError as exc:
        return "error", [], type(exc).__name__

    try:
        assert remaining is not None
        stdout_bytes, _ = proc.communicate(input=payload, timeout=remaining)
    except subprocess.TimeoutExpired:
        proc.kill()
        if proc.stdin is not None:
            proc.stdin.close()
        if proc.stdout is not None:
            proc.stdout.close()
        try:
            proc.wait(timeout=MAX_KILL_REAP_SECONDS)
        except subprocess.TimeoutExpired:
            pass
        return "timeout", [], f"exceeded {budget_seconds:g}s time budget"

    if proc.returncode != 0:
        return "error", [], f"analyzer exited with status {proc.returncode}"

    try:
        parsed = json.loads(stdout_bytes.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError):
        return "error", [], "malformed analyzer output"

    if not isinstance(parsed, dict):
        return "error", [], "malformed analyzer output"

    status = parsed.get("status")
    if status == "missing":
        reason = parsed.get("reason")
        return "missing", [], reason if isinstance(reason, str) and reason else "optional NLP tools are not installed"
    if status == "error":
        reason = parsed.get("reason")
        return "error", [], f"analyzer failed ({reason})" if isinstance(reason, str) and reason else "analyzer failed"
    if status != "ok":
        return "error", [], "malformed analyzer output"

    raw_findings = parsed.get("findings")
    if not isinstance(raw_findings, list):
        return "error", [], "malformed analyzer output"
    findings: list[tuple[int, list[str]]] = []
    for entry in raw_findings:
        if not isinstance(entry, dict):
            continue
        idx = entry.get("index")
        digests = entry.get("digests")
        if (
            isinstance(idx, int)
            and 0 <= idx < len(items)
            and isinstance(digests, list)
            and all(isinstance(d, str) and len(d) == 64 for d in digests)
        ):
            findings.append((idx, digests))
    return "ok", findings, ""


# --- public entry point -----------------------------------------------------


def run_person_name_check(
    root: Path,
    *,
    configured_mode: str = DEFAULT_MODE,
    cli_mode: str | None = None,
    commits: Sequence[str] = (),
    pr_body_file: Path | None = None,
    allow_env_pr_body: bool | None = None,
    exemptions: Sequence[object] = (),
    budget_seconds: float | None = None,
    model_name: str = DEFAULT_SPACY_MODEL,
    python_executable: str | None = None,
    env: Mapping[str, str] | None = None,
    display_path_fn: Callable[[str], str] | None = None,
    worker_runner: Callable[..., tuple[str, list[tuple[int, list[str]]], str]] | None = None,
) -> PersonNameCheckResult:
    """Run the optional local warn-only person-name check on changed prose.

    Always prints its mode in `notes`. Never runs in CI, never blocks a push,
    never emits matched text, applies a single finite wall-clock deadline across
    the entire check, and applies tracked exemptions for rule `person-name`.
    """
    source_env = os.environ if env is None else env
    try:
        mode = resolve_mode(configured_mode, cli_mode=cli_mode, env=source_env)
    except ValueError:
        mode = DEFAULT_MODE
    mode_note = f"Person-name check mode: {mode}"

    if is_ci_environment(source_env):
        return PersonNameCheckResult(
            mode=mode,
            warnings=(),
            notes=(mode_note, "Person-name check skipped: disabled in CI."),
            applied_exemptions=frozenset(),
            ran_analyzer=False,
        )

    if mode == "off":
        return PersonNameCheckResult(
            mode=mode,
            warnings=(),
            notes=(mode_note,),
            applied_exemptions=frozenset(),
            ran_analyzer=False,
        )

    try:
        effective_budget = resolve_budget(cli_budget=budget_seconds, env=source_env)
    except ValueError:
        return PersonNameCheckResult(
            mode=mode,
            warnings=(),
            notes=(mode_note, "Person-name check skipped: invalid time budget."),
            applied_exemptions=frozenset(),
            ran_analyzer=False,
        )

    deadline = time.monotonic() + effective_budget

    effective_pr_body = pr_body_file
    use_env_pr_body = bool(commits) if allow_env_pr_body is None else allow_env_pr_body
    if effective_pr_body is None and use_env_pr_body:
        env_pr = source_env.get(PR_BODY_ENV_VAR, "").strip()
        if env_pr:
            effective_pr_body = Path(env_pr)

    if not commits and effective_pr_body is None:
        return PersonNameCheckResult(
            mode=mode,
            warnings=(),
            notes=(mode_note,),
            applied_exemptions=frozenset(),
            ran_analyzer=False,
        )

    try:
        prose_items: list[ProseLine] = []
        total_prose_bytes = 0
        for commit in commits:
            commit_items = extract_prose_from_commit(
                root,
                commit,
                deadline=deadline,
                max_items=MAX_PROSE_ITEMS - len(prose_items),
                max_bytes=MAX_PROSE_BYTES - total_prose_bytes,
            )
            prose_items.extend(commit_items)
            total_prose_bytes += sum(len(item.text) for item in commit_items)
        if effective_pr_body is not None:
            if effective_pr_body.is_file():
                try:
                    pr_items = extract_prose_from_pr_body(
                        effective_pr_body,
                        root=root,
                        deadline=deadline,
                        max_items=MAX_PROSE_ITEMS - len(prose_items),
                    )
                except OSError:
                    return PersonNameCheckResult(
                        mode=mode,
                        warnings=(),
                        notes=(mode_note, "Person-name check skipped: PR body file could not be read."),
                        applied_exemptions=frozenset(),
                        ran_analyzer=False,
                    )
                total_prose_bytes += sum(len(item.text) for item in pr_items)
                if total_prose_bytes > MAX_PROSE_BYTES:
                    raise _ParseLimitExceededError("changed prose exceeds parsing size bound")
                prose_items.extend(pr_items)
            else:
                return PersonNameCheckResult(
                    mode=mode,
                    warnings=(),
                    notes=(mode_note, "Person-name check skipped: PR body file does not exist."),
                    applied_exemptions=frozenset(),
                    ran_analyzer=False,
                )

        if not prose_items:
            return PersonNameCheckResult(
                mode=mode,
                warnings=(),
                notes=(mode_note,),
                applied_exemptions=frozenset(),
                ran_analyzer=False,
            )

        _remaining_budget(deadline)
        if worker_runner is None:
            status, raw_findings, reason = _invoke_worker_subprocess(
                prose_items,
                budget_seconds=effective_budget,
                deadline=deadline,
                model_name=model_name,
                python_executable=python_executable,
                env=source_env,
            )
        else:
            status, raw_findings, reason = worker_runner(
                prose_items,
                budget_seconds=effective_budget,
                model_name=model_name,
                python_executable=python_executable,
                env=source_env,
            )
        if status != "ok":
            return PersonNameCheckResult(
                mode=mode,
                warnings=(),
                notes=(mode_note, f"Person-name check skipped: {reason}."),
                applied_exemptions=frozenset(),
                ran_analyzer=(status in {"timeout", "error"}),
            )

        _remaining_budget(deadline)
        exemption_keys: set[tuple[str, str, str]] = set()
        for record in exemptions:
            _remaining_budget(deadline)
            rec_path = getattr(record, "path", None)
            rec_rule = getattr(record, "rule", None)
            rec_digest = getattr(record, "digest", None)
            if rec_rule == PERSON_NAME_RULE_ID and isinstance(rec_path, str) and isinstance(rec_digest, str):
                exemption_keys.add((rec_path, rec_rule, rec_digest))

        applied: set[tuple[str, str, str]] = set()
        warnings: list[str] = []
        warned_locations: set[tuple[str, int]] = set()

        for idx, digests in raw_findings:
            _remaining_budget(deadline)
            item = prose_items[idx]
            unexempted = False
            for digest in digests:
                _remaining_budget(deadline)
                key = (item.path, PERSON_NAME_RULE_ID, digest)
                if key in exemption_keys:
                    applied.add(key)
                else:
                    unexempted = True
            if unexempted and (item.path, item.line_no) not in warned_locations:
                warned_locations.add((item.path, item.line_no))
                shown = (
                    item.path
                    if item.is_synthetic_path or display_path_fn is None
                    else display_path_fn(item.path)
                )
                _remaining_budget(deadline)
                warnings.append(f"{shown}:{item.line_no}: matched rule '{PERSON_NAME_RULE_ID}'")

        _remaining_budget(deadline)
        return PersonNameCheckResult(
            mode=mode,
            warnings=tuple(warnings),
            notes=(mode_note,),
            applied_exemptions=frozenset(applied),
            ran_analyzer=True,
        )
    except _BudgetExceededError:
        return PersonNameCheckResult(
            mode=mode,
            warnings=(),
            notes=(mode_note, f"Person-name check skipped: exceeded {effective_budget:g}s time budget."),
            applied_exemptions=frozenset(),
            ran_analyzer=False,
        )
    except _ParseLimitExceededError as exc:
        return PersonNameCheckResult(
            mode=mode,
            warnings=(),
            notes=(mode_note, f"Person-name check skipped: {exc}."),
            applied_exemptions=frozenset(),
            ran_analyzer=False,
        )
    except Exception as exc:  # noqa: BLE001 - warn-only check never fails or leaks prose
        return PersonNameCheckResult(
            mode=mode,
            warnings=(),
            notes=(mode_note, f"Person-name check skipped: internal error ({type(exc).__name__})."),
            applied_exemptions=frozenset(),
            ran_analyzer=False,
        )


def _worker_main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Internal worker for local person-name check.")
    parser.add_argument("--worker", action="store_true", required=True)
    parser.add_argument("--model", default=DEFAULT_SPACY_MODEL)
    args = parser.parse_args(argv)
    try:
        raw = sys.stdin.read(MAX_WORKER_INPUT_BYTES + 1)
        if len(raw) > MAX_WORKER_INPUT_BYTES:
            print(json.dumps({"status": "error", "reason": "input exceeds parsing size bound"}))
            return 0
        payload = json.loads(raw) if raw.strip() else {"items": []}
    except Exception as exc:  # noqa: BLE001
        print(json.dumps({"status": "error", "reason": type(exc).__name__}))
        return 0
    result = _worker_analyze_payload(payload, model_name=args.model)
    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(_worker_main())
