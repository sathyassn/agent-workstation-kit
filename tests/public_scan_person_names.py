"""Optional local pre-push person-name warning check on changed prose (TSK-050).

Runs locally only (never in CI), warn-only (never fails a push), on changed
prose lines only (Markdown/text docs, code comments, commit messages, and an
optional PR body file), using presidio-analyzer with spaCy's en_core_web_sm
model inside a single end-to-end time budget covering extraction and analysis.
"""

from __future__ import annotations

import hashlib
import json
import os
import re
import shlex
import stat
import subprocess
import sys
import time
import tomllib
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass
from pathlib import Path

PERSON_NAME_RULE_ID = "person-name"
DEFAULT_BUDGET_SECONDS = 2.5
DEFAULT_SPACY_MODEL = "en_core_web_sm"
VALID_PERSON_NAME_MODES = frozenset({"warn", "off"})

MISSING_TOOLS_EXIT = 42

CI_ENV_VARS = (
    "CI",
    "GITHUB_ACTIONS",
    "GITLAB_CI",
    "BUILDKITE",
    "CIRCLECI",
    "JENKINS_URL",
    "TF_BUILD",
    "TRAVIS",
    "BITBUCKET_BUILD_NUMBER",
    "CODEBUILD_BUILD_ID",
    "TEAMCITY_VERSION",
    "DRONE",
)

PROSE_EXTENSIONS = frozenset({".md", ".markdown", ".txt", ".rst", ".adoc"})
HASH_COMMENT_EXTENSIONS = frozenset({".py", ".sh", ".bash", ".zsh", ".rb", ".toml", ".yaml", ".yml"})
SLASH_COMMENT_EXTENSIONS = frozenset({".go", ".js", ".ts", ".tsx", ".jsx", ".c", ".h", ".cpp", ".rs"})
BACKTICK_RAW_EXTENSIONS = frozenset({".go", ".js", ".ts", ".tsx", ".jsx"})

HUNK_RE = re.compile(r"^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@")
DIRECTIVE_PREFIXES = ("nolint", "nosec", "noqa", "type:", "pragma:", "go:", "+build", "fmt:")
SHA256_RE = re.compile(r"^sha256:[0-9a-f]{64}$")

_WORKER_SCRIPT = r"""
import json
import sys

EXIT_MISSING = 42

def main():
    model_name = sys.argv[1] if len(sys.argv) > 1 else "en_core_web_sm"
    try:
        import spacy
        from presidio_analyzer import AnalyzerEngine
        from presidio_analyzer.nlp_engine import NlpEngineProvider
    except Exception:
        sys.exit(EXIT_MISSING)

    try:
        spacy.load(model_name)
    except Exception:
        sys.exit(EXIT_MISSING)

    provider = NlpEngineProvider(
        nlp_configuration={
            "nlp_engine_name": "spacy",
            "models": [{"lang_code": "en", "model_name": model_name}],
        }
    )
    nlp_engine = provider.create_engine()
    analyzer = AnalyzerEngine(nlp_engine=nlp_engine, supported_languages=["en"])

    payload = json.load(sys.stdin)
    results = []
    for item in payload.get("items", []):
        text = item.get("text", "")
        if not text:
            continue
        hits = analyzer.analyze(text=text, entities=["PERSON"], language="en")
        matched = []
        for h in hits:
            span = text[h.start:h.end].strip()
            if span:
                matched.append(span)
        if matched:
            results.append({"id": item["id"], "matches": matched})
    json.dump({"results": results}, sys.stdout)

if __name__ == "__main__":
    main()
"""


class _BudgetExceededError(Exception):
    """Internal sentinel raised when the end-to-end check exceeds its budget."""


@dataclass(frozen=True)
class ProseLine:
    path: str
    line: int
    text: str


@dataclass(frozen=True)
class PersonNameResult:
    warnings: tuple[str, ...] = ()
    notes: tuple[str, ...] = ()
    applied_exemptions: frozenset[tuple[str, str, str]] = frozenset()


def is_ci_environment(env: Mapping[str, str] | None = None) -> bool:
    """Return True when running in any recognised CI environment."""
    source = os.environ if env is None else env
    for key in CI_ENV_VARS:
        raw = source.get(key)
        if raw is None:
            continue
        if raw.strip().lower() not in ("", "0", "false", "no", "off"):
            return True
    return False


def _is_directive_comment(text: str) -> bool:
    stripped = text.strip().lower()
    if not stripped:
        return True
    return any(stripped.startswith(prefix) for prefix in DIRECTIVE_PREFIXES)


def _remaining_budget(deadline: float) -> float:
    rem = deadline - time.monotonic()
    if rem <= 0:
        raise _BudgetExceededError()
    return rem


def _split_lf_lines(content: str) -> list[str]:
    """Split text on LF only (matching Git hunk line numbering, never U+2028/U+2029)."""
    if not content:
        return []
    lines = content.split("\n")
    if lines and lines[-1] == "":
        lines.pop()
    return [line[:-1] if line.endswith("\r") else line for line in lines]


def _unquote_git_path(raw: str) -> str:
    """Decode a Git C-quoted path (e.g. \"b/docs/a\\tb.md\") or strip b/ prefix."""
    text = raw.rstrip("\t")
    if text.startswith('"') and text.endswith('"') and len(text) >= 2:
        inner = text[1:-1]
        buf = bytearray()
        i = 0
        n = len(inner)
        esc_map = {
            "a": 7, "b": 8, "t": 9, "n": 10, "v": 11, "f": 12, "r": 13,
            '"': ord('"'), "\\": ord("\\"),
        }
        while i < n:
            ch = inner[i]
            if ch == "\\" and i + 1 < n:
                nxt = inner[i + 1]
                if nxt in esc_map:
                    buf.append(esc_map[nxt])
                    i += 2
                    continue
                if i + 3 < n and all(c in "01234567" for c in inner[i + 1 : i + 4]):
                    buf.append(int(inner[i + 1 : i + 4], 8))
                    i += 4
                    continue
            buf.extend(ch.encode("utf-8"))
            i += 1
        text = buf.decode("utf-8", errors="replace")
    if text.startswith("b/"):
        return text[2:]
    return text


def _read_worktree_file_nofollow(root: Path, rel_path: str) -> str | None:
    """Read a regular file inside root via dir_fd traversal with O_NOFOLLOW."""
    rel = Path(rel_path)
    if rel.is_absolute() or not rel.parts or ".." in rel.parts:
        return None
    dir_flags = os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | getattr(os, "O_CLOEXEC", 0)
    nofollow = getattr(os, "O_NOFOLLOW", 0)
    try:
        cur_fd = os.open(root, dir_flags)
    except OSError:
        return None
    try:
        for part in rel.parts[:-1]:
            if part in ("", "."):
                continue
            try:
                next_fd = os.open(part, dir_flags | nofollow, dir_fd=cur_fd)
            except OSError:
                return None
            os.close(cur_fd)
            cur_fd = next_fd
        final_name = rel.parts[-1]
        open_flags = (
            os.O_RDONLY
            | nofollow
            | getattr(os, "O_NONBLOCK", 0)
            | getattr(os, "O_CLOEXEC", 0)
        )
        try:
            fd = os.open(final_name, open_flags, dir_fd=cur_fd)
        except OSError:
            return None
        try:
            st = os.fstat(fd)
            if not stat.S_ISREG(st.st_mode):
                os.close(fd)
                return None
            with os.fdopen(fd, "rb") as handle:
                data = handle.read()
        except OSError:
            return None
        return data.decode("utf-8", errors="replace")
    finally:
        os.close(cur_fd)


def _extract_prose_lines_from_file(
    path: str,
    content: str,
    changed_lines: set[int],
    *,
    deadline: float | None = None,
) -> list[ProseLine]:
    """Extract prose/comments only on changed_lines using full-file fence/string state."""
    if not changed_lines:
        return []
    ext = Path(path).suffix.lower()
    items: list[ProseLine] = []
    file_lines = _split_lf_lines(content)

    if ext in PROSE_EXTENSIONS:
        in_fence = False
        fence_char = ""
        fence_len = 0
        for lineno, raw in enumerate(file_lines, start=1):
            if deadline is not None and (lineno & 0xFF) == 0:
                _remaining_budget(deadline)
            stripped = raw.strip()
            if not in_fence:
                if stripped.startswith("```") or stripped.startswith("~~~"):
                    ch = stripped[0]
                    run = len(stripped) - len(stripped.lstrip(ch))
                    in_fence = True
                    fence_char = ch
                    fence_len = run
                    continue
                if lineno in changed_lines and stripped:
                    items.append(ProseLine(path=path, line=lineno, text=stripped))
            else:
                if (
                    stripped.startswith(fence_char * fence_len)
                    and stripped.strip(fence_char) == ""
                ):
                    in_fence = False
                    fence_char = ""
                    fence_len = 0
        return items

    if ext in HASH_COMMENT_EXTENSIONS:
        for lineno, raw in enumerate(file_lines, start=1):
            if deadline is not None and (lineno & 0xFF) == 0:
                _remaining_budget(deadline)
            if lineno not in changed_lines:
                continue
            comment = extract_comment_from_line(path, raw)
            if comment:
                items.append(ProseLine(path=path, line=lineno, text=comment))
        return items

    if ext in SLASH_COMMENT_EXTENSIONS:
        in_block_comment = False
        in_backtick = False
        allow_backtick = ext in BACKTICK_RAW_EXTENSIONS
        for lineno, raw in enumerate(file_lines, start=1):
            if deadline is not None and (lineno & 0xFF) == 0:
                _remaining_budget(deadline)
            comment_parts: list[str] = []
            i = 0
            n = len(raw)
            in_single = False
            in_double = False
            next_check = 4096
            while i < n:
                if deadline is not None and i >= next_check:
                    _remaining_budget(deadline)
                    next_check = i + 4096
                if in_block_comment:
                    end = raw.find("*/", i)
                    if end == -1:
                        comment_parts.append(raw[i:])
                        break
                    comment_parts.append(raw[i:end])
                    in_block_comment = False
                    i = end + 2
                    continue
                if in_backtick:
                    end = raw.find("`", i)
                    if end == -1:
                        break
                    in_backtick = False
                    i = end + 1
                    continue
                ch = raw[i]
                if in_single:
                    if ch == "\\" and i + 1 < n:
                        i += 2
                        continue
                    if ch == "'":
                        in_single = False
                    i += 1
                    continue
                if in_double:
                    if ch == "\\" and i + 1 < n:
                        i += 2
                        continue
                    if ch == '"':
                        in_double = False
                    i += 1
                    continue
                if allow_backtick and ch == "`":
                    in_backtick = True
                    i += 1
                    continue
                if ch == "'":
                    in_single = True
                    i += 1
                    continue
                if ch == '"':
                    in_double = True
                    i += 1
                    continue
                if i + 1 < n and raw[i : i + 2] == "//":
                    comment_parts.append(raw[i + 2 :])
                    break
                if i + 1 < n and raw[i : i + 2] == "/*":
                    in_block_comment = True
                    i += 2
                    continue
                i += 1

            if lineno in changed_lines and comment_parts:
                body = " ".join(p.strip(" *") for p in comment_parts).strip()
                if body and not _is_directive_comment(body):
                    items.append(ProseLine(path=path, line=lineno, text=body))
        return items

    return []


def extract_comment_from_line(path: str, raw_line: str) -> str | None:
    """Extract comment prose from a single hash-comment source line, or None."""
    ext = Path(path).suffix.lower()
    stripped = raw_line.strip()
    if not stripped or ext not in HASH_COMMENT_EXTENSIONS:
        return None
    if stripped.startswith("#!"):
        return None
    if stripped.startswith("#"):
        body = stripped.lstrip("#").strip()
        return None if _is_directive_comment(body) else body
    in_single = False
    in_double = False
    for i, ch in enumerate(raw_line):
        if ch == "\\" and (in_single or in_double):
            continue
        if ch == "'" and not in_double:
            in_single = not in_single
        elif ch == '"' and not in_single:
            in_double = not in_double
        elif ch == "#" and not in_single and not in_double:
            body = raw_line[i + 1 :].strip()
            return None if _is_directive_comment(body) else body
    return None


def _collect_changed_lines_from_diff(diff_text: str) -> dict[str, set[int]]:
    """Parse unified-0 diff into {path: {1-based added line numbers}}.

    Tracks hunk state explicitly so added lines beginning with `++` (for example
    `+++`) are counted as content lines rather than mistaking them for file
    headers.
    """
    changed: dict[str, set[int]] = {}
    cur_path: str | None = None
    cur_line = 0
    in_hunk = False

    for raw in _split_lf_lines(diff_text):
        if raw.startswith("diff --git "):
            cur_path = None
            cur_line = 0
            in_hunk = False
            continue
        if not in_hunk:
            if raw.startswith("+++ /dev/null"):
                cur_path = None
                continue
            if raw.startswith("+++ "):
                cur_path = _unquote_git_path(raw[4:])
                continue
        m = HUNK_RE.match(raw)
        if m:
            cur_line = int(m.group(1))
            in_hunk = True
            continue
        if not in_hunk or cur_path is None:
            continue
        if raw.startswith("+"):
            changed.setdefault(cur_path, set()).add(cur_line)
            cur_line += 1
        elif raw.startswith(" "):
            cur_line += 1
    return changed


def _run_git(root: Path, args: Sequence[str], *, deadline: float) -> str:
    timeout = _remaining_budget(deadline)
    try:
        proc = subprocess.run(
            ["git", "-c", "core.quotepath=false", *args],
            cwd=root,
            capture_output=True,
            check=False,
            timeout=timeout,
        )
    except subprocess.TimeoutExpired as exc:
        raise _BudgetExceededError() from exc
    if proc.returncode != 0:
        return ""
    return proc.stdout.decode("utf-8", errors="replace")


def extract_changed_prose_from_commits(
    root: Path,
    commits: Sequence[str],
    *,
    deadline: float,
) -> list[ProseLine]:
    """Extract changed prose lines and commit messages for commits within deadline."""
    items: list[ProseLine] = []
    for sha in commits:
        msg = _run_git(root, ["show", "-s", "--format=%B", sha], deadline=deadline)
        short_sha = sha[:12]
        for idx, line in enumerate(msg.splitlines(), start=1):
            stripped = line.strip()
            if stripped and not stripped.startswith("#"):
                items.append(ProseLine(path=f"commit:{short_sha}:message", line=idx, text=stripped))
        diff = _run_git(
            root,
            ["diff-tree", "--root", "-p", "--unified=0", "--no-color", "--no-ext-diff", sha],
            deadline=deadline,
        )
        changed_by_path = _collect_changed_lines_from_diff(diff)
        for path, lines in sorted(changed_by_path.items()):
            ext = Path(path).suffix.lower()
            if ext not in PROSE_EXTENSIONS and ext not in HASH_COMMENT_EXTENSIONS and ext not in SLASH_COMMENT_EXTENSIONS:
                continue
            blob = _run_git(root, ["show", f"{sha}:{path}"], deadline=deadline)
            if blob:
                items.extend(_extract_prose_lines_from_file(path, blob, lines, deadline=deadline))
    return items


def extract_changed_prose_from_worktree(root: Path, *, deadline: float) -> list[ProseLine]:
    """Extract changed prose lines from staged and unstaged worktree diffs within deadline."""
    diff = _run_git(root, ["diff", "HEAD", "--unified=0", "--no-color", "--no-ext-diff"], deadline=deadline)
    if not diff:
        diff = _run_git(root, ["diff", "--unified=0", "--no-color", "--no-ext-diff"], deadline=deadline)
    changed_by_path = _collect_changed_lines_from_diff(diff)
    items: list[ProseLine] = []
    for path, lines in sorted(changed_by_path.items()):
        _remaining_budget(deadline)
        ext = Path(path).suffix.lower()
        if ext not in PROSE_EXTENSIONS and ext not in HASH_COMMENT_EXTENSIONS and ext not in SLASH_COMMENT_EXTENSIONS:
            continue
        content = _read_worktree_file_nofollow(root, path)
        if content is None:
            continue
        items.extend(_extract_prose_lines_from_file(path, content, lines, deadline=deadline))
    return items


def extract_prose_from_pr_body(pr_body_file: Path) -> list[ProseLine]:
    """Extract non-fenced prose lines from a PR body file."""
    if not pr_body_file.is_file():
        return []
    content = pr_body_file.read_text(encoding="utf-8", errors="replace")
    all_lines = set(range(1, len(content.splitlines()) + 1))
    # Use a synthetic .md suffix for fence parsing while preserving the real label.
    label = str(pr_body_file)
    parsed = _extract_prose_lines_from_file("pr-body.md", content, all_lines)
    return [ProseLine(path=label, line=it.line, text=it.text) for it in parsed]


def _default_normalize(text: str) -> str:
    return " ".join(text.casefold().split())


def _default_digest(text: str, normalize_fn: Callable[[str], str]) -> str:
    return hashlib.sha256(normalize_fn(text).encode("utf-8")).hexdigest()


def _invoke_analyzer(
    items: Sequence[ProseLine],
    *,
    deadline: float,
    budget_seconds: float,
    model_name: str,
    analyzer_cmd: Sequence[str] | None,
    env: Mapping[str, str],
) -> tuple[dict[int, list[str]] | None, str | None]:
    """Run the person-name analyzer in a child process bounded by deadline."""
    timeout = _remaining_budget(deadline)
    if analyzer_cmd is not None:
        cmd = list(analyzer_cmd)
    else:
        env_cmd = env.get("PUBLIC_SCAN_PERSON_NAME_CMD", "").strip()
        if env_cmd:
            cmd = shlex.split(env_cmd)
        else:
            cmd = [sys.executable, "-c", _WORKER_SCRIPT, model_name]

    payload = {
        "model": model_name,
        "items": [{"id": idx, "text": item.text} for idx, item in enumerate(items)],
    }
    try:
        proc = subprocess.run(
            cmd,
            input=json.dumps(payload),
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            check=False,
            timeout=timeout,
            env=dict(env),
        )
    except subprocess.TimeoutExpired:
        return None, f"person-name check skipped: exceeded {budget_seconds:.1f}s time budget"
    except FileNotFoundError:
        return None, (
            "person-name check skipped: optional local tools not installed "
            "(presidio-analyzer / spacy / en_core_web_sm)"
        )
    except OSError as exc:
        return None, f"person-name check skipped: analyzer launch error ({type(exc).__name__})"

    if proc.returncode == MISSING_TOOLS_EXIT:
        return None, (
            "person-name check skipped: optional local tools not installed "
            "(presidio-analyzer / spacy / en_core_web_sm)"
        )
    if proc.returncode != 0:
        return None, f"person-name check skipped: analyzer failed (exit {proc.returncode})"

    try:
        decoded = json.loads(proc.stdout)
    except json.JSONDecodeError:
        return None, "person-name check skipped: analyzer returned invalid output"

    if not isinstance(decoded, dict) or not isinstance(decoded.get("results"), list):
        return None, "person-name check skipped: analyzer returned unexpected schema"

    matched_by_id: dict[int, list[str]] = {}
    for entry in decoded["results"]:
        if not isinstance(entry, dict):
            continue
        idx = entry.get("id")
        matches = entry.get("matches")
        if isinstance(idx, int) and isinstance(matches, list):
            clean = [m for m in matches if isinstance(m, str) and m.strip()]
            if clean:
                matched_by_id[idx] = clean
    return matched_by_id, None


def run_person_name_check(
    root: Path,
    *,
    mode: str,
    commits: Sequence[str] | None = None,
    pr_body_file: Path | None = None,
    exemptions: Sequence[object] = (),
    normalize_fn: Callable[[str], str] | None = None,
    format_path_fn: Callable[[str], str] | None = None,
    budget_seconds: float = DEFAULT_BUDGET_SECONDS,
    model_name: str = DEFAULT_SPACY_MODEL,
    analyzer_cmd: Sequence[str] | None = None,
    env: Mapping[str, str] | None = None,
) -> PersonNameResult:
    """Run the local warn-only person-name check on changed prose.

    Never raises and never returns failures; every error, timeout, missing tool,
    or CI environment degrades to a single redacted note without printing
    scanned text.
    """
    active_env = os.environ if env is None else env
    norm = normalize_fn if normalize_fn is not None else _default_normalize
    fmt_path = format_path_fn if format_path_fn is not None else (lambda p: p)

    if mode not in VALID_PERSON_NAME_MODES:
        return PersonNameResult(
            notes=("person-name check skipped: unsupported mode (expected warn or off)",),
        )

    if is_ci_environment(active_env):
        return PersonNameResult(
            notes=(f"person-name check (mode={mode}) skipped: CI environment detected (local pre-push only)",),
        )

    if mode == "off":
        return PersonNameResult(
            notes=("person-name check (mode=off): disabled by configuration",),
        )

    deadline = time.monotonic() + max(0.05, float(budget_seconds))
    try:
        items: list[ProseLine] = []
        if commits:
            items.extend(extract_changed_prose_from_commits(root, commits, deadline=deadline))
        else:
            items.extend(extract_changed_prose_from_worktree(root, deadline=deadline))
        if pr_body_file is not None:
            _remaining_budget(deadline)
            items.extend(extract_prose_from_pr_body(pr_body_file))

        if not items:
            return PersonNameResult(
                notes=(f"person-name check (mode={mode}, model={model_name}): no changed prose lines to inspect",),
            )

        matched_by_id, skip_note = _invoke_analyzer(
            items,
            deadline=deadline,
            budget_seconds=budget_seconds,
            model_name=model_name,
            analyzer_cmd=analyzer_cmd,
            env=active_env,
        )
        if skip_note is not None or matched_by_id is None:
            return PersonNameResult(notes=(f"person-name check (mode={mode}): {skip_note}",))

        # Index active person-name exemptions by (path, digest) using ExemptionRecord's (path, rule, digest) key.
        exempt_lookup: dict[tuple[str, str], tuple[str, str, str]] = {}
        for ex in exemptions:
            ex_rule = getattr(ex, "rule", None) or getattr(ex, "rule_id", None)
            ex_path = getattr(ex, "path", None)
            ex_digest = getattr(ex, "digest", None) or getattr(ex, "value_sha256", None)
            if ex_rule == PERSON_NAME_RULE_ID and isinstance(ex_path, str) and isinstance(ex_digest, str):
                exempt_lookup[(ex_path, ex_digest)] = (ex_path, ex_rule, ex_digest)

        pending: list[tuple[ProseLine, list[str]]] = []
        applied: set[tuple[str, str, str]] = set()
        redacted_paths: set[str] = set()
        for idx, matches in sorted(matched_by_id.items()):
            if idx < 0 or idx >= len(items):
                continue
            item = items[idx]
            unexempted_matches: list[str] = []
            for matched_text in matches:
                dg = _default_digest(matched_text, norm)
                key = (item.path, dg)
                if key in exempt_lookup:
                    applied.add(exempt_lookup[key])
                else:
                    unexempted_matches.append(matched_text)
            if unexempted_matches:
                pending.append((item, unexempted_matches))
                norm_path = norm(item.path)
                if any(norm(m) and norm(m) in norm_path for m in unexempted_matches):
                    redacted_paths.add(item.path)

        warnings: list[str] = []
        for item, _ in pending:
            if item.path in redacted_paths:
                path_hash = hashlib.sha256(item.path.encode("utf-8")).hexdigest()[:12]
                safe_loc = f"<redacted-{path_hash}>"
            else:
                safe_loc = fmt_path(item.path)
            warnings.append(
                f"{safe_loc}:{item.line}: {PERSON_NAME_RULE_ID} (possible person name in changed prose)"
            )

        notes = (
            f"person-name check (mode={mode}, model={model_name}): inspected {len(items)} changed prose line(s)",
        )
        return PersonNameResult(
            warnings=tuple(warnings),
            notes=notes,
            applied_exemptions=frozenset(applied),
        )
    except _BudgetExceededError:
        return PersonNameResult(
            notes=(f"person-name check (mode={mode}) skipped: exceeded {budget_seconds:.1f}s time budget",),
        )
    except Exception as exc:  # noqa: BLE001 - warn-only optional check must never block push
        return PersonNameResult(
            notes=(f"person-name check (mode={mode}) skipped: internal error ({type(exc).__name__})",),
        )


def load_pinned_python_tools(tools_toml_path: Path) -> dict[str, dict[str, str]]:
    """Load and validate the pinned python-tool entries from registry/tools.toml."""
    data = tomllib.loads(tools_toml_path.read_text(encoding="utf-8"))
    out: dict[str, dict[str, str]] = {}
    for entry in data.get("tool", []):
        if entry.get("kind") != "python-tool":
            continue
        module = str(entry.get("module", "")).strip()
        version = str(entry.get("version", "")).strip()
        checksum = str(entry.get("sum", "")).strip()
        source = str(entry.get("source", "")).strip()
        if not module or not version or not SHA256_RE.match(checksum) or not source.startswith("https://"):
            raise ValueError(f"invalid python-tool entry in {tools_toml_path}: {entry.get('id', '?')}")
        out[module] = {
            "id": str(entry.get("id", "")),
            "module": module,
            "version": version,
            "sum": checksum,
            "source": source,
            "licence": str(entry.get("licence", "")),
        }
    return out


def build_pinned_pip_requirements(tools_toml_path: Path) -> str:
    """Build hash-pinned pip requirement lines for the optional person-name tools."""
    pinned = load_pinned_python_tools(tools_toml_path)
    required = ("presidio-analyzer", "spacy", DEFAULT_SPACY_MODEL)
    missing = [pkg for pkg in required if pkg not in pinned]
    if missing:
        raise ValueError(f"registry/tools.toml missing pinned python-tool(s): {', '.join(missing)}")
    if "en_core_web_lg" in pinned:
        raise ValueError("registry/tools.toml must not pin en_core_web_lg by default")
    lines: list[str] = []
    for pkg in required:
        entry = pinned[pkg]
        digest = entry["sum"]
        if pkg == DEFAULT_SPACY_MODEL:
            lines.append(f"{pkg} @ {entry['source']} --hash={digest}")
        else:
            lines.append(f"{pkg}=={entry['version']} --hash={digest}")
    return "\n".join(lines) + "\n"
