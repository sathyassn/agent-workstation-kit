#!/usr/bin/env python3
"""Enforce the repository's self-contained Git contribution policy."""

from __future__ import annotations

import argparse
import fnmatch
import json
import os
import re
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path
from typing import TextIO


ROOT = Path(__file__).resolve().parents[1]
POLICY_PATH = ROOT / ".codeflow/policy.json"
# The branch where `codeflow task new` records id reservations.
CODEFLOW_REGISTRY_REF = "refs/heads/codeflow/registry"
# The only paths a registry commit may change to skip the full gate; the same
# shape as REGISTRY_RECORD_PATH_RE in tests/check_public_release.py.
REGISTRY_RECORD_PATH = re.compile(r"ids/[A-Z]{2,8}/[0-9]{1,9}\.toml")
# A full SHA-1 or SHA-256 object id, as ls-remote and cat-file print them.
OBJECT_ID = re.compile(r"[0-9a-f]{40}|[0-9a-f]{64}")
# How long pre-push waits to list the destination's live tips before it
# gives up and leaves them out of the range bound.
LS_REMOTE_TIMEOUT_SECONDS = 60
CONVENTIONAL_SUBJECT = re.compile(
    r"^(?P<type>[a-z][a-z0-9-]*)(?:\((?P<scope>[a-z0-9][a-z0-9._/-]*)\))?"
    r"(?P<breaking>!)?: (?P<description>.+)$"
)
HEADING = re.compile(r"^##\s+(.+?)\s*$", re.MULTILINE)
AI_ATTRIBUTION = re.compile(
    r"(?:co-authored-by:.*(?:claude|anthropic|chatgpt|codex|openai|grok)|"
    r"generated (?:by|with) (?:ai|claude|chatgpt|codex|grok))",
    re.IGNORECASE,
)
EMOJI = re.compile(
    "["
    "\U0001F1E6-\U0001F1FF"
    "\U0001F300-\U0001FAFF"
    "\U00002600-\U000027BF"
    "]"
)
SECRET_LIKE = re.compile(
    r"(?:AKIA[0-9A-Z]{16}|gh[pousr]_[A-Za-z0-9]{30,}|"
    r"glpat-[A-Za-z0-9_-]{20,}|sk-[A-Za-z0-9_-]{24,})"
)
FORBIDDEN_STAGED_NAMES = {
    ".env",
    "auth.json",
    "credentials.json",
    "id_ed25519",
    "id_rsa",
}


class DisciplineError(RuntimeError):
    """A policy violation suitable for concise command-line output."""


@dataclass(frozen=True)
class Policy:
    """The validated Git subset consumed by this repository's checker."""

    protected_branches: tuple[str, ...]
    commit_types: tuple[str, ...]
    commit_desc_max_len: int
    commit_subject_max_len: int
    commit_body_max_bullets: int
    commit_body_bullet_max_len: int
    commit_footer_tokens: tuple[str, ...]
    branch_prefixes: tuple[str, ...]
    pr_required_sections: tuple[str, ...]
    pr_code_sections: tuple[str, ...]
    breaking_watch_paths: tuple[str, ...]


def git(*args: str, check: bool = True, input_text: str | None = None) -> str:
    """Run Git in the repository and return stdout."""
    result = subprocess.run(
        ["git", *args],
        cwd=ROOT,
        check=False,
        capture_output=True,
        text=True,
        input=input_text,
    )
    if check and result.returncode != 0:
        detail = result.stderr.strip() or result.stdout.strip() or "Git command failed"
        raise DisciplineError(detail)
    return result.stdout


def _string_list(container: dict[str, object], key: str) -> tuple[str, ...]:
    value = container.get(key)
    if not isinstance(value, list) or not value or not all(
        isinstance(item, str) and item for item in value
    ):
        raise DisciplineError(f"policy key git.{key} must be a non-empty string list")
    return tuple(value)


def _positive_int(container: dict[str, object], key: str) -> int:
    value = container.get(key)
    if not isinstance(value, int) or isinstance(value, bool) or value <= 0:
        raise DisciplineError(f"policy key git.{key} must be a positive integer")
    return value


def load_policy(path: Path = POLICY_PATH) -> Policy:
    """Load and validate the policy fields enforced by the native checker."""
    try:
        raw = json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError as exc:
        raise DisciplineError(f"policy file is missing: {path}") from exc
    except json.JSONDecodeError as exc:
        raise DisciplineError(f"invalid policy JSON: {exc}") from exc
    if not isinstance(raw, dict) or raw.get("schema_version") != 1:
        raise DisciplineError("policy schema_version must be 1")
    rules = raw.get("git")
    if not isinstance(rules, dict):
        raise DisciplineError("policy must contain a git object")

    for key in (
        "commit_to_protected",
        "push_to_protected",
        "force_push_protected",
        "force_push_unprotected",
        "delete_protected",
        "hard_reset_protected",
        "merge_to_protected",
        "pr_merge_to_protected",
        "local_ref_protection",
        "hook_integrity",
        "commit_format",
        "commit_body",
        "ai_attribution",
        "commit_emoji",
        "pr_sections",
        "branch_naming",
        "secret_scan",
        "test_gate_on_push",
    ):
        if rules.get(key) != "block":
            raise DisciplineError(f"policy key git.{key} must remain 'block'")

    prefixes = _string_list(rules, "branch_prefixes")
    if any(not prefix.endswith("/") for prefix in prefixes):
        raise DisciplineError("every branch prefix must end with '/'")

    return Policy(
        protected_branches=_string_list(rules, "protected_branches"),
        commit_types=_string_list(rules, "commit_types"),
        commit_desc_max_len=_positive_int(rules, "commit_desc_max_len"),
        commit_subject_max_len=_positive_int(rules, "commit_subject_max_len"),
        commit_body_max_bullets=_positive_int(rules, "commit_body_max_bullets"),
        commit_body_bullet_max_len=_positive_int(
            rules, "commit_body_bullet_max_len"
        ),
        commit_footer_tokens=_string_list(rules, "commit_footer_tokens"),
        branch_prefixes=prefixes,
        pr_required_sections=_string_list(rules, "pr_required_sections"),
        pr_code_sections=_string_list(rules, "pr_code_sections"),
        breaking_watch_paths=_string_list(rules, "breaking_watch_paths"),
    )


def current_branch() -> str:
    """Return the current branch, rejecting detached HEAD."""
    branch = git("branch", "--show-current").strip()
    if not branch:
        raise DisciplineError("detached HEAD is not a valid contribution branch")
    return branch


def validate_branch(
    branch: str, policy: Policy, *, allow_protected: bool = False
) -> None:
    """Validate a contribution branch against the configured prefixes."""
    if branch in policy.protected_branches:
        if allow_protected:
            return
        raise DisciplineError(f"protected branch is not writable: {branch}")
    if not any(branch.startswith(prefix) for prefix in policy.branch_prefixes):
        allowed = ", ".join(policy.branch_prefixes)
        raise DisciplineError(f"branch '{branch}' must start with one of: {allowed}")
    remainder = branch.split("/", 1)[1]
    if branch.startswith("dependabot/"):
        if (
            re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._+@~/-]*", remainder)
            and ".." not in remainder
            and "//" not in remainder
            and "@{" not in remainder
        ):
            return
        raise DisciplineError("Dependabot branch description is invalid")
    # CodeFlow anchors a standalone task's record on task/TSK-NNN-<slug>, so
    # task/ takes that form and nothing else.
    if branch.startswith("task/"):
        if not re.fullmatch(r"TSK-[0-9]{3,}(?:-[a-z0-9]+)+", remainder):
            raise DisciplineError(
                "task/ branch must be task/TSK-<three or more digits>-<slug>, "
                "with a lower-case kebab-case slug"
            )
        return
    # A planning branch may name its epic first; the rest follows the common form.
    if branch.startswith("plan/"):
        remainder = re.sub(r"\AEPC-[0-9]{3,}-", "", remainder)
    if not re.fullmatch(
        r"(?:TSK-[0-9]+|[a-z0-9]+)(?:-(?:TSK-[0-9]+|[a-z0-9]+))*", remainder
    ):
        raise DisciplineError(
            "branch description must be lower-case kebab-case "
            "(with optional TSK-<digits> token)"
        )


def _visible_message_lines(message: str) -> list[str]:
    return [line.rstrip() for line in message.splitlines() if not line.startswith("#")]


def validate_message(
    message: str, policy: Policy, *, allow_generated_body: bool = False
) -> None:
    """Validate one non-merge commit message."""
    lines = _visible_message_lines(message)
    while lines and not lines[-1]:
        lines.pop()
    if not lines or not lines[0]:
        raise DisciplineError("commit message is empty")
    subject = lines[0]
    if subject.startswith("Merge "):
        return
    if len(subject) > policy.commit_subject_max_len:
        raise DisciplineError(
            f"commit subject exceeds {policy.commit_subject_max_len} characters"
        )
    match = CONVENTIONAL_SUBJECT.fullmatch(subject)
    if not match:
        raise DisciplineError("commit subject must use type(scope): description")
    if match.group("type") not in policy.commit_types:
        allowed = ", ".join(policy.commit_types)
        raise DisciplineError(f"commit type must be one of: {allowed}")
    description = match.group("description")
    if len(description) > policy.commit_desc_max_len:
        raise DisciplineError(
            f"commit description exceeds {policy.commit_desc_max_len} characters"
        )
    if description.endswith("."):
        raise DisciplineError("commit description must not end with a period")
    visible_message = "\n".join(lines)
    if AI_ATTRIBUTION.search(visible_message):
        raise DisciplineError("AI attribution is not allowed in commit messages")
    if EMOJI.search(visible_message):
        raise DisciplineError("emoji is not allowed in commit messages")

    if allow_generated_body:
        if match.group("breaking") and "BREAKING CHANGE:" not in visible_message:
            raise DisciplineError(
                "a breaking subject requires a BREAKING CHANGE: footer"
            )
        return

    body = lines[1:]
    while body and not body[0]:
        body.pop(0)
    bullets = 0
    breaking_footer = False
    allowed_footers = (*policy.commit_footer_tokens, "BREAKING CHANGE")
    for line in body:
        if not line:
            continue
        footer = next(
            (token for token in allowed_footers if line.startswith(f"{token}:")),
            None,
        )
        if footer:
            breaking_footer = breaking_footer or footer == "BREAKING CHANGE"
            continue
        if not line.startswith("- "):
            raise DisciplineError("commit body may contain only short '-' bullets")
        bullets += 1
        if len(line) > policy.commit_body_bullet_max_len:
            raise DisciplineError(
                "commit body bullet exceeds "
                f"{policy.commit_body_bullet_max_len} characters"
            )
    if bullets > policy.commit_body_max_bullets:
        raise DisciplineError(
            f"commit body has more than {policy.commit_body_max_bullets} bullets"
        )
    if match.group("breaking") and not breaking_footer:
        raise DisciplineError("a breaking subject requires a BREAKING CHANGE: footer")


def warn_unmarked_contract_change(
    message: str, paths: list[str], policy: Policy
) -> None:
    """Warn when declared contract surfaces change without a breaking marker."""
    lines = _visible_message_lines(message)
    if not lines or "!:" in lines[0] or "BREAKING CHANGE:" in message:
        return
    watched = sorted(
        path
        for path in paths
        if any(
            fnmatch.fnmatchcase(path, pattern)
            for pattern in policy.breaking_watch_paths
        )
    )
    if watched:
        print(
            "Git discipline warning: review whether this changes a consumed contract: "
            + ", ".join(watched),
            file=sys.stderr,
        )


def _staged_paths() -> list[str]:
    return [
        item
        for item in git(
            "diff", "--cached", "--name-only", "--diff-filter=ACMR"
        ).splitlines()
        if item
    ]


def validate_staged_secrets() -> None:
    """Reject obvious credential files and secret-shaped staged additions."""
    for relative in _staged_paths():
        path = Path(relative)
        if (
            path.name in FORBIDDEN_STAGED_NAMES
            or path.suffix.lower() in {".key", ".pem", ".p12", ".pfx"}
        ):
            raise DisciplineError(
                f"credential-like file must not be staged: {relative}"
            )
    added = git("diff", "--cached", "--no-ext-diff", "--unified=0", "--")
    additions = "\n".join(
        line[1:]
        for line in added.splitlines()
        if line.startswith("+") and not line.startswith("+++")
    )
    if SECRET_LIKE.search(additions):
        raise DisciplineError("secret-shaped value found in staged additions")


def validate_pr_body(body: str, policy: Policy, *, code_change: bool) -> None:
    """Validate required PR sections plus attribution and emoji rules."""
    if AI_ATTRIBUTION.search(body):
        raise DisciplineError("AI attribution is not allowed in pull-request bodies")
    if EMOJI.search(body):
        raise DisciplineError("emoji is not allowed in pull-request bodies")
    headings = {heading.strip().lower() for heading in HEADING.findall(body)}
    required = list(policy.pr_required_sections)
    if code_change:
        required.extend(policy.pr_code_sections)
    missing = [section for section in required if section.lower() not in headings]
    if missing:
        raise DisciplineError(
            "pull-request body is missing sections: " + ", ".join(missing)
        )


def _changed_paths(base: str, head: str) -> list[str]:
    return [
        item
        for item in git("diff", "--name-only", base, head).splitlines()
        if item
    ]


def _is_docs_only(paths: list[str]) -> bool:
    top_level_docs = {
        "CHANGELOG.md",
        "CODE_OF_CONDUCT.md",
        "CONTRIBUTING.md",
        "README.md",
        "SECURITY.md",
    }
    return bool(paths) and all(
        path.startswith("docs/")
        or path in top_level_docs
        or Path(path).name.startswith("LICENSE")
        or path == ".github/pull_request_template.md"
        for path in paths
    )


def validate_commit_range(
    base: str,
    head: str,
    policy: Policy,
    *,
    allow_generated_body: bool = False,
) -> None:
    """Validate every non-merge commit in an explicit, bounded range."""
    commits = [
        item
        for item in git(
            "rev-list", "--reverse", "--no-merges", f"{base}..{head}"
        ).splitlines()
        if item
    ]
    if not commits:
        raise DisciplineError(f"commit range is empty: {base}..{head}")
    for commit in commits:
        message = git("show", "-s", "--format=%B", commit)
        try:
            validate_message(
                message, policy, allow_generated_body=allow_generated_body
            )
        except DisciplineError as exc:
            short = git("rev-parse", "--short", commit).strip()
            raise DisciplineError(f"commit {short}: {exc}") from exc
        paths = [
            item
            for item in git(
                "diff-tree", "--no-commit-id", "--name-only", "-r", commit
            ).splitlines()
            if item
        ]
        warn_unmarked_contract_change(message, paths, policy)


def _is_ancestor(old: str, new: str) -> bool:
    result = subprocess.run(
        ["git", "merge-base", "--is-ancestor", old, new],
        cwd=ROOT,
        check=False,
        capture_output=True,
        text=True,
    )
    return result.returncode == 0


def _is_zero_oid(value: str) -> bool:
    """Recognize Git's null object ID for either SHA-1 or SHA-256 repositories."""
    return bool(value) and set(value) == {"0"}


def _protected_sync_head(branch: str) -> str:
    """Return the exact configured upstream tip used to prove a safe sync."""
    upstream = git(
        "rev-parse",
        "--symbolic-full-name",
        f"{branch}@{{upstream}}",
        check=False,
    ).strip()
    if not upstream:
        return ""
    return git("rev-parse", "--verify", upstream, check=False).strip()


def _peel_commit(oid: str, ref_label: str) -> str:
    """Dereference a commit or annotated tag OID to its commit SHA, failing closed otherwise."""
    peeled = git("rev-parse", "--verify", f"{oid}^{{commit}}", check=False).strip()
    if peeled:
        return peeled
    obj_type = git("cat-file", "-t", oid, check=False).strip() or "unknown"
    raise DisciplineError(
        f"refusing to push non-commit object ({obj_type}) to {ref_label}"
    )


def _collect_tag_objects(oid: str, *, max_depth: int = 16) -> list[str]:
    """Return every annotated tag object OID in a (possibly nested) tag chain.

    Fails closed on cycles, malformed tag headers, or chains deeper than max_depth.
    """
    tags: list[str] = []
    seen: set[str] = set()
    current = oid
    while True:
        obj_type = git("cat-file", "-t", current, check=False).strip()
        if obj_type != "tag":
            break
        if current in seen:
            raise DisciplineError(f"cyclic annotated tag chain at {current}")
        if len(tags) >= max_depth:
            raise DisciplineError(
                f"annotated tag chain exceeded maximum depth ({max_depth})"
            )
        seen.add(current)
        tags.append(current)
        raw = git("cat-file", "tag", current)
        header = raw.split("\n\n", 1)[0]
        target = ""
        for line in header.splitlines():
            if line.startswith("object "):
                target = line.split(" ", 1)[1].strip()
                break
        if not target:
            raise DisciplineError(f"malformed annotated tag object: {current}")
        current = target
    return tags


def _destination_commits(remote_location: str | None) -> list[str]:
    """Return local commits that the push destination holds now, from its live tips.

    Local refs/remotes/<remote>/* can be stale: a branch deleted or rewound on
    the destination still shows there until the next fetch, and a commit it
    hid would never be scanned. So the destination's branch and tag tips are
    read live with ls-remote at the exact location pre-push was given, and
    only tips that exist here as commits are returned. A missing location, a
    failed, timed-out or empty listing, or an unreadable tip adds nothing.
    """
    location = (remote_location or "").strip()
    if not location or location.startswith("-"):
        return []
    env = os.environ.copy()
    env["GIT_TERMINAL_PROMPT"] = "0"
    try:
        listing = subprocess.run(
            ["git", "ls-remote", "--heads", "--tags", location],
            cwd=ROOT,
            check=False,
            capture_output=True,
            text=True,
            timeout=LS_REMOTE_TIMEOUT_SECONDS,
            env=env,
        )
    except (subprocess.TimeoutExpired, OSError):
        return []
    if listing.returncode != 0:
        return []
    tips: list[str] = []
    seen: set[str] = set()
    for line in listing.stdout.splitlines():
        oid, _, refname = line.partition("\t")
        if not refname or not OBJECT_ID.fullmatch(oid) or _is_zero_oid(oid) or oid in seen:
            continue
        seen.add(oid)
        tips.append(oid)
    if not tips:
        return []
    # A tip this repository does not hold, or one that is not a commit or a
    # tag of one, prints "missing" or another type and is left out.
    checked = git(
        "cat-file",
        "--batch-check=%(objectname) %(objecttype)",
        check=False,
        input_text="".join(f"{oid}^{{commit}}\n" for oid in tips),
    )
    commits: list[str] = []
    kept: set[str] = set()
    for line in checked.splitlines():
        fields = line.split()
        if len(fields) == 2 and fields[1] == "commit" and OBJECT_ID.fullmatch(fields[0]):
            if fields[0] not in kept:
                kept.add(fields[0])
                commits.append(fields[0])
    return commits


def _pushed_commits(
    local_oid: str,
    remote_oid: str,
    *,
    destination_commits: list[str] | None = None,
    ref_label: str = "ref",
) -> list[str]:
    """Return every new commit being pushed to the destination remote.

    A commit the destination already holds is not new. Commits reachable from
    the destination's verified live tips (see _destination_commits) are left
    out, for an existing remote branch as well as a new one: a branch that
    merges the remote's main must not rescan main's history. Local
    remote-tracking refs are never used. Without verified tips only the remote
    branch's old tip bounds the range.
    """
    commit_oid = _peel_commit(local_oid, ref_label)
    exclusions: list[str] = []
    if not _is_zero_oid(remote_oid):
        exclusions.append(f"^{_peel_commit(remote_oid, ref_label)}")
    exclusions.extend(f"^{oid}" for oid in destination_commits or ())
    raw = git(
        "rev-list",
        "--reverse",
        "--stdin",
        commit_oid,
        input_text="".join(f"{item}\n" for item in exclusions),
    )
    return [item for item in raw.splitlines() if item]


def _is_registry_record_commit(sha: str) -> bool:
    """Return True when a non-merge commit only adds or edits registry record files."""
    parents = git("rev-list", "--parents", "-n", "1", sha, check=False).split()
    if len(parents) != 2:
        # A merge, a root commit or an unreadable commit gets the full gate.
        return False
    raw = git(
        "diff-tree", "-r", "--root", "--no-renames", "--no-commit-id", "--raw", "-z", sha,
        check=False,
    )
    fields = raw.split("\0")
    if fields and not fields[-1]:
        fields.pop()
    if not fields or len(fields) % 2:
        return False
    for index in range(0, len(fields), 2):
        meta, path = fields[index], fields[index + 1]
        parts = meta.lstrip(":").split()
        if len(parts) != 5 or parts[4] not in ("A", "M") or parts[1] != "100644":
            return False
        if not REGISTRY_RECORD_PATH.fullmatch(path):
            return False
    return True


def _registry_only_push_skips_gate(
    updates: list[list[str]],
    non_delete_updates: list[tuple[str, str, str]],
    *,
    destination_commits: list[str],
) -> bool:
    """Return True when every update fast-forwards the id registry ref with record files only.

    Anything else runs the full gate: a delete, another ref, a new registry
    branch (no remote object), a range that cannot be read, a merge commit,
    or any path outside the registry's record files.
    """
    if not non_delete_updates or len(non_delete_updates) != len(updates):
        return False
    for local_oid, remote_oid, remote_ref in non_delete_updates:
        if remote_ref != CODEFLOW_REGISTRY_REF or _is_zero_oid(remote_oid):
            return False
        try:
            shas = _pushed_commits(
                local_oid,
                remote_oid,
                destination_commits=destination_commits,
                ref_label=remote_ref,
            )
        except DisciplineError:
            return False
        if not shas or not all(_is_registry_record_commit(sha) for sha in shas):
            return False
    return True


def run_pre_push(
    stdin: TextIO,
    policy: Policy,
    *,
    remote_name: str | None = None,
    remote_location: str | None = None,
) -> None:
    """Validate ref updates from Git's pre-push protocol, then run the full gate."""
    updates = [line.split() for line in stdin if line.strip()]
    non_delete_updates: list[tuple[str, str, str]] = []
    for fields in updates:
        if len(fields) != 4:
            raise DisciplineError("unexpected pre-push input")
        local_ref, local_oid, remote_ref, remote_oid = fields
        if remote_ref.startswith("refs/heads/"):
            branch = remote_ref.removeprefix("refs/heads/")
            if branch in policy.protected_branches:
                raise DisciplineError(
                    f"direct push to protected branch is blocked: {branch}"
                )
            validate_branch(branch, policy)
            if _is_zero_oid(local_oid):
                continue
            if not _is_zero_oid(remote_oid) and not _is_ancestor(remote_oid, local_oid):
                raise DisciplineError(f"force push is blocked: {branch}")
        if _is_zero_oid(local_oid):
            continue
        non_delete_updates.append((local_oid, remote_oid, remote_ref))
    if updates:
        gate_env = os.environ.copy()
        for inherited_git_key in ("GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"):
            gate_env.pop(inherited_git_key, None)
        # Only the destination's live tips bound the pushed range; remote_name
        # is not used, because its tracking refs can be stale.
        destination_commits = (
            _destination_commits(remote_location) if non_delete_updates else []
        )
        # A registry-only push of id record files skips the full gate; the
        # commit-range privacy scan below still runs on those commits.
        if not _registry_only_push_skips_gate(
            updates,
            non_delete_updates,
            destination_commits=destination_commits,
        ):
            try:
                result = subprocess.run(
                    ["make", "IDENTITY_SOURCE=local", "ci-check"],
                    cwd=ROOT,
                    check=False,
                    timeout=600,
                    env=gate_env,
                )
            except subprocess.TimeoutExpired as exc:
                raise DisciplineError(
                    "pre-push repository gate exceeded 10 minutes"
                ) from exc
            if result.returncode != 0:
                raise DisciplineError("pre-push repository gate failed")

        scanner = ROOT / "tests/check_public_release.py"
        if non_delete_updates and scanner.is_file():
            commits: list[str] = []
            seen_commits: set[str] = set()
            tag_objects: list[str] = []
            seen_tags: set[str] = set()
            # A commit gets the scan's registry issuer allowance only when every
            # update that pushes it targets the CodeFlow id registry ref.
            registry_only: dict[str, bool] = {}
            for local_oid, remote_oid, remote_ref in non_delete_updates:
                for tag_oid in _collect_tag_objects(local_oid):
                    if tag_oid not in seen_tags:
                        seen_tags.add(tag_oid)
                        tag_objects.append(tag_oid)
                to_registry = remote_ref == CODEFLOW_REGISTRY_REF
                for sha in _pushed_commits(
                    local_oid,
                    remote_oid,
                    destination_commits=destination_commits,
                    ref_label=remote_ref,
                ):
                    registry_only[sha] = registry_only.get(sha, True) and to_registry
                    if sha not in seen_commits:
                        seen_commits.add(sha)
                        commits.append(sha)
            registry_commits = [sha for sha in commits if registry_only[sha]]
            if commits or tag_objects:
                cmd = [
                    sys.executable,
                    "-I",
                    "-B",
                    str(scanner),
                    "--identity-source",
                    "local",
                ]
                if commits:
                    cmd.extend(["--commits", *commits])
                if registry_commits:
                    cmd.extend(["--registry-commits", *registry_commits])
                if tag_objects:
                    cmd.extend(["--tag-objects", *tag_objects])
                try:
                    scan_result = subprocess.run(
                        cmd,
                        cwd=ROOT,
                        check=False,
                        timeout=600,
                        env=gate_env,
                    )
                except subprocess.TimeoutExpired as exc:
                    raise DisciplineError(
                        "pre-push commit-range privacy scan exceeded 10 minutes"
                    ) from exc
                if scan_result.returncode != 0:
                    raise DisciplineError("pre-push commit-range privacy scan failed")


def run_reference_transaction(stage: str, stdin: TextIO, policy: Policy) -> None:
    """Allow exact upstream syncs but block other protected local ref changes."""
    # Git 2.54 adds preparing before refs are locked and symbolic refs resolve.
    # Enforce the existing policy at prepared on every supported Git version.
    if stage != "prepared":
        return
    for line in stdin:
        fields = line.split()
        if len(fields) != 3:
            continue
        _old_oid, new_oid, ref = fields
        if ref.startswith("refs/heads/"):
            branch = ref.removeprefix("refs/heads/")
            if branch not in policy.protected_branches:
                continue
            # Packing a loose ref creates a packed record (old=zero) without
            # changing its logical value. The zero-old-value packed record is safe when
            # the logical ref already matches. Never allow ambiguous deletion.
            current = git("rev-parse", "--verify", ref, check=False).strip()
            if _is_zero_oid(_old_oid) and not _is_zero_oid(new_oid) and current == new_oid:
                continue
            sync_head = _protected_sync_head(branch)
            if not sync_head:
                raise DisciplineError(
                    f"protected branch has no configured upstream: {branch}"
                )
            if _is_zero_oid(new_oid) or new_oid != sync_head:
                raise DisciplineError(
                    "local update that is not an exact upstream sync is blocked: "
                    f"{branch}"
                )


def command_policy(_args: argparse.Namespace, policy: Policy) -> None:
    print(f"Git discipline policy is valid: {POLICY_PATH.relative_to(ROOT)}")


def command_pre_commit(_args: argparse.Namespace, policy: Policy) -> None:
    validate_branch(current_branch(), policy)
    validate_staged_secrets()


def command_commit_msg(args: argparse.Namespace, policy: Policy) -> None:
    validate_branch(current_branch(), policy)
    message = Path(args.message_file).read_text(encoding="utf-8")
    validate_message(message, policy)
    warn_unmarked_contract_change(message, _staged_paths(), policy)


def command_pre_merge(_args: argparse.Namespace, policy: Policy) -> None:
    validate_branch(current_branch(), policy)


def command_pre_push(args: argparse.Namespace, policy: Policy) -> None:
    run_pre_push(
        sys.stdin,
        policy,
        remote_name=getattr(args, "remote_name", None),
        remote_location=getattr(args, "remote_location", None),
    )


def command_reference(args: argparse.Namespace, policy: Policy) -> None:
    run_reference_transaction(args.stage, sys.stdin, policy)


def command_ci(args: argparse.Namespace, policy: Policy) -> None:
    head_repository = getattr(args, "head_repository", "")
    base_repository = getattr(args, "base_repository", "")
    is_fork = bool(
        head_repository
        and base_repository
        and head_repository != base_repository
    )
    actor = getattr(args, "actor", "")
    is_dependabot = actor == "dependabot[bot]" and args.branch.startswith(
        "dependabot/"
    )
    validate_branch(args.branch, policy, allow_protected=is_fork)
    validate_commit_range(
        args.base,
        args.head,
        policy,
        allow_generated_body=is_dependabot,
    )
    body = os.environ.get(args.pr_body_env)
    if body is None:
        raise DisciplineError(f"environment variable is missing: {args.pr_body_env}")
    if not is_dependabot:
        validate_pr_body(
            body,
            policy,
            code_change=not _is_docs_only(_changed_paths(args.base, args.head)),
        )
    print(f"Git discipline passed for {args.base}..{args.head} on {args.branch}")


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    subparsers = parser.add_subparsers(dest="command", required=True)
    subparsers.add_parser("policy", help="validate the checked-in policy")
    subparsers.add_parser("pre-commit", help="run the pre-commit policy")
    commit_msg = subparsers.add_parser("commit-msg", help="validate a message file")
    commit_msg.add_argument("message_file")
    subparsers.add_parser("pre-merge-commit", help="block merges on protected branches")
    pre_push = subparsers.add_parser(
        "pre-push", help="validate ref updates and run the full gate"
    )
    pre_push.add_argument("remote_name", nargs="?")
    pre_push.add_argument("remote_location", nargs="?")
    reference = subparsers.add_parser(
        "reference-transaction", help="protect local branch refs"
    )
    reference.add_argument("stage", choices=("preparing", "prepared", "committed", "aborted"))
    ci = subparsers.add_parser("ci", help="validate a pull-request commit range")
    ci.add_argument("--base", required=True)
    ci.add_argument("--head", required=True)
    ci.add_argument("--branch", required=True)
    ci.add_argument("--head-repository", default="")
    ci.add_argument("--base-repository", default="")
    ci.add_argument("--actor", default="")
    ci.add_argument("--pr-body-env", required=True)
    return parser


COMMANDS = {
    "policy": command_policy,
    "pre-commit": command_pre_commit,
    "commit-msg": command_commit_msg,
    "pre-merge-commit": command_pre_merge,
    "pre-push": command_pre_push,
    "reference-transaction": command_reference,
    "ci": command_ci,
}


def main() -> int:
    args = build_parser().parse_args()
    try:
        policy = load_policy()
        COMMANDS[args.command](args, policy)
    except (DisciplineError, OSError) as exc:
        print(f"Git discipline blocked the operation: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
