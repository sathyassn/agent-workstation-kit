"""Doctor checks for the forge tokens an agent account uses (K6).

Tokens belong in the account's keyring. These checks never print or return a
token value: they report only where a token sits and when it expires.
"""
from __future__ import annotations

import datetime as dt
import json
import os
import re
import shutil
import subprocess
from pathlib import Path

WARN_DAYS = 14
# gh writes oauth_token only with insecure storage; glab writes token only
# without --use-keyring. An empty value ("", '', ~, null, or nothing before a
# comment or the end of the line) is not a token. Only spaces and tabs count as
# blanks, so an empty key never matches the next line.
_EMPTY = r"(?!(?:\"\"|''|~|null)?[ \t]*(?:#.*)?$)"
PLAIN_TOKEN = {
    "gh": re.compile(r"^[ \t]*oauth_token:[ \t]*" + _EMPTY + r"\S", re.MULTILINE),
    "glab": re.compile(r"^[ \t]*token:[ \t]*" + _EMPTY + r"\S", re.MULTILINE),
}


def config_files(env=None):
    """Return the gh and glab config files that may hold a plain token."""
    env = os.environ if env is None else env
    home = Path(env.get("HOME", "~")).expanduser()
    xdg = Path(env["XDG_CONFIG_HOME"]) if env.get("XDG_CONFIG_HOME") else home / ".config"
    gh_dir = Path(env["GH_CONFIG_DIR"]) if env.get("GH_CONFIG_DIR") else xdg / "gh"
    glab_dir = Path(env["GLAB_CONFIG_DIR"]) if env.get("GLAB_CONFIG_DIR") else xdg / "glab-cli"
    return {"gh": gh_dir / "hosts.yml", "glab": glab_dir / "config.yml"}


def plain_token_files(env=None):
    """Return the config files that hold a forge token in plain text."""
    found = []
    for tool, path in config_files(env).items():
        try:
            text = path.read_text(errors="replace")
        except (FileNotFoundError, NotADirectoryError):
            continue
        except OSError:
            found.append(path)  # unreadable: cannot prove it is clean
            continue
        if PLAIN_TOKEN[tool].search(text):
            found.append(path)
    return found


def github_expiry(header_text):
    """Parse GitHub's token expiry header from `gh api --include` output."""
    match = re.search(r"^github-authentication-token-expiration:\s*(\d{4}-\d{2}-\d{2})", header_text,
                      re.IGNORECASE | re.MULTILINE)
    return _date(match.group(1)) if match else None


def _date(text):
    try:
        return dt.date.fromisoformat(text)
    except ValueError:
        return None


def gitlab_expiry(body):
    """Parse `expires_at` from GitLab's personal_access_tokens/self response."""
    try:
        value = json.loads(body).get("expires_at")
    except (ValueError, AttributeError):
        return None
    return _date(value[:10]) if isinstance(value, str) else None


def expiry_rows(run=subprocess.run, today=None, which=shutil.which):
    """Return doctor rows for each signed-in forge: its token expiry."""
    today = today or dt.date.today()
    rows = []
    probes = (
        ("GitHub token", "gh", ["gh", "api", "--include", "/rate_limit"], github_expiry),
        ("GitLab token", "glab", ["glab", "api", "personal_access_tokens/self"], gitlab_expiry),
    )
    for label, tool, argv, parse in probes:
        if not which(tool):
            continue
        try:
            result = run(argv, capture_output=True, text=True, timeout=15, check=False)
        except (OSError, subprocess.TimeoutExpired):
            rows.append((label, "unknown: the forge did not answer"))
            continue
        if result.returncode:
            rows.append((label, "not signed in, or the forge did not answer"))
            continue
        expires = parse(result.stdout)
        if expires is None:
            rows.append((label, "no expiry reported"))
            continue
        days = (expires - today).days
        state = "WARN: renew now" if days <= WARN_DAYS else "ok"
        rows.append((label, f"{state}: expires {expires.isoformat()} ({days} days)"))
    return rows
