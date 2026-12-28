#!/usr/bin/env python3
"""Rehearse a wskit release on this machine, without GitHub.

The rehearsal clones a commit into the output folder, sets the release version
and a local tag there, and runs the commands of both jobs in
.github/workflows/release.yml: the build on a fresh checkout of that tag, and
the publication against a local stand-in for the GitHub CLI. It installs from
the published files with the unmodified scripts/bootstrap.sh. It also lets every
publication step fail, and breaks the release in several ways, and expects that
only a complete, checked release becomes public and nothing broken is installed.

It leaves a test release in the output folder that install.sh there installs on
another machine. It never pushes or publishes, and installs only into test home
folders below the output folder.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import platform
import re
import shutil
import subprocess
import sys
from collections.abc import Callable
from dataclasses import dataclass, field
from pathlib import Path


ROOT = Path(__file__).resolve().parent.parent
WORKFLOW = Path(".github/workflows/release.yml")
BOOTSTRAP = Path("scripts/bootstrap.sh")
MODULE = "github.com/sathyassn/agent-workstation-kit"
REPOSITORY = MODULE.removeprefix("github.com/")
TARGETS = {
    "wskit-linux-amd64": ("linux", "amd64"),
    "wskit-linux-arm64": ("linux", "arm64"),
    "wskit-darwin-arm64": ("darwin", "arm64"),
}
HOST_ASSETS = {
    ("Linux", "x86_64"): "wskit-linux-amd64",
    ("Linux", "aarch64"): "wskit-linux-arm64",
    ("Darwin", "arm64"): "wskit-darwin-arm64",
}
# Steps the rehearsal replaces itself: the checkout, the Go setup, the upload.
KNOWN_ACTIONS = ("actions/checkout", "actions/setup-go", "actions/upload-artifact")
BUILD_NAME = "the-build-of-this-attempt"
KNOWN_EXPRESSIONS = {
    "${{ github.repository }}": REPOSITORY,
    "${{ github.token }}": "rehearsal",
    "${{ needs.build.outputs.name }}": BUILD_NAME,
}
FAULT_CHECK = "make go-release-check\n"
DOWNLOAD = "go mod download\n"
MANIFEST_LINE = re.compile(r"[0-9a-f]{64}  (wskit-[a-z0-9-]+)")

INSTALL_SH = """#!/bin/sh
# Installs the TEST release in this folder with the kit's own bootstrap.sh.
# Nothing is downloaded: offline/curl serves the files in release/.
set -eu
here=$(CDPATH='' cd "$(dirname "$0")" && pwd)
case "$#:${1:-}" in
    0:) set -- ;;
    1:--apply) set -- --apply version ;;
    *) printf 'Usage: install.sh [--apply]\\n' >&2; exit 2 ;;
esac
PATH="$here/offline:$PATH"
export PATH
exec /bin/sh "$here/bootstrap.sh" "$@"
"""

OFFLINE_CURL = """#!/bin/sh
# Stands in for curl: copies files of the test release, refuses every other URL.
set -eu
release=$(CDPATH='' cd "$(dirname "$0")/../release" && pwd)
output= url=
while [ "$#" -gt 0 ]; do
    case "$1" in
        --output) output=$2; shift ;;
        --proto|--proto-redir) shift ;;
        -*) ;;
        *) url=$1 ;;
    esac
    shift
done
asset=${url##*/}
[ "$url" = "@PREFIX@$asset" ] && [ -f "$release/$asset" ] || {
    printf 'offline curl: not in the test release: %s\\n' "$url" >&2
    exit 22
}
cp "$release/$asset" "$output"
"""

README = """TEST RELEASE of wskit @TAG@. Do not publish it.

It was built on one machine from commit @COMMIT@ plus a local commit
that only sets the version@PATCHED@.

Install it on another machine (no network needed):

1. Copy this whole folder there, for example as a tar archive.
2. Preview:  sh install.sh
   It shows the text of the real installer. Here nothing is downloaded.
   Its last line names bootstrap.sh. Here, do step 3 instead.
3. Install:  sh install.sh --apply
   The line below "Verified ..." must be @TAG@.
   If this terminal does not find the new wskit, a hint with an "export PATH" line
   follows. This is not an error. Run that line to use wskit in this terminal.

The program is then at ~/.local/bin/wskit. It reports the same version as the
real release. Before you install the real one, delete ~/.local/bin/wskit and
~/.local/bin/.wskit-bootstrap; the real installer keeps a program that is not
older than itself.
"""

# What GitHub really answers about the commit of a tag, recorded with gh on
# 2026-12-23: the exit code, the body, and the error text of gh. Only the long
# form of the address, with refs/, finds the tag.
NO_TAG_ANSWER = "GitHub gave no answer about the tag"
RECORDED_TAG = "v1.0.0-alpha.1"
RECORDED_COMMIT = "b041d9d52c6082b834bb4a5faf4c9e68c93fa83c"
TAG_ANSWERS = {
    f"repos/{REPOSITORY}/commits/tags/v1.0.0-alpha.1": (
        1,
        '{"message":"No commit found for SHA: tags/v1.0.0-alpha.1",'
        '"documentation_url":"https://docs.github.com/rest/commits/commits#get-a-commit","status":"422"}',
        "gh: No commit found for SHA: tags/v1.0.0-alpha.1 (HTTP 422)",
    ),
    f"repos/{REPOSITORY}/commits/refs/tags/v1.0.0-alpha.1": (
        0,
        '{"html_url":"https://github.com/sathyassn/agent-workstation-kit/commit/b041d9d52c6082b834bb4a5faf4c9e68c93fa83c",'
        '"sha":"b041d9d52c6082b834bb4a5faf4c9e68c93fa83c",'
        '"url":"https://api.github.com/repos/' + REPOSITORY + '/commits/b041d9d52c6082b834bb4a5faf4c9e68c93fa83c"}',
        "",
    ),
}

# Stands in for gh in the publish job. It keeps one release store in a folder
# and refuses every call it does not know. Asked for the commit of the tag, it
# gives the recorded answer, with the rehearsed tag and commit in place of the
# recorded ones. Each of these names call numbers:
# FAIL_AT: the call fails and changes nothing. REPORT_AT: the call does its work
# and then reports an error. STOP_AT: the runner stops after the call.
GH = """#!@PYTHON@
import json, os, shutil, signal, sys
from pathlib import Path

store = Path(os.environ["GH_STORE"])
state, log, assets = store / "state.json", store / "calls", store / "assets"
args = sys.argv[1:]
tag, tag_answers = os.environ["GITHUB_REF_NAME"], @TAG_ANSWERS@
with log.open("a") as file:
    file.write(json.dumps(args) + "\\n")
releases = json.loads(state.read_text()) if state.exists() else {}
number = str(len(log.read_text().splitlines()))

def now(name):
    return number in os.environ.get(name, "").split(",")

def option(name):
    return args[args.index(name) + 1]

if now("FAIL_AT"):
    sys.exit("gh stand-in: failed on purpose")
call = " ".join(args[:2])
if call == "run download" and option("--name") == "@BUILD_NAME@":
    shutil.copytree(os.environ["GH_ARTIFACT"], option("--dir"))
elif args[0] == "api" and args[-1] == ".[].tag_name":
    print("\\n".join(releases))
elif args[0] == "api" and args[1].replace(tag, "@RECORDED_TAG@") in tag_answers and args[2:] == ["--jq", ".sha"]:
    code, body, error = tag_answers[args[1].replace(tag, "@RECORDED_TAG@")]
    if code:
        # gh prints the body of a refusal as it is; --jq does not apply to it.
        print(body.replace("@RECORDED_TAG@", tag))
        sys.exit(error.replace("@RECORDED_TAG@", tag))
    print(json.loads(body.replace("@RECORDED_COMMIT@", os.environ["TAG_COMMIT"]))["sha"])
elif call == "release create" and "--draft" in args and "--verify-tag" in args:
    releases[args[2]] = {"draft": True, "prerelease": "--prerelease" in args, "title": option("--title")}
    assets.mkdir()
elif call == "release upload":
    for name in args[3:]:
        shutil.copy(name, assets / name)
    if os.environ.get("DAMAGE"):
        (assets / args[-1]).write_text("damaged")
elif call == "release download":
    shutil.copytree(assets, option("--dir"))
elif call == "release edit" and args[3:] == ["--draft=false"]:
    releases[args[2]]["draft"] = False
else:
    sys.exit(f"gh stand-in: unexpected call {args}")
state.write_text(json.dumps(releases))
if now("STOP_AT"):
    os.kill(os.getppid(), signal.SIGKILL)
if now("REPORT_AT"):
    sys.exit("gh stand-in: done, but reported as failed on purpose")
"""


class RehearsalError(Exception):
    """The rehearsal cannot go on, or a check failed."""


def may_delete(args: list[str]) -> bool:
    """Say whether a gh call can delete something, by its command and HTTP method.

    A path or a text that only holds the word "delete" does not count. An option
    before the command hides the command, so such a call counts.
    """
    if args[:1] == ["api"]:
        parser = argparse.ArgumentParser(add_help=False, allow_abbrev=False)
        parser.add_argument("-X", "--method", default="")
        parser.add_argument("-i", "--include", action="store_true")
        known, rest = parser.parse_known_args(args[1:])
        return known.method.upper() == "DELETE" or ("graphql" in rest and "delete" in " ".join(rest).lower())
    return "".join(args[:1]).startswith("-") or "".join(args[1:2]).startswith("delete")


@dataclass
class Step:
    """One step of a workflow job."""

    name: str
    uses: str = ""
    run: str = ""
    env: dict[str, str] = field(default_factory=dict)


def parse_steps(text: str) -> dict[str, list[Step]]:
    """Read the steps of each job of a workflow in the layout release.yml uses.

    It is not a YAML parser. Anything it does not know in a step is an error, so
    a workflow change cannot be skipped silently.
    """
    jobs: dict[str, list[Step]] = {}
    steps: list[Step] = []
    block = part = ""
    for number, line in enumerate(text.partition("\njobs:\n")[2].splitlines(), text.count("\n", 0, text.find("\njobs:\n")) + 3):
        if part == "steps" and block == "run" and (not line.strip() or line.startswith(" " * 10)):
            steps[-1].run += line[10:] + "\n"
            continue
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        if match := re.fullmatch(r"  ([a-z-]+):", line):
            steps = jobs.setdefault(match[1], [])
            part = block = ""
        elif match := re.match(r"    ([a-z-]+):", line):
            part = match[1]
            if part in ("if", "container", "services", "strategy", "uses", "env"):
                raise RehearsalError(f"line {number}: the rehearsal does not know the job key {part}")
        elif part != "steps":
            continue
        elif match := re.fullmatch(r"      - name: (.+)", line):
            steps.append(Step(match[1]))
            block = ""
        elif not steps:
            raise RehearsalError(f"line {number}: the first step has no name")
        elif match := re.fullmatch(r"        (uses|run): (.+)", line):
            block = "run" if match.groups() == ("run", "|") else ""
            if match[1] == "uses":
                steps[-1].uses = match[2].split(" #")[0].strip()
            elif not block:
                steps[-1].run = match[2] + "\n"
        elif match := re.fullmatch(r"        (with|env):", line):
            block = match[1]
        elif block == "with" and line.startswith(" " * 10):
            continue
        elif block == "env" and (match := re.fullmatch(r"          ([A-Z_]+): '?([^']*?)'?", line)):
            steps[-1].env[match[1]] = KNOWN_EXPRESSIONS.get(match[2], match[2])
        else:
            raise RehearsalError(f"line {number}: the rehearsal does not know this: {line.strip()}")
    for step in (step for job in jobs.values() for step in job):
        if bool(step.uses) == bool(step.run):
            raise RehearsalError(f"step {step.name!r} needs either uses or run")
        if step.uses and step.uses.split("@")[0] not in KNOWN_ACTIONS:
            raise RehearsalError(f"step {step.name!r} uses {step.uses}, which the rehearsal does not replace")
        if "${{" in step.run or any("${{" in value for value in step.env.values()):
            raise RehearsalError(f"step {step.name!r} uses an expression the rehearsal cannot fill in")
    if list(jobs) != ["build", "publish"] or not all(jobs.values()):
        raise RehearsalError(f"expected the jobs build and publish with steps, found {list(jobs)}")
    if any(step.uses for step in jobs["publish"]):
        raise RehearsalError("the publish job may use no action")
    return jobs


def clean_env() -> dict[str, str]:
    """The caller's environment without settings that would change the build."""
    drop = ("GH_", "GITHUB_", "RUNNER_", "WSKIT_")
    names = {"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "CDPATH", "FAIL_AT", "REPORT_AT", "STOP_AT", "DAMAGE"}
    names |= {"GOFLAGS", "GOOS", "GOARCH", "GOARM64", "GOAMD64", "GOEXPERIMENT", "CGO_ENABLED"}
    return {k: v for k, v in os.environ.items() if not k.startswith(drop) and k not in names}


class Rehearsal:
    """One rehearsal below one output folder."""

    def __init__(self, out: Path, rev: str, patches: list[Path], *, skip_fault_check: bool, offline: bool) -> None:
        self.out = out
        self.work = out / "work"
        self.rev = rev
        self.patches = [patch.absolute() for patch in patches]
        self.skip_fault_check = skip_fault_check
        self.offline = offline
        self.env = clean_env()
        self.commit = ""
        self.tagged = ""
        self.tag = ""

    def run(
        self,
        *args: str | Path,
        cwd: Path | None = None,
        env: dict[str, str] | None = None,
        check: bool = True,
        split: bool = False,
    ) -> subprocess.CompletedProcess[str]:
        """Run one command and return its result.

        Standard output also holds standard error, as in a terminal. With split,
        the two stay apart.
        """
        done = subprocess.run(
            [str(arg) for arg in args],
            cwd=cwd or self.work,
            env=self.env | (env or {}),
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE if split else subprocess.STDOUT,
            check=False,
        )
        text, errors = (part.decode("utf-8", "replace") for part in (done.stdout, done.stderr or b""))
        if check and done.returncode != 0:
            raise RehearsalError(f"{args[0]} exited {done.returncode}: {' '.join(map(str, args))}\n{text}{errors}")
        return subprocess.CompletedProcess(done.args, done.returncode, text, errors)

    def git(self, folder: Path, *args: str, env: dict[str, str] | None = None) -> str:
        return self.run("git", *args, cwd=folder, env=env).stdout.strip()

    def shell(self, commands: str, cwd: Path, env: dict[str, str], check: bool = True) -> subprocess.CompletedProcess[str]:
        """Run the commands of a step the way the runner's `shell: bash` does."""
        script = self.work / "step.sh"
        script.write_text(commands, encoding="utf-8")
        return self.run("bash", "--noprofile", "--norc", "-eo", "pipefail", script, cwd=cwd, env=env, check=check)

    # The build job.

    def tag_clone(self) -> Path:
        """Clone the commit as main, set the release version, and tag it."""
        source = self.work / "source"
        source.mkdir()
        self.commit = self.git(ROOT, "rev-parse", "--verify", f"{self.rev}^{{commit}}")
        self.git(source, "init", "-q", "--template=")
        self.git(source, "fetch", "-q", "--depth=1", "--no-tags", ROOT.as_uri(), self.commit)
        self.git(source, "checkout", "-q", "-B", "main", self.commit)
        for patch in self.patches:
            self.git(source, "apply", "--index", str(patch))
            print(f"PASS patch: {patch.name} applies; the tree is then {self.git(source, 'write-tree')}")
        pin = re.search(r"^tag=(v\S+)$", (source / BOOTSTRAP).read_text(encoding="utf-8"), re.MULTILINE)
        if not pin:
            raise RehearsalError(f"{BOOTSTRAP} pins no release tag")
        self.tag = pin[1]
        for name in ("VERSION", "templates/private-fleet/kit.lock"):
            (source / name).write_text(self.tag[1:] + "\n", encoding="utf-8")
        # A fixed name, no address and the source commit's date: the same
        # commit always gives the same tagged commit, and so the same binaries.
        date = self.git(source, "show", "-s", "--format=%cI", self.commit)
        who = {
            f"GIT_{role}_{key}": value
            for role in ("AUTHOR", "COMMITTER")
            for key, value in (("NAME", "release rehearsal"), ("EMAIL", ""), ("DATE", date))
        }
        message = "chore(release): rehearse the version"
        self.git(source, "commit", "-q", "--no-gpg-sign", "--allow-empty", "-am", message, env=who)
        self.git(source, "tag", "-a", "--no-sign", self.tag, "-m", f"rehearsal of {self.tag}", env=who)
        self.tagged = self.git(source, "rev-parse", "HEAD")
        return source

    def check_out_tag(self, source: Path) -> Path:
        """Fetch branches and tags and check out the tag, as the action does."""
        checkout = self.work / "checkout"
        checkout.mkdir()
        ref = f"refs/tags/{self.tag}"
        self.git(checkout, "init", "-q", "--template=")
        specs = ("+refs/heads/*:refs/remotes/origin/*", "+refs/tags/*:refs/tags/*")
        # The clone is shallow; without the option Git leaves its refs out.
        self.git(checkout, "fetch", "-q", "--no-tags", "--update-shallow", source.as_uri(), *specs)
        if self.git(checkout, "rev-parse", f"{ref}^{{commit}}") != self.tagged:
            raise RehearsalError("the fetched tag does not point at the tagged commit")
        self.git(checkout, "checkout", "-q", "--force", ref)
        return checkout

    def job_env(self) -> dict[str, str]:
        return {
            "GITHUB_REF": f"refs/tags/{self.tag}",
            "GITHUB_REF_NAME": self.tag,
            "GITHUB_RUN_ID": "1",
            "GITHUB_SHA": self.tagged,
        }

    def check_tag_guard(self, checkout: Path, step: Step) -> None:
        """The first step must stop a tag off main and a tag with another version."""
        main = "refs/remotes/origin/main"
        env = self.job_env()
        self.git(checkout, "update-ref", main, f"{self.tagged}^")
        off_main = self.shell(step.run, checkout, env, check=False)
        self.git(checkout, "update-ref", main, self.tagged)
        other = self.shell(step.run, checkout, env | {"GITHUB_REF_NAME": f"{self.tag}0"}, check=False)
        moved = self.shell(step.run, checkout, env | {"GITHUB_SHA": self.commit}, check=False)
        for name, done, reason in (
            ("a tag that is not on main", off_main, "not on main"),
            ("a tag that does not fit VERSION", other, "must match VERSION"),
            ("a checkout of another commit", moved, "not the commit that was tagged"),
        ):
            if done.returncode == 0 or reason not in done.stdout:
                raise RehearsalError(f"the workflow did not refuse {name}:\n{done.stdout}")
            print(f"PASS refused by the build: {name}")

    def build(self, checkout: Path, steps: list[Step]) -> Path:
        """Run the build job's own commands and return what it uploads."""
        want = re.search(r"^go (\S+)$", (checkout / "go.mod").read_text(encoding="utf-8"), re.MULTILINE)
        if not want:
            raise RehearsalError("go.mod names no Go version")
        temp = self.work / "build-runner"
        temp.mkdir()
        # The workflow installs exactly the go.mod version. Any other one makes
        # other binaries.
        env = self.job_env() | {"RUNNER_TEMP": str(temp), "GOTOOLCHAIN": f"go{want[1]}"}
        if self.offline:
            # Without GONOPROXY=none, Go still fetches the modules that the
            # user lists there or in GOPRIVATE.
            env |= {"GOPROXY": "off", "GONOPROXY": "none"}
        print(f"PASS go: {self.run('go', 'env', 'GOVERSION', cwd=checkout, env=env).stdout.strip()}, as in go.mod")
        for step in steps:
            commands = step.run
            if step.uses:
                continue
            if self.skip_fault_check and commands == FAULT_CHECK:
                print(f"SKIP {step.name}: --skip-fault-check")
                continue
            if self.offline and DOWNLOAD in commands:
                commands = commands.replace(DOWNLOAD, "")
                print("SKIP go mod download: --offline, only modules from the module cache")
            self.shell(commands, checkout, env | step.env)
            print(f"PASS build step: {step.name}")
        built = temp / "wskit-release"
        for path in built.iterdir():
            path.chmod(0o644)  # An uploaded build loses the file mode.
        return built

    # The publish job.

    def publish(self, step: Step, built: Path, before: dict[str, object] | None = None, **env: str) -> tuple[int, object, str]:
        """Run the publish step against a new release store.

        Return the exit code, the release that is left, and the output. A call
        that would delete anything is an error, even if the step hides it.
        """
        folder = self.work / "publish"
        shutil.rmtree(folder, ignore_errors=True)
        store = folder / "store"
        store.mkdir(parents=True)
        (folder / "bin").mkdir()
        stand_in = GH.replace("@PYTHON@", sys.executable).replace("@BUILD_NAME@", BUILD_NAME)
        stand_in = stand_in.replace("@TAG_ANSWERS@", repr(TAG_ANSWERS))
        stand_in = stand_in.replace("@RECORDED_TAG@", RECORDED_TAG).replace("@RECORDED_COMMIT@", RECORDED_COMMIT)
        (folder / "bin/gh").write_text(stand_in, encoding="utf-8")
        (folder / "bin/gh").chmod(0o755)
        if before is not None:
            (store / "state.json").write_text(json.dumps({self.tag: before}), encoding="utf-8")
        job = self.job_env() | step.env
        job |= {"RUNNER_TEMP": str(folder), "PATH": f"{folder / 'bin'}:{self.env['PATH']}"}
        job |= {"GH_STORE": str(store), "GH_ARTIFACT": str(built), "TAG_COMMIT": self.tagged}
        done = self.shell(step.run, folder, job | env, check=False)
        log = store / "calls"
        for line in log.read_text(encoding="utf-8").splitlines() if log.exists() else []:
            if may_delete(json.loads(line)):
                raise RehearsalError(f"the publish job may delete nothing, but it called gh with {line}")
        state = store / "state.json"
        releases = json.loads(state.read_text(encoding="utf-8")) if state.exists() else {}
        return done.returncode, releases.get(self.tag), done.stdout

    def check_publish(self, step: Step, built: Path) -> int:
        """Publish once, keep the files, then let every part go wrong."""
        code, release, output = self.publish(step, built)
        public = {"draft": False, "prerelease": "-" in self.tag, "title": self.tag[1:]}
        if code != 0 or release != public:
            raise RehearsalError(f"the publish job exited {code} with release {release}:\n{output}")
        store = self.work / "publish/store"
        calls = [json.loads(line)[:2] for line in (store / "calls").read_text(encoding="utf-8").splitlines()]
        create, last = calls.index(["release", "create"]) + 1, len(calls)
        asks_tag = next((number for number, call in enumerate(calls, 1) if "/commits/" in call[1]), 0)
        if not create < asks_tag < last:
            raise RehearsalError("the publish job must ask GitHub for the commit of the tag before it publishes the draft")
        shutil.copytree(store / "assets", self.out / "release")
        print(f"PASS publish: public after {last} calls, pre-release: {public['prerelease']}")

        def changed(change: Callable[[Path], object]) -> Path:
            folder = self.work / "changed-build"
            shutil.rmtree(folder, ignore_errors=True)
            shutil.copytree(built, folder)
            change(folder)
            return folder

        def rows(change: Callable[[list[str]], list[str]]) -> Path:
            def apply(folder: Path) -> None:
                path = folder / "SHA256SUMS"
                lines = path.read_text(encoding="utf-8").splitlines(keepends=True)
                path.write_text("".join(change(lines)), encoding="utf-8")

            return changed(apply)

        draft = public | {"draft": True}
        before = {"draft": True, "title": "made before"}, {"draft": False, "title": "made before"}
        one_row = "exactly one row for each"
        # Each case: its name, the result, the release that may be left, and a
        # text the output must hold.
        cases: list[tuple[str, tuple[int, object, str], object, str]] = [
            (f"call {number} of {last} fails", self.publish(step, built, FAIL_AT=str(number)), draft if number > create else None, "on purpose")
            for number in range(1, last + 1)
        ]
        cases += [
            ("a file arrives damaged", self.publish(step, built, DAMAGE="1"), draft, "wskit-uploaded/"),
            ("the tag names another commit", self.publish(step, built, TAG_COMMIT=self.commit), draft, "The tag names another commit"),
            ("the question about the tag fails", self.publish(step, built, FAIL_AT=str(asks_tag)), draft, NO_TAG_ANSWER),
            ("the answer about the tag names no commit", self.publish(step, built, TAG_COMMIT=""), draft, NO_TAG_ANSWER),
            ("a program does not fit SHA256SUMS", self.publish(step, changed(lambda f: (f / "wskit-linux-arm64").write_bytes(b"x"))), None, "FAILED"),
            ("the build holds another file", self.publish(step, changed(lambda f: (f / "extra").write_bytes(b""))), None, "exactly the three"),
            ("SHA256SUMS is empty", self.publish(step, rows(lambda r: [])), None, one_row),
            ("SHA256SUMS has one row", self.publish(step, rows(lambda r: r[:1])), None, one_row),
            ("SHA256SUMS has a row twice", self.publish(step, rows(lambda r: [*r, r[0]])), None, one_row),
            ("SHA256SUMS has a row twice and one missing", self.publish(step, rows(lambda r: [r[0], r[0], r[1]])), None, one_row),
            ("SHA256SUMS has a row for another file", self.publish(step, rows(lambda r: [*r, "0" * 64 + "  other\n"])), None, one_row),
            ("SHA256SUMS has a row of another form", self.publish(step, rows(lambda r: [r[0], r[1], r[2].replace("  ", " *")])), None, one_row),
            ("the draft is made, but reported as failed", self.publish(step, built, REPORT_AT=str(create)), draft, "on purpose"),
            ("the runner stops", self.publish(step, built, STOP_AT=str(create + 1)), draft, ""),
            ("a draft is there already", self.publish(step, built, before=before[0]), before[0], "already has a release"),
            ("the release is public already", self.publish(step, built, before=before[1]), before[1], "already has a release"),
            ("the publication is done, but reported as failed", self.publish(step, built, REPORT_AT=str(last)), public, "on purpose"),
        ]
        for name, (code, release, output), left, text in cases:
            if code == 0 or release != left or text not in output:
                raise RehearsalError(f"publish, {name}: exit {code}, release {release}, expected {left} and {text!r}:\n{output}")
            state = "nothing" if left is None else "a draft" if left["draft"] else "the public release"
            print(f"PASS the job fails and leaves {state}: {name}")
        return len(cases)

    # The checks of the published files.

    def check_release(self, release: Path) -> None:
        """Check the files as a careful user does before installing."""
        manifest = (release / "SHA256SUMS").read_text(encoding="utf-8")
        names = [m[1] if (m := MANIFEST_LINE.fullmatch(line)) else line for line in manifest.splitlines()]
        if names != list(TARGETS) or not manifest.endswith("\n"):
            raise RehearsalError(f"SHA256SUMS has an unexpected form:\n{manifest}")
        tool = ["sha256sum"] if platform.system() == "Linux" else ["shasum", "-a", "256"]
        self.run(*tool, "-c", "SHA256SUMS", cwd=release)
        print("PASS checksums: the system tool confirms the three programs")
        for name, (goos, goarch) in TARGETS.items():
            info = {tuple(line.split()) for line in self.run("go", "version", "-m", release / name).stdout.splitlines()}
            for want in (
                ("mod", MODULE, self.tag),
                ("build", "CGO_ENABLED=0"),
                ("build", "-trimpath=true"),
                ("build", f"GOOS={goos}"),
                ("build", f"GOARCH={goarch}"),
                ("build", f"vcs.revision={self.tagged}"),
                ("build", "vcs.modified=false"),
            ):
                if want not in info:
                    raise RehearsalError(f"{name}: build info lacks {' '.join(want)}")
            named = next(" ".join(line) for line in info if line[:1] == ("mod",))
            print(f"PASS go version -m {name}: {named}")
        print(f"PASS source: every program names {self.tag} and the tagged commit, unchanged")

    def write_installer(self, source: Path) -> None:
        """Add what another machine needs to install the test release."""
        shutil.copy2(source / BOOTSTRAP, self.out / "bootstrap.sh")
        (self.out / "offline").mkdir()
        patched = f" and applies {', '.join(patch.name for patch in self.patches)}" if self.patches else ""
        readme = README.replace("@TAG@", self.tag).replace("@COMMIT@", self.commit).replace("@PATCHED@", patched)
        for path, text in (
            ("install.sh", INSTALL_SH),
            ("offline/curl", OFFLINE_CURL.replace("@PREFIX@", f"https://{MODULE}/releases/download/{self.tag}/")),
            ("README.txt", readme),
        ):
            (self.out / path).write_text(text, encoding="utf-8")
        for path in ("bootstrap.sh", "install.sh", "offline/curl"):
            (self.out / path).chmod(0o755)

    def install(self, folder: Path, home: Path, *args: str) -> subprocess.CompletedProcess[str]:
        """Run install.sh with a test home folder and keep its two outputs apart."""
        home.mkdir(parents=True, exist_ok=True)
        return self.run("/bin/sh", folder / "install.sh", *args, env={"HOME": str(home)}, check=False, split=True)

    def check_install(self, asset: str) -> None:
        """Preview, install, and install again from the folder a user gets."""
        home = self.work / "home"
        preview = self.install(self.out, home)
        if preview.returncode != 0 or any(home.iterdir()):
            raise RehearsalError(f"the preview failed or changed the home folder:\n{both_outputs(preview)}")
        print("PASS preview: it changes nothing")
        # No terminal finds a program in the test home, so the installer always
        # shows how to find it. It does so after the version, on standard error.
        hint = f'  export PATH="{home}/.local/bin:$PATH"'
        for attempt in ("install", "second install"):
            done = self.install(self.out, home, "--apply")
            if done.returncode != 0 or done.stdout.splitlines()[-1:] != [self.tag]:
                raise RehearsalError(
                    f"{attempt} exited {done.returncode}, expected {self.tag} as the last line of standard output:\n{both_outputs(done)}"
                )
            if hint not in done.stderr.splitlines():
                raise RehearsalError(f"{attempt} gave no hint on standard error that names {home}/.local/bin:\n{both_outputs(done)}")
            if digest(home / ".local/bin/wskit") != digest(self.out / "release" / asset):
                raise RehearsalError(f"{attempt} installed another file than {asset}")
            if left := list((home / ".local/bin").glob(".wskit.*")):
                raise RehearsalError(f"{attempt} left {left}")
            print(f"PASS {attempt}: wskit reports {self.tag}")

    def check_refusals(self, asset: str) -> int:
        """Break the release one way at a time; each must install nothing."""

        def manifest(change: Callable[[str], str]) -> Callable[[Path], None]:
            def apply(folder: Path) -> None:
                path = folder / "release/SHA256SUMS"
                path.write_text(change(path.read_text(encoding="utf-8")), encoding="utf-8")

            return apply

        def own_line(text: str) -> str:
            return next(line for line in text.splitlines(keepends=True) if line.endswith(f"  {asset}\n"))

        def change_binary(folder: Path) -> None:
            with (folder / "release" / asset).open("ab") as file:
                file.write(b"\n")

        def foreign_file(folder: Path) -> None:
            target = folder / "home/.local/bin/wskit"
            target.parent.mkdir(parents=True)
            target.write_text("#!/bin/sh\n", encoding="utf-8")
            target.chmod(0o755)

        mismatch = f"SHA-256 mismatch for {asset}"
        one_entry = f"expected one SHA-256 entry for {asset}"
        cases: list[tuple[str, Callable[[Path], object], str]] = [
            ("changed program", change_binary, mismatch),
            ("checksum of another file", manifest(lambda t: t.replace(own_line(t)[:64], "0" * 64)), mismatch),
            ("no SHA256SUMS", lambda f: (f / "release/SHA256SUMS").unlink(), "download failed for SHA256SUMS"),
            ("no program", lambda f: (f / "release" / asset).unlink(), f"download failed for {asset}"),
            ("program missing in SHA256SUMS", manifest(lambda t: t.replace(own_line(t), "")), one_entry),
            ("program twice in SHA256SUMS", manifest(lambda t: t + own_line(t)), one_entry),
            ("binary-mode SHA256SUMS", manifest(lambda t: t.replace("  ", " *")), one_entry),
            ("upper-case checksum", manifest(lambda t: t.replace(own_line(t)[:64], "A" * 64)), one_entry),
            ("another program already installed", foreign_file, "this script did not install it"),
        ]
        for number, (name, change, reason) in enumerate(cases):
            folder = self.work / f"case-{number}"
            folder.mkdir()
            for part in ("release", "offline"):
                shutil.copytree(self.out / part, folder / part)
            for part in ("install.sh", "bootstrap.sh"):
                shutil.copy2(self.out / part, folder / part)
            change(folder)
            target = folder / "home/.local/bin/wskit"
            before = digest(target) if target.exists() else ""
            done = self.install(folder, folder / "home", "--apply")
            after = digest(target) if target.exists() else ""
            if done.returncode == 0 or reason not in done.stderr or before != after:
                raise RehearsalError(f"{name}: exit {done.returncode}, expected a refusal with {reason!r}:\n{both_outputs(done)}")
            print(f"PASS refused by the installer: {name}")
            shutil.rmtree(folder)
        return len(cases)

    def rehearse(self) -> None:
        asset = HOST_ASSETS.get((platform.system(), platform.machine()))
        if not asset:
            raise RehearsalError(f"no release program runs on {platform.system()} {platform.machine()}")
        source = self.tag_clone()
        print(f"PASS tag: {self.tag} on a local copy of {self.commit}")
        jobs = parse_steps((source / WORKFLOW).read_text(encoding="utf-8"))
        checkout = self.check_out_tag(source)
        self.check_tag_guard(checkout, next(step for step in jobs["build"] if step.run))
        built = self.build(checkout, jobs["build"])
        if len(jobs["publish"]) != 1:
            raise RehearsalError("expected one publish step")
        faults = self.check_publish(jobs["publish"][0], built)
        self.write_installer(source)
        self.check_release(self.out / "release")
        self.check_install(asset)
        refused = self.check_refusals(asset)
        print(f"READY: test release {self.tag} in {self.out}; {faults} faults in the publication handled, {refused} bad releases refused")


def both_outputs(done: subprocess.CompletedProcess[str]) -> str:
    """Both outputs of a split run, for an error text."""
    return f"standard output:\n{done.stdout}standard error:\n{done.stderr}"


def digest(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Build, publish and install a local test release without GitHub.")
    parser.add_argument("--out", required=True, type=Path, help="folder for the test release; must not exist yet")
    parser.add_argument("--rev", default="HEAD", help="commit to rehearse; uncommitted changes are not in it (default: HEAD)")
    parser.add_argument("--patch", action="append", default=[], type=Path, help="patch to apply in the clone first; may be repeated")
    parser.add_argument("--skip-fault-check", action="store_true", help="leave out the slow fault-injection step")
    parser.add_argument("--offline", action="store_true", help="download no Go modules; use only the module cache")
    args = parser.parse_args(argv)
    out: Path = args.out.absolute()
    try:
        out.mkdir(parents=True)
    except OSError as error:
        print(f"ERROR --out: {error}", file=sys.stderr)
        return 2
    # The folder is new, so everything in it is ours to delete. A release that
    # failed a check is not left behind.
    delete = out
    rehearsal = Rehearsal(out, args.rev, args.patch, skip_fault_check=args.skip_fault_check, offline=args.offline)
    rehearsal.work.mkdir()
    try:
        rehearsal.rehearse()
        delete = rehearsal.work
    except (RehearsalError, OSError) as error:
        print(f"FAIL {error}", file=sys.stderr)
        return 1
    finally:
        shutil.rmtree(delete)
    return 0


if __name__ == "__main__":
    sys.exit(main())
