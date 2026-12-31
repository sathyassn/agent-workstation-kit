#!/usr/bin/env bash
# Tests for the rule that the root scripts follow for the files and settings
# they replace (A7 to A9): first every check, then the difference or the old
# value, a copy of a replaced file with its mode, and a stop at a file with
# content that the kit did not write.
#
# No script runs as a whole. The tests call functions of scripts/lib/common.sh
# and the main function of each script, with stand-ins for every command that
# changes the machine. Every path that a test writes is in its own temporary
# folder; the stand-ins record each call that would change the machine.

set -Eeuo pipefail

# Isolate from an interactive SSH session so harden-remote-access-linux.sh
# fixtures never inherit the caller's real SSH_CONNECTION, SSH_CLIENT, or SSH_TTY.
unset SSH_CONNECTION SSH_CLIENT SSH_TTY

repo_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/tmp"
export TMPDIR="$work/tmp"
changes_log="$work/changes.log"
: >"$changes_log"

fail() {
  printf 'test_kit_file_rule: %s\n' "$*" >&2
  exit 1
}

# snapshot DIR: every path below DIR with its type, mode and checksum.
snapshot() {
  (
    cd "$1"
    find . -print | LC_ALL=C sort | while IFS= read -r path; do
      if [[ -L "$path" ]]; then
        printf 'L %s -> %s\n' "$path" "$(readlink "$path")"
      elif [[ -f "$path" ]]; then
        printf 'F %s %s %s\n' "$path" "$(stat -c %a "$path" 2>/dev/null || stat -f %Lp "$path")" "$(cksum <"$path")"
      else
        printf 'D %s %s\n' "$path" "$(stat -c %a "$path" 2>/dev/null || stat -f %Lp "$path")"
      fi
    done
  )
}

# load_library: common.sh with its state folders in the test folder. The test
# does not run as root, so a stand-in reports root as the owner of each file.
load_library() {
  # shellcheck source=../scripts/lib/common.sh
  source "$repo_dir/scripts/lib/common.sh"
  KIT_BACKUP_ROOT="$work/state/backups"
  KIT_RECORD_ROOT="$work/state/written"
  KIT_BACKUP_DIR=''
  kit_file_access() { printf 'root:root %s\n' "$(kit_file_mode "$1")"; }
}

# Stand-ins. install copies with the mode and never changes the owner; the
# commands that change accounts, groups, firewall or services only record the
# call. A preview must record nothing.
install() {
  local mode='' make_dir=false args=()
  printf 'install %s\n' "$*" >>"$changes_log"
  while (($#)); do
    case "$1" in
      -o|-g) shift 2 ;;
      -m) mode=$2; shift 2 ;;
      -d) make_dir=true; shift ;;
      --) shift ;;
      *) args+=("$1"); shift ;;
    esac
  done
  if [[ "$make_dir" == true ]]; then
    mkdir -p -- "${args[@]}"
    # The paths are absolute. A Mac reads a -- after the mode as a file name.
    [[ -z "$mode" ]] || chmod "$mode" "${args[@]}"
    return 0
  fi
  cp -- "${args[0]}" "${args[1]}"
  [[ -z "$mode" ]] || chmod "$mode" "${args[1]}"
}
for command_name in useradd groupadd usermod ufw systemctl loginctl visudo; do
  eval "$command_name() { printf '%s %s\n' $command_name \"\$*\" >>\"\$changes_log\"; }"
done

load_library

# 1. A new file: the check says NEW and changes nothing; the install writes it
#    with its mode and keeps no copy.
target="$work/etc/app/settings.conf"
mkdir -p "$work/etc/app"
printf 'value = 1\n' >"$work/new-1"
before=$(snapshot "$work/etc")
out=$(kit_check_file "$target" "$work/new-1") || fail 'the check refused a new file'
grep -Fq "NEW $target" <<<"$out" || fail "the check of a new file printed: $out"
[[ "$(snapshot "$work/etc")" == "$before" ]] || fail 'the check of a new file changed a file'
APPLY_CHANGES=true
kit_install_file test "$work/new-1" "$target" root root 0640 >/dev/null
[[ "$(cat "$target")" == 'value = 1' ]] || fail 'the install did not write the new file'
[[ "$(kit_file_mode "$target")" == 640 ]] || fail "the new file has mode $(kit_file_mode "$target")"
[[ ! -e "$KIT_BACKUP_ROOT" ]] || fail 'the install kept a copy of a file that did not exist'
[[ "$(kit_file_state "$target" "$work/new-1")" == same ]] || fail 'the written file is not the same as its source'

# 2. The same content: SAME, and the install changes nothing.
before=$(snapshot "$work/etc")
out=$(kit_check_file "$target" "$work/new-1")
grep -Fq "SAME $target" <<<"$out" || fail "the check of the same content printed: $out"
kit_install_file test "$work/new-1" "$target" root root 0640 >/dev/null
[[ "$(snapshot "$work/etc")" == "$before" ]] || fail 'the install of the same content changed the file or its mode'

# 2b. The same content with a wrong mode or owner is installed again, after a
#     copy is kept: its owner could otherwise change the file later.
access_target="$work/etc/app/access.rules"
cp "$work/new-1" "$access_target"
chmod 0666 "$access_target"
(
  KIT_BACKUP_ROOT="$work/access-backups"
  kit_install_file test "$work/new-1" "$access_target" root root 0644 >/dev/null
)
[[ "$(kit_file_mode "$access_target")" == 644 ]] || fail "the same content kept mode $(kit_file_mode "$access_target")"
[[ -n "$(find "$work/access-backups" -type f -name access.rules)" ]] || fail 'no copy was kept of the file with the wrong mode'
: >"$changes_log"
(
  KIT_BACKUP_ROOT="$work/access-backups"
  kit_file_access() { printf 'agent-01:agent-01 644\n'; }
  kit_install_file test "$work/new-1" "$access_target" root root 0644 >/dev/null
)
grep -Fq 'install -o root -g root -m 0644' "$changes_log" || fail 'the same content of another owner was left as it is'

# 3. A file that the kit wrote, with new content from the kit: the check shows
#    the difference and passes; the install keeps a copy with its mode.
printf 'value = 2\n' >"$work/new-2"
[[ "$(kit_file_state "$target" "$work/new-2")" == kit ]] || fail 'a file that the kit wrote is not recognised'
out=$(kit_check_file "$target" "$work/new-2") || fail 'the check refused a file that the kit wrote'
grep -Fq -- '-value = 1' <<<"$out" || fail "the check did not show the old line: $out"
grep -Fq -- '+value = 2' <<<"$out" || fail "the check did not show the new line: $out"
out=$(kit_install_file test "$work/new-2" "$target" root root 0640)
copy=$(find "$KIT_BACKUP_ROOT/test" -type f -name settings.conf)
[[ -n "$copy" && "$(cat "$copy")" == 'value = 1' ]] || fail 'the install kept no copy of the old file'
[[ "$(kit_file_mode "$copy")" == 640 ]] || fail "the copy has mode $(kit_file_mode "$copy"), not that of the old file"
grep -Fq "KEPT a copy of $target (mode 640) at $copy" <<<"$out" || fail "the install did not say where the copy is: $out"
[[ "$(cat "$target")" == 'value = 2' ]] || fail 'the install did not replace the file'

# 4. A file that a person changed: the check stops, changes nothing and does not
#    print the content, which can hold a token; with --replace-changed the check
#    says only that the file differs, and the install keeps a copy with its mode.
printf 'value = 2\n# a note of a person\n' >"$target"
chmod 0600 "$target"
KIT_BACKUP_DIR=''
before=$(snapshot "$work")
if out=$(kit_check_file "$target" "$work/new-2" 2>&1); then
  fail 'the check did not stop at a file that a person changed'
fi
grep -Fq "STOP $target has content that the kit did not write" <<<"$out" || fail "the stop printed: $out"
grep -Fq 'a note of a person' <<<"$out" && fail "the stop printed the content of a file that the kit did not write: $out"
[[ "$(snapshot "$work")" == "$before" ]] || fail 'the stop changed a file'
KIT_REPLACE_CHANGED=true
out=$(kit_check_file "$target" "$work/new-2") || fail '--replace-changed did not let the check pass'
grep -Fq 'a note of a person' <<<"$out" && fail "--replace-changed printed the content of a file that the kit did not write: $out"
grep -Fq "REPLACE $target (mode 600): it differs" <<<"$out" || fail "--replace-changed did not name the file that differs: $out"
kit_install_file test "$work/new-2" "$target" root root 0640 >/dev/null
copy=$(find "$KIT_BACKUP_DIR" -type f -name settings.conf)
grep -Fq '# a note of a person' "$copy" || fail 'the copy of the changed file lost the note'
[[ "$(kit_file_mode "$copy")" == 600 ]] || fail "the copy of the changed file has mode $(kit_file_mode "$copy")"
KIT_REPLACE_CHANGED=false

# 5. Links, pipes, and symlinked parent folders are refused without reading
#    their contents, even when --replace-changed is set (Points 1 & 20).
printf 'TOP_SECRET_LINE=do-not-leak\n' >"$work/secret.txt"
ln -s "$work/secret.txt" "$work/etc/app/linked.conf"
if out=$(kit_check_file "$work/etc/app/linked.conf" "$work/new-1" 2>&1); then
  fail 'the check followed a link'
fi
grep -Fq 'TOP_SECRET_LINE' <<<"$out" && fail "the check read content behind a link: $out"

KIT_REPLACE_CHANGED=true
if out=$(kit_check_file "$work/etc/app/linked.conf" "$work/new-1" 2>&1); then
  fail '--replace-changed allowed a link in kit_check_file'
fi
grep -Fq 'TOP_SECRET_LINE' <<<"$out" && fail "--replace-changed read content behind a link: $out"
if out=$( (kit_install_file test "$work/new-1" "$work/etc/app/linked.conf" root root 0644) 2>&1 ); then
  fail '--replace-changed allowed a link in kit_install_file'
fi
[[ -L "$work/etc/app/linked.conf" ]] || fail 'kit_install_file replaced the symlink'
[[ "$(cat "$work/secret.txt")" == 'TOP_SECRET_LINE=do-not-leak' ]] || fail 'kit_install_file modified the symlink target'

mkfifo "$work/etc/app/pipe.conf"
if out=$(kit_check_file "$work/etc/app/pipe.conf" "$work/new-1" 2>&1); then
  fail 'the check accepted a FIFO'
fi
if out=$( (kit_install_file test "$work/new-1" "$work/etc/app/pipe.conf" root root 0644) 2>&1 ); then
  fail 'kit_install_file accepted a FIFO'
fi
[[ -p "$work/etc/app/pipe.conf" ]] || fail 'kit_install_file removed or replaced the FIFO'

ln -s "$work/etc/app" "$work/etc/linked-parent"
if out=$(kit_check_file "$work/etc/linked-parent/settings.conf" "$work/new-1" 2>&1); then
  fail 'the check allowed a symlinked parent folder'
fi
if out=$( (kit_install_file test "$work/new-1" "$work/etc/linked-parent/settings.conf" root root 0644) 2>&1 ); then
  fail 'kit_install_file allowed a symlinked parent folder'
fi
KIT_REPLACE_CHANGED=false

# 5b. Recheck before replace and record hash of staged payload (Point 3).
recheck_target="$work/etc/app/recheck.conf"
printf 'base = 1\n' >"$recheck_target"
kit_record_written "$recheck_target"
printf 'base = 2\n' >"$work/recheck-new"
kit_check_file "$recheck_target" "$work/recheck-new" >/dev/null || fail 'recheck baseline check failed'
# Edit made after preflight without --replace-changed must stop kit_install_file.
printf 'base = user-after-preflight\n' >"$recheck_target"
if out=$( (kit_install_file test "$work/recheck-new" "$recheck_target" root root 0640) 2>&1 ); then
  fail 'kit_install_file overwrote an edit made after preflight'
fi
[[ "$(cat "$recheck_target")" == 'base = user-after-preflight' ]] || fail 'post-preflight edit was lost'

# Edit made right after backup/staging and before atomic replace must abort and clean staging.
printf 'base = 1\n' >"$recheck_target"
kit_record_written "$recheck_target"
if out=$( (
  install() {
    cp -- "$7" "$8"
    chmod "$6" "$8"
    printf 'base = edited-after-backup\n' >"$recheck_target"
  }
  kit_install_file test "$work/recheck-new" "$recheck_target" root root 0640
) 2>&1 ); then
  fail 'kit_install_file overwrote a file edited after its backup copy was taken'
fi
[[ "$(cat "$recheck_target")" == 'base = edited-after-backup' ]] || fail 'post-backup edit was overwritten'
[[ -z "$(find "$work/etc/app" -name '.kit-stage.*')" ]] || fail 'aborted kit_install_file left a staging file behind'

# Record written stores the digest of the staged payload, not a post-replace edit.
printf 'base = 1\n' >"$recheck_target"
kit_record_written "$recheck_target"
expected_staged_sha=$(kit_sha256 "$work/recheck-new")
(
  mv() {
    command mv "$@"
    if [[ "${!#}" == "$recheck_target" ]]; then
      printf 'post-replace-user-edit\n' >>"$recheck_target"
    fi
  }
  kit_install_file test "$work/recheck-new" "$recheck_target" root root 0640 >/dev/null
)
recorded_sha=$(cat "$(kit_record_path "$recheck_target")")
[[ "$recorded_sha" == "$expected_staged_sha" ]] || \
  fail "kit_record_written recorded post-replace edit ($recorded_sha != $expected_staged_sha)"

# 5c. Backup copy errors stop even inside a conditional, backup and its folder
#     are synced before target replacement, and existing backup folder keeps its mode.
p1_backup_root="$work/p1-backups"
mkdir -p "$p1_backup_root/test"
chmod 0750 "$p1_backup_root" "$p1_backup_root/test"
p1_target="$work/etc/app/p1.conf"
printf 'old = 1\n' >"$p1_target"
kit_record_written "$p1_target"
printf 'new = 2\n' >"$work/p1-new"

# Copy failure inside a conditional must still fail and leave target untouched.
if out=$( (
  KIT_BACKUP_ROOT="$p1_backup_root"
  KIT_BACKUP_DIR=''
  cp() { return 1; }
  if kit_keep_copy test "$p1_target"; then
    printf 'MASKED\n'
    exit 0
  fi
) 2>&1 ); then
  fail "kit_keep_copy masked a copy error inside a conditional: $out"
fi
grep -Fq 'MASKED' <<<"$out" && fail 'kit_keep_copy returned 0 on copy failure'

# Existing backup root and category folders keep mode 0750; backup file & dir
# are synced before mv replaces target; new file uses no-clobber link.
p1_order="$work/p1-order.log"
: >"$p1_order"
(
  KIT_BACKUP_ROOT="$p1_backup_root"
  KIT_BACKUP_DIR=''
  kit_fsync_file() { printf 'fsync_file %s\n' "$1" >>"$p1_order"; }
  kit_fsync_dir() { printf 'fsync_dir %s\n' "$1" >>"$p1_order"; }
  mv() { printf 'mv %s\n' "$*" >>"$p1_order"; command mv "$@"; }
  kit_install_file test "$work/p1-new" "$p1_target" root root 0640 >/dev/null
)
[[ "$(kit_file_mode "$p1_backup_root")" == 750 ]] || fail "existing KIT_BACKUP_ROOT lost mode 750: $(kit_file_mode "$p1_backup_root")"
[[ "$(kit_file_mode "$p1_backup_root/test")" == 750 ]] || fail "existing backup subdir lost mode 750: $(kit_file_mode "$p1_backup_root/test")"
python3 - "$p1_order" "$p1_target" <<'PY' || fail 'backup file and folder were not synced before target replacement'
import sys
lines = open(sys.argv[1], encoding="utf-8").read().splitlines()
target = sys.argv[2]
replace_idx = next(i for i, l in enumerate(lines) if l.startswith("mv ") and l.endswith(f" {target}"))
before = lines[:replace_idx]
assert any(l.startswith("fsync_file ") and ".backup." in l for l in before), before
assert any(l.startswith("fsync_dir ") and "p1-backups/test/" in l for l in before), before
PY

# Mode-only change to existing target after backup must also abort replacement.
printf 'old = 1\n' >"$p1_target"
chmod 0640 "$p1_target"
kit_record_written "$p1_target"
if out=$( (
  KIT_BACKUP_ROOT="$p1_backup_root"
  KIT_BACKUP_DIR=''
  install() {
    cp -- "$7" "$8"
    chmod "$6" "$8"
    chmod 0600 "$p1_target"
  }
  kit_install_file test "$work/p1-new" "$p1_target" root root 0640
) 2>&1 ); then
  fail 'kit_install_file replaced a target whose mode changed after backup'
fi
[[ "$(kit_file_mode "$p1_target")" == 600 ]] || fail 'post-backup mode change was overwritten'

# Absent target that appears before no-clobber link(2) must not be clobbered.
p1_new_target="$work/etc/app/p1-noclobber.conf"
rm -f "$p1_new_target"
if out=$( (
  KIT_BACKUP_ROOT="$p1_backup_root"
  KIT_BACKUP_DIR=''
  install() {
    cp -- "$7" "$8"
    chmod "$6" "$8"
    printf 'user-created-meanwhile\n' >"$p1_new_target"
  }
  kit_install_file test "$work/p1-new" "$p1_new_target" root root 0640
) 2>&1 ); then
  fail 'kit_install_file clobbered a file that appeared before publication'
fi
[[ "$(cat "$p1_new_target")" == 'user-created-meanwhile' ]] || fail 'newly appeared file was overwritten'

# 6. A folder that exists keeps its mode; a missing one is made with its mode.
mkdir -p "$work/etc/kept"
chmod 0750 "$work/etc/kept"
kit_ensure_dir "$work/etc/kept" root root 0755 >/dev/null
[[ "$(kit_file_mode "$work/etc/kept")" == 750 ]] || fail 'an existing folder lost its mode'
kit_ensure_dir "$work/etc/made" root root 0755 >/dev/null
[[ "$(kit_file_mode "$work/etc/made")" == 755 ]] || fail 'a new folder did not get its mode'
APPLY_CHANGES=false

# 7. The outgoing default of the firewall and the account of agentctl.
[[ "$(ufw_output_policy $'DEFAULT_INPUT_POLICY="DROP"\nDEFAULT_OUTPUT_POLICY="DROP"')" == DROP ]] || fail 'DROP not read'
[[ "$(ufw_output_policy 'DEFAULT_OUTPUT_POLICY=REJECT')" == REJECT ]] || fail 'REJECT not read'
[[ "$(ufw_output_policy 'DEFAULT_OUTPUT_POLICY="ACCEPT"')" == ACCEPT ]] || fail 'ACCEPT not read'
[[ -z "$(ufw_output_policy '# DEFAULT_OUTPUT_POLICY="DROP"')" ]] || fail 'a comment was read as the default'
printf "AGENTCTL_TARGET='ac-ws-001'\nAGENTCTL_ACCOUNT='agent-01'\n" >"$work/target.conf"
[[ "$(agentctl_config_other_account "$work/target.conf" agent-02)" == agent-01 ]] || fail 'the other account was not named'
[[ -z "$(agentctl_config_other_account "$work/target.conf" agent-01)" ]] || fail 'the same account was named'
[[ -z "$(agentctl_config_other_account "$work/missing.conf" agent-01)" ]] || fail 'a missing file named an account'
mkdir "$work/conf-dir"
cp "$work/target.conf" "$work/conf-dir/target.conf"
ln -s "$work/conf-dir" "$work/conf-dir-link"
ln -s "$work/target.conf" "$work/conf-link"
[[ -z "$(agentctl_config_other_account "$work/conf-link" agent-02)" ]] || fail 'the settings behind a link were read'
[[ -z "$(agentctl_config_other_account "$work/conf-dir-link/target.conf" agent-02)" ]] || fail 'the settings behind a linked parent folder were read'

# 8. The preview of each script, through its main function with stand-ins,
#    records no change and changes no file. The accounts preview names the old
#    mode of an existing home and leaves it.
uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
id() {
  case "${1:-}" in
    -u) printf '1001\n' ;;
    -nG) printf '%s\n' "${2:-user}" ;;
    *) [[ "${1:-}" == agent-01 || "${1:-}" == alice ]] ;;
  esac
}
getent() {
  case "${1:-}:${2:-}" in
    passwd:agent-01) printf 'agent-01:x:1001:1001::%s:/bin/zsh\n' "$work/home/agent-01" ;;
    passwd:alice) printf 'alice:x:1002:1002::%s:/bin/zsh\n' "$work/home/alice" ;;
    group:*) return 0 ;;
    *) return 2 ;;
  esac
}
sudo() { printf 'Sudo version 1.9.15p5\n'; }
mkdir -p "$work/home/agent-01" "$work/home/alice"
chmod 0755 "$work/home/agent-01"
chmod 0700 "$work/home/alice"
# The previews read a prepared folder tree, never the system folders of the
# machine that runs the test: on a build machine /usr/local/bin can be
# writable by every account. The tree belongs to the account that runs the test.
preview_root="$work/preview-host"
preview_uid=$(stat -c %u "$work" 2>/dev/null || stat -f %u "$work")
mkdir -p "$preview_root/usr/local/bin" "$preview_root/usr/local/libexec" \
  "$preview_root/etc/agentctl" "$preview_root/etc/sudoers.d"
chmod 0755 "$preview_root/usr/local/bin" "$preview_root/usr/local/libexec" \
  "$preview_root/etc/agentctl" "$preview_root/etc/sudoers.d"
: >"$changes_log"
before=$(snapshot "$work/home")
state_before=$(snapshot "$work/state")
preview_before=$(snapshot "$preview_root")

# shellcheck source=../scripts/setup-accounts-linux.sh
source "$repo_dir/scripts/setup-accounts-linux.sh"
load_library
ACCOUNTS_HOST_ROOT="$preview_root"
out=$( (main --agent agent-01 --human alice --admin admin-01 --operator admin-01) 2>&1 ) ||
  fail "the accounts preview failed: $out"
grep -Fq "Home of agent-01 changes from mode 755 to 0700: $work/home/agent-01" <<<"$out" ||
  fail "the accounts preview did not name the old mode: $out"
grep -Fq "Home of alice is already private (mode 0700)" <<<"$out" || fail "the accounts preview printed: $out"
[[ "$(snapshot "$work/home")" == "$before" ]] || fail 'the accounts preview changed a home'
if out=$( (main --agent agent-01 --operator nobody-here) 2>&1 ); then
  fail 'the accounts preview did not stop at a missing operator'
fi
grep -Fq 'Nothing was changed' <<<"$out" || fail "the stop at a missing operator printed: $out"

# shellcheck source=../scripts/install-agentctl-linux.sh
source "$repo_dir/scripts/install-agentctl-linux.sh"
load_library
AGENTCTL_HOST_ROOT="$preview_root"
AGENTCTL_TRUSTED_UID="$preview_uid"
out=$( (main --agent agent-01 --target ac-ws-001) 2>&1 ) || fail "the agentctl preview failed: $out"
grep -Fq "AGENTCTL_TARGET='ac-ws-001'" <<<"$out" || fail "the agentctl preview printed: $out"
# The same preview stops at a /usr/local/bin that every account can write.
chmod 0777 "$preview_root/usr/local/bin"
if out=$( (main --agent agent-01 --target ac-ws-001) 2>&1 ); then
  fail 'the agentctl preview went on at a /usr/local/bin with mode 777'
fi
grep -Fq "STOP $preview_root/usr/local/bin must be owned by uid $preview_uid and not group/world writable (found uid $preview_uid, mode 777). Nothing was changed." <<<"$out" ||
  fail "the agentctl preview at a /usr/local/bin with mode 777 printed: $out"
chmod 0755 "$preview_root/usr/local/bin"

# shellcheck source=../scripts/harden-remote-access-linux.sh
source "$repo_dir/scripts/harden-remote-access-linux.sh"
load_library
KIT_HOST_ROOT="$preview_root"
out=$( (main --agent agent-01 --ssh-user alice) 2>&1 ) || fail "the remote access preview failed: $out"
grep -Fq 'Outgoing traffic: current default is unknown; leaving it untouched.' <<<"$out" ||
  fail "the remote access preview read a firewall default outside the prepared tree: $out"

[[ ! -s "$changes_log" ]] || fail "a preview called a command that changes the machine: $(cat "$changes_log")"
[[ "$(snapshot "$work/state")" == "$state_before" ]] || fail 'a preview wrote into the state folder'
[[ "$(snapshot "$preview_root")" == "$preview_before" ]] || fail 'a preview changed the prepared folder tree'

# 9. Remote-access firewall apply, unknown outgoing policy, status probe,
#    backups before first write, and rollback preserving later edits and prior
#    active state.
setup_fw_fixture() {
  local root=$1 output_line=$2
  rm -rf "$root"
  mkdir -p "$root/etc/default" "$root/etc/ufw" "$root/etc/ssh/sshd_config.d" \
    "$root/etc/agent-workstation-kit" "$root/users/alice/.ssh"
  {
    printf 'DEFAULT_INPUT_POLICY="DROP"\n'
    printf 'DEFAULT_FORWARD_POLICY="DROP"\n'
    [[ -z "$output_line" ]] || printf '%s\n' "$output_line"
  } >"$root/etc/default/ufw"
  printf '# orig user rules\n' >"$root/etc/ufw/user.rules"
  printf '# orig user6 rules\n' >"$root/etc/ufw/user6.rules"
  printf 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMockKeyForUnitTestsOnly alice@lab\n' \
    >"$root/users/alice/.ssh/authorized_keys"
}

run_fw_case() {
  local root=$1 mode=$2
  (
    # shellcheck source=../scripts/harden-remote-access-linux.sh
    source "$repo_dir/scripts/harden-remote-access-linux.sh"
    load_library
    KIT_HOST_ROOT="$root"
    KIT_BACKUP_ROOT="$root/state/backups"
    KIT_RECORD_ROOT="$root/state/written"
    KIT_BACKUP_DIR=''
    KIT_PYTHON=(true)
    fw_log="$root/fw.log"
    : >"$fw_log"
    require_root_for_apply() { return 0; }
    uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
    command_exists() { return 0; }
    id() { [[ "${1:-}" == agent-01 || "${1:-}" == alice ]]; }
    getent() {
      case "${1:-}:${2:-}" in
        passwd:alice) printf 'alice:x:1002:1002::%s:/bin/zsh\n' "$root/users/alice" ;;
        *) return 2 ;;
      esac
    }
    ip() { return 0; }
    tailscale() { return 0; }
    sshd() {
      if [[ "${1:-}" == -t ]]; then
        # Another run writes its rule and enables the firewall meanwhile.
        [[ "$mode" != other-run-enabled ]] || printf '# rule of another run\n' >>"$root/etc/ufw/user.rules"
        [[ "$mode" != fail-sshd ]]
        return
      fi
      cat <<'SSHD'
permitrootlogin no
passwordauthentication no
kbdinteractiveauthentication no
denyusers agent-01
allowusers alice
SSHD
    }
    systemctl() {
      printf 'systemctl %s\n' "$*" >>"$fw_log"
      case "$1" in
        is-active)
          [[ "${3:-}" == tailscaled ]] && return 0
          return 0
          ;;
        enable)
          if [[ "$mode" == fail-after-later-edit ]]; then
            printf '# later operator edit\n' >"$root/etc/ufw/user.rules"
            return 1
          fi
          if [[ "$mode" == fail-inactive-rollback ]]; then
            return 1
          fi
          return 0
          ;;
        reload) return 0 ;;
      esac
      return 0
    }
    ufw() {
      printf 'ufw %s\n' "$*" >>"$fw_log"
      case "${1:-}:${2:-}" in
        show:added)
          printf 'Added user rules (see '\''ufw status'\'' for running firewall):\n'
          return 0
          ;;
        status:)
          case "$mode" in
            fail-status) return 1 ;;
            unknown-status) printf 'Status: weird\n'; return 0 ;;
            fail-inactive-rollback|other-run-enabled)
              [[ "${LC_ALL:-}" == C ]] && printf 'Status: inactive\n' || printf 'Etat : inactif\n'
              return 0
              ;;
            *)
              [[ "${LC_ALL:-}" == C ]] && printf 'Status: active\n' || printf 'Etat : actif\n'
              return 0
              ;;
          esac
          ;;
        default:deny)
          if [[ "${3:-}" == incoming ]]; then
            sed -i.bak 's/^DEFAULT_INPUT_POLICY="DROP"$/DEFAULT_INPUT_POLICY=DROP/' "$root/etc/default/ufw"
            rm -f "$root/etc/default/ufw.bak"
          elif [[ "${3:-}" == routed ]]; then
            sed -i.bak 's/^DEFAULT_FORWARD_POLICY="DROP"$/DEFAULT_FORWARD_POLICY=DROP/' "$root/etc/default/ufw"
            rm -f "$root/etc/default/ufw.bak"
          fi
          return 0
          ;;
        allow:in)
          printf -- '-A ufw-user-input -i tailscale0 -p %s --dport %s -j ACCEPT\n' "${10:-tcp}" "${8:-22}" >>"$root/etc/ufw/user.rules"
          return 0
          ;;
        *) return 0 ;;
      esac
    }
    if [[ "$mode" == preview-unknown-out ]]; then
      main --agent agent-01 --ssh-user alice
    else
      main --agent agent-01 --ssh-user alice --confirm-recovery-tested \
        --connection-context tailscale-ssh --ssh-source-ip 192.0.2.7 --apply
    fi
  )
}

# 9a. Unknown outgoing policy stays untouched in preview and apply; explicit ACCEPT still applies.
fw_root="$work/fw-unknown-out"
setup_fw_fixture "$fw_root" ''
out=$(run_fw_case "$fw_root" preview-unknown-out 2>&1) || fail "unknown outgoing preview failed: $out"
grep -Fq 'unknown' <<<"$out" || fail "unknown outgoing preview did not report unknown: $out"
grep -Fq 'becomes ACCEPT' <<<"$out" && fail "unknown outgoing preview still claimed ACCEPT: $out"
out=$(run_fw_case "$fw_root" unknown-out-apply 2>&1) || fail "unknown outgoing apply failed: $out"
grep -Fq 'unknown' <<<"$out" || fail "unknown outgoing apply did not report unknown: $out"
grep -Fq 'ufw default allow outgoing' "$fw_root/fw.log" && fail 'unknown outgoing apply set ACCEPT'

fw_root="$work/fw-accept-out"
setup_fw_fixture "$fw_root" 'DEFAULT_OUTPUT_POLICY="ACCEPT"'
out=$(run_fw_case "$fw_root" accept-out-apply 2>&1) || fail "ACCEPT outgoing apply failed: $out"
grep -Fq 'ufw default allow outgoing' "$fw_root/fw.log" || fail 'ACCEPT outgoing apply did not keep allow outgoing'

# 9a-ssh. Explicit SSH_CONNECTION guard still refuses mismatched peers and allows matching peers.
fw_root="$work/fw-ssh-mismatch"
setup_fw_fixture "$fw_root" 'DEFAULT_OUTPUT_POLICY="DROP"'
before_ssh_mismatch_etc=$(snapshot "$fw_root/etc")
before_ssh_mismatch_users=$(snapshot "$fw_root/users")
if out=$(SSH_CONNECTION='192.0.2.10 50000 192.0.2.1 22' SSH_CLIENT='192.0.2.10 50000 22' SSH_TTY='/dev/ttys009' \
  run_fw_case "$fw_root" ok 2>&1); then
  fail 'harden-remote-access-linux.sh accepted a mismatched SSH_CONNECTION'
fi
grep -Fq 'The supplied SSH source does not match SSH_CONNECTION.' <<<"$out" || \
  fail "mismatched SSH_CONNECTION printed unexpected output: $out"
[[ ! -e "$fw_root/etc/ssh/sshd_config.d/00-agent-workstation.conf" ]] || \
  fail 'mismatched SSH_CONNECTION wrote sshd drop-in before stopping'
[[ ! -s "$fw_root/fw.log" ]] || \
  fail "mismatched SSH_CONNECTION ran firewall or service commands: $(cat "$fw_root/fw.log")"
[[ ! -e "$fw_root/state" ]] || \
  fail 'mismatched SSH_CONNECTION created backup or record state before stopping'
[[ "$(snapshot "$fw_root/etc")" == "$before_ssh_mismatch_etc" ]] || \
  fail 'mismatched SSH_CONNECTION mutated /etc fixture state before stopping'
[[ "$(snapshot "$fw_root/users")" == "$before_ssh_mismatch_users" ]] || \
  fail 'mismatched SSH_CONNECTION mutated user fixture state before stopping'

fw_root="$work/fw-ssh-match"
setup_fw_fixture "$fw_root" 'DEFAULT_OUTPUT_POLICY="DROP"'
out=$(SSH_CONNECTION='192.0.2.7 50000 192.0.2.1 22' SSH_CLIENT='192.0.2.7 50000 22' SSH_TTY='/dev/ttys009' \
  run_fw_case "$fw_root" ok 2>&1) || fail "matching SSH_CONNECTION apply failed: $out"
[[ -f "$fw_root/etc/ssh/sshd_config.d/00-agent-workstation.conf" ]] || \
  fail 'matching SSH_CONNECTION did not write sshd drop-in'

# 9b. Failed or unknown UFW status stops before any write.
for bad_status in fail-status unknown-status; do
  fw_root="$work/fw-$bad_status"
  setup_fw_fixture "$fw_root" 'DEFAULT_OUTPUT_POLICY="DROP"'
  if out=$(run_fw_case "$fw_root" "$bad_status" 2>&1); then
    fail "$bad_status did not stop"
  fi
  [[ ! -e "$fw_root/etc/ssh/sshd_config.d/00-agent-workstation.conf" ]] || \
    fail "$bad_status wrote sshd drop-in before stopping"
  grep -Eq '^ufw (default|allow|--force)' "$fw_root/fw.log" && \
    fail "$bad_status mutated UFW after status failure"
done

# 9c. Backups happen before first write; symlinked firewall file stops before drop-in write.
fw_root="$work/fw-link"
setup_fw_fixture "$fw_root" 'DEFAULT_OUTPUT_POLICY="DROP"'
rm -f "$fw_root/etc/ufw/user.rules"
ln -s "$fw_root/etc/default/ufw" "$fw_root/etc/ufw/user.rules"
if out=$(run_fw_case "$fw_root" ok 2>&1); then
  fail 'symlinked user.rules did not stop apply'
fi
[[ ! -e "$fw_root/etc/ssh/sshd_config.d/00-agent-workstation.conf" ]] || \
  fail 'symlinked user.rules wrote sshd drop-in before stopping'

fw_root="$work/fw-sshd-fail"
setup_fw_fixture "$fw_root" 'DEFAULT_OUTPUT_POLICY="DROP"'
if out=$(run_fw_case "$fw_root" fail-sshd 2>&1); then
  fail 'fail-sshd did not fail'
fi
[[ -n "$(find "$fw_root/state/backups/remote-access" -type f -name user.rules)" ]] || \
  fail 'UFW backups were not made before first write'
grep -Eq '^ufw (default|allow|--force)' "$fw_root/fw.log" && \
  fail 'fail-sshd touched UFW'

# 9d. Failed apply keeps a later edit and preserves prior active firewall state.
fw_root="$work/fw-later-edit"
setup_fw_fixture "$fw_root" 'DEFAULT_OUTPUT_POLICY="DROP"'
orig_default=$(cat "$fw_root/etc/default/ufw")
set +e
out=$(run_fw_case "$fw_root" fail-after-later-edit 2>&1)
rc=$?
set -e
((rc != 0)) || fail 'fail-after-later-edit did not fail'
[[ "$(cat "$fw_root/etc/ufw/user.rules")" == '# later operator edit' ]] || \
  fail "rollback overwrote later firewall edit: $(cat "$fw_root/etc/ufw/user.rules")"
[[ "$(cat "$fw_root/etc/default/ufw")" == "$orig_default" ]] || \
  fail 'rollback did not restore unmodified kit-written /etc/default/ufw'
grep -Fq 'ufw --force reload' "$fw_root/fw.log" || \
  fail 'rollback did not reload an active firewall'
grep -Fq 'ufw --force disable' "$fw_root/fw.log" && \
  fail 'rollback disabled an active firewall'

# 9e. Failed apply when firewall was inactive restores files and disables firewall.
fw_root="$work/fw-inactive-rollback"
setup_fw_fixture "$fw_root" 'DEFAULT_OUTPUT_POLICY="DROP"'
orig_default=$(cat "$fw_root/etc/default/ufw")
orig_rules=$(cat "$fw_root/etc/ufw/user.rules")
set +e
out=$(run_fw_case "$fw_root" fail-inactive-rollback 2>&1)
rc=$?
set -e
((rc != 0)) || fail 'fail-inactive-rollback did not fail'
[[ "$(cat "$fw_root/etc/default/ufw")" == "$orig_default" ]] || \
  fail 'inactive rollback did not restore /etc/default/ufw'
[[ "$(cat "$fw_root/etc/ufw/user.rules")" == "$orig_rules" ]] || \
  fail 'inactive rollback did not restore /etc/ufw/user.rules'
grep -Fq 'ufw --force disable' "$fw_root/fw.log" || \
  fail 'inactive rollback did not disable previously inactive firewall'

# 9e2. Two runs both saw an inactive firewall. The one that stops at the edits
#      of the other, before it enabled anything, does not disable the firewall.
fw_root="$work/fw-other-run"
setup_fw_fixture "$fw_root" 'DEFAULT_OUTPUT_POLICY="DROP"'
if out=$(run_fw_case "$fw_root" other-run-enabled 2>&1); then
  fail 'the apply went on over the firewall edits of another run'
fi
grep -Fq 'changed outside this run before: ufw default deny incoming' <<<"$out" || \
  fail "the stop at the edits of another run printed: $out"
grep -Fq '# rule of another run' "$fw_root/etc/ufw/user.rules" || fail 'the rule of another run was lost'
grep -Fq 'ufw --force disable' "$fw_root/fw.log" && \
  fail 'a run that changed nothing disabled the firewall of another run'

# 9f. Point 7a: drop-in publishes no-clobber, rollback keeps an edited drop-in,
#     and prior SSH service state is recorded before enablement.
fw_root="$work/fw-dropin-noclobber"
setup_fw_fixture "$fw_root" 'DEFAULT_OUTPUT_POLICY="DROP"'
if out=$( (
  # shellcheck source=../scripts/harden-remote-access-linux.sh
  source "$repo_dir/scripts/harden-remote-access-linux.sh"
  load_library
  KIT_HOST_ROOT="$fw_root"
  KIT_BACKUP_ROOT="$fw_root/state/backups"
  KIT_RECORD_ROOT="$fw_root/state/written"
  KIT_BACKUP_DIR=''
  KIT_PYTHON=(true)
  require_root_for_apply() { return 0; }
  uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
  command_exists() { return 0; }
  id() { [[ "${1:-}" == agent-01 || "${1:-}" == alice ]]; }
  getent() { printf 'alice:x:1002:1002::%s:/bin/zsh\n' "$fw_root/users/alice"; }
  ip() { return 0; }
  tailscale() { return 0; }
  systemctl() { return 0; }
  ufw() {
    case "${1:-}" in
      show) printf 'Added user rules:\n' ;;
      status) printf 'Status: active\n' ;;
    esac
  }
  # Simulate a drop-in appearing after preflight, right during staging.
  install() {
    local args=() mode=''
    while (($#)); do
      case "$1" in -o|-g) shift 2 ;; -m) mode=$2; shift 2 ;; --) shift ;; *) args+=("$1"); shift ;; esac
    done
    cp -- "${args[0]}" "${args[1]}"
    [[ -z "$mode" ]] || chmod "$mode" "${args[1]}"
    printf '# user dropin appeared\n' >"$fw_root/etc/ssh/sshd_config.d/00-agent-workstation.conf"
  }
  main --agent agent-01 --ssh-user alice --confirm-recovery-tested \
    --connection-context tailscale-ssh --ssh-source-ip 192.0.2.7 --apply
) 2>&1 ); then
  fail 'harden-remote-access-linux.sh clobbered a drop-in that appeared after preflight'
fi
[[ "$(cat "$fw_root/etc/ssh/sshd_config.d/00-agent-workstation.conf")" == '# user dropin appeared' ]] || \
  fail 'appeared drop-in was overwritten'

# Editing the newly installed drop-in before a later failure must keep it on rollback,
# and ssh-service-state.txt must be written before enablement.
fw_root="$work/fw-dropin-edited"
setup_fw_fixture "$fw_root" 'DEFAULT_OUTPUT_POLICY="DROP"'
if out=$( (
  # shellcheck source=../scripts/harden-remote-access-linux.sh
  source "$repo_dir/scripts/harden-remote-access-linux.sh"
  load_library
  KIT_HOST_ROOT="$fw_root"
  KIT_BACKUP_ROOT="$fw_root/state/backups"
  KIT_RECORD_ROOT="$fw_root/state/written"
  KIT_BACKUP_DIR=''
  KIT_PYTHON=(true)
  require_root_for_apply() { return 0; }
  uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
  command_exists() { return 0; }
  id() { [[ "${1:-}" == agent-01 || "${1:-}" == alice ]]; }
  getent() { printf 'alice:x:1002:1002::%s:/bin/zsh\n' "$fw_root/users/alice"; }
  ip() { return 0; }
  tailscale() { return 0; }
  sshd() {
    if [[ "${1:-}" == -t ]]; then
      printf '# operator edit after install\n' >>"$fw_root/etc/ssh/sshd_config.d/00-agent-workstation.conf"
      return 1
    fi
  }
  systemctl() { return 0; }
  ufw() {
    case "${1:-}" in
      show) printf 'Added user rules:\n' ;;
      status) printf 'Status: active\n' ;;
    esac
  }
  main --agent agent-01 --ssh-user alice --confirm-recovery-tested \
    --connection-context tailscale-ssh --ssh-source-ip 192.0.2.7 --apply
) 2>&1 ); then
  fail 'edited drop-in test unexpectedly succeeded'
fi
grep -Fq '# operator edit after install' "$fw_root/etc/ssh/sshd_config.d/00-agent-workstation.conf" || \
  fail 'rollback deleted a drop-in that was edited after installation'

# Verify prior SSH service state file is recorded before enablement.
fw_root="$work/fw-ssh-state"
setup_fw_fixture "$fw_root" 'DEFAULT_OUTPUT_POLICY="DROP"'
out=$(run_fw_case "$fw_root" accept-out-apply 2>&1) || fail "ssh-state apply failed: $out"
[[ -n "$(find "$fw_root/state/backups/remote-access" -type f -name 'ssh-service-state.txt')" ]] || \
  fail 'harden-remote-access-linux.sh did not record ssh-service-state.txt before enablement'

# 10. install-user-tooling.sh: linked parent directory is refused and a new
#     config never clobbers an existing file (Point 7).
ut_bin="$work/ut-bin"
mkdir -p "$ut_bin"
cat >"$ut_bin/mise" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
chmod +x "$ut_bin/mise"

ut_outside="$work/ut-outside"
mkdir -p "$ut_outside"
ut_home_cfglink="$work/ut-home-cfglink"
mkdir -p "$ut_home_cfglink"
ln -s "$ut_outside" "$ut_home_cfglink/.config"
if out=$(HOME="$ut_home_cfglink" PATH="$ut_bin:$PATH" \
  "$repo_dir/scripts/install-user-tooling.sh" --agents --apply 2>&1); then
  fail 'install-user-tooling.sh followed a symlinked .config folder'
fi
[[ ! -e "$ut_outside/mise/config.toml" ]] || fail 'install-user-tooling.sh wrote through a symlinked .config'

ut_home_miselink="$work/ut-home-miselink"
mkdir -p "$ut_home_miselink/.config"
ln -s "$ut_outside" "$ut_home_miselink/.config/mise"
if out=$(HOME="$ut_home_miselink" PATH="$ut_bin:$PATH" \
  "$repo_dir/scripts/install-user-tooling.sh" --agents --apply 2>&1); then
  fail 'install-user-tooling.sh followed a symlinked .config/mise folder'
fi
[[ ! -e "$ut_outside/config.toml" ]] || fail 'install-user-tooling.sh wrote through a symlinked .config/mise'

ut_home_clobber="$work/ut-home-clobber"
mkdir -p "$ut_home_clobber"
ut_clobber_bin="$work/ut-clobber-bin"
mkdir -p "$ut_clobber_bin"
cp "$ut_bin/mise" "$ut_clobber_bin/mise"
real_install=$(type -P install)
cat >"$ut_clobber_bin/install" <<EOF
#!/usr/bin/env bash
"$real_install" "\$@"
if [[ "\${!#}" == "$ut_home_clobber/.config/mise" ]]; then
  printf '# concurrent user config\n' >"$ut_home_clobber/.config/mise/config.toml"
fi
EOF
chmod +x "$ut_clobber_bin/install"
if out=$(HOME="$ut_home_clobber" PATH="$ut_clobber_bin:$PATH" \
  "$repo_dir/scripts/install-user-tooling.sh" --agents --apply 2>&1); then
  fail 'install-user-tooling.sh overwrote a config created after preflight'
fi
[[ "$(cat "$ut_home_clobber/.config/mise/config.toml")" == '# concurrent user config' ]] || \
  fail 'install-user-tooling.sh clobbered the existing config.toml'

# 10b. mise writes mise.lock beside the config: a lock file of the person is
#      kept as a copy before mise runs, and a linked lock file stops the apply.
ut_home_lock="$work/ut-home-lock"
mkdir -p "$ut_home_lock/.config/mise"
cp "$repo_dir/config/mise.toml" "$ut_home_lock/.config/mise/config.toml"
printf '# lock of the person\n' >"$ut_home_lock/.config/mise/mise.lock"
chmod 0640 "$ut_home_lock/.config/mise/mise.lock"
ut_lock_bin="$work/ut-lock-bin"
mkdir -p "$ut_lock_bin"
cat >"$ut_lock_bin/mise" <<'EOF'
#!/usr/bin/env bash
printf '# written by mise\n' >"$HOME/.config/mise/mise.lock"
exit 0
EOF
chmod +x "$ut_lock_bin/mise"
HOME="$ut_home_lock" PATH="$ut_lock_bin:$PATH" \
  "$repo_dir/scripts/install-user-tooling.sh" --agents --apply >/dev/null 2>&1 || true
ut_kept_locks=("$ut_home_lock/.config/mise/"mise.lock.before-install-*)
[[ -f "${ut_kept_locks[0]}" ]] || fail 'install-user-tooling.sh kept no copy of the mise.lock of the person'
[[ "$(cat "${ut_kept_locks[0]}")" == '# lock of the person' ]] || fail 'the kept mise.lock copy has other content'
[[ "$(kit_file_mode "${ut_kept_locks[0]}")" == 640 ]] || fail "the kept mise.lock copy lost its mode: $(kit_file_mode "${ut_kept_locks[0]}")"

ut_home_locklink="$work/ut-home-locklink"
mkdir -p "$ut_home_locklink/.config/mise"
cp "$repo_dir/config/mise.toml" "$ut_home_locklink/.config/mise/config.toml"
printf '# elsewhere\n' >"$ut_outside/lock-target"
ln -s "$ut_outside/lock-target" "$ut_home_locklink/.config/mise/mise.lock"
if out=$(HOME="$ut_home_locklink" PATH="$ut_lock_bin:$PATH" \
  "$repo_dir/scripts/install-user-tooling.sh" --agents --apply 2>&1); then
  fail 'install-user-tooling.sh ran mise with a linked mise.lock'
fi
grep -Fq 'mise.lock is a link' <<<"$out" || fail "linked mise.lock printed: $out"
[[ "$(cat "$ut_outside/lock-target")" == '# elsewhere' ]] || fail 'mise wrote through a linked mise.lock'

# 11. install-agentctl-linux.sh: reject byte-identical executable/sourced files
#     with unsafe permissions or owner, and reject writable target dirs (Point 2).
run_agentctl_case() {
  local root=$1 trusted_uid=$2
  (
    # shellcheck source=../scripts/install-agentctl-linux.sh
    source "$repo_dir/scripts/install-agentctl-linux.sh"
    load_library
    AGENTCTL_HOST_ROOT="$root"
    AGENTCTL_TRUSTED_UID="$trusted_uid"
    KIT_BACKUP_ROOT="$root/state/backups"
    KIT_RECORD_ROOT="$root/state/written"
    KIT_BACKUP_DIR=''
    require_root_for_apply() { return 0; }
    uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
    id() { [[ "${1:-}" == agent-01 ]]; }
    getent() { [[ "${1:-}" == group ]]; }
    sudo() { printf 'Sudo version 1.9.15p5\n'; }
    visudo() { return 0; }
    main --agent agent-01 --target ac-ws-001 --apply
  )
}

ag_uid=$(stat -c %u "$work" 2>/dev/null || stat -f %u "$work")
ag_root="$work/ag-unsafe-perm"
mkdir -p "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
cp "$repo_dir/agentctl/agentctl" "$ag_root/usr/local/bin/agentctl"
chmod 0777 "$ag_root/usr/local/bin/agentctl"
if out=$(run_agentctl_case "$ag_root" "$ag_uid" 2>&1); then
  fail 'install-agentctl-linux.sh accepted a byte-identical world-writable executable'
fi
grep -Fq 'unsafe owner or permissions' <<<"$out" || fail "unexpected message for unsafe executable: $out"

# Sourced target.conf with same content but group-writable mode must be refused.
ag_root="$work/ag-unsafe-conf"
mkdir -p "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
cat >"$ag_root/etc/agentctl/target.conf" <<'EOF'
AGENTCTL_TARGET='ac-ws-001'
AGENTCTL_ACCOUNT='agent-01'
AGENTCTL_OPERATOR_GROUP='agent-01-operators'
AGENTCTL_VIEWER_GROUP='agent-01-viewers'
EOF
chmod 0664 "$ag_root/etc/agentctl/target.conf"
if out=$(run_agentctl_case "$ag_root" "$ag_uid" 2>&1); then
  fail 'install-agentctl-linux.sh accepted a byte-identical group-writable target.conf'
fi
grep -Fq 'unsafe owner or permissions' <<<"$out" || fail "unexpected message for unsafe target.conf: $out"

# A refused target.conf is not read for an account name. One that the kit wrote
# for another account stops the run, and the stop names no value from the file.
ag_root="$work/ag-other-account"
mkdir -p "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
chmod 0755 "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
ag_conf="$ag_root/etc/agentctl/target.conf"
printf "AGENTCTL_ACCOUNT='value-of-a-person'\n" >"$ag_conf"
chmod 0644 "$ag_conf"
if out=$(run_agentctl_case "$ag_root" "$ag_uid" 2>&1); then
  fail 'install-agentctl-linux.sh replaced a target.conf that the kit did not write'
fi
grep -Fq "STOP $ag_conf has content that the kit did not write" <<<"$out" || fail "unexpected message for a foreign target.conf: $out"
grep -Fq 'value-of-a-person' <<<"$out" && fail "a value from a refused target.conf was printed: $out"
grep -Fq 'serves another agent account' <<<"$out" && fail "a refused target.conf was read for its account: $out"
mkdir -p "$ag_root/state/written$ag_root/etc/agentctl"
kit_sha256 "$ag_conf" >"$ag_root/state/written$ag_conf.sha256"
if out=$(run_agentctl_case "$ag_root" "$ag_uid" 2>&1); then
  fail 'install-agentctl-linux.sh replaced the target.conf of another agent account'
fi
ag_stop=$(grep -F "STOP $ag_conf serves another agent account." <<<"$out") || fail "unexpected message for the target.conf of another account: $out"
grep -Fq 'value-of-a-person' <<<"$ag_stop" && fail "the stop printed a value from target.conf: $ag_stop"

# Writable directory (/usr/local/libexec mode 0775) must be refused.
ag_root="$work/ag-writable-dir"
mkdir -p "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
chmod 0775 "$ag_root/usr/local/libexec"
if out=$(run_agentctl_case "$ag_root" "$ag_uid" 2>&1); then
  fail 'install-agentctl-linux.sh accepted a group-writable /usr/local/libexec directory'
fi
grep -Fq 'not group/world writable' <<<"$out" || fail "unexpected message for writable dir: $out"

# Non-root owner (when trusted uid is 0) must be refused on non-root runner.
if [[ "$ag_uid" != 0 ]]; then
  ag_root="$work/ag-nonroot-owner"
  mkdir -p "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
  chmod 0755 "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
  if out=$(run_agentctl_case "$ag_root" 0 2>&1); then
    fail 'install-agentctl-linux.sh accepted a non-root-owned directory'
  fi
fi

# Clean directories and files succeed and write a recovery manifest.
ag_root="$work/ag-clean"
mkdir -p "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
chmod 0755 "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
out=$(run_agentctl_case "$ag_root" "$ag_uid" 2>&1) || fail "clean agentctl apply failed: $out"
[[ -f "$ag_root/usr/local/bin/agentctl" && -f "$ag_root/etc/agentctl/target.conf" ]] || \
  fail 'clean agentctl apply did not install files'
ag_manifest=$(find "$ag_root/state/backups/agentctl" -type f -name 'recovery-manifest.tsv' | head -n 1)
[[ -n "$ag_manifest" && -f "$ag_manifest" ]] || fail 'clean agentctl apply did not persist recovery-manifest.tsv'
grep -Fq '/etc/agentctl/target.conf' "$ag_manifest" || fail 'recovery-manifest.tsv missing target.conf'

# A helper with the right content that the agent account cannot run is
# installed again with its mode, after a copy is kept, and the check says so.
ag_root="$work/ag-wrong-mode"
mkdir -p "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
chmod 0755 "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
ag_session="$ag_root/usr/local/libexec/agentctl-session"
cp "$repo_dir/agentctl/agentctl-session" "$ag_session"
chmod 0700 "$ag_session"
out=$(run_agentctl_case "$ag_root" "$ag_uid" 2>&1) || fail "agentctl apply over a 0700 helper failed: $out"
[[ "$(kit_file_mode "$ag_session")" == 755 ]] || fail "agentctl left a helper at mode $(kit_file_mode "$ag_session")"
grep -Fq "REPLACE $ag_session: the content is the same" <<<"$out" || fail "the check did not name the wrong mode: $out"
ag_copy=$(find "$ag_root/state/backups/agentctl" -type f -name agentctl-session)
[[ -n "$ag_copy" && "$(kit_file_mode "$ag_copy")" == 700 ]] || fail 'agentctl kept no copy of the 0700 helper'

# Point 3: staging failure on the last file (sudoers) publishes ZERO earlier files
# and leaves no staging temp files behind.
ag_root="$work/ag-stage-fail"
mkdir -p "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
chmod 0755 "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
if out=$( (
  # shellcheck source=../scripts/install-agentctl-linux.sh
  source "$repo_dir/scripts/install-agentctl-linux.sh"
  load_library
  AGENTCTL_HOST_ROOT="$ag_root"
  AGENTCTL_TRUSTED_UID="$ag_uid"
  KIT_BACKUP_ROOT="$ag_root/state/backups"
  KIT_RECORD_ROOT="$ag_root/state/written"
  KIT_BACKUP_DIR=''
  require_root_for_apply() { return 0; }
  uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
  id() { [[ "${1:-}" == agent-01 ]]; }
  getent() { [[ "${1:-}" == group ]]; }
  sudo() { printf 'Sudo version 1.9.15p5\n'; }
  visudo() { return 0; }
  install() {
    if [[ "${!#}" == "$ag_root/etc/sudoers.d/"* ]]; then
      return 1
    fi
    local mode='' args=()
    while (($#)); do
      case "$1" in
        -o|-g) shift 2 ;;
        -m) mode=$2; shift 2 ;;
        --) shift ;;
        *) args+=("$1"); shift ;;
      esac
    done
    cp -- "${args[0]}" "${args[1]}"
    [[ -z "$mode" ]] || chmod "$mode" "${args[1]}"
  }
  main --agent agent-01 --target ac-ws-001 --apply
) 2>&1 ); then
  fail 'agentctl apply succeeded despite staging failure on sudoers'
fi
[[ ! -e "$ag_root/usr/local/bin/agentctl" ]] || fail 'agentctl published helper binary before all files staged'
[[ ! -e "$ag_root/etc/agentctl/target.conf" ]] || fail 'agentctl published target.conf before all files staged'
[[ -z "$(find "$ag_root" -name '.kit-stage.*')" ]] || fail 'agentctl left staging files behind after failure'

# 12. Point 4: setup-accounts-linux.sh writes rollback info before the first
#     account/group mutation and verifies home owner & identity at chmod.
ac_root="$work/ac-order"
mkdir -p "$ac_root/home/agent-01" "$ac_root/etc/polkit-1/rules.d"
chmod 0755 "$ac_root/home/agent-01"
# The deny rule has the right content, but every account can write it.
ac_rule="$ac_root/etc/polkit-1/rules.d/10-agent-workstation-deny.rules"
cp "$repo_dir/config/polkit/10-agent-workstation-deny.rules" "$ac_rule"
chmod 0666 "$ac_rule"
ac_out="$work/ac-order.out"
ac_order_log="$work/ac-order.log"
: >"$ac_order_log"
(
  # shellcheck source=../scripts/setup-accounts-linux.sh
  source "$repo_dir/scripts/setup-accounts-linux.sh"
  load_library
  ACCOUNTS_HOST_ROOT="$ac_root"
  KIT_BACKUP_ROOT="$ac_root/state/backups"
  KIT_RECORD_ROOT="$ac_root/state/written"
  KIT_BACKUP_DIR=''
  require_root_for_apply() { return 0; }
  uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
  id() {
    case "${1:-}" in
      -u) printf '1001\n' ;;
      -nG) printf 'agent-01\n' ;;
      *) [[ "${1:-}" == agent-01 ]] ;;
    esac
  }
  getent() {
    case "${1:-}:${2:-}" in
      passwd:agent-01) printf 'agent-01:x:1001:1001::%s:/bin/zsh\n' "$ac_root/home/agent-01" ;;
      group:*) return 1 ;;
      *) return 2 ;;
    esac
  }
  accounts_home_uid() { printf '1001\n'; }
  groupadd() {
    if [[ -n "$(find "$ac_root/state/backups/accounts" -type f -name 'rollback-plan.tsv' 2>/dev/null)" ]] && \
       [[ -n "$(find "$ac_root/state/backups/accounts" -type f -name 'home-modes.txt' 2>/dev/null)" ]]; then
      printf 'rollback-before-groupadd\n' >>"$ac_order_log"
    else
      printf 'missing-rollback-before-groupadd\n' >>"$ac_order_log"
    fi
  }
  useradd() { return 0; }
  usermod() { return 0; }
  main --agent agent-01 --apply >"$ac_out"
)
[[ "$(kit_file_mode "$ac_rule")" == 644 ]] || fail "setup-accounts-linux.sh left the polkit rule at mode $(kit_file_mode "$ac_rule")"
grep -Fq "REPLACE $ac_rule: the content is the same" "$ac_out" || fail "the check did not name the wrong mode of the polkit rule: $(cat "$ac_out")"
grep -Fq 'rollback-before-groupadd' "$ac_order_log" || \
  fail "setup-accounts-linux.sh did not persist rollback info before groupadd: $(cat "$ac_order_log")"
grep -Fq 'missing-rollback-before-groupadd' "$ac_order_log" && \
  fail 'rollback files were missing before first groupadd'
[[ "$(kit_file_mode "$ac_root/home/agent-01")" == 700 ]] || fail 'setup-accounts-linux.sh did not chmod verified home'

# Replacing the home directory (new inode) between preflight and chmod must stop chmod.
ac_swap="$work/ac-swap"
mkdir -p "$ac_swap/home/agent-01" "$ac_swap/home/other-dir" "$ac_swap/etc/polkit-1/rules.d"
chmod 0755 "$ac_swap/home/agent-01" "$ac_swap/home/other-dir"
if out=$( (
  # shellcheck source=../scripts/setup-accounts-linux.sh
  source "$repo_dir/scripts/setup-accounts-linux.sh"
  load_library
  ACCOUNTS_HOST_ROOT="$ac_swap"
  KIT_BACKUP_ROOT="$ac_swap/state/backups"
  KIT_RECORD_ROOT="$ac_swap/state/written"
  KIT_BACKUP_DIR=''
  require_root_for_apply() { return 0; }
  uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
  id() {
    case "${1:-}" in
      -u) printf '1001\n' ;;
      -nG) printf 'agent-01\n' ;;
      *) [[ "${1:-}" == agent-01 ]] ;;
    esac
  }
  getent() {
    case "${1:-}:${2:-}" in
      passwd:agent-01) printf 'agent-01:x:1001:1001::%s:/bin/zsh\n' "$ac_swap/home/agent-01" ;;
      group:*) return 0 ;;
      *) return 2 ;;
    esac
  }
  accounts_home_uid() { printf '1001\n'; }
  useradd() { return 0; }
  usermod() { return 0; }
  groupadd() { return 0; }
  # Swap home directory with another inode right after rollback-plan is written.
  kit_fsync_dir() {
    if [[ "$1" == "$ac_swap/state/backups/accounts/"* && -d "$ac_swap/home/other-dir" ]]; then
      command mv "$ac_swap/home/agent-01" "$ac_swap/home/agent-01-orig"
      command mv "$ac_swap/home/other-dir" "$ac_swap/home/agent-01"
    fi
  }
  main --agent agent-01 --apply
) 2>&1 ); then
  fail 'setup-accounts-linux.sh chmodded a swapped home directory'
fi
grep -Fq 'identity of agent-01' <<<"$out" || fail "unexpected message on swapped home: $out"
[[ "$(kit_file_mode "$ac_swap/home/agent-01")" == 755 ]] || fail 'swapped home directory had its mode changed'

# Wrong owner UID on home directory must stop before any account change.
ac_owner="$work/ac-owner"
mkdir -p "$ac_owner/home/agent-01" "$ac_owner/etc/polkit-1/rules.d"
chmod 0755 "$ac_owner/home/agent-01"
if out=$( (
  # shellcheck source=../scripts/setup-accounts-linux.sh
  source "$repo_dir/scripts/setup-accounts-linux.sh"
  load_library
  ACCOUNTS_HOST_ROOT="$ac_owner"
  KIT_BACKUP_ROOT="$ac_owner/state/backups"
  KIT_RECORD_ROOT="$ac_owner/state/written"
  KIT_BACKUP_DIR=''
  require_root_for_apply() { return 0; }
  uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
  id() {
    case "${1:-}" in
      -u) printf '1001\n' ;;
      *) [[ "${1:-}" == agent-01 ]] ;;
    esac
  }
  getent() {
    case "${1:-}:${2:-}" in
      passwd:agent-01) printf 'agent-01:x:1001:1001::%s:/bin/zsh\n' "$ac_owner/home/agent-01" ;;
      group:*) return 0 ;;
      *) return 2 ;;
    esac
  }
  accounts_home_uid() { printf '9999\n'; }
  main --agent agent-01 --apply
) 2>&1 ); then
  fail 'setup-accounts-linux.sh accepted a home owned by the wrong uid'
fi
grep -Fq 'owned by uid 9999, not 1001' <<<"$out" || fail "unexpected message on wrong home uid: $out"

# 13. Final point 3: concurrent edit during a UFW command is detected against
#     the expected rule diff and preserved, and UFW rollback restores through a
#     synced sibling temp file and rename rather than in-place cp.
fw_root="$work/fw-mid-ufw-edit"
setup_fw_fixture "$fw_root" 'DEFAULT_OUTPUT_POLICY="DROP"'
if out=$( (
  # shellcheck source=../scripts/harden-remote-access-linux.sh
  source "$repo_dir/scripts/harden-remote-access-linux.sh"
  load_library
  KIT_HOST_ROOT="$fw_root"
  KIT_BACKUP_ROOT="$fw_root/state/backups"
  KIT_RECORD_ROOT="$fw_root/state/written"
  KIT_BACKUP_DIR=''
  KIT_PYTHON=(true)
  require_root_for_apply() { return 0; }
  uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
  command_exists() { return 0; }
  id() { [[ "${1:-}" == agent-01 || "${1:-}" == alice ]]; }
  getent() { printf 'alice:x:1002:1002::%s:/bin/zsh\n' "$fw_root/users/alice"; }
  ip() { return 0; }
  tailscale() { return 0; }
  sshd() {
    [[ "${1:-}" == -t ]] && return 0
    printf 'permitrootlogin no\npasswordauthentication no\nkbdinteractiveauthentication no\ndenyusers agent-01\nallowusers alice\n'
  }
  systemctl() {
    case "$1" in
      is-active) return 0 ;;
      enable) return 1 ;;
    esac
    return 0
  }
  ufw() {
    case "${1:-}:${2:-}" in
      show:added) printf 'Added user rules:\n' ;;
      status:) printf 'Status: active\n' ;;
      allow:in)
        printf '\n# concurrent user firewall edit\n' >>"$fw_root/etc/ufw/user.rules"
        ;;
    esac
    return 0
  }
  main --agent agent-01 --ssh-user alice --confirm-recovery-tested \
    --connection-context tailscale-ssh --ssh-source-ip 192.0.2.7 --apply
) 2>&1 ); then
  fail 'harden-remote-access-linux.sh accepted an unexpected user edit during a UFW command'
fi
grep -Fq '# concurrent user firewall edit' "$fw_root/etc/ufw/user.rules" || \
  fail 'UFW rollback overwrote a concurrent user edit made during a UFW command'

# Rollback of a Kit-only UFW file must restore via sibling temp + rename (not cp over live file).
fw_root="$work/fw-atomic-restore"
setup_fw_fixture "$fw_root" 'DEFAULT_OUTPUT_POLICY="DROP"'
fw_cp_log="$work/fw-cp.log"
: >"$fw_cp_log"
if out=$( (
  # shellcheck source=../scripts/harden-remote-access-linux.sh
  source "$repo_dir/scripts/harden-remote-access-linux.sh"
  load_library
  KIT_HOST_ROOT="$fw_root"
  KIT_BACKUP_ROOT="$fw_root/state/backups"
  KIT_RECORD_ROOT="$fw_root/state/written"
  KIT_BACKUP_DIR=''
  KIT_PYTHON=(true)
  require_root_for_apply() { return 0; }
  uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
  command_exists() { return 0; }
  id() { [[ "${1:-}" == agent-01 || "${1:-}" == alice ]]; }
  getent() { printf 'alice:x:1002:1002::%s:/bin/zsh\n' "$fw_root/users/alice"; }
  ip() { return 0; }
  tailscale() { return 0; }
  sshd() {
    [[ "${1:-}" == -t ]] && return 0
    printf 'permitrootlogin no\npasswordauthentication no\nkbdinteractiveauthentication no\ndenyusers agent-01\nallowusers alice\n'
  }
  systemctl() {
    case "$1" in
      is-active) return 0 ;;
      enable) return 1 ;;
    esac
    return 0
  }
  cp() {
    printf 'cp %s\n' "$*" >>"$fw_cp_log"
    command cp "$@"
  }
  ufw() {
    case "${1:-}:${2:-}" in
      show:added) printf 'Added user rules:\n' ;;
      status:) printf 'Status: active\n' ;;
      default:deny)
        sed -i.bak 's/^DEFAULT_INPUT_POLICY="DROP"$/DEFAULT_INPUT_POLICY=DROP/' "$fw_root/etc/default/ufw"
        rm -f "$fw_root/etc/default/ufw.bak"
        ;;
    esac
    return 0
  }
  main --agent agent-01 --ssh-user alice --confirm-recovery-tested \
    --connection-context tailscale-ssh --ssh-source-ip 192.0.2.7 --apply
) 2>&1 ); then
  fail 'fw-atomic-restore unexpectedly succeeded'
fi
if grep -Eq " $fw_root/etc/default/ufw\$" "$fw_cp_log"; then
  fail "UFW rollback wrote in place with cp over live file: $(cat "$fw_cp_log")"
fi
grep -Fq "$fw_root/etc/default/.ufw-restore." "$fw_cp_log" || \
  fail "UFW rollback did not stage via sibling temp file: $(cat "$fw_cp_log")"
grep -Fq 'DEFAULT_INPUT_POLICY="DROP"' "$fw_root/etc/default/ufw" || \
  fail 'UFW atomic rollback did not restore /etc/default/ufw'

# 14. Final point 5: install-agentctl-linux.sh rolls back published files via
#     synced sibling temp + rename when kit_record_written fails after publish.
ag_root="$work/ag-record-fail"
mkdir -p "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
chmod 0755 "$ag_root/usr/local/bin" "$ag_root/usr/local/libexec" "$ag_root/etc/agentctl" "$ag_root/etc/sudoers.d"
printf '#!/bin/sh\necho old-session\n' >"$ag_root/usr/local/libexec/agentctl-session"
chmod 0755 "$ag_root/usr/local/libexec/agentctl-session"
ag_orig_session_sha=$(kit_sha256 "$ag_root/usr/local/libexec/agentctl-session")
mkdir -p "$ag_root/state/written$ag_root/usr/local/libexec"
printf '%s\n' "$ag_orig_session_sha" >"$ag_root/state/written$ag_root/usr/local/libexec/agentctl-session.sha256"
ag_cp_log="$work/ag-cp.log"
: >"$ag_cp_log"
if out=$( (
  # shellcheck source=../scripts/install-agentctl-linux.sh
  source "$repo_dir/scripts/install-agentctl-linux.sh"
  load_library
  AGENTCTL_HOST_ROOT="$ag_root"
  AGENTCTL_TRUSTED_UID="$ag_uid"
  KIT_BACKUP_ROOT="$ag_root/state/backups"
  KIT_RECORD_ROOT="$ag_root/state/written"
  KIT_BACKUP_DIR=''
  require_root_for_apply() { return 0; }
  uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
  id() { [[ "${1:-}" == agent-01 ]]; }
  getent() { [[ "${1:-}" == group ]]; }
  sudo() { printf 'Sudo version 1.9.15p5\n'; }
  visudo() { return 0; }
  cp() {
    printf 'cp %s\n' "$*" >>"$ag_cp_log"
    command cp "$@"
  }
  rec_calls=0
  kit_record_written() {
    rec_calls=$((rec_calls + 1))
    if ((rec_calls == 2)); then
      die 'simulated kit_record_written failure after publishing'
    fi
    local target=$1 digest=$2 record record_dir
    record=$(kit_record_path "$target")
    record_dir=$(dirname -- "$record")
    mkdir -p "$record_dir"
    printf '%s\n' "$digest" >"$record"
  }
  main --agent agent-01 --target ac-ws-001 --apply
) 2>&1 ); then
  fail 'agentctl apply succeeded despite kit_record_written failure'
fi
[[ ! -e "$ag_root/usr/local/bin/agentctl" ]] || \
  fail 'agentctl did not roll back newly published binary after kit_record_written failure'
grep -Fq 'echo old-session' "$ag_root/usr/local/libexec/agentctl-session" || \
  fail 'agentctl did not restore replaced agentctl-session after kit_record_written failure'
if grep -Eq " $ag_root/usr/local/libexec/agentctl-session\$" "$ag_cp_log"; then
  fail "agentctl rollback copied directly over live file instead of renaming: $(cat "$ag_cp_log")"
fi
grep -Fq "$ag_root/usr/local/libexec/.kit-restore." "$ag_cp_log" || \
  fail "agentctl rollback did not stage via sibling temp file: $(cat "$ag_cp_log")"

# 14b. install-agentctl-linux.sh: a second run while one holds the lock stops
#      before any change, and a target.conf that changes while earlier files
#      are published is compared again right before its own replacement.
agentctl_root_case() {
  local root=$1
  mkdir -p "$root/usr/local/bin" "$root/usr/local/libexec" "$root/etc/agentctl" "$root/etc/sudoers.d"
  chmod 0755 "$root/usr/local/bin" "$root/usr/local/libexec" "$root/etc/agentctl" "$root/etc/sudoers.d"
  printf "AGENTCTL_TARGET='old'\nAGENTCTL_ACCOUNT='agent-01'\n" >"$root/etc/agentctl/target.conf"
  chmod 0644 "$root/etc/agentctl/target.conf"
  mkdir -p "$root/state/written$root/etc/agentctl"
  kit_sha256 "$root/etc/agentctl/target.conf" >"$root/state/written$root/etc/agentctl/target.conf.sha256"
}
ag_root="$work/ag-locked"
agentctl_root_case "$ag_root"
ag_before_conf=$(cat "$ag_root/etc/agentctl/target.conf")
if out=$( (
  source "$repo_dir/scripts/install-agentctl-linux.sh"
  load_library
  AGENTCTL_HOST_ROOT="$ag_root"
  AGENTCTL_TRUSTED_UID="$ag_uid"
  KIT_BACKUP_ROOT="$ag_root/state/backups"
  KIT_RECORD_ROOT="$ag_root/state/written"
  KIT_BACKUP_DIR=''
  require_root_for_apply() { return 0; }
  uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
  id() { [[ "${1:-}" == agent-01 ]]; }
  getent() { [[ "${1:-}" == group ]]; }
  sudo() { printf 'Sudo version 1.9.15p5\n'; }
  visudo() { return 0; }
  exec 7>>"$ag_root/state/agentctl.lock"
  "${KIT_PYTHON[@]}" -c 'import fcntl; fcntl.flock(7, fcntl.LOCK_EX | fcntl.LOCK_NB)'
  main --agent agent-01 --target ac-ws-001 --apply
) 2>&1 ); then
  fail 'agentctl apply ran while another run held the lock'
fi
grep -Fq 'Another run of install-agentctl-linux.sh holds' <<<"$out" || fail "held agentctl lock printed: $out"
[[ "$(cat "$ag_root/etc/agentctl/target.conf")" == "$ag_before_conf" ]] || fail 'agentctl changed target.conf while locked out'
[[ ! -e "$ag_root/usr/local/bin/agentctl" ]] || fail 'agentctl published a file while locked out'

ag_root="$work/ag-newer-conf"
agentctl_root_case "$ag_root"
if out=$( (
  source "$repo_dir/scripts/install-agentctl-linux.sh"
  load_library
  AGENTCTL_HOST_ROOT="$ag_root"
  AGENTCTL_TRUSTED_UID="$ag_uid"
  KIT_BACKUP_ROOT="$ag_root/state/backups"
  KIT_RECORD_ROOT="$ag_root/state/written"
  KIT_BACKUP_DIR=''
  require_root_for_apply() { return 0; }
  uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
  id() { [[ "${1:-}" == agent-01 ]]; }
  getent() { [[ "${1:-}" == group ]]; }
  sudo() { printf 'Sudo version 1.9.15p5\n'; }
  visudo() { return 0; }
  kit_record_written() {
    local target=$1 digest=$2 record
    record=$(kit_record_path "$target")
    mkdir -p "$(dirname -- "$record")"
    printf '%s\n' "$digest" >"$record"
    if [[ "$target" == "$ag_root/usr/local/libexec/agentctl-policy" ]]; then
      printf "# newer, from another run\nAGENTCTL_ACCOUNT='agent-01'\n" >"$ag_root/etc/agentctl/target.conf"
    fi
  }
  main --agent agent-01 --target ac-ws-001 --apply
) 2>&1 ); then
  fail 'agentctl apply replaced a target.conf that changed during publication'
fi
grep -Fq 'target.conf changed after staging' <<<"$out" || fail "changed target.conf printed: $out"
grep -Fq '# newer, from another run' "$ag_root/etc/agentctl/target.conf" || \
  fail 'agentctl overwrote the newer target.conf'

# 15. Final point 9: setup-accounts-linux.sh records prior group memberships
#     and planned group changes in rollback-plan.tsv before any mutation.
ac_grp="$work/ac-groups"
mkdir -p "$ac_grp/users/agent-01" "$ac_grp/users/admin-01" "$ac_grp/etc/polkit-1/rules.d"
chmod 0755 "$ac_grp/users/agent-01" "$ac_grp/users/admin-01"
ac_grp_log="$work/ac-grp.log"
: >"$ac_grp_log"
(
  # shellcheck source=../scripts/setup-accounts-linux.sh
  source "$repo_dir/scripts/setup-accounts-linux.sh"
  load_library
  ACCOUNTS_HOST_ROOT="$ac_grp"
  KIT_BACKUP_ROOT="$ac_grp/state/backups"
  KIT_RECORD_ROOT="$ac_grp/state/written"
  KIT_BACKUP_DIR=''
  require_root_for_apply() { return 0; }
  uname() { if [[ "${1:-}" == -s ]]; then printf 'Linux\n'; else command uname "$@"; fi; }
  id() {
    case "${1:-}:${2:-}" in
      -u:agent-01) printf '1001\n' ;;
      -u:admin-01) printf '1002\n' ;;
      -u:op-01) printf '1003\n' ;;
      -u:vw-01) printf '1004\n' ;;
      -nG:agent-01) printf 'agent-01\n' ;;
      -nG:admin-01) printf 'admin-01 staff\n' ;;
      -nG:op-01) printf 'op-01 devs\n' ;;
      -nG:vw-01) printf 'vw-01 audit\n' ;;
      agent-01:|admin-01:|op-01:|vw-01:) return 0 ;;
      *) return 1 ;;
    esac
  }
  getent() {
    case "${1:-}:${2:-}" in
      passwd:agent-01) printf 'agent-01:x:1001:1001::%s:/bin/zsh\n' "$ac_grp/users/agent-01" ;;
      passwd:admin-01) printf 'admin-01:x:1002:1002::%s:/bin/zsh\n' "$ac_grp/users/admin-01" ;;
      group:sudo) printf 'sudo:x:27:root,prior-admin\n' ;;
      group:*) return 1 ;;
      *) return 2 ;;
    esac
  }
  accounts_home_uid() {
    case "$1" in
      */agent-01) printf '1001\n' ;;
      */admin-01) printf '1002\n' ;;
    esac
  }
  groupadd() { return 0; }
  useradd() { return 0; }
  usermod() {
    local plan
    plan=$(find "$ac_grp/state/backups/accounts" -type f -name 'rollback-plan.tsv' | head -n 1)
    [[ -n "$plan" ]] && printf 'plan-before-usermod\n' >>"$ac_grp_log"
    return 0
  }
  main --agent agent-01 --admin admin-01 --operator op-01 --viewer vw-01 --apply >/dev/null
)
ac_plan=$(find "$ac_grp/state/backups/accounts" -type f -name 'rollback-plan.tsv' | head -n 1)
[[ -n "$ac_plan" && -f "$ac_plan" ]] || fail 'setup-accounts-linux.sh did not write rollback-plan.tsv'
grep -Fq 'plan-before-usermod' "$ac_grp_log" || fail 'rollback-plan.tsv was not written before usermod'
grep -Fq 'groups=admin-01,staff' "$ac_plan" || fail "rollback-plan.tsv missing admin-01 prior groups: $(cat "$ac_plan")"
grep -Fq 'groups=op-01,devs' "$ac_plan" || fail "rollback-plan.tsv missing op-01 prior groups: $(cat "$ac_plan")"
grep -Fq 'groups=vw-01,audit' "$ac_plan" || fail "rollback-plan.tsv missing vw-01 prior groups: $(cat "$ac_plan")"
grep -Fq 'members=root,prior-admin' "$ac_plan" || fail "rollback-plan.tsv missing sudo prior members: $(cat "$ac_plan")"
grep -Fq $'group_member_add\top-01\tgroup=agent-01-operators' "$ac_plan" || fail "rollback-plan.tsv missing planned operator group add: $(cat "$ac_plan")"

printf 'Kit file rule tests passed.\n'
