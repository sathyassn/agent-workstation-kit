#!/usr/bin/env bash
# Dry-run and invariant tests for scripts/run-bounded and
# scripts/proactive-worktree-cleanup.sh.

set -Eeuo pipefail

repo_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d)
work=$(cd -- "$work" && pwd -P)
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
printf '{"name":"fx","lockfileVersion":3}\n' >"$repo_a/.worktrees/wt-build/node_modules/.package-lock.json"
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

# 10. scripts/proactive-worktree-cleanup.sh (A5, A6): notes of a person in
# target/unit or .dev/unit, at any depth, keep their worktree; the report names
# the ignored build output that goes, the last commit of each branch, and a
# worktree whose folder is missing, whose Git data stays; a preview changes no
# file, mode or Git data.
fx2="$work/fx-losses"
repo_b="$fx2/repo-b"
mkdir -p "$repo_b"
git -C "$repo_b" init -b main >/dev/null 2>&1
git -C "$repo_b" config user.name "Test User"
git -C "$repo_b" config user.email "test@example.com"
printf 'target/\n.dev/\n' >"$repo_b/.gitignore"
git -C "$repo_b" add .gitignore >/dev/null 2>&1
git -C "$repo_b" commit -m "init" >/dev/null 2>&1
git -C "$repo_b" checkout -b done-feature >/dev/null 2>&1
printf 'done\n' >"$repo_b/done.txt"
git -C "$repo_b" add done.txt >/dev/null 2>&1
git -C "$repo_b" commit -m "done" >/dev/null 2>&1
done_head=$(git -C "$repo_b" rev-parse done-feature)
git -C "$repo_b" checkout main >/dev/null 2>&1
git -C "$repo_b" merge --no-ff done-feature -m "merge done" >/dev/null 2>&1
mkdir -p "$repo_b/.worktrees"
for wt in wt-notes wt-devnotes wt-deep wt-build-only wt-gone; do
  git -C "$repo_b" worktree add -b "$wt" "$repo_b/.worktrees/$wt" main >/dev/null 2>&1
done
mkdir -p "$repo_b/.worktrees/wt-notes/target/unit" "$repo_b/.worktrees/wt-notes/target/debug"
printf 'notes\n' >"$repo_b/.worktrees/wt-notes/target/unit/loss-list.md"
printf '\177ELF\n' >"$repo_b/.worktrees/wt-notes/target/debug/app"
mkdir -p "$repo_b/.worktrees/wt-devnotes/.dev/unit"
printf 'plan\n' >"$repo_b/.worktrees/wt-devnotes/.dev/unit/plan.md"
mkdir -p "$repo_b/.worktrees/wt-deep/sub/target/unit"
printf 'deep\n' >"$repo_b/.worktrees/wt-deep/sub/target/unit/notes.md"
mkdir -p "$repo_b/.worktrees/wt-build-only/target/debug"
printf 'Signature: 8a477f597d28d172789f06886806bc55\n' >"$repo_b/.worktrees/wt-build-only/target/CACHEDIR.TAG"
printf '\177ELF\n' >"$repo_b/.worktrees/wt-build-only/target/debug/app"
# The folder of wt-gone is away, as on a disk that is not connected.
mv "$repo_b/.worktrees/wt-gone" "$fx2/wt-gone-away"

ok_orca="$work/orca-ok"
mkdir -p "$ok_orca"
cat >"$ok_orca/orca" <<'EOF'
#!/bin/sh
exit 0
EOF
chmod +x "$ok_orca/orca"

snapshot_tree() {
  python3 - "$1" <<'PY'
import hashlib, os, stat, sys
top = sys.argv[1]
for root, dirs, files in os.walk(top, followlinks=False):
    dirs.sort()
    for name in sorted(dirs + files):
        path = os.path.join(root, name)
        st = os.lstat(path)
        line = f"{os.path.relpath(path, top)} {stat.filemode(st.st_mode)}"
        if stat.S_ISREG(st.st_mode):
            with open(path, "rb") as fh:
                line += " " + hashlib.sha256(fh.read()).hexdigest()
        print(line)
PY
}

before_preview="$work/before-preview.txt"
after_preview="$work/after-preview.txt"
snapshot_tree "$fx2" >"$before_preview"
losses_dry="$work/losses-dry.json"
losses_dry_err="$work/losses-dry.err"
PATH="$ok_orca:$PATH" "$cleanup_script" --dry-run --repo "$repo_b" --min-age-hours 0 >"$losses_dry" 2>"$losses_dry_err"
snapshot_tree "$fx2" >"$after_preview"
cmp -s "$before_preview" "$after_preview" || \
  fail "proactive-worktree-cleanup.sh --dry-run changed files: $(diff "$before_preview" "$after_preview" | head -5)"
grep -Fq 'target/' "$losses_dry_err" || fail "cleanup preview stderr did not name marked tool folder target/: $(cat "$losses_dry_err")"
python3 - "$losses_dry" "$done_head" <<'PY' || fail 'cleanup preview did not keep notes or name what goes'
import json, os, sys
data = json.loads(open(sys.argv[1], encoding="utf-8").read())
done_head = sys.argv[2]
kept = {os.path.basename(x["worktree"]): x for x in data["worktrees_skipped_ignored"]}
assert set(kept) == {"wt-notes", "wt-devnotes", "wt-deep"}, set(kept)
assert "target/unit/loss-list.md" in kept["wt-notes"]["ignored_sample"], kept["wt-notes"]
assert kept["wt-devnotes"]["ignored_sample"] == ".dev/unit/plan.md", kept["wt-devnotes"]
assert kept["wt-deep"]["ignored_sample"] == "sub/target/unit/notes.md", kept["wt-deep"]
assert kept["wt-notes"]["ignored_non_build"] == 2, kept["wt-notes"]
would = {os.path.basename(x["worktree"]): x for x in data["worktrees_would_remove"]}
assert set(would) == {"wt-build-only"}, set(would)
assert would["wt-build-only"]["ignored_build_names"] == "target/", would["wt-build-only"]
assert would["wt-build-only"]["ignored_build_count"] == 1, would["wt-build-only"]
assert would["wt-build-only"]["head"], would["wt-build-only"]
missing = [os.path.basename(x["worktree"]) for x in data["worktrees_missing_folder"]]
assert missing == ["wt-gone"], missing
assert data["worktrees_missing_folder"][0]["head"], data["worktrees_missing_folder"]
branches = {x["branch"]: x["head"] for x in data["branches_would_delete_list"]}
assert branches == {"done-feature": done_head}, branches
PY

losses_apply="$work/losses-apply.json"
PATH="$ok_orca:$PATH" "$cleanup_script" --apply --repo "$repo_b" --min-age-hours 0 >"$losses_apply" 2>/dev/null
[[ ! -e "$repo_b/.worktrees/wt-build-only" ]] || fail 'cleanup --apply kept the worktree with only build output'
for notes in wt-notes/target/unit/loss-list.md wt-devnotes/.dev/unit/plan.md wt-deep/sub/target/unit/notes.md; do
  [[ -f "$repo_b/.worktrees/$notes" ]] || fail "cleanup --apply removed notes of a person: $notes"
done
[[ -d "$repo_b/.git/worktrees/wt-gone" ]] || fail 'cleanup --apply dropped the Git data of a worktree whose folder is missing'
python3 - "$losses_apply" "$done_head" <<'PY' || fail 'cleanup --apply did not report the last commit of the deleted branch'
import json, sys
data = json.loads(open(sys.argv[1], encoding="utf-8").read())
branches = {x["branch"]: x["head"] for x in data["branches_deleted_list"]}
assert branches.get("done-feature") == sys.argv[2], branches
assert all(len(head) == 40 for head in branches.values()), branches
PY

# 11. --json-out (A15): a file that the script did not write stays, and the
# run stops before it changes anything; its own report is replaced.
notes_out="$work/notes-of-a-person.md"
printf 'notes of a person\n' >"$notes_out"
cp -p "$notes_out" "$work/notes-copy.md"
snapshot_tree "$fx2" >"$before_preview"
if PATH="$ok_orca:$PATH" "$cleanup_script" --apply --repo "$repo_b" --min-age-hours 0 \
  --json-out "$notes_out" >/dev/null 2>"$work/json-out.err"; then
  fail 'cleanup --json-out replaced a file that it did not write'
fi
cmp -s "$notes_out" "$work/notes-copy.md" || fail 'cleanup --json-out changed a file that it did not write'
grep -Fq "$notes_out is not a report of this script" "$work/json-out.err" || \
  fail "cleanup --json-out did not name the file: $(cat "$work/json-out.err")"
snapshot_tree "$fx2" >"$after_preview"
cmp -s "$before_preview" "$after_preview" || fail 'cleanup --json-out changed worktrees before it stopped'
ln -s "$losses_apply" "$work/report-link.json"
if PATH="$ok_orca:$PATH" "$cleanup_script" --dry-run --repo "$repo_b" \
  --json-out "$work/report-link.json" >/dev/null 2>&1; then
  fail 'cleanup --json-out wrote through a link'
fi
PATH="$ok_orca:$PATH" "$cleanup_script" --dry-run --repo "$repo_b" --min-age-hours 0 \
  --json-out "$losses_apply" >/dev/null 2>&1 || fail 'cleanup --json-out refused its own report'

# 12. Point 14: unrecognized content under target/ and unreadable directories
# inside safe build dirs keep the worktree.
fx3="$work/fx-unknown-unreadable"
repo_c="$fx3/repo-c"
mkdir -p "$repo_c"
git -C "$repo_c" init -b main >/dev/null 2>&1
git -C "$repo_c" config user.name "Test User"
git -C "$repo_c" config user.email "test@example.com"
printf 'target/\nnode_modules/\n' >"$repo_c/.gitignore"
git -C "$repo_c" add .gitignore >/dev/null 2>&1
git -C "$repo_c" commit -m "init" >/dev/null 2>&1
mkdir -p "$repo_c/.worktrees"
for wt in wt-target-file wt-target-dir wt-unreadable-nm wt-unreadable-target wt-target-release; do
  git -C "$repo_c" worktree add -b "$wt" "$repo_c/.worktrees/$wt" main >/dev/null 2>&1
done
mkdir -p "$repo_c/.worktrees/wt-target-file/target"
printf 'personal scratch\n' >"$repo_c/.worktrees/wt-target-file/target/notes.txt"
mkdir -p "$repo_c/.worktrees/wt-target-dir/target/drafts"
printf 'draft\n' >"$repo_c/.worktrees/wt-target-dir/target/drafts/plan.md"
mkdir -p "$repo_c/.worktrees/wt-target-release/target/release"
printf 'Signature: 8a477f597d28d172789f06886806bc55\n' >"$repo_c/.worktrees/wt-target-release/target/CACHEDIR.TAG"
printf '\177ELF\n' >"$repo_c/.worktrees/wt-target-release/target/release/app"
mkdir -p "$repo_c/.worktrees/wt-unreadable-nm/node_modules/locked"
printf 'hidden\n' >"$repo_c/.worktrees/wt-unreadable-nm/node_modules/locked/secret.txt"
mkdir -p "$repo_c/.worktrees/wt-unreadable-target/target/debug/locked"
printf 'hidden\n' >"$repo_c/.worktrees/wt-unreadable-target/target/debug/locked/secret.txt"

if [[ "$(id -u)" -ne 0 ]]; then
  chmod 000 "$repo_c/.worktrees/wt-unreadable-nm/node_modules/locked" \
    "$repo_c/.worktrees/wt-unreadable-target/target/debug/locked"
fi
fx3_apply="$work/fx3-apply.json"
PATH="$ok_orca:$PATH" "$cleanup_script" --apply --repo "$repo_c" --min-age-hours 0 \
  --json-out "$fx3_apply" >/dev/null 2>&1
if [[ "$(id -u)" -ne 0 ]]; then
  chmod 0700 "$repo_c/.worktrees/wt-unreadable-nm/node_modules/locked" \
    "$repo_c/.worktrees/wt-unreadable-target/target/debug/locked"
fi
[[ ! -e "$repo_c/.worktrees/wt-target-release" ]] || fail 'recognized target/release worktree was not removed'
[[ -f "$repo_c/.worktrees/wt-target-file/target/notes.txt" ]] || fail 'unrecognized target/notes.txt worktree was deleted'
[[ -f "$repo_c/.worktrees/wt-target-dir/target/drafts/plan.md" ]] || fail 'unrecognized target/drafts/ worktree was deleted'
if [[ "$(id -u)" -ne 0 ]]; then
  [[ -d "$repo_c/.worktrees/wt-unreadable-nm" ]] || fail 'worktree with unreadable node_modules subdir was deleted'
  [[ -d "$repo_c/.worktrees/wt-unreadable-target" ]] || fail 'worktree with unreadable target/debug subdir was deleted'
fi

# 13. Points 15 & 5: branch tip and lasting recovery ref are written before
# deletion; moved tip refuses deletion; branch checked out in a worktree at
# deletion time is protected by git branch -d.
fx4="$work/fx-branch-order"
repo_d="$fx4/repo-d"
mkdir -p "$repo_d"
git -C "$repo_d" init -b main >/dev/null 2>&1
git -C "$repo_d" config user.name "Test User"
git -C "$repo_d" config user.email "test@example.com"
printf 'base\n' >"$repo_d/a.txt"
git -C "$repo_d" add a.txt >/dev/null 2>&1
git -C "$repo_d" commit -m "base" >/dev/null 2>&1
git -C "$repo_d" checkout -b steady-branch >/dev/null 2>&1
printf 'steady\n' >"$repo_d/steady.txt"
git -C "$repo_d" add steady.txt >/dev/null 2>&1
git -C "$repo_d" commit -m "steady" >/dev/null 2>&1
steady_sha=$(git -C "$repo_d" rev-parse steady-branch)
git -C "$repo_d" checkout main >/dev/null 2>&1
git -C "$repo_d" merge --no-ff steady-branch -m "merge steady" >/dev/null 2>&1

git -C "$repo_d" checkout -b moving-branch >/dev/null 2>&1
printf 'm1\n' >"$repo_d/m1.txt"
git -C "$repo_d" add m1.txt >/dev/null 2>&1
git -C "$repo_d" commit -m "m1" >/dev/null 2>&1
moving_old_sha=$(git -C "$repo_d" rev-parse moving-branch)
git -C "$repo_d" checkout main >/dev/null 2>&1
git -C "$repo_d" merge --no-ff moving-branch -m "merge m1" >/dev/null 2>&1

git -C "$repo_d" checkout -b late-checkout-branch >/dev/null 2>&1
printf 'lc\n' >"$repo_d/lc.txt"
git -C "$repo_d" add lc.txt >/dev/null 2>&1
git -C "$repo_d" commit -m "lc" >/dev/null 2>&1
late_co_sha=$(git -C "$repo_d" rev-parse late-checkout-branch)
git -C "$repo_d" checkout main >/dev/null 2>&1
git -C "$repo_d" merge --no-ff late-checkout-branch -m "merge lc" >/dev/null 2>&1

printf 'm2\n' >"$repo_d/m2.txt"
git -C "$repo_d" add m2.txt >/dev/null 2>&1
git -C "$repo_d" commit -m "m2 on main" >/dev/null 2>&1
moving_new_sha=$(git -C "$repo_d" rev-parse main)

real_git=$(command -v git)
git_wrap_dir="$work/git-wrap"
mkdir -p "$git_wrap_dir"
fx4_report="$work/fx4-report.json"
fx4_marker="$work/fx4-prewrite.txt"
fx4_late_wt="$fx4/late-wt"
cat >"$git_wrap_dir/git" <<EOF
#!/usr/bin/env bash
if [[ "\${3:-}" == update-ref && "\${4:-}" == refs/agent-workstation-kit/deleted-branches/*/moving-branch ]]; then
  "$real_git" "\$@"
  rc=\$?
  "$real_git" -C "$repo_d" update-ref refs/heads/moving-branch "$moving_new_sha" "$moving_old_sha"
  exit \$rc
fi
if [[ "\${3:-}" == update-ref && "\${4:-}" == refs/agent-workstation-kit/deleted-branches/*/late-checkout-branch ]]; then
  "$real_git" "\$@"
  rc=\$?
  "$real_git" -C "$repo_d" worktree add "$fx4_late_wt" late-checkout-branch >/dev/null 2>&1
  exit \$rc
fi
if [[ "\${3:-}" == update-ref && "\${4:-}" == -d && "\${5:-}" == --no-deref && "\${6:-}" == refs/heads/steady-branch ]]; then
  rec_refs=\$("$real_git" -C "$repo_d" for-each-ref --format='%(objectname)' 'refs/agent-workstation-kit/deleted-branches/*/steady-branch')
  if [[ -f "$fx4_report" ]] && grep -Fq "$steady_sha" "$fx4_report" && [[ "\$rec_refs" == "$steady_sha" ]]; then
    printf 'recorded-before-delete\n' >"$fx4_marker"
  else
    printf 'missing-before-delete\n' >"$fx4_marker"
  fi
fi
exec "$real_git" "\$@"
EOF
chmod +x "$git_wrap_dir/git"

PATH="$git_wrap_dir:$ok_orca:$PATH" "$cleanup_script" --apply --repo "$repo_d" --min-age-hours 0 \
  --json-out "$fx4_report" >/dev/null 2>&1
[[ "$(cat "$fx4_marker" 2>/dev/null || true)" == "recorded-before-delete" ]] || \
  fail "branch tip and recovery ref were not written before deletion (marker: $(cat "$fx4_marker" 2>/dev/null || true))"
if git -C "$repo_d" show-ref --verify --quiet refs/heads/steady-branch; then
  fail 'steady-branch with unchanged tip was not deleted'
fi
steady_rec=$(git -C "$repo_d" for-each-ref --format='%(objectname)' 'refs/agent-workstation-kit/deleted-branches/*/steady-branch')
[[ "$steady_rec" == "$steady_sha" ]] || fail "lasting recovery ref missing for deleted steady-branch (got: $steady_rec)"
[[ "$(git -C "$repo_d" rev-parse refs/heads/moving-branch 2>/dev/null || true)" == "$moving_new_sha" ]] || \
  fail 'moving-branch whose tip moved before deletion was deleted or altered'
[[ "$(git -C "$repo_d" rev-parse refs/heads/late-checkout-branch 2>/dev/null || true)" == "$late_co_sha" ]] || \
  fail 'late-checkout-branch checked out at deletion time was deleted'

# Also verify lasting recovery ref is created even when --json-out is omitted.
git -C "$repo_d" checkout -b nojson-branch main~1 >/dev/null 2>&1
nojson_sha=$(git -C "$repo_d" rev-parse nojson-branch)
git -C "$repo_d" checkout main >/dev/null 2>&1
PATH="$ok_orca:$PATH" "$cleanup_script" --apply --repo "$repo_d" --min-age-hours 0 >/dev/null 2>&1
if git -C "$repo_d" show-ref --verify --quiet refs/heads/nojson-branch; then
  fail 'nojson-branch was not deleted'
fi
nojson_rec=$(git -C "$repo_d" for-each-ref --format='%(objectname)' 'refs/agent-workstation-kit/deleted-branches/*/nojson-branch')
[[ "$nojson_rec" == "$nojson_sha" ]] || fail "lasting recovery ref missing without --json-out (got: $nojson_rec)"

# 14. Point 16: unrelated JSON with matching keys (without tool/version) is
# refused both at startup and on recheck before atomic replace.
foreign_json="$work/foreign-matching-keys.json"
printf '{"mode": "dry-run", "scan_root": "/tmp", "totals": {}}\n' >"$foreign_json"
if PATH="$ok_orca:$PATH" "$cleanup_script" --dry-run --root "$empty_root" \
  --json-out "$foreign_json" >/dev/null 2>&1; then
  fail 'cleanup --json-out accepted foreign JSON without tool and report_version'
fi
grep -Fq '"scan_root": "/tmp"' "$foreign_json" || fail 'foreign JSON was modified'

# A foreign file created at --json-out during the run is refused at replace time.
raced_out="$work/raced-out.json"
race_orca="$work/orca-race"
mkdir -p "$race_orca"
cat >"$race_orca/orca" <<EOF
#!/bin/sh
printf '{"user": "saved during run"}\n' >"$raced_out"
exit 0
EOF
chmod +x "$race_orca/orca"
if PATH="$race_orca:$PATH" "$cleanup_script" --dry-run --root "$empty_root" \
  --json-out "$raced_out" >/dev/null 2>&1; then
  fail 'cleanup --json-out overwrote a foreign file created during the run'
fi
grep -Fq '"saved during run"' "$raced_out" || fail 'raced foreign file was overwritten'

# 15. Point 19: empty arrays expand safely under stock /bin/bash (Bash 3.2 on macOS) with set -u.
if [[ -x /bin/bash ]]; then
  /bin/bash "$cleanup_script" --dry-run --root "$empty_root" >/dev/null || \
    fail 'proactive-worktree-cleanup.sh failed under /bin/bash with empty arrays'
fi

# 16. Point 2: edited versioned report is kept; recognized unmarked legacy
# report from previous release is migrated with an owner-only backup.
edited_rep="$work/edited-versioned.json"
python3 - "$losses_apply" "$edited_rep" <<'PY'
import json, sys
data = json.loads(open(sys.argv[1], encoding="utf-8").read())
data["user_note"] = "keep my edit"
open(sys.argv[2], "w", encoding="utf-8").write(json.dumps(data, indent=2) + "\n")
PY
if PATH="$ok_orca:$PATH" "$cleanup_script" --dry-run --root "$empty_root" \
  --json-out "$edited_rep" >/dev/null 2>&1; then
  fail 'cleanup --json-out overwrote a versioned report containing an extra user field'
fi
grep -Fq '"keep my edit"' "$edited_rep" || fail 'user_note in versioned report was lost'

legacy_rep="$work/legacy-report.json"
python3 - "$losses_apply" "$legacy_rep" <<'PY'
import json, sys
data = json.loads(open(sys.argv[1], encoding="utf-8").read())
for k in ("tool", "report_version", "content_sha256", "branch_recovery_records"):
    data.pop(k, None)
open(sys.argv[2], "w", encoding="utf-8").write(json.dumps(data, indent=2) + "\n")
PY
legacy_before=$(cat "$legacy_rep")
PATH="$ok_orca:$PATH" "$cleanup_script" --dry-run --root "$empty_root" \
  --json-out "$legacy_rep" >/dev/null 2>"$work/legacy-mig.err" || \
  fail "cleanup --json-out refused recognized legacy report: $(cat "$work/legacy-mig.err")"
legacy_backup=$(find "$work" -maxdepth 1 -name 'legacy-report.json.legacy-backup-*' | head -n 1)
[[ -n "$legacy_backup" && -f "$legacy_backup" ]] || fail 'legacy migration did not create backup copy'
[[ "$(cat "$legacy_backup")" == "$legacy_before" ]] || fail 'legacy backup content did not match original'
grep -Fq '"tool": "proactive-worktree-cleanup"' "$legacy_rep" || fail 'legacy report was not migrated to versioned format'

# 17. Final point 1 & KTR112/KTR118 points 1, 8: only marked tool folders
# (target/ with CACHEDIR.TAG signature, .venv/ or venv/ with pyvenv.cfg,
# node_modules/ with .package-lock.json / .modules.yaml / .yarn-state.yml,
# __pycache__/ holding only .pyc files) count as generated and are named in
# the preview. Unmarked or wrongly marked folders, build/dist .css/.js, and
# ending-only files keep the worktree and are named.
fx5="$work/fx-build-notes"
repo_e="$fx5/repo-e"
mkdir -p "$repo_e"
git -C "$repo_e" init -b main >/dev/null 2>&1
git -C "$repo_e" config user.name "Test User"
git -C "$repo_e" config user.email "test@example.com"
printf 'target/\nbuild/\ndist/\n.venv/\nnode_modules/\n__pycache__/\n*.pyc\n*.o\n' >"$repo_e/.gitignore"
git -C "$repo_e" add .gitignore >/dev/null 2>&1
git -C "$repo_e" commit -m "init" >/dev/null 2>&1
mkdir -p "$repo_e/.worktrees"
for wt in wt-debug-note wt-build-note wt-build-web wt-dist-web wt-ending-only \
          wt-bad-tag wt-unmarked-nm wt-bad-pycache wt-comment-pnpm wt-comment-yarn \
          wt-marked-venv wt-marked-pycache wt-marked-pnpm wt-marked-yarn wt-many-marked; do
  git -C "$repo_e" worktree add -b "$wt" "$repo_e/.worktrees/$wt" main >/dev/null 2>&1
done
mkdir -p \
  "$repo_e/.worktrees/wt-debug-note/target/debug" \
  "$repo_e/.worktrees/wt-build-note/build/sub" \
  "$repo_e/.worktrees/wt-build-web/build" \
  "$repo_e/.worktrees/wt-dist-web/dist" \
  "$repo_e/.worktrees/wt-bad-tag/target/debug" \
  "$repo_e/.worktrees/wt-unmarked-nm/node_modules/pkg" \
  "$repo_e/.worktrees/wt-bad-pycache/__pycache__" \
  "$repo_e/.worktrees/wt-comment-pnpm/node_modules/pkg" \
  "$repo_e/.worktrees/wt-comment-yarn/node_modules/pkg" \
  "$repo_e/.worktrees/wt-marked-venv/.venv/bin" \
  "$repo_e/.worktrees/wt-marked-pycache/__pycache__" \
  "$repo_e/.worktrees/wt-marked-pnpm/node_modules/pkg" \
  "$repo_e/.worktrees/wt-marked-yarn/node_modules/pkg"
printf 'keep this debug note\n' >"$repo_e/.worktrees/wt-debug-note/target/debug/note.txt"
printf 'keep this build note\n' >"$repo_e/.worktrees/wt-build-note/build/sub/notes.md"
printf 'body { color: #111; }\n' >"$repo_e/.worktrees/wt-build-web/build/app.css"
printf 'export const kept = 1;\n' >"$repo_e/.worktrees/wt-build-web/build/app.js"
printf '.theme { display: block; }\n' >"$repo_e/.worktrees/wt-dist-web/dist/theme.css"
printf 'console.log("hand-written");\n' >"$repo_e/.worktrees/wt-dist-web/dist/bundle.js"
printf 'not compiled bytecode\n' >"$repo_e/.worktrees/wt-ending-only/scratch.pyc"
printf 'not an object file\n' >"$repo_e/.worktrees/wt-ending-only/local.o"
printf 'wrong signature\n' >"$repo_e/.worktrees/wt-bad-tag/target/CACHEDIR.TAG"
printf '\177ELF\n' >"$repo_e/.worktrees/wt-bad-tag/target/debug/app"
printf 'export default 1;\n' >"$repo_e/.worktrees/wt-unmarked-nm/node_modules/pkg/index.js"
printf 'pyc-bytes' >"$repo_e/.worktrees/wt-bad-pycache/__pycache__/mod.pyc"
printf 'keep me\n' >"$repo_e/.worktrees/wt-bad-pycache/__pycache__/notes.txt"
printf '# layoutVersion: 5\n' >"$repo_e/.worktrees/wt-comment-pnpm/node_modules/.modules.yaml"
printf 'export default 1;\n' >"$repo_e/.worktrees/wt-comment-pnpm/node_modules/pkg/index.js"
printf '# Warning: This file is automatically generated. Removing it or modifying it might cause Yarn to malfunction.\n' \
  >"$repo_e/.worktrees/wt-comment-yarn/node_modules/.yarn-state.yml"
printf 'export default 1;\n' >"$repo_e/.worktrees/wt-comment-yarn/node_modules/pkg/index.js"
printf 'home = /usr/bin\n' >"$repo_e/.worktrees/wt-marked-venv/.venv/pyvenv.cfg"
printf 'venv-file\n' >"$repo_e/.worktrees/wt-marked-venv/.venv/bin/activate"
printf 'pyc-bytes' >"$repo_e/.worktrees/wt-marked-pycache/__pycache__/mod.cpython-312.pyc"
printf 'layoutVersion: 5\n' >"$repo_e/.worktrees/wt-marked-pnpm/node_modules/.modules.yaml"
printf 'export default 1;\n' >"$repo_e/.worktrees/wt-marked-pnpm/node_modules/pkg/index.js"
printf '__metadata:\n  version: 2\n' >"$repo_e/.worktrees/wt-marked-yarn/node_modules/.yarn-state.yml"
printf 'export default 1;\n' >"$repo_e/.worktrees/wt-marked-yarn/node_modules/pkg/index.js"
for i in $(seq -w 1 52); do
  mkdir -p "$repo_e/.worktrees/wt-many-marked/p${i}/__pycache__"
  printf 'pyc-bytes' >"$repo_e/.worktrees/wt-many-marked/p${i}/__pycache__/m.pyc"
done

fx5_dry="$work/fx5-dry.json"
fx5_dry_err="$work/fx5-dry.err"
PATH="$ok_orca:$PATH" "$cleanup_script" --dry-run --repo "$repo_e" --min-age-hours 0 \
  --json-out "$fx5_dry" >/dev/null 2>"$fx5_dry_err" || fail 'cleanup --dry-run failed on fx5'
grep -Fq '.venv/' "$fx5_dry_err" || fail "preview stderr did not name .venv/: $(cat "$fx5_dry_err")"
grep -Fq '__pycache__/' "$fx5_dry_err" || fail "preview stderr did not name __pycache__/: $(cat "$fx5_dry_err")"
grep -Fq 'node_modules/' "$fx5_dry_err" || fail "preview stderr did not name node_modules/: $(cat "$fx5_dry_err")"
grep -Fq '+2 more' "$fx5_dry_err" || fail "preview stderr did not report hidden marked folder count (+2 more): $(cat "$fx5_dry_err")"
python3 - "$fx5_dry" <<'PY' || fail 'cleanup --dry-run did not classify marked vs unmarked tool folders accurately'
import json, os, sys
data = json.loads(open(sys.argv[1], encoding="utf-8").read())
kept = {os.path.basename(x["worktree"]): x for x in data["worktrees_skipped_ignored"]}
assert set(kept) == {
    "wt-debug-note", "wt-build-note", "wt-build-web", "wt-dist-web",
    "wt-ending-only", "wt-bad-tag", "wt-unmarked-nm", "wt-bad-pycache",
    "wt-comment-pnpm", "wt-comment-yarn",
}, set(kept)
assert "build/app.css" in kept["wt-build-web"]["ignored_sample"] and "build/app.js" in kept["wt-build-web"]["ignored_sample"], kept["wt-build-web"]
assert "dist/bundle.js" in kept["wt-dist-web"]["ignored_sample"] and "dist/theme.css" in kept["wt-dist-web"]["ignored_sample"], kept["wt-dist-web"]
assert "local.o" in kept["wt-ending-only"]["ignored_sample"] and "scratch.pyc" in kept["wt-ending-only"]["ignored_sample"], kept["wt-ending-only"]
assert "target/debug/app" in kept["wt-bad-tag"]["ignored_sample"], kept["wt-bad-tag"]
assert "node_modules/pkg/index.js" in kept["wt-unmarked-nm"]["ignored_sample"], kept["wt-unmarked-nm"]
assert "__pycache__/notes.txt" in kept["wt-bad-pycache"]["ignored_sample"], kept["wt-bad-pycache"]
assert "node_modules/pkg/index.js" in kept["wt-comment-pnpm"]["ignored_sample"], kept["wt-comment-pnpm"]
assert "node_modules/pkg/index.js" in kept["wt-comment-yarn"]["ignored_sample"], kept["wt-comment-yarn"]
would = {os.path.basename(x["worktree"]): x for x in data["worktrees_would_remove"]}
assert set(would) == {"wt-marked-venv", "wt-marked-pycache", "wt-marked-pnpm", "wt-marked-yarn", "wt-many-marked"}, set(would)
assert would["wt-marked-venv"]["ignored_build_names"] == ".venv/", would["wt-marked-venv"]
assert would["wt-marked-pycache"]["ignored_build_names"] == "__pycache__/", would["wt-marked-pycache"]
assert would["wt-marked-pnpm"]["ignored_build_names"] == "node_modules/", would["wt-marked-pnpm"]
assert would["wt-marked-yarn"]["ignored_build_names"] == "node_modules/", would["wt-marked-yarn"]
assert would["wt-many-marked"]["ignored_build_count"] == 52, would["wt-many-marked"]
assert "... (+2 more)" in would["wt-many-marked"]["ignored_build_names"], would["wt-many-marked"]
PY

PATH="$ok_orca:$PATH" "$cleanup_script" --apply --repo "$repo_e" --min-age-hours 0 >/dev/null 2>&1
[[ ! -e "$repo_e/.worktrees/wt-marked-venv" ]] || fail 'marked .venv worktree was not removed'
[[ ! -e "$repo_e/.worktrees/wt-marked-pycache" ]] || fail 'marked __pycache__ worktree was not removed'
[[ ! -e "$repo_e/.worktrees/wt-marked-pnpm" ]] || fail 'marked pnpm node_modules worktree was not removed'
[[ ! -e "$repo_e/.worktrees/wt-marked-yarn" ]] || fail 'marked yarn node_modules worktree was not removed'
[[ ! -e "$repo_e/.worktrees/wt-many-marked" ]] || fail 'worktree with 52 marked __pycache__ folders was not removed'
[[ -f "$repo_e/.worktrees/wt-comment-pnpm/node_modules/pkg/index.js" ]] || \
  fail 'node_modules/ with commented .modules.yaml key was deleted with its worktree'
[[ -f "$repo_e/.worktrees/wt-comment-yarn/node_modules/pkg/index.js" ]] || \
  fail 'node_modules/ with comment-only .yarn-state.yml was deleted with its worktree'
[[ -f "$repo_e/.worktrees/wt-debug-note/target/debug/note.txt" ]] || \
  fail 'note inside unmarked target/debug/ was deleted with its worktree'
[[ -f "$repo_e/.worktrees/wt-build-note/build/sub/notes.md" ]] || \
  fail 'note inside build/sub/ was deleted with its worktree'
[[ -f "$repo_e/.worktrees/wt-build-web/build/app.css" && -f "$repo_e/.worktrees/wt-build-web/build/app.js" ]] || \
  fail 'hand-written .css/.js inside build/ was deleted with its worktree'
[[ -f "$repo_e/.worktrees/wt-dist-web/dist/theme.css" && -f "$repo_e/.worktrees/wt-dist-web/dist/bundle.js" ]] || \
  fail 'hand-written .css/.js inside dist/ was deleted with its worktree'
[[ -f "$repo_e/.worktrees/wt-ending-only/scratch.pyc" && -f "$repo_e/.worktrees/wt-ending-only/local.o" ]] || \
  fail 'ignored file matched only by ending outside a marked tool folder was deleted with its worktree'
[[ -f "$repo_e/.worktrees/wt-bad-tag/target/debug/app" ]] || \
  fail 'target/ with invalid CACHEDIR.TAG was deleted with its worktree'
[[ -f "$repo_e/.worktrees/wt-unmarked-nm/node_modules/pkg/index.js" ]] || \
  fail 'unmarked node_modules/ was deleted with its worktree'
[[ -f "$repo_e/.worktrees/wt-bad-pycache/__pycache__/notes.txt" ]] || \
  fail '__pycache__/ containing non-.pyc file was deleted with its worktree'

# 18. Final point 2: deleting a branch uses CAS against the pinned tip
# (`git update-ref -d <ref> <old>`), so a tip move right at deletion leaves the
# branch untouched rather than deleting the moved branch by name.
fx6="$work/fx-cas-delete"
repo_f="$fx6/repo-f"
mkdir -p "$repo_f"
git -C "$repo_f" init -b main >/dev/null 2>&1
git -C "$repo_f" config user.name "Test User"
git -C "$repo_f" config user.email "test@example.com"
printf 'base\n' >"$repo_f/a.txt"
git -C "$repo_f" add a.txt >/dev/null 2>&1
git -C "$repo_f" commit -m "base" >/dev/null 2>&1
git -C "$repo_f" checkout -b raced-cas-branch >/dev/null 2>&1
printf 'r1\n' >"$repo_f/r1.txt"
git -C "$repo_f" add r1.txt >/dev/null 2>&1
git -C "$repo_f" commit -m "r1" >/dev/null 2>&1
raced_old_sha=$(git -C "$repo_f" rev-parse raced-cas-branch)
git -C "$repo_f" checkout main >/dev/null 2>&1
git -C "$repo_f" merge --no-ff raced-cas-branch -m "merge r1" >/dev/null 2>&1
printf 'r2\n' >"$repo_f/r2.txt"
git -C "$repo_f" add r2.txt >/dev/null 2>&1
git -C "$repo_f" commit -m "r2" >/dev/null 2>&1
raced_new_sha=$(git -C "$repo_f" rev-parse main)

cas_git_wrap="$work/cas-git-wrap"
mkdir -p "$cas_git_wrap"
cat >"$cas_git_wrap/git" <<EOF
#!/usr/bin/env bash
if [[ "\${3:-}" == branch && "\${4:-}" == -d && "\${5:-}" == raced-cas-branch ]]; then
  "$real_git" -C "$repo_f" update-ref refs/heads/raced-cas-branch "$raced_new_sha" "$raced_old_sha"
elif [[ "\${3:-}" == update-ref && "\${4:-}" == -d && "\${5:-}" == --no-deref && "\${6:-}" == refs/heads/raced-cas-branch ]]; then
  "$real_git" -C "$repo_f" update-ref refs/heads/raced-cas-branch "$raced_new_sha" "$raced_old_sha"
fi
exec "$real_git" "\$@"
EOF
chmod +x "$cas_git_wrap/git"
PATH="$cas_git_wrap:$ok_orca:$PATH" "$cleanup_script" --apply --repo "$repo_f" --min-age-hours 0 >/dev/null 2>&1
[[ "$(git -C "$repo_f" rev-parse refs/heads/raced-cas-branch 2>/dev/null || true)" == "$raced_new_sha" ]] || \
  fail 'raced-cas-branch moved at delete time was deleted instead of refused by CAS update-ref'

# 19. Final point 8: replacing an existing report preserves its mode, and a
# directory fsync failure on legacy backup stops before replacing the report.
mode_rep="$work/mode-report.json"
cp "$losses_apply" "$mode_rep"
chmod 0640 "$mode_rep"
PATH="$ok_orca:$PATH" "$cleanup_script" --dry-run --root "$empty_root" \
  --json-out "$mode_rep" >/dev/null 2>&1 || fail 'cleanup --json-out failed on 0640 report'
mode_after=$(stat -c %a "$mode_rep" 2>/dev/null || stat -f %Lp "$mode_rep")
[[ "$mode_after" == 640 ]] || fail "cleanup --json-out lost mode 640 on report (got $mode_after)"

sync_legacy="$work/sync-fail-legacy.json"
python3 - "$losses_apply" "$sync_legacy" <<'PY'
import json, sys
data = json.loads(open(sys.argv[1], encoding="utf-8").read())
for k in ("tool", "report_version", "content_sha256", "branch_recovery_records"):
    data.pop(k, None)
open(sys.argv[2], "w", encoding="utf-8").write(json.dumps(data, indent=2) + "\n")
PY
sync_legacy_before=$(cat "$sync_legacy")
py_sync_wrap="$work/py-sync-wrap"
mkdir -p "$py_sync_wrap"
cat >"$py_sync_wrap/sitecustomize.py" <<'PY'
import errno, os, stat
_orig_fsync = os.fsync
def _failing_dir_fsync(fd):
    if stat.S_ISDIR(os.fstat(fd).st_mode):
        raise OSError(errno.EIO, "simulated backup dir fsync failure")
    return _orig_fsync(fd)
os.fsync = _failing_dir_fsync
PY
if PYTHONPATH="$py_sync_wrap" PATH="$ok_orca:$PATH" "$cleanup_script" --dry-run --root "$empty_root" \
  --json-out "$sync_legacy" >/dev/null 2>&1; then
  fail 'cleanup --json-out replaced legacy report despite backup directory fsync failure'
fi
[[ "$(cat "$sync_legacy")" == "$sync_legacy_before" ]] || \
  fail 'legacy report was replaced after backup directory fsync failed'

# 20. KTR112 point 4: in write_json_out_atomic, the live-file check runs last,
# directly before os.replace (after chmod/fsync/backup). A single valid change
# restarts once from the new state; a foreign edit or a second change stops
# and writes nothing.
recheck_once="$work/recheck-once.json"
cp "$losses_apply" "$recheck_once"
chmod 0640 "$recheck_once"
py_recheck_once="$work/py-recheck-once"
mkdir -p "$py_recheck_once"
cat >"$py_recheck_once/sitecustomize.py" <<'PY'
import os
_orig_chmod = os.chmod
_calls = [0]
_target = os.environ["AWK_RECHECK_TARGET"]
def _hooked_chmod(path, mode, *args, **kwargs):
    res = _orig_chmod(path, mode, *args, **kwargs)
    if ".cleanup-report-" in str(path):
        _calls[0] += 1
        if _calls[0] == 1:
            _orig_chmod(_target, 0o600)
    return res
os.chmod = _hooked_chmod
PY
AWK_RECHECK_TARGET="$recheck_once" PYTHONPATH="$py_recheck_once" PATH="$ok_orca:$PATH" \
  "$cleanup_script" --dry-run --root "$empty_root" \
  --json-out "$recheck_once" >/dev/null 2>&1 || fail 'cleanup --json-out did not retry once after single live mode change'
mode_retried=$(stat -c %a "$recheck_once" 2>/dev/null || stat -f %Lp "$recheck_once")
[[ "$mode_retried" == 600 ]] || fail "cleanup --json-out did not pick up new mode 600 on retry (got $mode_retried)"

recheck_foreign="$work/recheck-foreign.json"
cp "$losses_apply" "$recheck_foreign"
chmod 0640 "$recheck_foreign"
py_recheck_foreign="$work/py-recheck-foreign"
mkdir -p "$py_recheck_foreign"
cat >"$py_recheck_foreign/sitecustomize.py" <<'PY'
import os
_orig_chmod = os.chmod
_fired = [False]
_target = os.environ["AWK_RECHECK_TARGET"]
def _hooked_chmod(path, mode, *args, **kwargs):
    res = _orig_chmod(path, mode, *args, **kwargs)
    if ".cleanup-report-" in str(path) and not _fired[0]:
        _fired[0] = True
        with open(_target, "w", encoding="utf-8") as fh:
            fh.write('{"personal": "keep"}\n')
    return res
os.chmod = _hooked_chmod
PY
if AWK_RECHECK_TARGET="$recheck_foreign" PYTHONPATH="$py_recheck_foreign" PATH="$ok_orca:$PATH" \
  "$cleanup_script" --dry-run --root "$empty_root" \
  --json-out "$recheck_foreign" >/dev/null 2>&1; then
  fail 'cleanup --json-out overwrote foreign file planted after rights were set'
fi
grep -Fq '"personal": "keep"' "$recheck_foreign" || fail 'foreign file planted after rights was overwritten'

recheck_twice="$work/recheck-twice.json"
cp "$losses_apply" "$recheck_twice"
chmod 0640 "$recheck_twice"
py_recheck_twice="$work/py-recheck-twice"
mkdir -p "$py_recheck_twice"
cat >"$py_recheck_twice/sitecustomize.py" <<'PY'
import os
_orig_chmod = os.chmod
_calls = [0]
_target = os.environ["AWK_RECHECK_TARGET"]
def _hooked_chmod(path, mode, *args, **kwargs):
    res = _orig_chmod(path, mode, *args, **kwargs)
    if ".cleanup-report-" in str(path):
        _calls[0] += 1
        _orig_chmod(_target, 0o600 if _calls[0] == 1 else 0o640)
    return res
os.chmod = _hooked_chmod
PY
if AWK_RECHECK_TARGET="$recheck_twice" PYTHONPATH="$py_recheck_twice" PATH="$ok_orca:$PATH" \
  "$cleanup_script" --dry-run --root "$empty_root" \
  --json-out "$recheck_twice" >/dev/null 2>"$work/recheck-twice.err"; then
  fail 'cleanup --json-out did not stop after live report changed twice before rename'
fi
grep -Fq 'changed again before rename' "$work/recheck-twice.err" || \
  fail "unexpected error on double live change: $(cat "$work/recheck-twice.err")"

# 21. A branch name that is a symbolic ref to a protected branch is refused, and
# the branch that it points to stays.
new_fixture_repo() {
  mkdir -p "$1"
  git -C "$1" init -b main >/dev/null 2>&1
  git -C "$1" config user.name "Test User"
  git -C "$1" config user.email "test@example.com"
  git -C "$1" commit --allow-empty -m "base" >/dev/null 2>&1
}
repo_g="$work/fx-alias/repo-g"
new_fixture_repo "$repo_g"
alias_main_sha=$(git -C "$repo_g" rev-parse refs/heads/main)
git -C "$repo_g" checkout --detach >/dev/null 2>&1
git -C "$repo_g" symbolic-ref refs/heads/main-alias refs/heads/main
alias_out=$(PATH="$ok_orca:$PATH" "$cleanup_script" --apply --repo "$repo_g" --min-age-hours 0 2>/dev/null)
[[ "$(git -C "$repo_g" rev-parse --verify -q refs/heads/main || true)" == "$alias_main_sha" ]] || \
  fail 'cleanup deleted main through a symbolic ref'
[[ "$(git -C "$repo_g" symbolic-ref -q refs/heads/main-alias || true)" == refs/heads/main ]] || \
  fail 'cleanup deleted or changed a symbolic ref'
grep -Fq '"branches_refused_or_head_lag": 1' <<<"$alias_out" || fail 'cleanup did not report the refused symbolic ref'

# 22. As with git branch -d, a branch that its upstream does not contain yet
# stays. The settings of a deleted branch stay too, because a branch of that
# name can be made again at any time, and the report names them.
repo_h="$work/fx-upstream/repo-h"
new_fixture_repo "$repo_h"
base_sha=$(git -C "$repo_h" rev-parse main)
git -C "$repo_h" commit --allow-empty -m "topic" >/dev/null 2>&1
topic_sha=$(git -C "$repo_h" rev-parse main)
git -C "$repo_h" config remote.origin.url "$work/fx-upstream/no-remote"
git -C "$repo_h" config remote.origin.fetch '+refs/heads/*:refs/remotes/origin/*'
for name in unpushed pushed gone; do
  git -C "$repo_h" branch "$name" "$topic_sha"
  git -C "$repo_h" config "branch.$name.remote" origin
  git -C "$repo_h" config "branch.$name.merge" "refs/heads/$name"
done
git -C "$repo_h" update-ref refs/remotes/origin/unpushed "$base_sha"
git -C "$repo_h" update-ref refs/remotes/origin/pushed "$topic_sha"
upstream_dry=$(PATH="$ok_orca:$PATH" "$cleanup_script" --dry-run --repo "$repo_h" --base-ref main --min-age-hours 0 2>/dev/null)
grep -Fq '"branches_would_delete": 2' <<<"$upstream_dry" || fail 'cleanup preview would delete a branch that its upstream lacks'
git -C "$repo_h" config branch.gone.more.remote origin
upstream_settings=$(git -C "$repo_h" config --get-regexp '^branch\.')
upstream_apply=$(PATH="$ok_orca:$PATH" "$cleanup_script" --apply --repo "$repo_h" --base-ref main --min-age-hours 0 2>/dev/null)
[[ "$(git -C "$repo_h" for-each-ref --format='%(refname:short)' refs/heads | tr '\n' ' ')" == 'main unpushed ' ]] || \
  fail 'cleanup did not keep exactly main and the branch that its upstream lacks'
[[ "$(git -C "$repo_h" config --get-regexp '^branch\.')" == "$upstream_settings" ]] || \
  fail 'cleanup changed the settings of a branch'
for name in pushed gone; do
  grep -Fq "\"settings_kept\": \"branch.$name.remote,branch.$name.merge\"" <<<"$upstream_apply" || \
    fail "the cleanup report does not name the settings that stay for $name"
done

# 23. When the report cannot be written, no branch is deleted. Root can write in
# a folder without write permission, so the case needs another account.
if [[ "$(id -u)" -ne 0 ]]; then
  repo_i="$work/fx-report-write/repo-i"
  new_fixture_repo "$repo_i"
  git -C "$repo_i" branch merged-topic main
  no_write="$work/no-write"
  mkdir -p "$no_write"
  chmod 0555 "$no_write"
  if PATH="$ok_orca:$PATH" "$cleanup_script" --apply --repo "$repo_i" --base-ref main --min-age-hours 0 \
    --json-out "$no_write/report.json" >/dev/null 2>"$work/no-write.err"; then
    fail 'cleanup passed although its report could not be written'
  fi
  git -C "$repo_i" show-ref --verify --quiet refs/heads/merged-topic || \
    fail 'cleanup deleted a branch although its report could not be written'
  grep -Fq 'failed to write branch recovery record' "$work/no-write.err" || \
    fail "cleanup did not name the failed report: $(cat "$work/no-write.err")"
fi

# 24. A report of the first version of the script, with its 19 keys and 11
# totals, is replaced after a backup. The same report with one more key stays.
first_rep="$work/first-version-report.json"
cat >"$first_rep" <<'EOF'
{
  "generated_at": "2026-12-01T03:00:00+0000",
  "mode": "dry-run",
  "scan_root": "/srv/work",
  "min_age_hours": 24,
  "triage_hours": 48,
  "filesystem_before": {"path": "/srv/work", "total_bytes": 100, "used_bytes": 40, "avail_bytes": 60},
  "filesystem_after": {"path": "/srv/work", "total_bytes": 100, "used_bytes": 40, "avail_bytes": 60},
  "reclaimed_bytes_fs_avail_delta": 0,
  "reclaimed_bytes_worktrees_apparent": 0,
  "totals": {
    "repos_scanned": 1,
    "linked_worktrees_before": 0,
    "linked_worktrees_after": 0,
    "worktrees_removed": 0,
    "worktrees_would_remove": 0,
    "worktrees_remove_failed": 0,
    "worktrees_skipped_ignored": 0,
    "branches_deleted": 0,
    "branches_would_delete": 1,
    "branches_refused_or_head_lag": 0,
    "triage_overdue_worktrees": 0
  },
  "repos": {"/srv/work/repo": {"base": "main", "linked_before": 0, "linked_after": 0}},
  "worktrees_removed": [],
  "worktrees_would_remove": [],
  "worktrees_remove_failed": [],
  "worktrees_skipped_ignored": [],
  "branches_deleted_count_by_repo": {},
  "branches_would_delete_count_by_repo": {"/srv/work/repo": 1},
  "branches_refused_count_by_repo": {},
  "triage_overdue_worktrees": []
}
EOF
first_edited="$work/first-version-edited.json"
sed 's/^  "mode"/  "user_note": "keep", "mode"/' "$first_rep" >"$first_edited"
cp "$first_rep" "$work/first-version-copy.json"
cp "$first_edited" "$work/first-version-edited-copy.json"
PATH="$ok_orca:$PATH" "$cleanup_script" --dry-run --root "$empty_root" --json-out "$first_rep" \
  >/dev/null 2>"$work/first-version.err" || \
  fail "cleanup refused a report of its first version: $(cat "$work/first-version.err")"
grep -Fq '"report_version": 1' "$first_rep" || fail 'cleanup did not replace a report of its first version'
first_backup=$(find "$work" -maxdepth 1 -name 'first-version-report.json.legacy-backup-*' | head -n 1)
[[ -n "$first_backup" ]] || fail 'cleanup kept no backup of a report of its first version'
cmp -s "$first_backup" "$work/first-version-copy.json" || fail 'the backup differs from the report of the first version'
if PATH="$ok_orca:$PATH" "$cleanup_script" --dry-run --root "$empty_root" --json-out "$first_edited" >/dev/null 2>&1; then
  fail 'cleanup replaced an edited report of its first version'
fi
cmp -s "$first_edited" "$work/first-version-edited-copy.json" || fail 'cleanup changed an edited report of its first version'
# On macOS a new file takes over the access list of its folder, which mode 0600
# does not clear. The backup must not have one: ls -le shows it as more lines.
if [[ "$(uname -s)" == Darwin ]]; then
  acl_dir="$work/acl-folder"
  mkdir -p "$acl_dir"
  /bin/chmod +a 'everyone allow read,file_inherit' "$acl_dir"
  cp "$work/first-version-copy.json" "$acl_dir/report.json"
  [[ "$(/bin/ls -le "$acl_dir/report.json" | wc -l)" -gt 1 ]] || fail 'the test folder passes no access list on'
  PATH="$ok_orca:$PATH" "$cleanup_script" --dry-run --root "$empty_root" --json-out "$acl_dir/report.json" >/dev/null 2>&1 || \
    fail 'cleanup refused a report in a folder with an access list'
  acl_backup=$(find "$acl_dir" -name 'report.json.legacy-backup-*' | head -n 1)
  cmp -s "$acl_backup" "$work/first-version-copy.json" || fail 'the backup in a folder with an access list differs'
  [[ "$(/bin/ls -le "$acl_backup" | wc -l)" -eq 1 ]] || \
    fail "the backup took over the access list of its folder: $(/bin/ls -le "$acl_backup")"
fi

# 25. A commit made in a detached worktree after the first check keeps the
# worktree, because no branch would hold that commit after the removal.
repo_j="$work/fx-late-commit/repo-j"
new_fixture_repo "$repo_j"
late_wt="$repo_j/.worktrees/wt-detached"
git -C "$repo_j" worktree add --detach "$late_wt" main >/dev/null 2>&1
late_wrap="$work/late-commit-wrap"
mkdir -p "$late_wrap"
cat >"$late_wrap/git" <<EOF
#!/usr/bin/env bash
if [[ "\$#" -eq 4 && "\$2" == "$late_wt" && "\$3 \$4" == 'status --porcelain' ]]; then
  printf 'x' >>"$work/late-status-calls"
  if [[ "\$(cat "$work/late-status-calls")" == xx ]]; then
    "$real_git" "\$@"
    "$real_git" -C "$late_wt" commit --allow-empty -m "late" >/dev/null 2>&1
    exit 0
  fi
fi
exec "$real_git" "\$@"
EOF
chmod +x "$late_wrap/git"
late_out=$(PATH="$late_wrap:$ok_orca:$PATH" "$cleanup_script" --apply --repo "$repo_j" --base-ref main --min-age-hours 0 2>/dev/null)
[[ "$(cat "$work/late-status-calls")" == xx ]] || fail 'the late commit was not made at the second status check'
[[ "$(git -C "$late_wt" log -1 --format=%s 2>/dev/null || true)" == late ]] || \
  fail 'cleanup removed a detached worktree with a commit made after the first check'
grep -Fq '"worktrees_removed": 0' <<<"$late_out" || fail 'cleanup reported a removal of the detached worktree'

printf 'Guardrails Phase 1 tests passed.\n'
