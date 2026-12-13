#!/usr/bin/env bash
# Dry-run and invariant tests for scripts/run-bounded and
# scripts/proactive-worktree-cleanup.sh.

set -Eeuo pipefail

repo_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() {
  printf 'test_guardrails_phase1: %s\n' "$*" >&2
  exit 1
}

# 1. scripts/run-bounded: Linux dry-run emits systemd-run with --slice=agent-work.slice, hard caps, and NODE_OPTIONS.
linux_dry=$(AWK_RUN_BOUNDED_OS=Linux NODE_OPTIONS="" "$repo_dir/scripts/run-bounded" --dry-run -- echo hello)
for expected in \
  'systemd-run --user --scope --quiet --collect' \
  '--slice=agent-work.slice' \
  '-p MemoryMax=4G' \
  '-p MemorySwapMax=0' \
  '-p OOMPolicy=kill' \
  '-p CPUQuota=400%' \
  '-p TasksMax=512' \
  'NODE_OPTIONS=--max-old-space-size=2048' \
  'echo hello'; do
  grep -Fq -- "$expected" <<<"$linux_dry" || fail "Linux run-bounded dry-run missing: $expected (got: $linux_dry)"
done
help_out=$("$repo_dir/scripts/run-bounded" --help)
grep -Fq 'cpu' <<<"$help_out" || fail 'run-bounded --help missing delegated cpu controller caveat'

# 2. scripts/run-bounded: macOS dry-run emits soft ulimit -S -u + NODE_OPTIONS, and skips ulimit with warning if tasks_max is already exceeded.
mac_dry=$(AWK_RUN_BOUNDED_OS=Darwin NODE_OPTIONS="" "$repo_dir/scripts/run-bounded" --tasks-max 256 --node-heap-mb 1536 --dry-run -- echo hi)
for expected in 'ulimit -S -u 256' 'NODE_OPTIONS=--max-old-space-size=1536' 'echo hi'; do
  grep -Fq -- "$expected" <<<"$mac_dry" || fail "macOS run-bounded dry-run missing: $expected (got: $mac_dry)"
done
low_task_err="$work/low-task.err"
low_task_out=$(AWK_RUN_BOUNDED_OS=Darwin "$repo_dir/scripts/run-bounded" --tasks-max 1 -- echo still-runs 2>"$low_task_err")
[[ "$low_task_out" == "still-runs" ]] || fail "run-bounded with --tasks-max 1 failed to run command: $low_task_out"
grep -Fq 'skipping ulimit -S -u' "$low_task_err" || fail "run-bounded did not warn when skipping ulimit -S -u: $(cat "$low_task_err")"

# 3. scripts/run-bounded: preserves existing --max-old-space-size in NODE_OPTIONS.
keep_heap=$(AWK_RUN_BOUNDED_OS=Darwin NODE_OPTIONS="--max-old-space-size=1024" "$repo_dir/scripts/run-bounded" --dry-run -- echo keep)
grep -Fq 'NODE_OPTIONS=--max-old-space-size=1024' <<<"$keep_heap" || fail "run-bounded overwrote existing NODE_OPTIONS heap: $keep_heap"
if grep -Fq '2048' <<<"$keep_heap"; then
  fail "run-bounded appended duplicate heap flag: $keep_heap"
fi

# 4. scripts/run-bounded: invalid flags fail closed with exit 2.
if "$repo_dir/scripts/run-bounded" --memory-max 0 --dry-run -- echo bad >/dev/null 2>&1; then
  fail 'run-bounded accepted invalid --memory-max 0'
fi
if "$repo_dir/scripts/run-bounded" --cpu-quota 400 --dry-run -- echo bad >/dev/null 2>&1; then
  fail 'run-bounded accepted invalid --cpu-quota without %'
fi

# 5. scripts/proactive-worktree-cleanup.sh: static safety invariants (zero --force, zero branch -D).
cleanup_script="$repo_dir/scripts/proactive-worktree-cleanup.sh"
if grep -Eq 'worktree remove[[:space:]]+(-f|--force)' "$cleanup_script"; then
  fail 'proactive-worktree-cleanup.sh must never force-remove worktrees'
fi
if grep -Eq 'branch[[:space:]]+-D' "$cleanup_script"; then
  fail 'proactive-worktree-cleanup.sh must never force-delete branches with -D'
fi

# 6. scripts/proactive-worktree-cleanup.sh: dry-run on empty root emits valid JSON summary.
empty_root="$work/empty-root"
mkdir -p "$empty_root"
json_out="$work/summary.json"
out=$("$cleanup_script" --dry-run --root "$empty_root" --json-out "$json_out")
stdout_file="$work/stdout.json"
printf '%s\n' "$out" >"$stdout_file"
python3 - "$stdout_file" "$json_out" <<'PY' || fail 'proactive-worktree-cleanup.sh did not emit valid dry-run JSON'
import json, sys
from pathlib import Path
stdout_data = json.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
file_data = json.loads(Path(sys.argv[2]).read_text(encoding="utf-8"))
assert stdout_data == file_data
assert stdout_data["mode"] == "dry-run"
assert stdout_data["totals"]["repos_scanned"] == 0
assert stdout_data["totals"]["worktrees_removed"] == 0
PY

# 7. scripts/proactive-worktree-cleanup.sh: fail-closed on missing --exclusions-file and --keep-file.
if "$cleanup_script" --dry-run --root "$empty_root" --exclusions-file "$work/missing.tsv" >/dev/null 2>&1; then
  fail 'proactive-worktree-cleanup.sh did not fail closed on missing --exclusions-file'
fi
if "$cleanup_script" --dry-run --root "$empty_root" --keep-file "$work/missing.keep" >/dev/null 2>&1; then
  fail 'proactive-worktree-cleanup.sh did not fail closed on missing --keep-file'
fi

# 8. scripts/proactive-worktree-cleanup.sh: failing `orca` aborts --apply (fail-closed) and warns in --dry-run.
orca_stub_dir="$work/orca-stub"
mkdir -p "$orca_stub_dir"
cat >"$orca_stub_dir/orca" <<'EOF'
#!/bin/sh
exit 1
EOF
chmod +x "$orca_stub_dir/orca"
if PATH="$orca_stub_dir:$PATH" "$cleanup_script" --apply --root "$empty_root" >/dev/null 2>&1; then
  fail 'proactive-worktree-cleanup.sh --apply did not abort when orca worker-list failed'
fi
dry_err="$work/orca-dry.err"
PATH="$orca_stub_dir:$PATH" "$cleanup_script" --dry-run --root "$empty_root" >/dev/null 2>"$dry_err"
grep -Fq 'WARNING' "$dry_err" || fail "proactive-worktree-cleanup.sh --dry-run did not warn on failing orca: $(cat "$dry_err")"

# 9. scripts/proactive-worktree-cleanup.sh: fixture repo tests for default 24h min-age,
# non-build ignored files (.env), safe build artifacts (node_modules), branch skip-list,
# young branch at base_ref tip, and common-dir primary repo root derivation.
fx_root="$work/fx-scan"
repo_a="$fx_root/z-primary-repo"
mkdir -p "$repo_a"
git -C "$repo_a" init -b main >/dev/null 2>&1
git -C "$repo_a" config user.name "Test User"
git -C "$repo_a" config user.email "test@example.com"
printf '.env\nnode_modules/\nnotes.tmp\n' >"$repo_a/.gitignore"
printf 'hello\n' >"$repo_a/README.md"
git -C "$repo_a" add .gitignore README.md >/dev/null 2>&1
git -C "$repo_a" commit -m "init" >/dev/null 2>&1

# Create an older merged feature branch (commit behind tip) and protected branches + fresh branch at tip
git -C "$repo_a" checkout -b feat-old-merged >/dev/null 2>&1
printf 'v1\n' >"$repo_a/feat.txt"
git -C "$repo_a" add feat.txt >/dev/null 2>&1
git -C "$repo_a" commit -m "feat" >/dev/null 2>&1
git -C "$repo_a" checkout main >/dev/null 2>&1
git -C "$repo_a" merge --no-ff feat-old-merged -m "merge feat" >/dev/null 2>&1
for br in develop staging release/1.0 hotfix/urgent fresh-at-tip; do
  git -C "$repo_a" branch "$br" main >/dev/null 2>&1
done

# Create linked worktrees:
# - wt-fresh: brand new clean worktree at main (protected by default 24h min-age)
# - wt-env: clean worktree containing ignored .env (must be skipped & reported even with --min-age-hours 0)
# - wt-build: clean worktree containing only ignored node_modules/ (eligible when --min-age-hours 0)
# - a-linked-outside: linked worktree sorting alphabetically BEFORE z-primary-repo to test common-dir root derivation
mkdir -p "$repo_a/.worktrees"
git -C "$repo_a" worktree add -b wt-fresh "$repo_a/.worktrees/wt-fresh" main >/dev/null 2>&1
git -C "$repo_a" worktree add -b wt-env "$repo_a/.worktrees/wt-env" main >/dev/null 2>&1
printf 'SECRET_PLACEHOLDER=1\n' >"$repo_a/.worktrees/wt-env/.env"
git -C "$repo_a" worktree add -b wt-build "$repo_a/.worktrees/wt-build" main >/dev/null 2>&1
mkdir -p "$repo_a/.worktrees/wt-build/node_modules/pkg"
printf 'x\n' >"$repo_a/.worktrees/wt-build/node_modules/pkg/index.js"
git -C "$repo_a" worktree add -b wt-outside "$fx_root/a-linked-outside" main >/dev/null 2>&1

# Run with default --min-age-hours (24): brand-new worktrees and fresh-at-tip branch are skipped;
# feat-old-merged (strictly older than tip) is eligible; protected branches are never deleted;
# repo discovery resolves z-primary-repo (NOT a-linked-outside).
no_orca_path="$work/no-orca-bin"
mkdir -p "$no_orca_path"
default_json="$work/default-summary.json"
"$cleanup_script" --dry-run --root "$fx_root" --json-out "$default_json" >/dev/null 2>&1
python3 - "$default_json" "$repo_a" <<'PY' || fail 'default 24h min-age / branch skip-list / common-dir checks failed'
import json, os, sys
from pathlib import Path
data = json.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
primary = os.path.realpath(sys.argv[2])
assert data["min_age_hours"] == 24, data["min_age_hours"]
assert primary in data["repos"], f"primary repo {primary} not discovered: {list(data['repos'])}"
assert data["totals"]["worktrees_would_remove"] == 0, data["worktrees_would_remove"]
assert data["totals"]["worktrees_skipped_ignored"] == 1, data["totals"]
assert "wt-env" in data["worktrees_skipped_ignored"][0]["worktree"]
# Only feat-old-merged should be eligible for deletion; protected branches and fresh-at-tip must be skipped
assert data["branches_would_delete_count_by_repo"].get(primary) == 1, data["branches_would_delete_count_by_repo"]
PY

# Run with --min-age-hours 0 and --repo pointing at the linked worktree:
# wt-env (has .env) is STILL skipped & reported, while wt-fresh and wt-build are eligible.
zero_age_json="$work/zero-age-summary.json"
"$cleanup_script" --dry-run --repo "$fx_root/a-linked-outside" --min-age-hours 0 --json-out "$zero_age_json" >/dev/null 2>&1
python3 - "$zero_age_json" "$repo_a" <<'PY' || fail 'ignored-files protection or --repo common-dir derivation failed'
import json, os, sys
from pathlib import Path
data = json.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
primary = os.path.realpath(sys.argv[2])
assert primary in data["repos"], f"primary repo {primary} not resolved from linked worktree: {list(data['repos'])}"
would_rm = {os.path.basename(x["worktree"]) for x in data["worktrees_would_remove"]}
assert would_rm == {"wt-fresh", "wt-build"}, f"unexpected would_remove set: {would_rm}"
skipped_ign = {os.path.basename(x["worktree"]) for x in data["worktrees_skipped_ignored"]}
assert skipped_ign == {"wt-env"}, f"wt-env not reported in worktrees_skipped_ignored: {skipped_ign}"
PY

printf 'Guardrails Phase 1 tests passed.\n'
