#!/usr/bin/env python3
"""Fake GitHub CLI. Persist fixture metadata and calls, never prompt input."""

import json
import os
from pathlib import Path
import subprocess
import sys
from urllib.parse import parse_qs, unquote


NAME = os.environ.get("OWNER_TEST_REPO", "acme/example")
REPO = "github.com/" + NAME
PREFIX = "repos/" + NAME
args = sys.argv[1:]
state_path = Path(os.environ["OWNER_TEST_STATE"])
state = json.loads(state_path.read_text())
with Path(os.environ["OWNER_TEST_CALLS"]).open("a") as calls:
    calls.write(json.dumps(args) + "\n")


def put(key, value):
    state[key] = value
    state_path.write_text(json.dumps(state, indent=2) + "\n")


def prompt(kind, name):
    assert sys.stdin.isatty()
    print(f"Fake gh prompt for {kind} {name}", file=sys.stderr)
    assert sys.stdin.readline().strip()


def emit(data):
    if "--jq" in args:
        subprocess.run(
            ["jq", "-r", args[args.index("--jq") + 1]],
            input=json.dumps(data), text=True, check=True,
        )
    elif "--silent" not in args:
        print(json.dumps(data))


if args == ["auth", "status", "--hostname", "github.com"]:
    sys.exit(0 if state["signed_in"] else 1)
if args[:2] in (["secret", "set"], ["variable", "set"]):
    kind, _, name = args[:3]
    assert args[3:] == ["--repo", REPO]
    prompt(kind, name)
    put(kind + "s", state[kind + "s"] + [{"name": name}])
elif args[:3] == ["repo", "deploy-key", "add"]:
    assert args[3:] == ["--title", "fixture-workflow", "--repo", REPO, "--", args[-1]]
    assert Path(args[-1]).suffix == ".pub"
    put("keys", [{"title": args[4]}])
elif args[:3] == ["api", "--hostname", "github.com"]:
    method = args[4] if args[3] == "--method" else "GET"
    path = args[5] if args[3] == "--method" else args[3]
    assert path == PREFIX or path.startswith(PREFIX + "/")
    path = path[len(PREFIX):]
    if method == "GET":
        if not path:
            emit({"permissions": {"admin": state["admin"]}, "default_branch": state["default_branch"]})
        elif path in ("/actions/secrets", "/actions/variables", "/environments"):
            key = path.split("/")[-1]
            emit({key: state[key]})
        elif path == "/keys":
            emit(state["keys"])
        elif path == "/actions/permissions":
            emit(state["actions"])
        elif path == "/rulesets?includes_parents=false":
            emit([state["ruleset"]] if state["ruleset"] else [])
        elif path == "/rulesets/1":
            emit(state["ruleset"])
        elif path.startswith("/actions/runs?"):
            # Serve pages as GitHub does: 30 runs a page unless asked otherwise.
            query = parse_qs(path.split("?", 1)[1], strict_parsing=True)
            assert set(query) <= {"branch", "event", "page", "per_page"}
            assert query["branch"] == [state["default_branch"]]
            size = int(query.get("per_page", ["30"])[0])
            page = int(query.get("page", ["1"])[0])
            if page == state.get("fail_page"):
                sys.exit(f"fake gh failure on runs page {page}")
            runs = state["runs"]
            if "event" in query:
                runs = [run for run in runs if run["event"] == query["event"][0]]
            emit({"workflow_runs": runs[(page - 1) * size:page * size]})
        elif path.startswith("/actions/runs/") and path.endswith("/jobs"):
            run_id = int(path.split("/")[-2])
            run = next(run for run in state["runs"] if run["id"] == run_id)
            emit({"jobs": run["jobs"]})
        elif path.startswith("/check-runs/"):
            emit({"app": {"slug": "github-actions", "id": 15368}})
        else:
            sys.exit(f"unexpected fake gh GET {path}")
    elif method == "PUT" and path == "/actions/permissions":
        assert args[6:] == ["-F", "enabled=true", "-f", "allowed_actions=selected",
                            "-F", "sha_pinning_required=true", "--silent"]
        put("actions", dict(state["actions"], sha_pinning_required=True))
    elif method == "PUT" and path.startswith("/environments/"):
        assert json.load(sys.stdin) == {}
        put("environments", [{"name": unquote(path[len("/environments/"):])}])
    elif (method, path) in (("POST", "/rulesets"), ("PUT", "/rulesets/1")):
        put("ruleset", dict(json.load(sys.stdin), id=1))
    else:
        sys.exit(f"unexpected fake gh mutation {method} {path}")
else:
    sys.exit("unexpected fake gh command")
