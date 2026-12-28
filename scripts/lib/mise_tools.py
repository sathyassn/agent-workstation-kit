#!/usr/bin/env python3
"""Let mise work with one settings file, and compare what it installed with that file.

mise also reads the settings of the folder it starts in and of the folders above it, of
the home folder and of /etc/mise, and many variables. Each of them can choose another
version or let another package run its install step. So mise starts here in an empty
private folder, with an empty home folder and with only the variables named below. Its own
folders for programs, downloads and state stay the ones of the account. For a question the
last two are copies, and mise may install nothing.
"""
from __future__ import annotations
import argparse
import contextlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import tomllib

CLAUDE = "npm:@anthropic-ai/claude-code"
EXACT = re.compile(r"\d+\.\d+\.\d+")
LIMIT = 60  # seconds for one question
SLOW = 124  # as the command timeout: no answer in time, which says nothing about the program
# These help a program to run and to reach the network. None of them chooses a version.
# Access tokens are left out, because install steps would see them too.
KEPT = ("PATH", "TMPDIR", "USER", "LOGNAME", "TERM", "LANG", "LC_ALL", "SSL_CERT_FILE", "SSL_CERT_DIR",
        "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy")


def own_folders(home):
    """Return the folders in which mise keeps programs, downloads and state for this account."""
    caches = "Library/Caches" if sys.platform == "darwin" else ".cache"
    return {name: os.environ.get(name) or str(Path(os.environ.get(general) or home / usual) / "mise")
            for name, general, usual in (("MISE_DATA_DIR", "XDG_DATA_HOME", ".local/share"),
                                         ("MISE_CACHE_DIR", "XDG_CACHE_HOME", caches),
                                         ("MISE_STATE_DIR", "XDG_STATE_HOME", ".local/state"))}


@contextlib.contextmanager
def only_these_settings(config, home):
    """Yield a folder and variables with which mise finds no settings but this file."""
    private = Path(tempfile.mkdtemp(prefix="mise-tools-")).resolve()
    try:
        for name in ("home", "system", "work"):
            (private / name).mkdir()
        env = {name: os.environ[name] for name in KEPT if name in os.environ}
        env.update(own_folders(home), HOME=str(private / "home"), MISE_GLOBAL_CONFIG_FILE=str(config),
                   MISE_SYSTEM_CONFIG_DIR=str(private / "system"),
                   # mise looks in the folders above its own until it reaches this one.
                   MISE_CEILING_PATHS=str(private))
        yield private / "work", env
    finally:
        shutil.rmtree(private, ignore_errors=True)


def without_changes(env, private):
    """Return the variables with which mise answers a question and changes nothing.

    On its own mise installs what is missing before `mise exec` starts a program, and every
    command writes into its folders for downloads and state. It gets private ones, with a
    copy of the marks of installs that were cut off, because mise takes those for complete
    otherwise. internal/units/runtimes/question.go does the same.
    """
    quiet = dict(env, MISE_AUTO_INSTALL="false")
    for name, patterns in (("MISE_STATE_DIR", ("incomplete-installs/.migrated", "incomplete-installs/*/*/incomplete")),
                           ("MISE_CACHE_DIR", ("*/*/incomplete",))):
        account, own = Path(env[name]), private / name
        own.mkdir()
        for mark in (path for pattern in patterns for path in account.glob(pattern)):
            copy = own / mark.relative_to(account)
            copy.parent.mkdir(parents=True, exist_ok=True)
            copy.touch()
        quiet[name] = str(own)
    return quiet


def wanted_versions(config):
    """Return the versions that the file names for each tool."""
    tools = tomllib.loads(Path(config).read_text())["tools"]
    entries = {name: value if isinstance(value, list) else [value] for name, value in tools.items()}
    return {name: [item["version"] if isinstance(item, dict) else item for item in items] for name, items in entries.items()}


def tool_problems(mise, config, *, home=None, programs=()):
    """Return a sentence for each difference between the file and what is installed.

    `programs` names commands that must start. Claude Code must also print its version,
    because its folder can be there without the program in it.
    """
    wanted = wanted_versions(config)
    problems = []
    with only_these_settings(config, home or Path.home()) as (folder, env):
        env = without_changes(env, folder.parent)

        def ask(*arguments):
            try:
                return subprocess.run([mise, *arguments], cwd=folder, env=env, text=True, capture_output=True, timeout=LIMIT, check=False)
            except subprocess.TimeoutExpired:
                return subprocess.CompletedProcess(arguments, SLOW, "", "it did not answer in time (" + str(LIMIT) + " seconds). The computer may be busy")
            except OSError as error:
                return subprocess.CompletedProcess(arguments, 1, "", str(error))

        listed = ask("ls", "--current", "--json")
        try:
            rows = {name: [item for item in items if item["installed"]] for name, items in json.loads(listed.stdout).items()}
            found = {name: sorted(item["version"] for item in items) for name, items in rows.items()}
        except (ValueError, KeyError, TypeError, AttributeError):
            return ["mise does not say which versions are installed: " + (listed.stderr.strip() or "its answer cannot be read")]
        for name in sorted(wanted.keys() | found.keys()):
            versions, there = wanted.get(name, []), found.get(name, [])
            # Only an optional tool may have a name like "latest"; any one version is right for it.
            same = sorted(versions) == there if all(EXACT.fullmatch(item) for item in versions) else len(there) == 1
            if not same:
                problems.append(name + ": the list names " + (", ".join(versions) or "nothing") + ", installed is " + (", ".join(there) or "nothing"))
        for program in programs:
            answer = ask("exec", "--", program, "--version")
            if answer.returncode == SLOW:
                problems.append(program + ": " + answer.stderr)
            elif answer.returncode:
                problems.append(program + " does not start: " + (answer.stderr.strip() or "exit " + str(answer.returncode)))
        if CLAUDE in wanted and found.get(CLAUDE) == wanted[CLAUDE]:
            version = wanted[CLAUDE][0]
            path = ask("which", "claude")
            # Another claude on PATH does not count.
            inside = path.returncode == 0 and Path(path.stdout.strip()).is_relative_to(rows[CLAUDE][0]["install_path"])
            answer = ask("exec", "--", "claude", "--version") if inside else path
            if answer.returncode == SLOW:
                problems.append("claude: " + answer.stderr + ". Run this script again later")
            elif not inside or answer.returncode or version not in re.findall(r"(?<![\w.])\d+\.\d+\.\d+(?![\w.])", answer.stdout):
                said = answer.stderr.strip() or answer.stdout.strip() or "nothing"
                problems.append("claude --version must print " + version + ", but it says: " + said + "\nTake it out with this command, then run this script again:\n  mise uninstall '" + CLAUDE + "@" + version + "'")
    return problems


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("action", choices=("install", "check", "doctor"))
    parser.add_argument("config", type=Path)
    args = parser.parse_args()
    mise = shutil.which("mise")
    if not mise:
        print("ERROR mise is not on PATH", file=sys.stderr)
        return 1
    if args.action != "check":
        with only_these_settings(args.config, Path.home()) as (folder, env):
            command = [mise, "--yes", "install"] if args.action == "install" else [mise, "doctor"]
            return subprocess.run(command, cwd=folder, env=env, check=False).returncode
    problems = tool_problems(mise, args.config)
    for problem in problems:
        print("ERROR " + problem, file=sys.stderr)
    if problems:
        return 1
    print("PASS each tool has the version of the list")
    if CLAUDE in (wanted := wanted_versions(args.config)):
        print("PASS claude --version prints Claude Code " + wanted[CLAUDE][0])
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
