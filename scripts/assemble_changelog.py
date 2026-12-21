#!/usr/bin/env python3
"""Check the changelog fragments and assemble them into CHANGELOG.md for a release.

Each pull request adds one file under changelog.d/ instead of editing
CHANGELOG.md. A release moves every entry, from the [Unreleased] section and
from the fragments, under one dated version heading and deletes the fragments.

The default is a preview that writes nothing. Only --apply changes files.
"""

from __future__ import annotations

import argparse
import datetime
import os
import re
import sys
import tempfile
from dataclasses import dataclass, field
from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]
FRAGMENT_FOLDER = "changelog.d"
README_NAME = "README.md"
# The order in which a release lists its groups.
GROUPS = ("Added", "Changed", "Deprecated", "Removed", "Fixed", "Security", "Upgrade notes")
UNRELEASED = "## [Unreleased]"

# A task fragment, with an optional suffix for a second pull request of a task.
TASK_FRAGMENT = re.compile(r"TSK-([0-9]{3,})(?:-[a-z0-9]+)*\.md")
# A fragment for a change without a task, for example a dependency update.
OTHER_FRAGMENT = re.compile(r"(?!tsk-)[a-z0-9]+(?:-[a-z0-9]+)*\.md")
# Semantic Versioning 2.0.0: a numeric pre-release part has no leading zero.
SEMVER = re.compile(
    r"(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)"
    r"(?:-(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?"
    r"(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?"
)
ISO_DATE = re.compile(r"[0-9]{4}-[0-9]{2}-[0-9]{2}")
DATED_HEADING = re.compile(r"## \[([^\]]+)\] - ([0-9]{4}-[0-9]{2}-[0-9]{2})")
PLANNED_LINE = re.compile(r"Planned as release \S+\.")
LINK_DEFINITION = re.compile(r"\[[^\]]+\]:\s+\S+")
INLINE_CODE = re.compile(r"(?<![`\\])(`+)(?!`).*?(?<!`)\1(?!`)")
# A link target, plain or in angle brackets: [text](address), [text](<address>).
INLINE_LINK_TARGET = re.compile(r"\]\(\s*(?:<([^<>]*)>|([^)\s]*))")
# A plain http:// address, a www. name (GitHub links it over http), an autolink
# with another scheme, such as <mailto:...>, or an email autolink.
INSECURE_ADDRESS = re.compile(
    r"\bhttp://|(?<![\w/.-])www\.|<(?!https://)[a-z][a-z0-9+.-]*:[^\s<>]*>|<[^\s<>@/:]+@[^\s<>]+>", re.IGNORECASE
)
# [#12], [text][label] or [label]: fragments cannot define labels.
BARE_LABEL = re.compile(r"\[[^\[\]]*\](?!\()")
# How an entry ends: a task ID or a pull request address, then closing
# brackets and a full stop at most.
ENTRY_REFERENCE = re.compile(r"(?:\bTSK-[0-9]{3,}|https://[^\s()<>\[\]]+/pull/[0-9]+)[)>]*\.?$")


class ChangelogError(Exception):
    """The changelog or the request cannot be assembled as given."""


@dataclass(frozen=True)
class Fragment:
    """One valid fragment file and its entries by group."""

    path: Path
    entries: dict[str, list[str]]


@dataclass
class Section:
    """The body of one version section of CHANGELOG.md."""

    prelude: list[str] = field(default_factory=list)
    groups: dict[str, list[str]] = field(default_factory=dict)
    definitions: list[str] = field(default_factory=list)

    def is_empty(self) -> bool:
        return not (self.prelude or self.definitions or any(self.groups.values()))


def fragment_order(name: str) -> tuple[int, int, str]:
    """Task fragments by task number, then the others by name."""
    match = TASK_FRAGMENT.fullmatch(name)
    return (0, int(match.group(1)), name) if match else (1, 0, name)


def parse_fragment(text: str) -> tuple[dict[str, list[str]], list[str]]:
    """Return the entries by group and the problems found in one fragment."""
    entries: dict[str, list[str]] = {}
    problems: list[str] = []
    group: str | None = None
    in_entry = False
    for number, raw in enumerate(text.splitlines(), start=1):
        line = raw.rstrip()
        if not line:
            in_entry = False
            continue
        if line.startswith("### "):
            group, in_entry = line[4:].strip(), False
            if group not in GROUPS:
                problems.append(f"line {number}: unknown group {group!r}; use one of: {', '.join(GROUPS)}")
            elif group in entries:
                problems.append(f"line {number}: group {group!r} appears twice")
            entries.setdefault(group, [])
            continue
        if line.startswith("- ") and line[2:].strip():
            if group is None:
                problems.append(f"line {number}: an entry must follow a group heading such as '### Added'")
                continue
            entries[group].append(line)
            in_entry = True
        elif line.startswith("  ") and in_entry and group is not None:
            entries[group][-1] += "\n" + line
        else:
            in_entry = False
            problems.append(
                f"line {number}: expected a '### Group' heading, a '- ' entry, or a continuation "
                "line indented by two spaces directly below its entry"
            )
            continue
    for name, items in entries.items():
        if not items:
            problems.append(f"group {name!r} has no entry")
        for entry in items:
            problems.extend(f"entry {entry.splitlines()[0]!r}: {problem}" for problem in entry_problems(entry))
    if not entries and not problems:
        problems.append("the fragment has no entry")
    return entries, problems


def entry_problems(entry: str) -> list[str]:
    """Check the links and the closing reference of one entry, outside inline code."""
    # An entry is one paragraph, so a code span or a link may wrap across lines.
    visible = INLINE_CODE.sub("", " ".join(entry.split()))
    targets = [bracketed or plain for bracketed, plain in INLINE_LINK_TARGET.findall(visible)]
    problems = [
        f"link target {target!r} would break when the entry moves to CHANGELOG.md; "
        "use a full https:// address or name the path in backticks"
        for target in targets if not target.startswith("https://")
    ]
    if INSECURE_ADDRESS.search(visible):
        problems.append("use a full https:// address, not http://, www., an email address or another scheme")
    if BARE_LABEL.search(visible):
        problems.append(
            "a label such as [#12] or [text][label] has no definition here; write the task ID or a full "
            "https:// link, and put literal square brackets in backticks"
        )
    if not ENTRY_REFERENCE.search(visible):
        problems.append(
            "the entry must end with its task ID, such as (TSK-123), or with a full https:// link to its pull request"
        )
    return problems


def load_fragments(root: Path) -> tuple[list[Fragment], list[str]]:
    """Read every fragment in release order, with the problems found."""
    folder = root / FRAGMENT_FOLDER
    try:
        if folder.is_symlink() or not folder.is_dir():
            return [], [f"{FRAGMENT_FOLDER}/ is missing or is not a folder"]
        names = {entry.name for entry in folder.iterdir()}
    except OSError as exc:
        return [], [f"{FRAGMENT_FOLDER}/ cannot be read: {exc.strerror or exc}"]
    fragments: list[Fragment] = []
    issues: list[str] = []
    if README_NAME not in names:
        issues.append(f"{FRAGMENT_FOLDER}/{README_NAME} is missing")
    # Finder writes .DS_Store files; Git ignores them here.
    for name in sorted(names - {README_NAME, ".DS_Store"}, key=fragment_order):
        path = folder / name
        label = f"{FRAGMENT_FOLDER}/{name}"
        try:
            if path.is_symlink() or not path.is_file():
                issues.append(f"{label}: a fragment must be a regular file")
                continue
            if not (TASK_FRAGMENT.fullmatch(name) or OTHER_FRAGMENT.fullmatch(name)):
                issues.append(f"{label}: name it TSK-NNN.md, TSK-NNN-suffix.md, or lowercase-words.md without a task")
                continue
            text = path.read_text(encoding="utf-8")
        except OSError as exc:
            issues.append(f"{label}: cannot be read: {exc.strerror or exc}")
            continue
        except UnicodeDecodeError:
            issues.append(f"{label}: is not UTF-8 text")
            continue
        entries, problems = parse_fragment(text)
        issues.extend(f"{label}: {problem}" for problem in problems)
        if not problems:
            fragments.append(Fragment(path, entries))
    return fragments, issues


def _trim(lines: list[str]) -> list[str]:
    """Drop blank lines at both ends."""
    start, end = 0, len(lines)
    while start < end and not lines[start].strip():
        start += 1
    while end > start and not lines[end - 1].strip():
        end -= 1
    return lines[start:end]


def parse_section(lines: list[str]) -> Section:
    """Split the body of a version section into its groups, keeping entry text as is."""
    section = Section()
    bodies: dict[str, list[str]] = {}
    group: str | None = None
    for line in lines:
        if line.startswith("### "):
            group = line[4:].strip()
            if group not in GROUPS:
                raise ChangelogError(f"CHANGELOG.md has an unknown group {group!r} in the section to release")
            bodies[group] = _trim(bodies.get(group, []))
        elif LINK_DEFINITION.fullmatch(line.strip()):
            section.definitions.append(line.strip())
        elif group is None:
            if not PLANNED_LINE.fullmatch(line.strip()):
                section.prelude.append(line)
        else:
            bodies[group].append(line)
    section.prelude = _trim(section.prelude)
    section.groups = {name: split_entries(_trim(body)) for name, body in bodies.items()}
    return section


def split_entries(lines: list[str]) -> list[str]:
    """Split a group body into entries; every line stays with the entry above it."""
    entries: list[list[str]] = []
    for line in lines:
        if line.startswith("- ") or not entries:
            entries.append([line])
        else:
            entries[-1].append(line)
    return ["\n".join(entry) for entry in entries]


def render_section(heading: str, section: Section) -> str:
    """Render one version section with its groups in the fixed order."""
    blocks = [heading]
    if section.prelude:
        blocks.append("\n".join(section.prelude))
    for group in GROUPS:
        if section.groups.get(group):
            blocks.append(f"### {group}\n\n" + "\n".join(section.groups[group]))
    if section.definitions:
        blocks.append("\n".join(dict.fromkeys(section.definitions)))
    return "\n\n".join(blocks) + "\n"


def assemble(changelog: str, fragments: list[Fragment], version: str, date: str) -> tuple[str, str]:
    """Return the new CHANGELOG.md text and the release section on its own.

    A release is always assembled from all of its sources at once. An entry
    already in a release section no longer names its fragment, so adding to that
    section could neither keep the task order nor tell a repeated entry from an
    equal one.
    """
    lines = changelog.splitlines()
    headings = [index for index, line in enumerate(lines) if line.startswith("## ")]
    if not headings or lines[headings[0]].rstrip() != UNRELEASED:
        raise ChangelogError(f"the first version heading of CHANGELOG.md must be {UNRELEASED}")
    start = headings[0]
    after = headings[1] if len(headings) > 1 else len(lines)
    release = parse_section(lines[start + 1:after])

    heading = f"## [{version}] - {date}"
    for index in headings[1:]:
        match = DATED_HEADING.fullmatch(lines[index].rstrip())
        if not match or match.group(1) != version:
            continue
        if index == after and match.group(2) == date and release.is_empty() and not fragments:
            end = headings[2] if len(headings) > 2 else len(lines)
            return changelog, "\n".join(_trim(lines[index:end])) + "\n"
        raise ChangelogError(
            f"CHANGELOG.md already has release {version} dated {match.group(2)}; to assemble it again, first "
            f"restore CHANGELOG.md and {FRAGMENT_FOLDER}/ from main (see docs/maintenance/releasing.md)"
        )

    for fragment in fragments:
        for group, entries in fragment.entries.items():
            release.groups.setdefault(group, []).extend(entries)
    if not any(release.groups.values()):
        raise ChangelogError("there is no entry to release, in [Unreleased] or in " + FRAGMENT_FOLDER + "/")
    section = render_section(heading, release)

    before = "\n".join(lines[:start])
    rest = "\n".join(lines[after:])
    text = (before + "\n" if before else "") + UNRELEASED + "\n\n" + section
    return text + ("\n" + rest + "\n" if rest else ""), section


def write_atomic(path: Path, text: str) -> None:
    """Replace PATH in one step, keeping its mode."""
    descriptor, name = tempfile.mkstemp(prefix=path.name + ".", dir=path.parent)
    try:
        with os.fdopen(descriptor, "w", encoding="utf-8") as stream:
            stream.write(text)
        os.chmod(name, path.stat().st_mode & 0o777)
        os.replace(name, path)
    except BaseException:
        Path(name).unlink(missing_ok=True)
        raise


def is_date(value: str) -> bool:
    """Report whether VALUE is a calendar date written as YYYY-MM-DD."""
    try:
        return bool(ISO_DATE.fullmatch(value) and datetime.date.fromisoformat(value))
    except ValueError:
        return False


def is_release_heading(line: str) -> bool:
    """Report whether LINE is a heading that a release writes. The repository check uses this too."""
    match = DATED_HEADING.fullmatch(line.rstrip())
    return bool(match and SEMVER.fullmatch(match.group(1)) and is_date(match.group(2)))


def valid_date(value: str) -> str:
    if not is_date(value):
        raise argparse.ArgumentTypeError(f"{value!r} is not a date in the form YYYY-MM-DD")
    return value


def valid_version(value: str) -> str:
    if not SEMVER.fullmatch(value):
        raise argparse.ArgumentTypeError(f"{value!r} is not a Semantic Versioning version (without a leading v)")
    return value


def main(argv: list[str] | None = None, root: Path = ROOT) -> int:
    parser = argparse.ArgumentParser(
        description="Check the changelog.d/ fragments, or assemble them into CHANGELOG.md for a release. "
        "Previews by default; only --apply writes.",
    )
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--check", action="store_true", help="validate the fragments and exit; writes nothing")
    mode.add_argument("--apply", action="store_true", help="write CHANGELOG.md and delete the assembled fragments")
    parser.add_argument("--version", type=valid_version, help="the release version, for example 1.0.0-alpha.1")
    parser.add_argument("--date", type=valid_date, help="the release date as YYYY-MM-DD")
    args = parser.parse_args(argv)
    if args.check and (args.version or args.date):
        parser.error("--check takes no --version or --date")
    if not args.check and not (args.version and args.date):
        parser.error("a release needs both --version and --date; use --check to validate the fragments only")

    fragments, issues = load_fragments(root)
    if issues:
        print("Changelog fragment checks failed:", file=sys.stderr)
        for issue in issues:
            print(f"- {issue}", file=sys.stderr)
        return 1
    if args.check:
        print(f"Changelog fragment checks passed ({len(fragments)} pending).")
        return 0

    changelog = root / "CHANGELOG.md"
    try:
        if changelog.is_symlink():
            raise ChangelogError("CHANGELOG.md is a symbolic link; it must be a regular file")
        current = changelog.read_text(encoding="utf-8")
        updated, section = assemble(current, fragments, args.version, args.date)
        if args.apply:
            if updated != current:
                write_atomic(changelog, updated)
            for fragment in fragments:
                fragment.path.unlink()
    except (ChangelogError, OSError, UnicodeDecodeError) as exc:
        print(f"ERROR {exc}", file=sys.stderr)
        return 1

    print(section)
    names = ", ".join(fragment.path.name for fragment in fragments) or "none"
    if args.apply:
        print(f"APPLIED release section {args.version} in CHANGELOG.md; fragments deleted: {names}")
    else:
        print(f"PREVIEW only, nothing written; fragments that --apply deletes: {names}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
