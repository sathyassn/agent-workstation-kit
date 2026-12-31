#!/usr/bin/env bash

set -Eeuo pipefail

# Apply mode must be reachable only through an explicit command-line flag in the
# current process. Never inherit it from a caller's shell or fleet runner.
APPLY_CHANGES=false

# As root, never trust the caller's environment: sudo on macOS keeps PATH, and
# interpreter variables can load code. Use system tools and an isolated Python.
# This protects a staged helper; it cannot protect a checkout someone edited.
# shellcheck disable=SC2034 # used by scripts that source this library
KIT_PYTHON=(python3)

# Succeed only when this library is sourced by a script file that can be re-run
# as itself. From `bash -c` or an interactive shell, $0 is a label or the shell,
# and re-running it could execute an unrelated file.
# Recorded at source time: the file that sourced this library, if any.
KIT_SOURCED_BY=${BASH_SOURCE[1]:-}
kit_can_reexec_clean() {
  [[ -n "$KIT_SOURCED_BY" && "$KIT_SOURCED_BY" == "$0" && -f "$0" && ! -L "$0" ]]
}

if [[ ${EUID:-$(/usr/bin/id -u)} -eq 0 ]]; then
  # Re-run once with an empty environment, the standard design for privileged
  # scripts; the unsets below are the fallback when the marker is preset or the
  # library is not sourced by a re-runnable script file. Only
  # SSH_CONNECTION (a remote-login signal) and SUDO_USER, which load no code,
  # are carried over.
  if [[ -z ${AWK_CLEAN_ROOT_ENV:-} ]] && kit_can_reexec_clean; then
    root_home=/root
    [[ $(/usr/bin/uname -s) != Darwin ]] || root_home=/var/root
    exec /usr/bin/env -i PATH=/usr/bin:/bin:/usr/sbin:/sbin HOME="$root_home" \
      TERM="${TERM:-dumb}" LC_ALL=C AWK_CLEAN_ROOT_ENV=1 \
      SSH_CONNECTION="${SSH_CONNECTION:-}" SUDO_USER="${SUDO_USER:-}" /bin/bash "$0" "$@"
  fi
  PATH=/usr/bin:/bin:/usr/sbin:/sbin
  export PATH
  unset BASH_ENV ENV CDPATH PYTHONPATH PYTHONHOME PYTHONSTARTUP PYTHONUSERBASE PYTHONINSPECT
  # -B as well as -I: isolated mode ignores PYTHONDONTWRITEBYTECODE.
  # shellcheck disable=SC2034
  KIT_PYTHON=(/usr/bin/python3 -I -B)
fi

log() {
  printf '[agent-workstation] %s\n' "$*"
}

warn() {
  printf '[agent-workstation] WARNING: %s\n' "$*" >&2
}

die() {
  printf '[agent-workstation] ERROR: %s\n' "$*" >&2
  exit 1
}

quote_command() {
  local arg
  for arg in "$@"; do
    printf '%q ' "$arg"
  done
  printf '\n'
}

run() {
  printf '[agent-workstation] RUN: '
  quote_command "$@"
  if [[ "$APPLY_CHANGES" == true ]]; then
    "$@"
  fi
}

require_root_for_apply() {
  if [[ "$APPLY_CHANGES" == true && ${EUID:-$(id -u)} -ne 0 ]]; then
    die 'Apply mode requires root. Re-run the reviewed command with sudo.'
  fi
}

require_macos_for_apply() {
  if [[ "$APPLY_CHANGES" == true && $(uname -s) != Darwin ]]; then
    die 'This script applies only to macOS.'
  fi
}

validate_unix_name() {
  local value=$1
  [[ "$value" =~ ^[a-z_][a-z0-9_-]{0,30}$ ]] || die "Invalid Unix account/group name: $value"
}

validate_session_name() {
  local value=$1
  [[ "$value" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$ ]] || die "Invalid session name: $value"
}

command_exists() {
  command -v "$1" >/dev/null 2>&1
}

ufw_rule_is_unsafe() {
  local rule=$1 nomachine_port=${2:-4000}
  case "$rule" in
    'ufw allow out '*|'ufw limit out '*)
      return 1
      ;;
    'ufw allow '*|'ufw limit '*|'ufw route allow '*|'ufw route limit '*)
      [[ "$rule" == "ufw allow in on tailscale0 to any port 22 proto tcp"* ]] && return 1
      [[ "$rule" == "ufw allow in on tailscale0 to any port $nomachine_port proto tcp"* ]] && return 1
      [[ "$rule" == "ufw allow in on tailscale0 to any port $nomachine_port proto udp"* ]] && return 1
      return 0
      ;;
  esac
  return 1
}

first_unsafe_ufw_rule() {
  local nomachine_port=$1 rule
  while IFS= read -r rule; do
    if ufw_rule_is_unsafe "$rule" "$nomachine_port"; then
      printf '%s\n' "$rule"
      return 0
    fi
  done
  return 1
}

# Read `ufw status` (plain or verbose) on stdin; succeed when RULE is allowed
# inbound on INTERFACE. Plain output omits the IN direction for incoming rules.
ufw_status_allows_in() {
  local rule=$1 interface=$2
  awk -v rule="$rule" -v iface="$interface" '
    $1 == rule && $2 == "on" && $3 == iface && $4 == "ALLOW" && $5 != "OUT" && $5 != "FWD" { found = 1 }
    END { exit !found }'
}

ufw_default_policies_are_safe() {
  local defaults=$1
  grep -Eq '^[[:space:]]*DEFAULT_INPUT_POLICY="?DROP"?[[:space:]]*$' <<<"$defaults" &&
    grep -Eq '^[[:space:]]*DEFAULT_FORWARD_POLICY="?DROP"?[[:space:]]*$' <<<"$defaults"
}

# Print the default for outgoing traffic in the text of /etc/default/ufw:
# ACCEPT, DROP or REJECT. Print nothing when the text does not set it.
ufw_output_policy() {
  sed -nE 's/^[[:space:]]*DEFAULT_OUTPUT_POLICY="?([A-Z]+)"?[[:space:]]*$/\1/p' <<<"$1" | tail -n 1
}

# Files that the scripts of the kit replace as root.
#
# One rule holds for every such file: the script first checks all of them,
# then shows the difference, keeps a copy of a file that it replaces with its
# owner and mode, and stops at a file with content that the kit did not write.
# A record of what the kit wrote tells its own file from an edit of a person.
# These are plain assignments, so no caller's environment can move them; a
# test sets them after it loads this library.
KIT_BACKUP_ROOT=/var/lib/agent-workstation-kit/backups
KIT_RECORD_ROOT=/var/lib/agent-workstation-kit/written
# Set to true by an option such as --replace-changed: replace a file with
# other content after keeping its copy.
KIT_REPLACE_CHANGED=false
KIT_BACKUP_DIR=''

kit_sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum -- "$1" | cut -d' ' -f1
  else
    shasum -a 256 -- "$1" | cut -d' ' -f1
  fi
}

# Print the permission bits of a file in octal, on Linux and on a Mac.
kit_file_mode() {
  stat -c %a -- "$1" 2>/dev/null || stat -f %Lp -- "$1"
}

# Print the owner, group and permission bits of a file: "root:root 644".
kit_file_access() {
  stat -c '%U:%G %a' -- "$1" 2>/dev/null || stat -f '%Su:%Sg %Lp' -- "$1"
}

# kit_file_has_access FILE OWNER GROUP MODE succeeds when FILE has all three.
kit_file_has_access() {
  [[ "$(kit_file_access "$1")" == "$2:$3 ${4#0}" ]]
}

kit_record_path() {
  printf '%s%s.sha256\n' "$KIT_RECORD_ROOT" "$1"
}

kit_is_os_root_link() {
  local dir=$1
  [[ $(command uname -s) == Darwin ]] || return 1
  case "$dir" in
    /var|/tmp|/etc)
      [[ "$(readlink "$dir" 2>/dev/null || true)" == "private/${dir#/}" ]]
      return
      ;;
  esac
  return 1
}

# Print the first parent directory of PATH that is a symbolic link, or return 1.
kit_parent_has_symlink() {
  local dir
  dir=$(dirname -- "$1")
  while [[ "$dir" != / && "$dir" != . ]]; do
    if [[ -L "$dir" ]] && ! kit_is_os_root_link "$dir"; then
      printf '%s\n' "$dir"
      return 0
    fi
    dir=$(dirname -- "$dir")
  done
  return 1
}

# kit_file_state TARGET NEW prints what TARGET is compared with the file NEW:
#   unsafe_parent  a parent folder of TARGET is a symbolic link
#   link           TARGET itself is a symbolic link
#   nonregular     TARGET exists and is not a regular file (e.g. pipe, directory)
#   absent         TARGET does not exist
#   same           TARGET has the content of NEW
#   kit            TARGET has the content that the kit wrote last time
#   other          TARGET is a regular file with content the kit did not write
#   unreadable     this account cannot read TARGET; the apply as root compares it
kit_file_state() {
  local target=$1 new=$2 record
  if kit_parent_has_symlink "$target" >/dev/null; then
    printf 'unsafe_parent\n'
    return 0
  fi
  if [[ -L "$target" ]]; then
    printf 'link\n'
    return 0
  fi
  if [[ ! -e "$target" ]]; then
    printf 'absent\n'
    return 0
  fi
  if [[ ! -f "$target" ]]; then
    printf 'nonregular\n'
    return 0
  fi
  if [[ ! -r "$target" ]]; then
    printf 'unreadable\n'
    return 0
  fi
  if cmp -s -- "$target" "$new"; then
    printf 'same\n'
    return 0
  fi
  record=$(kit_record_path "$target")
  if [[ -f "$record" && "$(cat -- "$record")" == "$(kit_sha256 "$target")" ]]; then
    printf 'kit\n'
    return 0
  fi
  printf 'other\n'
}

# kit_check_file TARGET NEW [OWNER GROUP MODE] shows what the change of TARGET
# to the content of NEW would do, with the difference. It fails for a file with other content
# unless KIT_REPLACE_CHANGED is true, without printing that content, and always
# refuses links, non-regular files, and symlinked parent folders without
# reading them. It changes nothing.
kit_check_file() {
  local target=$1 new=$2 state bad_parent
  state=$(kit_file_state "$target" "$new")
  case "$state" in
    unsafe_parent)
      bad_parent=$(kit_parent_has_symlink "$target" || true)
      warn "STOP $target has a symbolic link in a parent folder ($bad_parent). Nothing was changed."
      return 1
      ;;
    link)
      warn "STOP $target is a symbolic link. Refusing to read or replace it, even with --replace-changed."
      return 1
      ;;
    nonregular)
      warn "STOP $target is not a regular file. Refusing to read or replace it, even with --replace-changed."
      return 1
      ;;
    absent)
      log "NEW $target"
      ;;
    same)
      if (($# == 5)) && ! kit_file_has_access "$target" "$3" "$4" "$5"; then
        log "REPLACE $target: the content is the same; owner and mode change from $(kit_file_access "$target") to $3:$4 ${5#0}"
      else
        log "SAME $target: no change"
      fi
      ;;
    unreadable)
      log "CHECK $target: this account cannot read it; the apply compares it first"
      ;;
    kit|other)
      if [[ "$state" == other && "$KIT_REPLACE_CHANGED" != true ]]; then
        warn "STOP $target has content that the kit did not write. Nothing was changed. Keep what you need from it, or run again with --replace-changed to see the difference and replace it after a copy is kept."
        return 1
      fi
      log "REPLACE $target (mode $(kit_file_mode "$target")); the difference:"
      diff -u -L "$target (now)" -L "$target (new)" -- "$target" "$new" || true
      if [[ "$state" == other ]]; then
        log "$target has content that the kit did not write; --replace-changed replaces it after a copy is kept."
      fi
      ;;
  esac
}

# Print stable file identity (dev:ino:uid:gid:mode:size:mtime) without following links.
kit_file_identity() {
  stat -c '%d:%i:%u:%g:%a:%s:%Y' -- "$1" 2>/dev/null || stat -f '%d:%i:%u:%g:%Lp:%z:%m' -- "$1"
}

kit_fsync_file() {
  local path=$1
  "${KIT_PYTHON[@]}" - "$path" <<'PY' || return 1
import os, sys
fd = os.open(sys.argv[1], os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0))
try:
    os.fsync(fd)
finally:
    os.close(fd)
PY
}

kit_fsync_dir() {
  local dir=$1
  "${KIT_PYTHON[@]}" - "$dir" <<'PY' || return 1
import os, sys
fd = os.open(sys.argv[1], os.O_RDONLY | getattr(os, "O_DIRECTORY", 0))
try:
    os.fsync(fd)
finally:
    os.close(fd)
PY
}

# Create DIR (and any missing ancestors) with mode 0700 without changing the mode
# of any directory that already exists and without following symbolic links.
kit_mkdir_private_if_missing() {
  local dir=$1 cur parent
  local -a missing=()
  cur=$dir
  while [[ "$cur" != / && "$cur" != . ]]; do
    if [[ -L "$cur" ]]; then
      if kit_is_os_root_link "$cur"; then
        break
      fi
      die "Refusing to traverse symbolic link folder: $cur"
    fi
    if [[ -d "$cur" ]]; then
      break
    fi
    if [[ -e "$cur" ]]; then
      die "$cur exists and is not a folder."
    fi
    missing+=("$cur")
    cur=$(dirname -- "$cur")
  done
  local idx
  for ((idx = ${#missing[@]} - 1; idx >= 0; idx--)); do
    cur=${missing[idx]}
    mkdir -m 0700 -- "$cur" || die "Cannot create folder $cur."
    chmod 0700 "$cur" || die "Cannot set mode 0700 on $cur."
    parent=$(dirname -- "$cur")
    kit_fsync_dir "$parent" || die "Cannot sync folder $parent."
  done
}

# kit_make_backup_dir NAME sets KIT_BACKUP_DIR to the folder for the copies of
# this run, and makes it on the first call: KIT_BACKUP_ROOT/NAME/TIME-PID, mode
# 0700. Existing parent backup folders keep their current mode. Call it
# directly, not in $( ), so the name stays for the next copy.
kit_make_backup_dir() {
  local name=$1 base candidate seq=1
  [[ -z "$KIT_BACKUP_DIR" ]] || return 0
  kit_mkdir_private_if_missing "$KIT_BACKUP_ROOT/$name"
  base="$KIT_BACKUP_ROOT/$name/$(date -u +%Y%m%dT%H%M%SZ)-$$"
  candidate=$base
  while ! mkdir -m 0700 -- "$candidate" 2>/dev/null; do
    if [[ -e "$candidate" || -L "$candidate" ]]; then
      seq=$((seq + 1))
      ((seq <= 100)) || die "Cannot create a unique backup folder under $KIT_BACKUP_ROOT/$name."
      candidate="${base}-${seq}"
      continue
    fi
    die "Cannot create backup folder $candidate."
  done
  chmod 0700 "$candidate" || die "Cannot set mode 0700 on $candidate."
  kit_fsync_dir "$KIT_BACKUP_ROOT/$name" || die "Cannot sync backup parent folder $KIT_BACKUP_ROOT/$name."
  KIT_BACKUP_DIR=$candidate
}

# kit_keep_copy NAME FILE copies FILE, with owner, mode and times, into the
# backup folder of this run under its full path, syncs the backup file and its
# folder to disk, and says where the copy is. Any copy error stops the run.
kit_keep_copy() {
  local name=$1 file=$2 bad_parent backup_dest backup_parent backup_tmp
  if bad_parent=$(kit_parent_has_symlink "$file"); then
    die "Refusing to back up $file through symlinked parent folder $bad_parent."
  fi
  if [[ -L "$file" ]]; then
    die "Refusing to back up symbolic link $file."
  fi
  [[ -e "$file" ]] || return 0
  [[ -f "$file" ]] || die "Refusing to back up non-regular file $file."
  kit_make_backup_dir "$name" || die "Cannot prepare backup folder for $name."
  backup_dest="$KIT_BACKUP_DIR$file"
  backup_parent=$(dirname -- "$backup_dest")
  kit_mkdir_private_if_missing "$backup_parent" || die "Cannot create backup folder $backup_parent."
  backup_tmp=$(mktemp "$backup_parent/.backup.XXXXXX") || die "Cannot create temporary backup file in $backup_parent."
  if ! cp -p -- "$file" "$backup_tmp"; then
    rm -f -- "$backup_tmp"
    die "Failed to copy $file to backup $backup_dest."
  fi
  if ! kit_fsync_file "$backup_tmp"; then
    rm -f -- "$backup_tmp"
    die "Failed to sync backup copy of $file."
  fi
  if ! mv -f -- "$backup_tmp" "$backup_dest"; then
    rm -f -- "$backup_tmp"
    die "Failed to publish backup copy $backup_dest."
  fi
  kit_fsync_dir "$backup_parent" || die "Failed to sync backup folder $backup_parent."
  log "KEPT a copy of $file (mode $(kit_file_mode "$file")) at $backup_dest"
}

# kit_record_written TARGET [SHA256] records the hash of what the kit wrote to
# TARGET. When SHA256 is supplied, it records that staged digest rather than
# re-reading TARGET after publication.
kit_record_written() {
  local target=$1 digest=${2:-} record record_dir tmp_record
  record=$(kit_record_path "$target")
  record_dir=$(dirname -- "$record")
  kit_mkdir_private_if_missing "$record_dir"
  [[ -n "$digest" ]] || digest=$(kit_sha256 "$target")
  tmp_record=$(mktemp "$record_dir/.sha256.XXXXXX") || die "Cannot create record temp file in $record_dir."
  if ! printf '%s\n' "$digest" >"$tmp_record" || ! kit_fsync_file "$tmp_record" || ! mv -f -- "$tmp_record" "$record"; then
    rm -f -- "$tmp_record"
    die "Failed to write record $record."
  fi
  kit_fsync_dir "$record_dir" || die "Failed to sync record folder $record_dir."
}

# kit_install_file NAME NEW TARGET OWNER GROUP MODE puts the content of NEW at
# TARGET after verifying TARGET's type, parent folders, and approved state right
# before atomic replacement. A file with the same content, owner, group and
# mode is left as it is. Before it replaces a file, it keeps and syncs a copy.
kit_install_file() {
  local name=$1 new=$2 target=$3 owner=$4 group=$5 mode=$6
  local state new_hash before_hash='' before_identity='' parent staged staged_hash recheck_state
  new_hash=$(kit_sha256 "$new")
  state=$(kit_file_state "$target" "$new")
  if [[ "$state" == same ]] && ! kit_file_has_access "$target" "$owner" "$group" "$mode"; then
    state=kit
  fi
  case "$state" in
    unsafe_parent)
      die "STOP $target has a symbolic link in a parent folder ($(kit_parent_has_symlink "$target" || true))."
      ;;
    link)
      die "STOP $target is a symbolic link; refusing to replace it."
      ;;
    nonregular)
      die "STOP $target is not a regular file; refusing to replace it."
      ;;
    unreadable)
      die "STOP $target is unreadable; refusing to replace it."
      ;;
    same)
      kit_record_written "$target" "$new_hash"
      return 0
      ;;
    other)
      [[ "$KIT_REPLACE_CHANGED" == true ]] || \
        die "STOP $target has content that the kit did not write; refusing to replace without --replace-changed."
      ;;
    absent|kit) ;;
  esac

  if [[ "$state" != absent ]]; then
    before_identity=$(kit_file_identity "$target") || die "Cannot inspect $target before backup."
    before_hash=$(kit_sha256 "$target") || die "Cannot read $target before backup."
    kit_keep_copy "$name" "$target" || die "Failed to keep a copy of $target."
  fi

  parent=$(dirname -- "$target")
  staged=$(mktemp "$parent/.kit-stage.XXXXXX") || die "Cannot create staging file in $parent."
  if ! install -o "$owner" -g "$group" -m "$mode" -- "$new" "$staged"; then
    rm -f -- "$staged"
    die "Failed to stage $target."
  fi
  if ! kit_fsync_file "$staged"; then
    rm -f -- "$staged"
    die "Failed to sync staged file for $target."
  fi
  staged_hash=$(kit_sha256 "$staged")

  recheck_state=$(kit_file_state "$target" "$new")
  case "$recheck_state" in
    unsafe_parent|link|nonregular|unreadable)
      rm -f -- "$staged"
      die "STOP $target changed to unsafe state ($recheck_state) before replacement."
      ;;
    other)
      if [[ "$KIT_REPLACE_CHANGED" != true ]]; then
        rm -f -- "$staged"
        die "STOP $target changed before replacement and has content that the kit did not write."
      fi
      ;;
    absent|kit|same) ;;
  esac
  if [[ -z "$before_hash" ]]; then
    # Publish a new file with no-clobber link(2) so a file created after
    # preflight is never overwritten.
    if ! ln -- "$staged" "$target" 2>/dev/null; then
      rm -f -- "$staged"
      die "STOP $target appeared before publication; refusing to overwrite without a copy."
    fi
    rm -f -- "$staged"
  else
    if [[ ! -f "$target" || -L "$target" ]] || \
       [[ "$(kit_file_identity "$target" 2>/dev/null || printf '')" != "$before_identity" ]] || \
       [[ "$(kit_sha256 "$target" 2>/dev/null || printf '')" != "$before_hash" ]]; then
      rm -f -- "$staged"
      die "STOP $target changed after its backup copy was taken; refusing to overwrite."
    fi
    if ! mv -f -- "$staged" "$target"; then
      rm -f -- "$staged"
      die "Failed to replace $target."
    fi
  fi
  kit_fsync_dir "$parent" || die "Failed to sync target folder $parent."
  kit_record_written "$target" "$staged_hash"
}

# agentctl_config_other_account FILE ACCOUNT prints the agent account that the
# agentctl settings FILE serves when that is not ACCOUNT, and nothing otherwise.
# It never reads FILE through a link or a linked parent folder.
agentctl_config_other_account() {
  local file=$1 account=$2 served
  [[ -f "$file" && ! -L "$file" && -r "$file" ]] || return 0
  ! kit_parent_has_symlink "$file" >/dev/null || return 0
  served=$(sed -nE "s/^AGENTCTL_ACCOUNT='?([^']*)'?[[:space:]]*$/\\1/p" "$file" | tail -n 1)
  [[ -z "$served" || "$served" == "$account" ]] || printf '%s\n' "$served"
}

# kit_ensure_dir DIR OWNER GROUP MODE makes a missing folder with OWNER, GROUP
# and MODE. A folder that exists keeps its owner and mode.
kit_ensure_dir() {
  local dir=$1 owner=$2 group=$3 mode=$4 bad_parent
  if bad_parent=$(kit_parent_has_symlink "$dir"); then
    die "$dir has a symbolic link in a parent folder ($bad_parent); the kit does not follow it."
  fi
  [[ ! -L "$dir" ]] || die "$dir is a link; the kit does not follow it."
  if [[ -d "$dir" ]]; then
    log "Folder exists and keeps its mode $(kit_file_mode "$dir"): $dir"
    return 0
  fi
  [[ ! -e "$dir" ]] || die "$dir exists and is not a folder."
  run install -d -o "$owner" -g "$group" -m "$mode" -- "$dir"
}

sudo_policy_has_command_grants() {
  grep -Fq 'may run the following commands' <<<"$1"
}

authorized_keys_has_usable_key() {
  local path=$1
  grep -Eq '^[[:space:]]*([^#].*[[:space:]])?((ssh-(rsa|ed25519)|ecdsa-sha2-nistp(256|384|521))(-cert-v01@openssh\.com)?|sk-(ssh-ed25519|ecdsa-sha2-nistp256)(-cert-v01)?@openssh\.com)[[:space:]]' "$path"
}

calculate_tasks_max() {
  local total_kib=$1 gib_kib=$((1024 * 1024)) result
  [[ "$total_kib" =~ ^[0-9]+$ ]] || return 2
  result=$(((total_kib / gib_kib) * 128))
  ((result >= 4096)) || result=4096
  ((result <= 16384)) || result=16384
  printf '%d\n' "$result"
}

# Print MemoryHigh, MemoryMax and MemorySwapMax in KiB as shares (percent) of
# total RAM. Fail when the ceiling would leave less than the reserve share.
calculate_memory_shares() {
  local total_kib=$1 high_percent=$2 max_percent=$3 swap_percent=$4 reserve_percent=$5
  local memory_high memory_max swap_max value
  for value in "$@"; do
    [[ "$value" =~ ^[0-9]+$ ]] || return 2
  done
  ((max_percent > high_percent && max_percent <= 100)) || return 2
  memory_high=$((total_kib * high_percent / 100))
  memory_max=$((total_kib * max_percent / 100))
  swap_max=$((total_kib * swap_percent / 100))
  ((memory_high > 0 && total_kib - memory_max >= total_kib * reserve_percent / 100)) || return 1
  printf '%d %d %d\n' "$memory_high" "$memory_max" "$swap_max"
}

# Print a whole-number flag value, checked before any arithmetic: digits only,
# at most six of them, and no leading zero. Rejects -1, 08, abc and ''.
normalize_int() {
  local value=$1
  [[ "$value" =~ ^(0|[1-9][0-9]{0,5})$ ]] || return 2
  printf '%d\n' "$((10#$value))"
}

# Print a positive GiB value (at most six integer digits and six decimals, no
# leading zero) without trailing decimal zeros: 6.50 -> 6.5, 8.0 -> 8.
normalize_gib() {
  local value=$1 whole fraction
  [[ "$value" =~ ^(0|[1-9][0-9]{0,5})([.]([0-9]{1,6}))?$ ]] || return 2
  whole=${BASH_REMATCH[1]}
  fraction=${BASH_REMATCH[3]}
  while [[ "$fraction" == *0 ]]; do fraction=${fraction%0}; done
  [[ "$whole" != 0 || -n "$fraction" ]] || return 2
  printf '%s%s\n' "$whole" "${fraction:+.$fraction}"
}

# Convert a positive integer or decimal GiB value to KiB (rounded to nearest KiB).
gib_to_kib() {
  local value=$1 kib
  value=$(normalize_gib "$value") || return 2
  kib=$(awk -v gib="$value" 'BEGIN { if (gib <= 0) exit 1; printf "%.0f\n", gib * 1048576 }') || return 2
  [[ "$kib" =~ ^[0-9]+$ && "$kib" -gt 0 ]] || return 2
  printf '%d\n' "$kib"
}

# Print memory reserve in KiB: fixed part + 2% of RAM, never below fixed part.
calculate_memory_reserve_kib() {
  local total_kib=$1 fixed_kib=$2 pct_kib reserve_kib
  [[ "$total_kib" =~ ^[0-9]+$ && "$fixed_kib" =~ ^[0-9]+$ ]] || return 2
  ((total_kib > 0)) || return 2
  pct_kib=$((total_kib * 2 / 100))
  reserve_kib=$((fixed_kib + pct_kib))
  ((reserve_kib >= fixed_kib)) || reserve_kib=$fixed_kib
  printf '%d\n' "$reserve_kib"
}

# Print MemoryHigh in KiB: MemoryMax - min(10% of MemoryMax, 8 GiB).
calculate_memory_high_kib() {
  local memory_max_kib=$1 cap_kib=$((8 * 1024 * 1024)) margin_kib memory_high_kib
  [[ "$memory_max_kib" =~ ^[0-9]+$ ]] || return 2
  ((memory_max_kib > 0)) || return 2
  margin_kib=$((memory_max_kib * 10 / 100))
  ((margin_kib <= cap_kib)) || margin_kib=$cap_kib
  memory_high_kib=$((memory_max_kib - margin_kib))
  ((memory_high_kib > 0 && memory_high_kib < memory_max_kib)) || return 1
  printf '%d\n' "$memory_high_kib"
}

# Print MemorySwapMax in KiB:
# - zram (default): min(25% of total swap, 8 GiB); 0 when no swap.
# - disk (2nd arg "disk"): min(10% of total swap, 1 GiB); 0 when no swap.
calculate_swap_max_kib() {
  local swap_total_kib=$1 mode=${2:-zram} cap_kib pct swap_max_kib
  [[ "$swap_total_kib" =~ ^[0-9]+$ ]] || return 2
  if ((swap_total_kib == 0)); then
    printf '0\n'
    return 0
  fi
  if [[ "$mode" == disk ]]; then
    cap_kib=$((1 * 1024 * 1024))
    pct=10
  else
    cap_kib=$((8 * 1024 * 1024))
    pct=25
  fi
  swap_max_kib=$((swap_total_kib * pct / 100))
  ((swap_max_kib <= cap_kib)) || swap_max_kib=$cap_kib
  printf '%d\n' "$swap_max_kib"
}

# Print reserved CPU cores: clamp(ceil(cores * 0.05), 2, 4), leaving at least 1 core.
calculate_cpu_reserve_cores() {
  local cores=$1 reserved
  [[ "$cores" =~ ^[0-9]+$ && "$cores" -ge 1 ]] || return 2
  reserved=$(((cores + 19) / 20))
  ((reserved >= 2)) || reserved=2
  ((reserved <= 4)) || reserved=4
  if ((cores <= reserved)); then
    reserved=$((cores - 1))
  fi
  printf '%d\n' "$reserved"
}

# Print CPUQuota percentage: (cores - reserved) * 100.
calculate_cpu_quota_percent() {
  local cores=$1 reserved=$2
  [[ "$cores" =~ ^[0-9]+$ && "$reserved" =~ ^[0-9]+$ ]] || return 2
  ((cores >= 1 && reserved < cores)) || return 1
  printf '%d\n' $(((cores - reserved) * 100))
}

# Read memory.current (bytes) of every top-level cgroup (init.scope,
# system.slice, user.slice, machine.slice and any other) and subtract the
# agent's agent.slice subtree in user@UID.service. Print
# "<raw_kib> <scaled_1_5x_kib>". The reading is informational only.
measure_non_agent_memory_kib() {
  local cgroup_root=$1 uid=$2 total_bytes=0 value file found=false agent_file
  [[ "$uid" =~ ^[0-9]+$ ]] || return 2
  for file in "$cgroup_root"/*/memory.current; do
    [[ -r "$file" ]] || continue
    value=$(cat "$file" 2>/dev/null) || continue
    [[ "$value" =~ ^[0-9]{1,19}$ ]] || continue
    total_bytes=$((total_bytes + value))
    found=true
  done
  [[ "$found" == true ]] || return 1
  agent_file="$cgroup_root/user.slice/user-$uid.slice/user@$uid.service/agent.slice/memory.current"
  if [[ -r "$agent_file" ]]; then
    value=$(cat "$agent_file" 2>/dev/null) || value=0
    [[ "$value" =~ ^[0-9]{1,19}$ ]] || value=0
    ((value <= total_bytes)) && total_bytes=$((total_bytes - value))
  fi
  printf '%d %d\n' $((total_bytes / 1024)) $(((total_bytes * 3) / 2048))
}

# Print the last value of KEY in a systemd unit FILE, as systemd reads it.
unit_value() {
  awk -F= -v key="$2" '$1 == key {value = substr($0, length(key) + 2)} END {print value}' "$1" 2>/dev/null
}

# Print one line per problem with the installed resource-policy slices: WORK is
# agent-work.slice (memory ceiling and CPUQuota) and PARENT is the agent.slice
# drop-in (CPUWeight). Prints nothing when both are sound. Values are read as
# text and checked by length before any arithmetic.
resource_slice_problems() {
  local work=$1 parent=$2 agent=$3 high max swap quota tasks weight
  if [[ ! -f "$work" || -L "$work" || -L "$(dirname -- "$work")" ]]; then
    printf 'agent-work.slice is missing or is a symbolic link\n'
  else
    grep -Fxq "ConditionUser=$agent" "$work" || printf 'agent-work.slice lacks ConditionUser=%s\n' "$agent"
    max=$(unit_value "$work" MemoryMax)
    high=$(unit_value "$work" MemoryHigh)
    swap=$(unit_value "$work" MemorySwapMax)
    quota=$(unit_value "$work" CPUQuota)
    tasks=$(unit_value "$work" TasksMax)
    if [[ ! "$max" =~ ^[0-9]{1,12}K$ ]] || ((${max%K} < 2097152)); then
      printf 'agent-work.slice MemoryMax is missing or below 2 GiB (%s)\n' "${max:-unset}"
      max=''
    fi
    if [[ ! "$high" =~ ^[0-9]{1,12}K$ ]] || [[ -z "$max" ]] || ((${high%K} >= ${max%K})); then
      printf 'agent-work.slice MemoryHigh is missing or not below MemoryMax (%s)\n' "${high:-unset}"
    fi
    [[ "$swap" =~ ^[0-9]{1,12}K$ ]] || printf 'agent-work.slice MemorySwapMax is missing (%s)\n' "${swap:-unset}"
    if [[ ! "$quota" =~ ^[0-9]{1,7}%$ ]] || ((${quota%\%} < 100)); then
      printf 'agent-work.slice CPUQuota is missing or below 100%% (%s)\n' "${quota:-unset}"
    fi
    if [[ ! "$tasks" =~ ^[0-9]{1,6}$ ]] || ((tasks < 4096 || tasks > 16384)); then
      printf 'agent-work.slice TasksMax is missing or outside 4096-16384 (%s)\n' "${tasks:-unset}"
    fi
    [[ -z "$(unit_value "$work" CPUWeight)" ]] || printf 'agent-work.slice sets CPUWeight, which belongs on agent.slice\n'
  fi
  if [[ ! -f "$parent" || -L "$parent" || -L "$(dirname -- "$parent")" ]]; then
    printf 'agent.slice drop-in is missing or is a symbolic link\n'
  else
    [[ -z "$(unit_value "$parent" ConditionUser)" ]] ||
      printf "agent.slice drop-in sets ConditionUser, which must be omitted so CPUWeight applies to every user's agent.slice\n"
    weight=$(unit_value "$parent" CPUWeight)
    if [[ ! "$weight" =~ ^[1-9][0-9]{0,4}$ ]] || ((weight > 10000)); then
      printf 'agent.slice drop-in CPUWeight is missing or outside 1-10000 (%s)\n' "${weight:-unset}"
    fi
  fi
}

# Succeed when the systemd-oomd binary is installed and executable under
# optional FS_ROOT (empty for the live host).
systemd_oomd_available() {
  local fs_root=${1:-} candidate
  for candidate in /usr/lib/systemd/systemd-oomd /lib/systemd/systemd-oomd; do
    [[ -x "${fs_root}${candidate}" ]] && return 0
  done
  return 1
}

# Print one line per problem with the extended resource guardrails:
# user-<uid>.slice drop-in, agent-work.slice user drop-in, orca_agents.slice
# user drop-in, ordered ceilings (orca_agents < agent-work < user-<uid>),
# user session.slice and agent-desktop.slice protection drop-ins,
# oomd.conf.d drop-in (when systemd-oomd is available), disk-only swap cap
# (<= 1 GiB), and optional multi-user desktop-protection drop-in.
# The 9th argument OOMD_AVAILABLE ("true" or "false") gates ManagedOOM* drop-in
# lines and oomd.conf.d checks; when omitted it defaults to true if OOMD_DROPIN
# is non-empty and false otherwise.
# Prints nothing when all checked files are sound.
resource_guardrail_problems() {
  local user_dropin=$1 work_dropin=$2 orca_dropin=$3 session_dropin=$4 agent_desktop_dropin=$5
  local oomd_dropin=$6 disk_only_swap=${7:-false} desktop_dropin=${8:-} oomd_available=${9:-}
  local user_max='' user_high='' work_max='' work_high='' orca_max='' orca_high=''
  local high max swap tasks weight oom_press oom_limit oom_swap dur swap_limit mem_min mem_low oom_pref
  local prot_label prot_path
  if [[ -z "$oomd_available" ]]; then
    if [[ -n "$oomd_dropin" ]]; then
      oomd_available=true
    else
      oomd_available=false
    fi
  fi
  if [[ ! -f "$user_dropin" || -L "$user_dropin" || -L "$(dirname -- "$user_dropin")" ]]; then
    printf 'user slice drop-in %s is missing or is a symbolic link\n' "$user_dropin"
  else
    max=$(unit_value "$user_dropin" MemoryMax)
    high=$(unit_value "$user_dropin" MemoryHigh)
    swap=$(unit_value "$user_dropin" MemorySwapMax)
    mem_low=$(unit_value "$user_dropin" MemoryLow)
    oom_press=$(unit_value "$user_dropin" ManagedOOMMemoryPressure)
    oom_limit=$(unit_value "$user_dropin" ManagedOOMMemoryPressureLimit)
    oom_swap=$(unit_value "$user_dropin" ManagedOOMSwap)
    if [[ ! "$max" =~ ^[0-9]{1,12}K$ ]] || ((${max%K} < 2097152)); then
      printf 'user slice drop-in MemoryMax is missing or below 2 GiB (%s)\n' "${max:-unset}"
    else
      user_max=${max%K}
    fi
    if [[ ! "$high" =~ ^[0-9]{1,12}K$ ]] || [[ -z "$user_max" ]] || ((${high%K} >= user_max)); then
      printf 'user slice drop-in MemoryHigh is missing or not below MemoryMax (%s)\n' "${high:-unset}"
    else
      user_high=${high%K}
    fi
    [[ "$mem_low" == 2G ]] || printf 'user slice drop-in MemoryLow is not 2G (%s)\n' "${mem_low:-unset}"
    [[ -z "$oom_press" ]] || printf 'user slice drop-in must not set ManagedOOMMemoryPressure (%s)\n' "$oom_press"
    [[ -z "$oom_limit" ]] || printf 'user slice drop-in must not set ManagedOOMMemoryPressureLimit (%s)\n' "$oom_limit"
    [[ -z "$oom_swap" ]] || printf 'user slice drop-in must not set ManagedOOMSwap (%s)\n' "$oom_swap"
    [[ "$swap" =~ ^[0-9]{1,12}K$ ]] || printf 'user slice drop-in MemorySwapMax is missing (%s)\n' "${swap:-unset}"
    if [[ "$disk_only_swap" == true ]] && [[ "$swap" =~ ^[0-9]{1,12}K$ ]] && ((${swap%K} > 1048576)); then
      printf 'user slice drop-in MemorySwapMax exceeds 1 GiB on disk-only swap (%s)\n' "$swap"
    fi
  fi
  if [[ "$work_dropin" != */etc/systemd/user/agent-work.slice.d/* ]]; then
    printf 'agent-work.slice drop-in %s must live under /etc/systemd/user/agent-work.slice.d/\n' "$work_dropin"
  elif [[ ! -f "$work_dropin" || -L "$work_dropin" || -L "$(dirname -- "$work_dropin")" ]]; then
    printf 'agent-work.slice drop-in %s is missing or is a symbolic link\n' "$work_dropin"
  else
    max=$(unit_value "$work_dropin" MemoryMax)
    high=$(unit_value "$work_dropin" MemoryHigh)
    swap=$(unit_value "$work_dropin" MemorySwapMax)
    oom_press=$(unit_value "$work_dropin" ManagedOOMMemoryPressure)
    oom_limit=$(unit_value "$work_dropin" ManagedOOMMemoryPressureLimit)
    oom_swap=$(unit_value "$work_dropin" ManagedOOMSwap)
    if [[ ! "$max" =~ ^[0-9]{1,12}K$ ]] || ((${max%K} < 2097152)); then
      printf 'agent-work.slice drop-in MemoryMax is missing or below 2 GiB (%s)\n' "${max:-unset}"
    else
      work_max=${max%K}
    fi
    if [[ ! "$high" =~ ^[0-9]{1,12}K$ ]] || [[ -z "$work_max" ]] || ((${high%K} >= work_max)); then
      printf 'agent-work.slice drop-in MemoryHigh is missing or not below MemoryMax (%s)\n' "${high:-unset}"
    else
      work_high=${high%K}
    fi
    [[ "$swap" =~ ^[0-9]{1,12}K$ ]] || printf 'agent-work.slice drop-in MemorySwapMax is missing (%s)\n' "${swap:-unset}"
    if [[ "$disk_only_swap" == true ]] && [[ "$swap" =~ ^[0-9]{1,12}K$ ]] && ((${swap%K} > 1048576)); then
      printf 'agent-work.slice drop-in MemorySwapMax exceeds 1 GiB on disk-only swap (%s)\n' "$swap"
    fi
    if [[ "$oomd_available" == true ]]; then
      [[ "$oom_press" == kill ]] || printf 'agent-work.slice drop-in lacks ManagedOOMMemoryPressure=kill (%s)\n' "${oom_press:-unset}"
      if [[ ! "$oom_limit" =~ ^[0-9]{1,2}%$ ]] || ((${oom_limit%\%} < 10 || ${oom_limit%\%} > 99)); then
        printf 'agent-work.slice drop-in ManagedOOMMemoryPressureLimit is missing or out of range (%s)\n' "${oom_limit:-unset}"
      fi
      [[ "$oom_swap" == kill ]] || printf 'agent-work.slice drop-in lacks ManagedOOMSwap=kill (%s)\n' "${oom_swap:-unset}"
    fi
  fi
  if [[ "$orca_dropin" != */etc/systemd/user/orca_agents.slice.d/* ]]; then
    printf 'orca_agents.slice drop-in %s must live under /etc/systemd/user/orca_agents.slice.d/\n' "$orca_dropin"
  elif [[ ! -f "$orca_dropin" || -L "$orca_dropin" || -L "$(dirname -- "$orca_dropin")" ]]; then
    printf 'orca_agents.slice drop-in %s is missing or is a symbolic link\n' "$orca_dropin"
  else
    max=$(unit_value "$orca_dropin" MemoryMax)
    high=$(unit_value "$orca_dropin" MemoryHigh)
    swap=$(unit_value "$orca_dropin" MemorySwapMax)
    tasks=$(unit_value "$orca_dropin" TasksMax)
    weight=$(unit_value "$orca_dropin" CPUWeight)
    oom_press=$(unit_value "$orca_dropin" ManagedOOMMemoryPressure)
    oom_limit=$(unit_value "$orca_dropin" ManagedOOMMemoryPressureLimit)
    oom_swap=$(unit_value "$orca_dropin" ManagedOOMSwap)
    if [[ ! "$max" =~ ^[0-9]{1,12}K$ ]] || ((${max%K} < 1048576)); then
      printf 'orca_agents.slice drop-in MemoryMax is missing or too low (%s)\n' "${max:-unset}"
    else
      orca_max=${max%K}
    fi
    if [[ ! "$high" =~ ^[0-9]{1,12}K$ ]] || [[ -z "$orca_max" ]] || ((${high%K} >= orca_max)); then
      printf 'orca_agents.slice drop-in MemoryHigh is missing or not below MemoryMax (%s)\n' "${high:-unset}"
    else
      orca_high=${high%K}
    fi
    [[ "$swap" =~ ^[0-9]{1,12}K$ ]] || printf 'orca_agents.slice drop-in MemorySwapMax is missing (%s)\n' "${swap:-unset}"
    if [[ "$disk_only_swap" == true ]] && [[ "$swap" =~ ^[0-9]{1,12}K$ ]] && ((${swap%K} > 1048576)); then
      printf 'orca_agents.slice drop-in MemorySwapMax exceeds 1 GiB on disk-only swap (%s)\n' "$swap"
    fi
    if [[ ! "$tasks" =~ ^[0-9]{1,6}$ ]] || ((tasks < 512 || tasks > 16384)); then
      printf 'orca_agents.slice drop-in TasksMax is missing or out of range (%s)\n' "${tasks:-unset}"
    fi
    if [[ ! "$weight" =~ ^[1-9][0-9]{0,4}$ ]] || ((weight > 10000)); then
      printf 'orca_agents.slice drop-in CPUWeight is missing or outside 1-10000 (%s)\n' "${weight:-unset}"
    fi
    if [[ "$oomd_available" == true ]]; then
      [[ "$oom_press" == kill ]] || printf 'orca_agents.slice drop-in lacks ManagedOOMMemoryPressure=kill (%s)\n' "${oom_press:-unset}"
      if [[ ! "$oom_limit" =~ ^[0-9]{1,2}%$ ]] || ((${oom_limit%\%} < 10 || ${oom_limit%\%} > 99)); then
        printf 'orca_agents.slice drop-in ManagedOOMMemoryPressureLimit is missing or out of range (%s)\n' "${oom_limit:-unset}"
      fi
      [[ "$oom_swap" == kill ]] || printf 'orca_agents.slice drop-in lacks ManagedOOMSwap=kill (%s)\n' "${oom_swap:-unset}"
    fi
  fi
  if [[ -n "$orca_max" && -n "$work_max" && -n "$user_max" ]]; then
    if ((orca_max >= work_max || work_max >= user_max)); then
      printf 'slice MemoryMax ceilings are not strictly ordered (orca_agents=%sK, agent-work=%sK, user=%sK)\n' "$orca_max" "$work_max" "$user_max"
    fi
  fi
  if [[ -n "$orca_high" && -n "$work_high" && -n "$user_high" ]]; then
    if ((orca_high >= work_high || work_high >= user_high)); then
      printf 'slice MemoryHigh ceilings are not strictly ordered (orca_agents=%sK, agent-work=%sK, user=%sK)\n' "$orca_high" "$work_high" "$user_high"
    fi
  fi
  for prot_label in session.slice agent-desktop.slice; do
    if [[ "$prot_label" == session.slice ]]; then
      prot_path=$session_dropin
    else
      prot_path=$agent_desktop_dropin
    fi
    if [[ ! -f "$prot_path" || -L "$prot_path" || -L "$(dirname -- "$prot_path")" ]]; then
      printf 'user %s protection drop-in %s is missing or is a symbolic link\n' "$prot_label" "$prot_path"
    else
      mem_low=$(unit_value "$prot_path" MemoryLow)
      oom_pref=$(unit_value "$prot_path" ManagedOOMPreference)
      [[ "$mem_low" == 2G ]] || printf 'user %s protection drop-in MemoryLow is not 2G (%s)\n' "$prot_label" "${mem_low:-unset}"
      [[ "$oom_pref" == omit ]] || printf 'user %s protection drop-in ManagedOOMPreference is not omit (%s)\n' "$prot_label" "${oom_pref:-unset}"
    fi
  done
  if [[ "$oomd_available" == true ]]; then
    if [[ -z "$oomd_dropin" || ! -f "$oomd_dropin" || -L "$oomd_dropin" || -L "$(dirname -- "$oomd_dropin")" ]]; then
      printf 'oomd config drop-in %s is missing or is a symbolic link\n' "${oomd_dropin:-unset}"
    else
      dur=$(unit_value "$oomd_dropin" DefaultMemoryPressureDurationSec)
      swap_limit=$(unit_value "$oomd_dropin" SwapUsedLimit)
      [[ "$dur" == 10s ]] || printf 'oomd config drop-in DefaultMemoryPressureDurationSec is not 10s (%s)\n' "${dur:-unset}"
      [[ "$swap_limit" == 50% ]] || printf 'oomd config drop-in SwapUsedLimit is not 50%% (%s)\n' "${swap_limit:-unset}"
    fi
  fi
  if [[ -n "$desktop_dropin" ]]; then
    if [[ ! -f "$desktop_dropin" || -L "$desktop_dropin" || -L "$(dirname -- "$desktop_dropin")" ]]; then
      printf 'desktop protection drop-in %s is missing or is a symbolic link\n' "$desktop_dropin"
    else
      mem_min=$(unit_value "$desktop_dropin" MemoryMin)
      mem_low=$(unit_value "$desktop_dropin" MemoryLow)
      oom_pref=$(unit_value "$desktop_dropin" ManagedOOMPreference)
      weight=$(unit_value "$desktop_dropin" CPUWeight)
      [[ "$mem_min" == 4G ]] || printf 'desktop protection drop-in MemoryMin is not 4G (%s)\n' "${mem_min:-unset}"
      [[ "$mem_low" == 8G ]] || printf 'desktop protection drop-in MemoryLow is not 8G (%s)\n' "${mem_low:-unset}"
      [[ "$oom_pref" == omit ]] || printf 'desktop protection drop-in ManagedOOMPreference is not omit (%s)\n' "${oom_pref:-unset}"
      [[ "$weight" == 200 ]] || printf 'desktop protection drop-in CPUWeight is not 200 (%s)\n' "${weight:-unset}"
    fi
  fi
}

agent_work_service_dropin() {
  printf '%s\n' '50-agent-workstation-kit.conf'
}

valid_agent_work_service() {
  local service=$1
  # Leave room for .d in a 255-byte filename. Accept concrete unit names.
  [[ ${#service} -le 253 && "$service" =~ ^[a-zA-Z0-9_.:-]+(@[a-zA-Z0-9_.:-]+)?\.service$ && "$service" != -* ]]
}

# Print a problem with the configuration loaded for a user service.
agent_work_service_config_problem() {
  local service=$1 state=$2 dropins dropin_suffix
  dropins=$(sed -n 's/^DropInPaths=//p' <<<"$state")
  dropin_suffix="/$service.d/$(agent_work_service_dropin)"
  if ! grep -Fxq 'LoadState=loaded' <<<"$state"; then
    printf 'user service %s is not loaded\n' "$service"
  # systemctl quotes paths containing spaces in the DropInPaths list.
  elif [[ " $dropins " != *"$dropin_suffix "* && " $dropins " != *"$dropin_suffix\" "* ]]; then
    printf 'user service %s has not loaded the kit placement drop-in\n' "$service"
  elif ! grep -Fxq 'Slice=agent-work.slice' <<<"$state"; then
    printf 'user service %s does not have Slice=agent-work.slice\n' "$service"
  fi
}

# Include the running unit's cgroup to catch services still in their old slice.
agent_work_service_problem() {
  local agent=$1 uid=$2 service=$3 state problem
  if ! state=$(systemctl --user -M "$agent@" show --property=LoadState,DropInPaths,Slice,ActiveState,ControlGroup -- "$service" 2>/dev/null); then
    printf 'cannot inspect %s in the user manager for %s\n' "$service" "$agent"
    return
  fi
  problem=$(agent_work_service_config_problem "$service" "$state")
  if [[ -n "$problem" ]]; then
    printf '%s\n' "$problem"
  elif ! grep -Fxq 'ActiveState=active' <<<"$state" ||
    ! grep -Fxq "ControlGroup=/user.slice/user-$uid.slice/user@$uid.service/agent.slice/agent-work.slice/$service" <<<"$state"; then
    printf 'user service %s has no live cgroup under agent-work.slice\n' "$service"
  fi
}

# Print "PID NAME CGROUP" for each agent process of account UID that runs
# outside agent-work.slice: a claude, codex or grok process, or any process in
# an agent manager's pty slice (orca_ptys_*.slice). PROC_ROOT is /proc, or a
# fixture tree in tests. Processes that exit while being read are skipped.
agent_processes_outside_slice() {
  local proc_root=$1 uid=$2 dir owner name cgroup argv0 argv1
  for dir in "$proc_root"/[0-9]*; do
    owner=$(awk '$1 == "Uid:" {print $2}' "$dir/status" 2>/dev/null) || continue
    [[ "$owner" == "$uid" ]] || continue
    cgroup=$(sed -n 1p "$dir/cgroup" 2>/dev/null) || continue
    case "$cgroup" in */agent-work.slice/*) continue ;; esac
    name=$(cat "$dir/comm" 2>/dev/null) || name=''
    argv0='' argv1=''
    { IFS= read -r -d '' argv0 && IFS= read -r -d '' argv1; } <"$dir/cmdline" 2>/dev/null || true
    case "$name:${argv0##*/}:${argv1##*/}" in
      claude:*|codex:*|grok*:*|*:claude:*|*:codex:*|*:grok*:*|*:*:claude|*:*:codex|*:*:grok*) ;;
      *) [[ "$cgroup" == */orca_ptys_* ]] || continue ;;
    esac
    printf '%s %s %s\n' "${dir##*/}" "${name:-${argv0##*/}}" "${cgroup#0::}"
  done
}

usage_mode() {
  cat <<'EOF'
Scripts are preview-only by default. Add --apply after reviewing every action.
No script accepts or writes credentials.
EOF
}

find_toolkit_python() {
  local candidate
  if [[ -n ${AWK_PYTHON:-} ]]; then
    "$AWK_PYTHON" -c 'import sys; raise SystemExit(sys.version_info < (3, 11))' || \
      die 'AWK_PYTHON must select Python 3.11 or newer for source/package tooling.'
    printf '%s\n' "$AWK_PYTHON"
    return
  fi
  for candidate in python3 /opt/homebrew/bin/python3 /usr/local/bin/python3; do
    command -v "$candidate" >/dev/null 2>&1 || continue
    if "$candidate" -c 'import sys; raise SystemExit(sys.version_info < (3, 11))' >/dev/null 2>&1; then
      printf '%s\n' "$candidate"
      return
    fi
  done
  die 'Python 3.11+ is required; complete the OS day-zero prerequisite or select AWK_PYTHON explicitly.'
}
