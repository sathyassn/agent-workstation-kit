#!/usr/bin/env bash
# Proactive safe Git worktree and strictly merged local branch cleanup.
#
# Safety invariants (fail-closed):
#   - Dry-run is the default; mutating git commands run only with --apply.
#   - Only linked worktrees directly inside <repo>/.worktrees/<name> are eligible.
#     Primary repository checkouts and out-of-repo worktrees are never touched.
#   - Never forces worktree removal (no force flag on git worktree remove).
#   - Never force-deletes branches (deletes strictly merged, unchecked-out
#     branches atomically against the pinned tip with git update-ref -d).
#   - Skips any worktree matching cleanup exclusions, keep-list globs,
#     transient landing lanes (.land-*), locked worktrees, active Orca workers,
#     live OS processes or cwd matches (Linux /proc + fuser and macOS lsof),
#     dirty, untracked, or non-build ignored files (e.g. .env, local notes),
#     or commits not strictly merged into the base ref.
#   - Cross-UID /proc/<pid>/cwd detection on Linux requires running as root
#     (or as the owning user on single-UID hosts).
#   - Emits a structured JSON summary to stdout (and optionally --json-out).

set -euo pipefail
umask 0022
# `git status` may otherwise write the index of a worktree it looks at, so a
# preview would change files.
export GIT_OPTIONAL_LOCKS=0

MODE="dry-run"
SCAN_ROOT="${AWK_WORKTREE_SCAN_ROOT:-/srv/work}"
TRIAGE_HOURS=48
MIN_AGE_HOURS=24
JSON_OUT=""
BASE_REF_OVERRIDE=""
SKIP_BRANCHES=0
EXCLUSIONS_EXPLICIT=0
declare -a KEEP_FILES=()
declare -a KEEP_PATTERNS=()
declare -a EXCLUSION_FILES=()
declare -a REPO_OVERRIDE=()

usage() {
  cat <<'EOF'
Usage: proactive-worktree-cleanup.sh [options]

Options:
  --dry-run                 Report eligible removals without modifying git state (default)
  --apply                   Execute safe worktree removals and merged branch deletes
  --root <dir>              Root directory to scan for git repositories (default: /srv/work)
  --repo <dir>              Restrict scan to a specific git repository (repeatable)
  --base-ref <ref>          Explicit git ref to check merge ancestry against
  --keep-glob <pattern>     Worktree basename glob to keep (repeatable)
  --keep-file <path>        File of worktree basename globs to keep, one per line (repeatable)
  --exclusions-file <path>  TSV exclusions file (machine<TAB>repository<TAB>path) (repeatable)
  --min-age-hours <N>       Minimum untouched hours before a clean merged worktree is eligible (default: 24)
  --triage-hours <N>        Threshold in hours for reporting untouched skipped worktrees (default: 48)
  --skip-branches           Skip merged local branch cleanup
  --json-out <path>         Write JSON summary to <path> in addition to stdout
  -h, --help                Show this help text

Note: Cross-UID /proc/<pid>/cwd inspection on Linux requires running as root
(or as the worktree owner on single-UID hosts).
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run)
      MODE="dry-run"
      shift
      ;;
    --apply)
      MODE="apply"
      shift
      ;;
    --root)
      [[ $# -ge 2 ]] || { echo "ERROR: --root requires an argument" >&2; exit 2; }
      SCAN_ROOT="$2"
      shift 2
      ;;
    --repo)
      [[ $# -ge 2 ]] || { echo "ERROR: --repo requires an argument" >&2; exit 2; }
      REPO_OVERRIDE+=("$2")
      shift 2
      ;;
    --base-ref)
      [[ $# -ge 2 ]] || { echo "ERROR: --base-ref requires an argument" >&2; exit 2; }
      BASE_REF_OVERRIDE="$2"
      shift 2
      ;;
    --keep-glob)
      [[ $# -ge 2 ]] || { echo "ERROR: --keep-glob requires an argument" >&2; exit 2; }
      KEEP_PATTERNS+=("$2")
      shift 2
      ;;
    --keep-file)
      [[ $# -ge 2 ]] || { echo "ERROR: --keep-file requires an argument" >&2; exit 2; }
      KEEP_FILES+=("$2")
      shift 2
      ;;
    --exclusions-file)
      [[ $# -ge 2 ]] || { echo "ERROR: --exclusions-file requires an argument" >&2; exit 2; }
      EXCLUSION_FILES+=("$2")
      EXCLUSIONS_EXPLICIT=1
      shift 2
      ;;
    --min-age-hours)
      [[ $# -ge 2 ]] || { echo "ERROR: --min-age-hours requires an argument" >&2; exit 2; }
      MIN_AGE_HOURS="$2"
      shift 2
      ;;
    --triage-hours)
      [[ $# -ge 2 ]] || { echo "ERROR: --triage-hours requires an argument" >&2; exit 2; }
      TRIAGE_HOURS="$2"
      shift 2
      ;;
    --skip-branches)
      SKIP_BRANCHES=1
      shift
      ;;
    --json-out)
      [[ $# -ge 2 ]] || { echo "ERROR: --json-out requires an argument" >&2; exit 2; }
      JSON_OUT="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "ERROR: unknown option: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if ! [[ "$MIN_AGE_HOURS" =~ ^[0-9]+$ ]] || ! [[ "$TRIAGE_HOURS" =~ ^[0-9]+$ ]]; then
  echo "ERROR: --min-age-hours and --triage-hours must be non-negative integers" >&2
  exit 2
fi

for req in git python3; do
  if ! command -v "$req" >/dev/null 2>&1; then
    echo "ERROR: required tool not found in PATH: $req" >&2
    exit 2
  fi
done

# --json-out replaces only an unedited versioned report of this script, or
# migrates a recognized unmarked report from the previous release after keeping
# a durable backup copy. At any other or edited file the run stops before it
# changes anything.
JSON_OUT_SNAPSHOT=""
if [[ -n "$JSON_OUT" ]]; then
  if ! JSON_OUT_SNAPSHOT=$(python3 - "$JSON_OUT" <<'PY'
import hashlib, json, os, stat, sys

LEGACY_KEYS = frozenset({
    "generated_at", "mode", "scan_root", "min_age_hours", "triage_hours",
    "filesystem_before", "filesystem_after", "reclaimed_bytes_fs_avail_delta",
    "reclaimed_bytes_worktrees_apparent", "totals", "repos",
    "worktrees_removed", "worktrees_would_remove", "worktrees_remove_failed",
    "worktrees_skipped_ignored", "worktrees_missing_folder",
    "branches_deleted_list", "branches_would_delete_list",
    "branches_deleted_count_by_repo", "branches_would_delete_count_by_repo",
    "branches_refused_count_by_repo", "triage_overdue_worktrees",
})
OWNED_KEYS = LEGACY_KEYS | frozenset({"tool", "report_version", "branch_recovery_records", "content_sha256"})
TOTAL_KEYS = frozenset({
    "repos_scanned", "linked_worktrees_before", "linked_worktrees_after",
    "worktrees_removed", "worktrees_would_remove", "worktrees_remove_failed",
    "worktrees_skipped_ignored", "worktrees_missing_folder",
    "branches_deleted", "branches_would_delete", "branches_refused_or_head_lag",
    "triage_overdue_worktrees",
})
# The first version of the script wrote a report without these keys.
FIRST_KEYS = LEGACY_KEYS - {"worktrees_missing_folder", "branches_deleted_list", "branches_would_delete_list"}
FIRST_TOTAL_KEYS = TOTAL_KEYS - {"worktrees_missing_folder"}

path = sys.argv[1]
flags = os.O_RDONLY | os.O_NOFOLLOW | getattr(os, "O_NONBLOCK", 0)
try:
    fd = os.open(path, flags)
except FileNotFoundError:
    print("absent")
    sys.exit(0)
except OSError:
    sys.exit(1)
try:
    st = os.fstat(fd)
    if not stat.S_ISREG(st.st_mode):
        sys.exit(1)
    with os.fdopen(fd, "rb") as fh:
        fd = -1
        raw = fh.read()
    data = json.loads(raw.decode("utf-8"))
except (OSError, UnicodeDecodeError, ValueError):
    sys.exit(1)
finally:
    if fd >= 0:
        os.close(fd)

if not isinstance(data, dict):
    sys.exit(1)
totals = data.get("totals")
shape_ok = (
    data.get("mode") in ("dry-run", "apply")
    and isinstance(data.get("scan_root"), str)
    and isinstance(totals, dict)
    and frozenset(totals.keys()) == (FIRST_TOTAL_KEYS if frozenset(data.keys()) == FIRST_KEYS else TOTAL_KEYS)
)
if not shape_ok:
    sys.exit(1)
raw_sha = hashlib.sha256(raw).hexdigest()
keys = frozenset(data.keys())
if keys == OWNED_KEYS and data.get("tool") == "proactive-worktree-cleanup" and data.get("report_version") == 1:
    body = {k: v for k, v in data.items() if k != "content_sha256"}
    want = hashlib.sha256(json.dumps(body, sort_keys=True, separators=(",", ":")).encode("utf-8")).hexdigest()
    if data.get("content_sha256") != want:
        sys.exit(1)
    print(f"owned|{st.st_dev}|{st.st_ino}|{st.st_uid}|{st.st_gid}|{stat.S_IMODE(st.st_mode)}|{raw_sha}")
    sys.exit(0)
if keys in (FIRST_KEYS, LEGACY_KEYS, LEGACY_KEYS | frozenset({"branch_recovery_records"})):
    print(f"legacy|{st.st_dev}|{st.st_ino}|{st.st_uid}|{st.st_gid}|{stat.S_IMODE(st.st_mode)}|{raw_sha}")
    sys.exit(0)
sys.exit(1)
PY
  ); then
    echo "ERROR: $JSON_OUT is not a report of this script. Nothing was changed. Name a new file, or move this one away." >&2
    exit 2
  fi
fi

if [[ "$EXCLUSIONS_EXPLICIT" -eq 0 ]]; then
  if [[ -f "${SCAN_ROOT}/cleanup-exclusions.tsv" ]]; then
    EXCLUSION_FILES+=("${SCAN_ROOT}/cleanup-exclusions.tsv")
  fi
else
  for ef in "${EXCLUSION_FILES[@]+"${EXCLUSION_FILES[@]}"}"; do
    if [[ ! -f "$ef" ]]; then
      echo "ERROR: exclusions file missing (fail-closed): $ef" >&2
      exit 2
    fi
  done
fi

for kf in "${KEEP_FILES[@]+"${KEEP_FILES[@]}"}"; do
  if [[ ! -f "$kf" ]]; then
    echo "ERROR: keep-file missing (fail-closed): $kf" >&2
    exit 2
  fi
done

if [[ -n "${AWK_KEEP_WORKTREES:-}" ]]; then
  IFS=',' read -r -a env_keeps <<<"${AWK_KEEP_WORKTREES}"
  for pat in "${env_keeps[@]+"${env_keeps[@]}"}"; do
    [[ -n "$pat" ]] && KEEP_PATTERNS+=("$pat")
  done
fi

# Temp workspace for NDJSON event capture and live process snapshots.
TMP_DIR=$(mktemp -d)
trap 'rm -rf "$TMP_DIR"' EXIT

EVENTS_FILE="${TMP_DIR}/events.ndjson"
: > "$EVENTS_FILE"

for kf in "${KEEP_FILES[@]+"${KEEP_FILES[@]}"}"; do
  while IFS= read -r line || [[ -n "$line" ]]; do
    line="${line%%#*}"
    line="${line#"${line%%[![:space:]]*}"}"
    line="${line%"${line##*[![:space:]]}"}"
    [[ -n "$line" ]] && KEEP_PATTERNS+=("$line")
  done < "$kf"
done

declare -a EXCLUSION_CHAINS=()
for ef in "${EXCLUSION_FILES[@]+"${EXCLUSION_FILES[@]}"}"; do
  line_no=0
  while IFS=$'\t' read -r col1 col2 col3 _rest || [[ -n "${col1:-}" ]]; do
    line_no=$((line_no + 1))
    [[ -z "${col1:-}" || "${col1:0:1}" == "#" ]] && continue
    [[ "$col1" == "machine" && "${col2:-}" == "repository" ]] && continue
    if [[ -z "${col2:-}" || -z "${col3:-}" ]]; then
      echo "ERROR: malformed exclusion row at ${ef}:${line_no} (fail-closed)" >&2
      exit 2
    fi
    norm_chain=$(python3 -c 'import os,sys; print(os.path.normpath(os.path.join(sys.argv[1], sys.argv[2])))' "$col2" "$col3")
    EXCLUSION_CHAINS+=("$norm_chain")
  done < "$ef"
done

# Capture active process and Orca worker snapshots once at startup.
ORCA_ACTIVE_FILE="${TMP_DIR}/orca-active.txt"
: > "$ORCA_ACTIVE_FILE"
if command -v orca >/dev/null 2>&1; then
  if ! orca orchestration worker-list --terminal-state active >"$ORCA_ACTIVE_FILE" 2>/dev/null; then
    if [[ "$MODE" == "apply" ]]; then
      echo "ERROR: orca is in PATH but 'orca orchestration worker-list' failed; refusing --apply (fail-closed)" >&2
      exit 2
    else
      echo "WARNING: 'orca orchestration worker-list' failed during dry-run; live Orca worker protection unavailable" >&2
    fi
  fi
fi

PS_SNAPSHOT="${TMP_DIR}/ps.txt"
ps -eo pid=,ppid=,args= >"$PS_SNAPSHOT" 2>/dev/null || true

PROC_CWDS="${TMP_DIR}/proc-cwds.txt"
: > "$PROC_CWDS"
if [[ -d /proc ]]; then
  # Attempt readlink across all readable /proc/<pid>/cwd entries.
  # Running as root inspects all UIDs; unprivileged runs inspect the caller's UID.
  python3 - "$$" "$PPID" >"$PROC_CWDS" <<'PY'
import os, sys
skip = {sys.argv[1], sys.argv[2]}
for pid in os.listdir("/proc"):
    if not pid.isdigit() or pid in skip:
        continue
    try:
        cwd = os.readlink(f"/proc/{pid}/cwd")
        if "/.worktrees/" in cwd:
            print(f"{pid}\t{cwd}")
    except OSError:
        pass
PY
elif command -v lsof >/dev/null 2>&1; then
  # macOS fallback: read current working directories (all users if root, else current UID).
  LSOF_SNAP="${TMP_DIR}/lsof-cwd.txt"
  if [[ "$(id -u)" -eq 0 ]]; then
    lsof -a -d cwd -Fn >"$LSOF_SNAP" 2>/dev/null || true
  else
    lsof -a -d cwd -u "$(id -u)" -Fn >"$LSOF_SNAP" 2>/dev/null || true
  fi
  python3 - "$LSOF_SNAP" "$$" "$PPID" >"$PROC_CWDS" <<'PY'
import sys
lsof_path, mypid, myppid = sys.argv[1:4]
skip = {mypid, myppid}
pid = None
with open(lsof_path, "r", encoding="utf-8", errors="replace") as fh:
    for raw in fh:
        line = raw.rstrip("\n")
        if line.startswith("p"):
            pid = line[1:]
        elif line.startswith("n") and pid and pid not in skip:
            cwd = line[1:]
            if "/.worktrees/" in cwd:
                print(f"{pid}\t{cwd}")
PY
fi

get_fs_stats_json() {
  python3 - "$1" <<'PY'
import json, os, sys
target = sys.argv[1]
while not os.path.exists(target) and target != "/":
    target = os.path.dirname(target)
st = os.statvfs(target)
total = st.f_blocks * st.f_frsize
avail = st.f_bavail * st.f_frsize
free = st.f_bfree * st.f_frsize
used = total - free
print(json.dumps({
    "path": target,
    "total_bytes": total,
    "used_bytes": used,
    "avail_bytes": avail,
}))
PY
}

get_age_hours() {
  python3 - "$1" <<'PY'
import os, sys, time
p = sys.argv[1]
try:
    best = os.stat(p).st_mtime
    with os.scandir(p) as it:
        for e in it:
            try:
                best = max(best, e.stat(follow_symlinks=False).st_mtime)
            except Exception:
                pass
    print(f"{(time.time() - best) / 3600.0:.2f}")
except Exception:
    print("-1")
PY
}

get_dir_bytes() {
  python3 - "$1" <<'PY'
import os, sys
total = 0
for root, _dirs, files in os.walk(sys.argv[1], followlinks=False):
    for f in files:
        fp = os.path.join(root, f)
        try:
            st = os.lstat(fp)
            total += st.st_size
        except Exception:
            pass
print(total)
PY
}

realpath_safe() {
  python3 -c 'import os,sys; print(os.path.realpath(sys.argv[1]))' "$1"
}

# classify_ignored prints four fields separated by the unit separator (0x1f):
# the number of ignored files that are no known build output, up to 20 of
# their names, the number of ignored build entries, and up to 50 of their
# names. Git names a whole ignored folder as one entry, so a build folder is
# Each ignored entry in the worktree is checked for a marked tool folder:
#   - target/ with CACHEDIR.TAG carrying the standard signature line
#   - .venv/ or venv/ with pyvenv.cfg
#   - node_modules/ with .package-lock.json, .modules.yaml or .yarn-state.yml
#   - __pycache__/ holding only plain .pyc files
# A marked tool folder counts as a whole and is named in the preview. Without
# that mark, every ignored file keeps the worktree and is named. On a Git error
# it prints ERR and the reason.
classify_ignored() {
  python3 - "$1" <<'PY'
import json, os, stat, subprocess, sys

SEP = "\x1f"
wt = sys.argv[1]
res = subprocess.run(
    ["git", "-C", wt, "status", "--porcelain", "-z", "--ignored=matching"],
    capture_output=True,
    check=False,
)
if res.returncode != 0:
    print(f"ERR{SEP}git_status_ignored_failed{SEP}0{SEP}")
    sys.exit(0)

CACHEDIR_TAG_SIG = b"Signature: 8a477f597d28d172789f06886806bc55"
MARKED_TOOL_DIRS = frozenset({"target", ".venv", "venv", "node_modules", "__pycache__"})
PNPM_MODULES_KEYS = ("hoistPattern:", "layoutVersion:", "packageManager:", "storeDir:", "virtualStoreDir:")

def parts_of(rel_path):
    return [p for p in rel_path.rstrip("/").split("/") if p and p != "."]

def read_plain_file(full_path, max_bytes=65536):
    """Read a plain regular file without following links or blocking on pipes."""
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0)
    try:
        fd = os.open(full_path, flags)
    except OSError:
        return None
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            return None
        chunks = []
        remaining = max_bytes
        while remaining > 0:
            chunk = os.read(fd, min(8192, remaining))
            if not chunk:
                break
            chunks.append(chunk)
            remaining -= len(chunk)
        return b"".join(chunks)
    except OSError:
        return None
    finally:
        os.close(fd)

def has_valid_cachedir_tag(dir_path):
    raw = read_plain_file(os.path.join(dir_path, "CACHEDIR.TAG"), max_bytes=4096)
    if raw is None:
        return False
    first_line = raw.splitlines()[0] if raw.splitlines() else b""
    return first_line == CACHEDIR_TAG_SIG

def has_valid_pyvenv_cfg(dir_path):
    raw = read_plain_file(os.path.join(dir_path, "pyvenv.cfg"), max_bytes=16384)
    if raw is None:
        return False
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError:
        return False
    for line in text.splitlines():
        if not line or line[0].isspace() or line.startswith("#") or "=" not in line:
            continue
        key, val = line.split("=", 1)
        if key.strip().lower() == "home" and val.strip():
            return True
    return False

def has_valid_yarn_state(text):
    in_metadata = False
    for line in text.splitlines():
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        if not line[0].isspace():
            in_metadata = line.strip() == "__metadata:"
            continue
        if in_metadata:
            stripped = line.lstrip()
            if stripped.startswith("version:") and stripped[len("version:"):].strip():
                return True
    return False

def has_valid_node_modules_mark(dir_path):
    lock_raw = read_plain_file(os.path.join(dir_path, ".package-lock.json"), max_bytes=262144)
    if lock_raw is not None:
        try:
            data = json.loads(lock_raw.decode("utf-8"))
        except (UnicodeDecodeError, ValueError):
            data = None
        if isinstance(data, dict) and "lockfileVersion" in data:
            return True
    pnpm_raw = read_plain_file(os.path.join(dir_path, ".modules.yaml"), max_bytes=65536)
    if pnpm_raw is not None:
        try:
            text = pnpm_raw.decode("utf-8")
        except UnicodeDecodeError:
            text = ""
        if any(line.startswith(PNPM_MODULES_KEYS) for line in text.splitlines()):
            return True
    yarn_raw = read_plain_file(os.path.join(dir_path, ".yarn-state.yml"), max_bytes=65536)
    if yarn_raw is not None:
        try:
            text = yarn_raw.decode("utf-8")
        except UnicodeDecodeError:
            text = ""
        if has_valid_yarn_state(text):
            return True
    return False

def is_only_pyc_pycache(dir_path):
    try:
        entries = os.listdir(dir_path)
    except OSError:
        return False
    if not entries:
        return False
    for name in entries:
        if not name.endswith(".pyc"):
            return False
        child_path = os.path.join(dir_path, name)
        try:
            cst = os.lstat(child_path)
        except OSError:
            return False
        if not stat.S_ISREG(cst.st_mode):
            return False
    return True

def is_marked_tool_dir(folder_path, dir_name):
    try:
        st = os.lstat(folder_path)
    except OSError:
        return False
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
        return False
    if dir_name == "target":
        return has_valid_cachedir_tag(folder_path)
    if dir_name in (".venv", "venv"):
        return has_valid_pyvenv_cfg(folder_path)
    if dir_name == "node_modules":
        return has_valid_node_modules_mark(folder_path)
    if dir_name == "__pycache__":
        return is_only_pyc_pycache(folder_path)
    return False

def files_of(rel_path):
    """Names each file in an ignored folder, so that the report names files, not folders."""
    top = os.path.join(wt, rel_path.rstrip("/"))
    try:
        st = os.lstat(top)
    except OSError:
        return [rel_path]
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
        return [rel_path]
    found = []
    def on_err(err):
        bad = getattr(err, "filename", None)
        found.append(os.path.relpath(bad, wt) if bad else rel_path)
    for root, dirs, files in os.walk(top, followlinks=False, onerror=on_err):
        dirs.sort()
        links = [d for d in dirs if os.path.islink(os.path.join(root, d))]
        for name in sorted(files + links):
            found.append(os.path.relpath(os.path.join(root, name), wt))
    return found or [rel_path]

def classify_entry(rel_path):
    """Returns (kept_files, marked_tool_folder).

    If rel_path is (or sits inside) a marked tool folder with no symlinked
    ancestors, returns ([], '<folder>/'). Otherwise returns (files_of(rel_path), None).
    """
    parts = parts_of(rel_path)
    if not parts:
        return files_of(rel_path), None
    cur = wt
    for idx, part in enumerate(parts):
        cur = os.path.join(cur, part)
        try:
            st = os.lstat(cur)
        except OSError:
            return files_of(rel_path), None
        if stat.S_ISLNK(st.st_mode):
            return files_of(rel_path), None
        if part in MARKED_TOOL_DIRS and stat.S_ISDIR(st.st_mode):
            if is_marked_tool_dir(cur, part):
                folder_rel = "/".join(parts[: idx + 1]) + "/"
                return [], folder_rel
    return files_of(rel_path), None

def plain(name):
    return name.replace(SEP, "?").replace("\n", "?").replace(",", "?")

non_build, build = [], []
for entry in res.stdout.split(b"\0"):
    if not entry.startswith(b"!! "):
        continue
    rel = entry[3:].decode("utf-8", errors="replace")
    kept_items, marked_folder = classify_entry(rel)
    if kept_items:
        non_build.extend(kept_items)
    elif marked_folder is not None:
        build.append(marked_folder)

build_folders = sorted(set(build))
shown_build = [plain(n) for n in build_folders[:50]]
hidden_build = len(build_folders) - len(shown_build)
if hidden_build > 0:
    shown_build.append(f"... (+{hidden_build} more)")
print(SEP.join([
    str(len(non_build)), ",".join(plain(n) for n in non_build[:20]),
    str(len(build_folders)), ",".join(shown_build),
]))
PY
}

build_summary_json() {
  local fs_after_json=$1
  python3 - "$MODE" "$SCAN_ROOT" "$TRIAGE_HOURS" "$MIN_AGE_HOURS" "$FS_BEFORE_JSON" "$fs_after_json" "$EVENTS_FILE" <<'PY'
import json, sys, time

mode, scan_root, triage_h, min_age_h, fs_before_s, fs_after_s, events_path = sys.argv[1:8]
fs_before = json.loads(fs_before_s)
fs_after = json.loads(fs_after_s)

events = []
with open(events_path, "r", encoding="utf-8") as fh:
    for line in fh:
        line = line.strip()
        if line:
            events.append(json.loads(line))

repos = {}
wt_removed = []
wt_would_remove = []
wt_remove_failed = []
wt_skipped_ignored = []
wt_missing_folder = []
wt_triage = []
br_deleted = []
br_would_delete = []
br_refused = []
br_recovery = []

for ev in events:
    k = ev["kind"]
    if k == "repo_counts":
        repos[ev["repo"]] = {
            "base": ev["base"],
            "linked_before": ev["linked_before"],
            "linked_after": ev["linked_after"],
        }
    elif k == "wt_removed":
        wt_removed.append(ev)
    elif k == "wt_would_remove":
        wt_would_remove.append(ev)
    elif k == "wt_remove_failed":
        wt_remove_failed.append(ev)
    elif k == "wt_skip" and ev.get("reason") == "ignored_files_present":
        wt_skipped_ignored.append(ev)
    elif k == "wt_prunable":
        wt_missing_folder.append(ev)
    elif k == "wt_skip" and ev.get("triage_overdue"):
        wt_triage.append(ev)
    elif k == "branch_deleted":
        br_deleted.append(ev)
    elif k == "branch_would_delete":
        br_would_delete.append(ev)
    elif k == "branch_recovery_record":
        br_recovery.append(ev)
    elif k in ("branch_refused_d", "branch_blocked_head_lag"):
        br_refused.append(ev)

reclaimed_du = sum(int(x.get("size_bytes", 0)) for x in (wt_removed if mode == "apply" else wt_would_remove))

out = {
    "tool": "proactive-worktree-cleanup",
    "report_version": 1,
    "generated_at": time.strftime("%Y-%m-%dT%H:%M:%S%z"),
    "mode": mode,
    "scan_root": scan_root,
    "min_age_hours": int(min_age_h),
    "triage_hours": int(triage_h),
    "filesystem_before": fs_before,
    "filesystem_after": fs_after,
    "reclaimed_bytes_fs_avail_delta": fs_after["avail_bytes"] - fs_before["avail_bytes"],
    "reclaimed_bytes_worktrees_apparent": reclaimed_du,
    "totals": {
        "repos_scanned": len(repos),
        "linked_worktrees_before": sum(v["linked_before"] for v in repos.values()),
        "linked_worktrees_after": sum(v["linked_after"] for v in repos.values()),
        "worktrees_removed": len(wt_removed),
        "worktrees_would_remove": len(wt_would_remove),
        "worktrees_remove_failed": len(wt_remove_failed),
        "worktrees_skipped_ignored": len(wt_skipped_ignored),
        "worktrees_missing_folder": len(wt_missing_folder),
        "branches_deleted": len(br_deleted),
        "branches_would_delete": len(br_would_delete),
        "branches_refused_or_head_lag": len(br_refused),
        "triage_overdue_worktrees": len(wt_triage),
    },
    "repos": repos,
    "worktrees_removed": wt_removed,
    "worktrees_would_remove": wt_would_remove,
    "worktrees_remove_failed": wt_remove_failed,
    "worktrees_skipped_ignored": wt_skipped_ignored,
    "worktrees_missing_folder": wt_missing_folder,
    "branch_recovery_records": br_recovery,
    "branches_deleted_list": br_deleted,
    "branches_would_delete_list": br_would_delete,
    "branches_deleted_count_by_repo": dict(sorted(
        ((r, sum(1 for b in br_deleted if b["repo"] == r)) for r in {b["repo"] for b in br_deleted})
    )),
    "branches_would_delete_count_by_repo": dict(sorted(
        ((r, sum(1 for b in br_would_delete if b["repo"] == r)) for r in {b["repo"] for b in br_would_delete})
    )),
    "branches_refused_count_by_repo": dict(sorted(
        ((r, sum(1 for b in br_refused if b["repo"] == r)) for r in {b["repo"] for b in br_refused})
    )),
    "triage_overdue_worktrees": wt_triage,
}
import hashlib
out["content_sha256"] = hashlib.sha256(
    json.dumps(out, sort_keys=True, separators=(",", ":")).encode("utf-8")
).hexdigest()
print(json.dumps(out, indent=2))
PY
}

write_json_out_atomic() {
  local payload=$1
  [[ -n "$JSON_OUT" ]] || return 0
  mkdir -p "$(dirname "$JSON_OUT")"
  local payload_file="${TMP_DIR}/report-payload.json"
  local next_snap_file="${TMP_DIR}/json-out-next-snap.txt"
  # A caller that tests this function turns off set -e, so each failure returns.
  rm -f "$next_snap_file" || return 1
  printf '%s\n' "$payload" >"$payload_file" || return 1
  python3 - "$JSON_OUT" "$payload_file" "$JSON_OUT_SNAPSHOT" "$next_snap_file" <<'PY' || return 1
import ctypes, errno, hashlib, json, os, stat, sys, tempfile, time

dest, src, expected_snap, next_snap_file = sys.argv[1:5]

LEGACY_KEYS = frozenset({
    "generated_at", "mode", "scan_root", "min_age_hours", "triage_hours",
    "filesystem_before", "filesystem_after", "reclaimed_bytes_fs_avail_delta",
    "reclaimed_bytes_worktrees_apparent", "totals", "repos",
    "worktrees_removed", "worktrees_would_remove", "worktrees_remove_failed",
    "worktrees_skipped_ignored", "worktrees_missing_folder",
    "branches_deleted_list", "branches_would_delete_list",
    "branches_deleted_count_by_repo", "branches_would_delete_count_by_repo",
    "branches_refused_count_by_repo", "triage_overdue_worktrees",
})
OWNED_KEYS = LEGACY_KEYS | frozenset({"tool", "report_version", "branch_recovery_records", "content_sha256"})
TOTAL_KEYS = frozenset({
    "repos_scanned", "linked_worktrees_before", "linked_worktrees_after",
    "worktrees_removed", "worktrees_would_remove", "worktrees_remove_failed",
    "worktrees_skipped_ignored", "worktrees_missing_folder",
    "branches_deleted", "branches_would_delete", "branches_refused_or_head_lag",
    "triage_overdue_worktrees",
})
# The first version of the script wrote a report without these keys.
FIRST_KEYS = LEGACY_KEYS - {"worktrees_missing_folder", "branches_deleted_list", "branches_would_delete_list"}
FIRST_TOTAL_KEYS = TOTAL_KEYS - {"worktrees_missing_folder"}

def inspect_dest(path: str):
    flags = os.O_RDONLY | os.O_NOFOLLOW | getattr(os, "O_NONBLOCK", 0)
    try:
        fd = os.open(path, flags)
    except FileNotFoundError:
        return "absent", None, None
    except OSError as exc:
        raise SystemExit(f"ERROR: {path} is not a report of this script ({exc}).")
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            raise SystemExit(f"ERROR: {path} is not a regular file.")
        with os.fdopen(fd, "rb") as fh:
            fd = -1
            raw = fh.read()
        data = json.loads(raw.decode("utf-8"))
    except (OSError, UnicodeDecodeError, ValueError):
        raise SystemExit(f"ERROR: {path} is not a report of this script.")
    finally:
        if fd >= 0:
            os.close(fd)
    if not isinstance(data, dict):
        raise SystemExit(f"ERROR: {path} is not a report of this script.")
    totals = data.get("totals")
    shape_ok = (
        data.get("mode") in ("dry-run", "apply")
        and isinstance(data.get("scan_root"), str)
        and isinstance(totals, dict)
        and frozenset(totals.keys()) == (FIRST_TOTAL_KEYS if frozenset(data.keys()) == FIRST_KEYS else TOTAL_KEYS)
    )
    if not shape_ok:
        raise SystemExit(f"ERROR: {path} is not a report of this script.")
    raw_sha = hashlib.sha256(raw).hexdigest()
    keys = frozenset(data.keys())
    meta = (st.st_uid, st.st_gid, stat.S_IMODE(st.st_mode))
    if keys == OWNED_KEYS and data.get("tool") == "proactive-worktree-cleanup" and data.get("report_version") == 1:
        body = {k: v for k, v in data.items() if k != "content_sha256"}
        want = hashlib.sha256(json.dumps(body, sort_keys=True, separators=(",", ":")).encode("utf-8")).hexdigest()
        if data.get("content_sha256") != want:
            raise SystemExit(f"ERROR: {path} was edited and is not replaced.")
        return f"owned|{st.st_dev}|{st.st_ino}|{st.st_uid}|{st.st_gid}|{stat.S_IMODE(st.st_mode)}|{raw_sha}", raw, meta
    if keys in (FIRST_KEYS, LEGACY_KEYS, LEGACY_KEYS | frozenset({"branch_recovery_records"})):
        return f"legacy|{st.st_dev}|{st.st_ino}|{st.st_uid}|{st.st_gid}|{stat.S_IMODE(st.st_mode)}|{raw_sha}", raw, meta
    raise SystemExit(f"ERROR: {path} is edited or not a report of this script.")

def clear_acl(fd: int) -> None:
    """Clear the access list that a new file takes over from its folder on macOS."""
    if sys.platform != "darwin":
        return
    libc = ctypes.CDLL(None, use_errno=True)
    libc.acl_init.restype = ctypes.c_void_p
    acl = ctypes.c_void_p(libc.acl_init(0))
    try:
        if libc.acl_set_fd(fd, acl) != 0 and ctypes.get_errno() != errno.ENOTSUP:
            raise OSError(ctypes.get_errno(), "cannot clear the access list of the backup")
    finally:
        libc.acl_free(acl)

def backup_legacy(path: str, raw: bytes) -> str:
    parent = os.path.dirname(os.path.abspath(path))
    base = os.path.basename(path)
    stamp = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
    for idx in range(1, 101):
        name = f"{base}.legacy-backup-{stamp}" if idx == 1 else f"{base}.legacy-backup-{stamp}-{idx}"
        backup = os.path.join(parent, name)
        try:
            bfd = os.open(backup, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        except FileExistsError:
            continue
        try:
            with os.fdopen(bfd, "wb") as bfh:
                bfd = -1
                clear_acl(bfh.fileno())
                bfh.write(raw)
                bfh.flush()
                os.fchmod(bfh.fileno(), 0o600)
                os.fsync(bfh.fileno())
        finally:
            if bfd >= 0:
                os.close(bfd)
        dfd = os.open(parent, os.O_RDONLY)
        try:
            os.fsync(dfd)
        finally:
            os.close(dfd)
        return backup
    raise SystemExit(f"ERROR: cannot allocate legacy backup beside {path}")

with open(src, "rb") as sfh:
    content_bytes = sfh.read()
parent = os.path.dirname(os.path.abspath(dest))
fd, tmp_path = tempfile.mkstemp(prefix=".cleanup-report-", suffix=".tmp", dir=parent)
try:
    with os.fdopen(fd, "wb") as fh:
        fh.write(content_bytes)
        fh.flush()
        os.fsync(fh.fileno())
    cur_snap, cur_raw, cur_meta = inspect_dest(dest)
    if expected_snap and cur_snap != expected_snap:
        raise SystemExit(f"ERROR: {dest} changed during run; refusing to overwrite.")
    if cur_snap == "absent":
        try:
            os.link(tmp_path, dest)
        except FileExistsError:
            raise SystemExit(f"ERROR: {dest} appeared during run; refusing to overwrite.")
        os.unlink(tmp_path)
        tmp_path = ""
    else:
        backed_up_raw = None
        for attempt in range(2):
            if cur_meta is not None:
                old_uid, old_gid, old_mode = cur_meta
                tmp_st = os.lstat(tmp_path)
                if (old_uid, old_gid) != (tmp_st.st_uid, tmp_st.st_gid):
                    os.chown(tmp_path, old_uid, old_gid)
                os.chmod(tmp_path, old_mode)
                tfd = os.open(tmp_path, os.O_RDONLY | os.O_NOFOLLOW)
                try:
                    os.fsync(tfd)
                finally:
                    os.close(tfd)
            if cur_snap.startswith("legacy|") and cur_raw is not None and cur_raw != backed_up_raw:
                backup = backup_legacy(dest, cur_raw)
                backed_up_raw = cur_raw
                sys.stderr.write(f"KEPT legacy copy of {dest} at {backup}\n")
            # The check of the live file comes last, directly before the rename,
            # after rights and old copy are done.
            final_snap, final_raw, final_meta = inspect_dest(dest)
            if final_snap == "absent":
                raise SystemExit(f"ERROR: {dest} disappeared before rename; refusing to overwrite.")
            if final_snap == cur_snap:
                os.replace(tmp_path, dest)
                tmp_path = ""
                break
            if attempt == 0:
                cur_snap, cur_raw, cur_meta = final_snap, final_raw, final_meta
                continue
            raise SystemExit(f"ERROR: {dest} changed again before rename; refusing to overwrite.")
    st_after = os.lstat(dest)
    new_sha = hashlib.sha256(content_bytes).hexdigest()
    with open(next_snap_file, "w", encoding="utf-8") as nfh:
        nfh.write(
            f"owned|{st_after.st_dev}|{st_after.st_ino}|{st_after.st_uid}|{st_after.st_gid}|{stat.S_IMODE(st_after.st_mode)}|{new_sha}\n"
        )
    dir_fd = os.open(parent, os.O_RDONLY)
    try:
        os.fsync(dir_fd)
    finally:
        os.close(dir_fd)
except BaseException:
    if tmp_path:
        try:
            os.unlink(tmp_path)
        except OSError:
            pass
    raise
PY
  if [[ -f "$next_snap_file" ]]; then
    JSON_OUT_SNAPSHOT=$(< "$next_snap_file")
  fi
}

is_excluded_path() {
  local raw="$1"
  local resolved="$2"
  local chain
  for chain in "${EXCLUSION_CHAINS[@]+"${EXCLUSION_CHAINS[@]}"}"; do
    if [[ "$raw" == *"/$chain" || "$raw" == *"/$chain/"* || "$resolved" == *"/$chain" || "$resolved" == *"/$chain/"* ]]; then
      return 0
    fi
  done
  return 1
}

matches_keep_glob() {
  local name="$1"
  local pat
  for pat in "${KEEP_PATTERNS[@]+"${KEEP_PATTERNS[@]}"}"; do
    # shellcheck disable=SC2053
    if [[ "$name" == $pat ]]; then
      return 0
    fi
  done
  return 1
}

find_live_reference() {
  local wt_path="$1"
  local wt_real="$2"
  if grep -Fq "$wt_path" "$ORCA_ACTIVE_FILE" || grep -Fq "$wt_real" "$ORCA_ACTIVE_FILE"; then
    echo "orca-active-worker"
    return 0
  fi
  local pid cwd
  while IFS=$'\t' read -r pid cwd; do
    [[ -z "${pid:-}" ]] && continue
    if [[ "$cwd" == "$wt_path" || "$cwd" == "$wt_path/"* || "$cwd" == "$wt_real" || "$cwd" == "$wt_real/"* ]]; then
      echo "proc-cwd:pid=${pid}"
      return 0
    fi
  done < "$PROC_CWDS"
  local ps_hit
  ps_hit=$(python3 - "$PS_SNAPSHOT" "$wt_path" "$wt_real" "$$" "$PPID" <<'PY'
import sys
snap, p1, p2, mypid, myppid = sys.argv[1:6]
skip = {mypid, myppid}
with open(snap, "r", encoding="utf-8", errors="replace") as fh:
    for line in fh:
        parts = line.strip().split(None, 2)
        if len(parts) < 3:
            continue
        pid, ppid, cmd = parts
        if pid in skip or ppid in skip:
            continue
        if p1 in cmd or p2 in cmd:
            print(f"ps:pid={pid}")
            break
PY
)
  if [[ -n "$ps_hit" ]]; then
    echo "$ps_hit"
    return 0
  fi
  if command -v fuser >/dev/null 2>&1; then
    local fuser_out fuser_pid
    fuser_out=$(fuser "$wt_real" 2>/dev/null || true)
    for fuser_pid in $fuser_out; do
      fuser_pid="${fuser_pid//[^0-9]/}"
      [[ -z "$fuser_pid" || "$fuser_pid" == "$$" || "$fuser_pid" == "$PPID" ]] && continue
      echo "fuser:pid=${fuser_pid}"
      return 0
    done
  fi
  return 1
}

resolve_base_ref() {
  local repo="$1"
  if [[ -n "$BASE_REF_OVERRIDE" ]]; then
    if git -C "$repo" rev-parse --verify --quiet "$BASE_REF_OVERRIDE" >/dev/null 2>&1; then
      echo "$BASE_REF_OVERRIDE"
      return 0
    fi
    return 1
  fi
  local origin_head=""
  if origin_head=$(git -C "$repo" symbolic-ref --quiet --short refs/remotes/origin/HEAD 2>/dev/null); then
    if git -C "$repo" rev-parse --verify --quiet "$origin_head" >/dev/null 2>&1; then
      echo "$origin_head"
      return 0
    fi
  fi
  local -a cands=("origin/main" "origin/master")
  if ! git -C "$repo" remote get-url origin >/dev/null 2>&1; then
    cands+=("main" "master")
  fi
  local ref
  for ref in "${cands[@]}"; do
    if git -C "$repo" rev-parse --verify --quiet "$ref" >/dev/null 2>&1; then
      echo "$ref"
      return 0
    fi
  done
  return 1
}

emit_event() {
  python3 - "$@" >>"$EVENTS_FILE" <<'PY'
import json, sys
rec = {}
for kv in sys.argv[1:]:
    k, v = kv.split("=", 1)
    if v in ("true", "false"):
        rec[k] = (v == "true")
    elif k.endswith("_int") or k.endswith("_bytes"):
        try:
            rec[k[:-4] if k.endswith("_int") else k] = int(v)
        except ValueError:
            rec[k] = v
    elif k.endswith("_float"):
        try:
            rec[k[:-6]] = float(v)
        except ValueError:
            rec[k] = v
    else:
        rec[k] = v
print(json.dumps(rec))
PY
}

# Discover deduplicated git repositories under SCAN_ROOT (skipping .dev, .worktrees, build dirs).
# Derive each primary repository root from its git common-dir parent so sorting
# never picks a linked worktree over the primary checkout.
DISCOVERED_REPOS_FILE="${TMP_DIR}/repos.txt"
if [[ ${#REPO_OVERRIDE[@]} -gt 0 ]]; then
  python3 - "${REPO_OVERRIDE[@]}" >"$DISCOVERED_REPOS_FILE" <<'PY'
import os, subprocess, sys
seen = set()
for r in sys.argv[1:]:
    r = r.strip()
    if not r or not os.path.isdir(r):
        continue
    p = subprocess.run(["git", "-C", r, "rev-parse", "--path-format=absolute", "--git-common-dir"], capture_output=True, text=True)
    if p.returncode != 0:
        continue
    cd = os.path.realpath(p.stdout.strip())
    if cd in seen:
        continue
    seen.add(cd)
    primary = os.path.dirname(cd) if os.path.basename(cd) == ".git" else os.path.realpath(r)
    print(os.path.realpath(primary))
PY
else
  python3 - "$SCAN_ROOT" >"$DISCOVERED_REPOS_FILE" <<'PY'
import os, subprocess, sys
root_dir = sys.argv[1]
skip = {".dev", ".worktrees", ".git", "node_modules", ".venv", "venv", "target", "build", "dist", ".cache", "__pycache__", "vendor", ".next", ".turbo", "Pods"}
candidates = []
for root, dirs, files in os.walk(root_dir):
    if ".git" in dirs or ".git" in files:
        candidates.append(root)
    dirs[:] = sorted(d for d in dirs if d not in skip and not d.startswith("."))
seen = set()
for r in sorted(candidates):
    p = subprocess.run(["git", "-C", r, "rev-parse", "--path-format=absolute", "--git-common-dir"], capture_output=True, text=True)
    if p.returncode != 0:
        continue
    cd = os.path.realpath(p.stdout.strip())
    if cd in seen:
        continue
    seen.add(cd)
    primary = os.path.dirname(cd) if os.path.basename(cd) == ".git" else os.path.realpath(r)
    print(os.path.realpath(primary))
PY
fi

FS_BEFORE_JSON=$(get_fs_stats_json "$SCAN_ROOT")

while IFS= read -r repo || [[ -n "$repo" ]]; do
  [[ -n "$repo" ]] || continue
  base_ref=""
  if ! base_ref=$(resolve_base_ref "$repo"); then
    emit_event "kind=repo_skip" "repo=${repo}" "reason=no_base_ref"
    continue
  fi

  repo_real=$(realpath_safe "$repo")
  dot_wt_real=$(realpath_safe "${repo}/.worktrees")

  # Parse git worktree list --porcelain
  WT_LIST_FILE="${TMP_DIR}/wt-list.txt"
  if ! git -C "$repo" worktree list --porcelain >"$WT_LIST_FILE" 2>/dev/null; then
    emit_event "kind=repo_skip" "repo=${repo}" "reason=worktree_list_failed"
    continue
  fi

  linked_before=0
  wt_path=""
  wt_head=""
  wt_branch="(detached)"
  wt_locked=0
  wt_prunable=0

  process_worktree() {
    [[ -n "$wt_path" ]] || return 0
    local p_real
    p_real=$(realpath_safe "$wt_path")
    if [[ "$p_real" == "$repo_real" ]]; then
      return 0
    fi
    linked_before=$((linked_before + 1))

    local wt_name parent_real
    wt_name=$(basename "$wt_path")
    parent_real=$(realpath_safe "$(dirname "$wt_path")")

    if [[ "$parent_real" != "$dot_wt_real" ]]; then
      emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" "reason=outside_dot_worktrees"
      return 0
    fi

    if [[ ! -d "$wt_path" || "$wt_prunable" -eq 1 ]]; then
      emit_event "kind=wt_prunable" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" \
        "head=${wt_head}" "reason=folder_missing_left_alone"
      return 0
    fi

    local age_h
    age_h=$(get_age_hours "$wt_path")
    local last_commit_date
    last_commit_date=$(git -C "$wt_path" log -1 --format=%cs 2>/dev/null || echo "unknown")

    if [[ "$wt_name" == .land-* ]]; then
      emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" "reason=transient_land" "age_hours_float=${age_h}" "last_commit_date=${last_commit_date}"
      return 0
    fi

    if is_excluded_path "$wt_path" "$p_real"; then
      emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" "reason=excluded" "age_hours_float=${age_h}" "last_commit_date=${last_commit_date}"
      return 0
    fi

    if matches_keep_glob "$wt_name"; then
      emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" "reason=keep_list" "age_hours_float=${age_h}" "last_commit_date=${last_commit_date}"
      return 0
    fi

    if [[ "$wt_locked" -eq 1 ]]; then
      emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" "reason=locked" "age_hours_float=${age_h}" "last_commit_date=${last_commit_date}"
      return 0
    fi

    local live_ref=""
    if live_ref=$(find_live_reference "$wt_path" "$p_real"); then
      emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" "reason=live_process:${live_ref}" "age_hours_float=${age_h}" "last_commit_date=${last_commit_date}"
      return 0
    fi

    local status_out dirty_cnt=0
    if ! status_out=$(git -C "$wt_path" status --porcelain 2>/dev/null); then
      emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" "reason=git_status_failed" "age_hours_float=${age_h}" "last_commit_date=${last_commit_date}"
      return 0
    fi
    if [[ -n "$status_out" ]]; then
      dirty_cnt=$(printf '%s\n' "$status_out" | wc -l | tr -d '[:space:]')
    fi

    local ahead_cnt=-1
    local is_ancestor=0
    if ahead_cnt=$(git -C "$wt_path" rev-list --count "${base_ref}..HEAD" 2>/dev/null); then
      if [[ "$ahead_cnt" == "0" ]] && git -C "$wt_path" merge-base --is-ancestor HEAD "$base_ref" >/dev/null 2>&1; then
        is_ancestor=1
      fi
    else
      ahead_cnt=-1
    fi

    if [[ "$dirty_cnt" -ne 0 || "$is_ancestor" -ne 1 ]]; then
      local skip_reason="dirty=${dirty_cnt},ahead=${ahead_cnt}"
      local is_triage="false"
      if python3 -c 'import sys; sys.exit(0 if float(sys.argv[1]) > float(sys.argv[2]) else 1)' "$age_h" "$TRIAGE_HOURS"; then
        is_triage="true"
      fi
      emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" \
        "reason=${skip_reason}" "dirty_int=${dirty_cnt}" "ahead_int=${ahead_cnt}" \
        "age_hours_float=${age_h}" "last_commit_date=${last_commit_date}" "triage_overdue=${is_triage}"
      return 0
    fi

    # Protect non-build ignored files (such as .env, credentials, or local notes)
    # that `git worktree remove` would otherwise delete silently. Name the
    # ignored build output that would go with the worktree.
    local ignored_check ignored_cnt ignored_sample build_cnt build_names
    ignored_check=$(classify_ignored "$wt_path")
    IFS=$'\x1f' read -r ignored_cnt ignored_sample build_cnt build_names <<<"$ignored_check"
    if [[ "$ignored_cnt" == "ERR" ]]; then
      emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" \
        "reason=git_status_ignored_failed" "age_hours_float=${age_h}" "last_commit_date=${last_commit_date}"
      return 0
    fi
    if [[ "$ignored_cnt" =~ ^[1-9][0-9]*$ ]]; then
      emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" \
        "reason=ignored_files_present" "ignored_non_build_int=${ignored_cnt}" \
        "ignored_sample=${ignored_sample}" "age_hours_float=${age_h}" "last_commit_date=${last_commit_date}"
      return 0
    fi

    if [[ "$MIN_AGE_HOURS" -gt 0 ]]; then
      if ! python3 -c 'import sys; sys.exit(0 if float(sys.argv[1]) >= float(sys.argv[2]) else 1)' "$age_h" "$MIN_AGE_HOURS"; then
        emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" \
          "reason=below_min_age_hours" "age_hours_float=${age_h}" "last_commit_date=${last_commit_date}"
        return 0
      fi
    fi

    local size_bytes
    size_bytes=$(get_dir_bytes "$wt_path")

    if [[ "$MODE" == "dry-run" ]]; then
      if [[ "$build_cnt" =~ ^[1-9][0-9]*$ ]]; then
        printf 'PREVIEW would remove worktree %s (marked tool folders deleted as a whole: %s)\n' \
          "$wt_path" "$build_names" >&2
      fi
      emit_event "kind=wt_would_remove" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" \
        "head=${wt_head}" "base=${base_ref}" "size_bytes=${size_bytes}" "age_hours_float=${age_h}" \
        "ignored_build_count_int=${build_cnt}" "ignored_build_names=${build_names}"
    else
      # Recheck clean status and ignored files right before deletion so a
      # file added while inspecting the worktree is not removed.
      local recheck_status recheck_ign recheck_cnt recheck_sample
      if ! recheck_status=$(git -C "$wt_path" status --porcelain 2>/dev/null) || [[ -n "$recheck_status" ]]; then
        emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" \
          "reason=changed_before_remove" "age_hours_float=${age_h}" "last_commit_date=${last_commit_date}"
        return 0
      fi
      recheck_ign=$(classify_ignored "$wt_path")
      IFS=$'\x1f' read -r recheck_cnt recheck_sample _ _ <<<"$recheck_ign"
      if [[ "$recheck_cnt" =~ ^[1-9][0-9]*$ ]]; then
        emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" \
          "reason=ignored_files_present" "ignored_non_build_int=${recheck_cnt}" \
          "ignored_sample=${recheck_sample}" "age_hours_float=${age_h}" "last_commit_date=${last_commit_date}"
        return 0
      fi
      if [[ "$recheck_cnt" != "0" ]]; then
        emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" \
          "reason=git_status_ignored_failed" "age_hours_float=${age_h}" "last_commit_date=${last_commit_date}"
        return 0
      fi
      # A commit made meanwhile would be lost with a detached worktree.
      if ! git -C "$wt_path" merge-base --is-ancestor HEAD "$base_ref" >/dev/null 2>&1; then
        emit_event "kind=wt_skip" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" \
          "reason=changed_before_remove" "age_hours_float=${age_h}" "last_commit_date=${last_commit_date}"
        return 0
      fi
      local rm_err=""
      if rm_err=$(git -C "$repo" worktree remove "$wt_path" 2>&1); then
        emit_event "kind=wt_removed" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" \
          "head=${wt_head}" "base=${base_ref}" "size_bytes=${size_bytes}" "age_hours_float=${age_h}" \
          "ignored_build_count_int=${build_cnt}" "ignored_build_names=${build_names}"
      else
        emit_event "kind=wt_remove_failed" "repo=${repo}" "worktree=${wt_path}" "branch=${wt_branch}" \
          "error=${rm_err}"
      fi
    fi
  }

  while IFS= read -r line || [[ -n "$line" ]]; do
    if [[ -z "$line" ]]; then
      process_worktree
      wt_path=""
      wt_head=""
      wt_branch="(detached)"
      wt_locked=0
      wt_prunable=0
      continue
    fi
    case "$line" in
      worktree\ *) wt_path="${line#worktree }" ;;
      HEAD\ *)     wt_head="${line#HEAD }" ;;
      branch\ *)   wt_branch="${line#branch refs/heads/}" ;;
      detached)    wt_branch="(detached)" ;;
      locked*)     wt_locked=1 ;;
      prunable*)   wt_prunable=1 ;;
    esac
  done < "$WT_LIST_FILE"
  process_worktree

  # No `git worktree prune`: `git worktree remove` already clears the Git data
  # of each worktree it removes, and prune would also drop the data of a
  # worktree whose folder is only missing for now, such as on a disk that is
  # not connected. Such a worktree is reported and left alone.

  # Count remaining linked worktrees after removal.
  linked_after=$(git -C "$repo" worktree list --porcelain 2>/dev/null | grep -c '^worktree ' || true)
  if [[ "$linked_after" -gt 0 ]]; then
    linked_after=$((linked_after - 1))
  fi

  emit_event "kind=repo_counts" "repo=${repo}" "base=${base_ref}" \
    "linked_before_int=${linked_before}" "linked_after_int=${linked_after}"

  # Merged local branch cleanup (ONLY strictly merged into base_ref, lowercase -d only).
  if [[ "$SKIP_BRANCHES" -eq 0 ]]; then
    BR_LIST_FILE="${TMP_DIR}/branches.txt"
    br_seq=0
    base_tip_sha=$(git -C "$repo" rev-parse --verify "${base_ref}^{commit}" 2>/dev/null || true)
    git_common_dir=$(git -C "$repo" rev-parse --path-format=absolute --git-common-dir 2>/dev/null || true)
    if git -C "$repo" branch --merged "$base_ref" --format='%(refname:short)|%(worktreepath)' >"$BR_LIST_FILE" 2>/dev/null; then
      while IFS='|' read -r bname bwt || [[ -n "${bname:-}" ]]; do
        [[ -n "${bname:-}" ]] || continue
        case "$bname" in
          main|master|develop|staging|integration/*|codeflow/*|release/*|hotfix/*) continue ;;
        esac
        # A symbolic ref is another name for a branch, which can be a protected one.
        if git -C "$repo" symbolic-ref -q "refs/heads/${bname}" >/dev/null 2>&1; then
          emit_event "kind=branch_refused_d" "repo=${repo}" "branch=${bname}" "base=${base_ref}" "error=symbolic_ref"
          continue
        fi
        if [[ -n "${bwt:-}" ]]; then
          emit_event "kind=branch_skip_checked_out" "repo=${repo}" "branch=${bname}" "worktree=${bwt}"
          continue
        fi
        if ! git -C "$repo" merge-base --is-ancestor "refs/heads/${bname}" "$base_ref" >/dev/null 2>&1; then
          continue
        fi
        if [[ -n "$base_tip_sha" && "$MIN_AGE_HOURS" -gt 0 ]]; then
          branch_tip_sha=$(git -C "$repo" rev-parse --verify "refs/heads/${bname}^{commit}" 2>/dev/null || true)
          if [[ "$branch_tip_sha" == "$base_tip_sha" ]]; then
            branch_age_h=$(python3 - "$repo" "$git_common_dir" "$bname" <<'PY'
import os, subprocess, sys, time
repo, common_dir, bname = sys.argv[1:4]
now = time.time()
ts_candidates = []
ref_file = os.path.join(common_dir, "refs", "heads", bname)
if os.path.isfile(ref_file):
    try:
        ts_candidates.append(os.stat(ref_file).st_mtime)
    except OSError:
        pass
p = subprocess.run(
    ["git", "-C", repo, "reflog", "show", "--format=%ct", "-1", f"refs/heads/{bname}"],
    capture_output=True, text=True, check=False,
)
if p.returncode == 0 and p.stdout.strip().isdigit():
    ts_candidates.append(float(p.stdout.strip()))
if not ts_candidates:
    p2 = subprocess.run(
        ["git", "-C", repo, "log", "-1", "--format=%ct", f"refs/heads/{bname}"],
        capture_output=True, text=True, check=False,
    )
    if p2.returncode == 0 and p2.stdout.strip().isdigit():
        ts_candidates.append(float(p2.stdout.strip()))
if not ts_candidates:
    print("0.00")
else:
    newest = max(ts_candidates)
    print(f"{max(0.0, (now - newest) / 3600.0):.2f}")
PY
)
            if ! python3 -c 'import sys; sys.exit(0 if float(sys.argv[1]) >= float(sys.argv[2]) else 1)' "$branch_age_h" "$MIN_AGE_HOURS"; then
              emit_event "kind=branch_skip_at_base_young" "repo=${repo}" "branch=${bname}" "base=${base_ref}" "age_hours_float=${branch_age_h}"
              continue
            fi
          fi
        fi
        # The last commit of the branch goes into the report before deletion:
        # after the delete, the name and its reflog are gone, and this is the
        # way back to it. Delete only if the ref still points to that exact tip.
        branch_head=$(git -C "$repo" rev-parse --verify "refs/heads/${bname}^{commit}" 2>/dev/null || echo unknown)
        # As git branch -d does, keep a branch that its upstream does not contain.
        upstream_ref=$(git -C "$repo" for-each-ref --format='%(upstream)' "refs/heads/${bname}")
        if [[ -n "$upstream_ref" ]] && git -C "$repo" rev-parse -q --verify "${upstream_ref}^{commit}" >/dev/null 2>&1 && \
           ! git -C "$repo" merge-base --is-ancestor "$branch_head" "$upstream_ref" >/dev/null 2>&1; then
          emit_event "kind=branch_refused_d" "repo=${repo}" "branch=${bname}" "head=${branch_head}" "base=${base_ref}" "error=not_merged_to_upstream:${upstream_ref}"
          continue
        fi
        if [[ "$MODE" == "dry-run" ]]; then
          if [[ "$branch_head" =~ ^[0-9a-f]{40,64}$ ]] && \
             git -C "$repo" merge-base --is-ancestor "$branch_head" HEAD >/dev/null 2>&1; then
            emit_event "kind=branch_would_delete" "repo=${repo}" "branch=${bname}" "head=${branch_head}" "base=${base_ref}"
          else
            emit_event "kind=branch_blocked_head_lag" "repo=${repo}" "branch=${bname}" "head=${branch_head}" "base=${base_ref}"
          fi
        else
          if [[ ! "$branch_head" =~ ^[0-9a-f]{40,64}$ ]]; then
            emit_event "kind=branch_refused_d" "repo=${repo}" "branch=${bname}" "head=${branch_head}" "base=${base_ref}" "error=unresolvable_branch_head"
            continue
          fi
          if [[ "$(git -C "$repo" symbolic-ref -q HEAD 2>/dev/null || true)" == "refs/heads/${bname}" ]] || \
             git -C "$repo" worktree list --porcelain 2>/dev/null | grep -Fxq "branch refs/heads/${bname}"; then
            emit_event "kind=branch_skip_checked_out" "repo=${repo}" "branch=${bname}" "worktree=checked_out"
            continue
          fi
          if ! git -C "$repo" merge-base --is-ancestor "$branch_head" "$base_ref" >/dev/null 2>&1 || \
             ! git -C "$repo" merge-base --is-ancestor "$branch_head" HEAD >/dev/null 2>&1; then
            emit_event "kind=branch_blocked_head_lag" "repo=${repo}" "branch=${bname}" "head=${branch_head}" "base=${base_ref}"
            continue
          fi
          br_seq=$((br_seq + 1))
          recovery_ref="refs/agent-workstation-kit/deleted-branches/$(date -u +%Y%m%dT%H%M%SZ)-$$-${br_seq}/${bname}"
          if ! ref_err=$(git -C "$repo" update-ref "$recovery_ref" "$branch_head" "" 2>&1); then
            emit_event "kind=branch_refused_d" "repo=${repo}" "branch=${bname}" "head=${branch_head}" "base=${base_ref}" "error=recovery_ref_failed:${ref_err}"
            continue
          fi
          emit_event "kind=branch_recovery_record" "repo=${repo}" "branch=${bname}" "head=${branch_head}" "recovery_ref=${recovery_ref}" "base=${base_ref}"
          printf 'RECOVERY branch=%s head=%s recovery_ref=%s repo=%s\n' "$bname" "$branch_head" "$recovery_ref" "$repo" >&2
          if [[ -n "$JSON_OUT" ]]; then
            pre_del_json=$(build_summary_json "$(get_fs_stats_json "$SCAN_ROOT")")
            if ! write_json_out_atomic "$pre_del_json"; then
              git -C "$repo" update-ref -d "$recovery_ref" "$branch_head" >/dev/null 2>&1 || true
              echo "ERROR: failed to write branch recovery record to $JSON_OUT before deleting $bname" >&2
              exit 1
            fi
          fi
          # Recheck checkout status right before atomic CAS deletion against
          # the exact pinned tip (`git update-ref -d <ref> <old>`). If the
          # branch moved meanwhile, Git refuses the delete and leaves it alone.
          if [[ "$(git -C "$repo" symbolic-ref -q HEAD 2>/dev/null || true)" == "refs/heads/${bname}" ]] || \
             git -C "$repo" worktree list --porcelain 2>/dev/null | grep -Fxq "branch refs/heads/${bname}"; then
            git -C "$repo" update-ref -d "$recovery_ref" "$branch_head" >/dev/null 2>&1 || true
            emit_event "kind=branch_skip_checked_out" "repo=${repo}" "branch=${bname}" "worktree=checked_out"
            continue
          fi
          br_err=""
          if br_err=$(git -C "$repo" update-ref -d --no-deref "refs/heads/${bname}" "$branch_head" 2>&1); then
            # The settings stay, because a branch of this name can be made again
            # at any time. A key without a dot after the name belongs to it.
            settings_kept=$(git -C "$repo" config --local --name-only --list 2>/dev/null | \
              awk -v p="branch.${bname}." 'index($0, p) == 1 && substr($0, length(p) + 1) !~ /\./' | paste -sd, - || true)
            emit_event "kind=branch_deleted" "repo=${repo}" "branch=${bname}" "head=${branch_head}" "recovery_ref=${recovery_ref}" "base=${base_ref}" \
              "settings_kept=${settings_kept}"
          else
            git -C "$repo" update-ref -d "$recovery_ref" "$branch_head" >/dev/null 2>&1 || true
            emit_event "kind=branch_refused_d" "repo=${repo}" "branch=${bname}" "head=${branch_head}" "base=${base_ref}" "error=${br_err}"
          fi
        fi
      done < "$BR_LIST_FILE"
    fi
  fi
done < "$DISCOVERED_REPOS_FILE"

FS_AFTER_JSON=$(get_fs_stats_json "$SCAN_ROOT")
SUMMARY_JSON=$(build_summary_json "$FS_AFTER_JSON")

if [[ -n "$JSON_OUT" ]]; then
  write_json_out_atomic "$SUMMARY_JSON"
fi
printf '%s\n' "$SUMMARY_JSON"
