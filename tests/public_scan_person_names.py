"""Optional local pre-push person-name warning check on changed prose (TSK-050).

Runs locally only (never in CI), warn-only (never fails a push), on changed
prose lines only (Markdown/text docs, code comments, commit messages, and an
optional PR body file), using presidio-analyzer with spaCy's en_core_web_sm
model inside a hard time budget.
"""

from __future__ import annotations

import hashlib
import json
import os
import re
import shlex
import subprocess
import sys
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


def extract_comment_from_line(path: str, raw_line: str) -> str | None:
    """Extract comment prose from a single source line, or None if not a comment."""
    ext = Path(path).suffix.lower()
    stripped = raw_line.strip()
    if not stripped:
        return None
    if ext in HASH_COMMENT_EXTENSIONS:
        if stripped.startswith("#!"):
            return None
        if stripped.startswith("#"):
            body = stripped.lstrip("#").strip()
            return None if _is_directive_comment(body) else body
        # Trailing inline comment outside quotes (best-effort simple scan)
        in_single = False
        in_double = False
        for i, ch in enumerate(raw_line):
            if ch == "'" and not in_double:
                in_single = not in_single
            elif ch == '"' and not in_single:
                in_double = not in_double
            elif ch == "#" and not in_single and not in_double:
                body = raw_line[i + 1 :].strip()
                return None if _is_directive_comment(body) else body
        return None
    if ext in SLASH_COMMENT_EXTENSIONS:
        if stripped.startswith("//"):
            body = stripped[2:].strip()
            return None if _is_directive_comment(body) else body
        if stripped.startswith("/*"):
            body = stripped[2:].removesuffix("*/").strip(" *")
            return None if _is_directive_comment(body) else body
        if stripped.startswith("* "):
            body = stripped[2:].strip()
            return None if _is_directive_comment(body) else body
        in_single = False
        in_double = False
        for i in range(len(raw_line) - 1):
            ch = raw_line[i]
            if ch == "'" and not in_double:
                in_single = not in_single
            elif ch == '"' and not in_single:
                in_double = not in_double
            elif not in_single and not in_double and raw_line[i : i + 2] == "//":
                if i > 0 and raw_line[i - 1] == ":":
                    continue  # skip https://
                body = raw_line[i + 2 :].strip()
                return None if _is_directive_comment(body) else body
        return None
    return None


def _extract_prose_from_unified_diff(diff_text: str) -> list[ProseLine]:
    items: list[ProseLine] = []
    cur_path: str | None = None
    cur_line = 0
    in_fence = False

    for raw in diff_text.splitlines():
        if raw.startswith("diff --git "):
            cur_path = None
            cur_line = 0
            in_fence = False
            continue
        if raw.startswith("+++ b/"):
            cur_path = raw[6:].strip()
            in_fence = False
            continue
        if raw.startswith("+++ /dev/null"):
            cur_path = None
            continue
        m = HUNK_RE.match(raw)
        if m:
            cur_line = int(m.group(1))
            in_fence = False
            continue
        if cur_path is None:
            continue
        if raw.startswith("+") and not raw.startswith("+++"):
            content = raw[1:]
            ext = Path(cur_path).suffix.lower()
            if ext in PROSE_EXTENSIONS:
                stripped = content.strip()
                if stripped.startswith("```") or stripped.startswith("~~~"):
                    in_fence = not in_fence
                elif not in_fence and stripped:
                    items.append(ProseLine(path=cur_path, line=cur_line, text=stripped))
            elif ext in HASH_COMMENT_EXTENSIONS or ext in SLASH_COMMENT_EXTENSIONS:
                comment = extract_comment_from_line(cur_path, content)
                if comment:
                    items.append(ProseLine(path=cur_path, line=cur_line, text=comment))
            cur_line += 1
        elif raw.startswith(" "):
            cur_line += 1
    return items


def _run_git(root: Path, args: Sequence[str]) -> str:
    proc = subprocess.run(
        ["git", *args],
        cwd=root,
        capture_output=True,
        text=True,
        check=False,
        timeout=15,
    )
    if proc.returncode != 0:
        return ""
    return proc.stdout


def extract_changed_prose_from_commits(root: Path, commits: Sequence[str]) -> list[ProseLine]:
    """Extract changed prose lines and commit messages for the given commits."""
    items: list[ProseLine] = []
    for sha in commits:
        msg = _run_git(root, ["show", "-s", "--format=%B", sha])
        short_sha = sha[:12]
        for idx, line in enumerate(msg.splitlines(), start=1):
            stripped = line.strip()
            if stripped and not stripped.startswith("#"):
                items.append(ProseLine(path=f"commit:{short_sha}:message", line=idx, text=stripped))
        diff = _run_git(root, ["diff-tree", "--root", "-p", "--unified=0", "--no-color", "--no-ext-diff", sha])
        items.extend(_extract_prose_from_unified_diff(diff))
    return items


def extract_changed_prose_from_worktree(root: Path) -> list[ProseLine]:
    """Extract changed prose lines from staged and unstaged worktree diffs."""
    diff = _run_git(root, ["diff", "HEAD", "--unified=0", "--no-color", "--no-ext-diff"])
    if not diff:
        diff = _run_git(root, ["diff", "--unified=0", "--no-color", "--no-ext-diff"])
    return _extract_prose_from_unified_diff(diff)


def extract_prose_from_pr_body(pr_body_file: Path) -> list[ProseLine]:
    """Extract non-fenced prose lines from a PR body file."""
    if not pr_body_file.is_file():
        return []
    items: list[ProseLine] = []
    in_fence = False
    label = str(pr_body_file)
    for idx, line in enumerate(pr_body_file.read_text(encoding="utf-8", errors="replace").splitlines(), start=1):
        stripped = line.strip()
        if stripped.startswith("```") or stripped.startswith("~~~"):
            in_fence = not in_fence
            continue
        if not in_fence and stripped:
            items.append(ProseLine(path=label, line=idx, text=stripped))
    return items


def _default_normalize(text: str) -> str:
    return " ".join(text.casefold().split())


def _default_digest(text: str, normalize_fn: Callable[[str], str]) -> str:
    return hashlib.sha256(normalize_fn(text).encode("utf-8")).hexdigest()


def _invoke_analyzer(
    items: Sequence[ProseLine],
    *,
    budget_seconds: float,
    model_name: str,
    analyzer_cmd: Sequence[str] | None,
    env: Mapping[str, str],
) -> tuple[dict[int, list[str]] | None, str | None]:
    """Run the person-name analyzer in a bounded child process."""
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
            check=False,
            timeout=budget_seconds,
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
    budget_seconds: float = DEFAULT_BUDGET_SECONDS,
    model_name: str = DEFAULT_SPACY_MODEL,
    analyzer_cmd: Sequence[str] | None = None,
    env: Mapping[str, str] | None = None,
) -> PersonNameResult:
    """Run the local warn-only person-name check on changed prose.

    Never raises and never returns failures; every error, timeout, missing tool,
    or CI environment degrades to a single note without printing scanned text.
    """
    active_env = os.environ if env is None else env
    norm = normalize_fn if normalize_fn is not None else _default_normalize

    if mode not in VALID_PERSON_NAME_MODES:
        return PersonNameResult(
            notes=(f"person-name check skipped: unsupported mode (expected warn or off)",),
        )

    if is_ci_environment(active_env):
        return PersonNameResult(
            notes=(f"person-name check (mode={mode}) skipped: CI environment detected (local pre-push only)",),
        )

    if mode == "off":
        return PersonNameResult(
            notes=("person-name check (mode=off): disabled by configuration",),
        )

    items: list[ProseLine] = []
    if commits:
        items.extend(extract_changed_prose_from_commits(root, commits))
    else:
        items.extend(extract_changed_prose_from_worktree(root))
    if pr_body_file is not None:
        items.extend(extract_prose_from_pr_body(pr_body_file))

    if not items:
        return PersonNameResult(
            notes=(f"person-name check (mode={mode}, model={model_name}): no changed prose lines to inspect",),
        )

    matched_by_id, skip_note = _invoke_analyzer(
        items,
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

    warnings: list[str] = []
    applied: set[tuple[str, str, str]] = set()
    for idx, matches in sorted(matched_by_id.items()):
        if idx < 0 or idx >= len(items):
            continue
        item = items[idx]
        unexempted = False
        for matched_text in matches:
            dg = _default_digest(matched_text, norm)
            key = (item.path, dg)
            if key in exempt_lookup:
                applied.add(exempt_lookup[key])
            else:
                unexempted = True
        if unexempted:
            warnings.append(
                f"{item.path}:{item.line}: {PERSON_NAME_RULE_ID} (possible person name in changed prose)"
            )

    notes = (
        f"person-name check (mode={mode}, model={model_name}): inspected {len(items)} changed prose line(s)",
    )
    return PersonNameResult(
        warnings=tuple(warnings),
        notes=notes,
        applied_exemptions=frozenset(applied),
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
