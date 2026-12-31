#!/usr/bin/env bash

set -Eeuo pipefail

case ${BASH_SOURCE[0]} in
  */*) source_dir=${BASH_SOURCE[0]%/*} ;;
  *) source_dir=. ;;
esac
script_dir=$(cd -- "$source_dir" && pwd -P)
repo_dir=$(cd -- "$script_dir/.." && pwd -P)

# This phase installs code that sudo will later execute as another account.
# Verify the privileged trust boundary before loading any repository helper.
requested_apply=false
for trust_arg in "$@"; do
  [[ "$trust_arg" == --apply ]] && requested_apply=true
done
if [[ "$requested_apply" == true && ${EUID:-$(/usr/bin/id -u)} -eq 0 ]]; then
  if [[ "$repo_dir" != /opt/agent-workstation-kit ]]; then
    printf '[agent-workstation] ERROR: Apply must run from /opt/agent-workstation-kit.\n' >&2
    exit 1
  fi
  for source_path in "$repo_dir" "$script_dir" "$script_dir/lib" \
    "$script_dir/lib/common.sh" "$repo_dir/agentctl" \
    "$repo_dir/agentctl/agentctl" "$repo_dir/agentctl/agentctl-session" \
    "$repo_dir/agentctl/agentctl-observe" "$repo_dir/agentctl/agentctl-policy"; do
    if [[ -L "$source_path" || ! -e "$source_path" ]]; then
      printf '[agent-workstation] ERROR: Missing or symlinked privileged source: %s\n' "$source_path" >&2
      exit 1
    fi
    owner=$(/usr/bin/stat -c '%U' -- "$source_path")
    mode=$(/usr/bin/stat -c '%a' -- "$source_path")
    if [[ "$owner" != root || $((8#$mode & 8#022)) -ne 0 ]]; then
      printf '[agent-workstation] ERROR: Privileged source must be root-owned and not group/world writable: %s\n' "$source_path" >&2
      exit 1
    fi
  done
fi
# Path is resolved from this script at runtime.
# shellcheck disable=SC1091
source "$script_dir/lib/common.sh"

# Plain assignments so caller environment cannot move system paths or trust
# owner; tests set them after sourcing this file before calling main.
AGENTCTL_HOST_ROOT=''
AGENTCTL_TRUSTED_UID=0

agentctl_stat_uid() {
  stat -c %u -- "$1" 2>/dev/null || stat -f %u -- "$1"
}

agentctl_stat_mode() {
  stat -c %a -- "$1" 2>/dev/null || stat -f %Lp -- "$1"
}

agentctl_check_dir_trust() {
  local dir=$1 bad_parent uid mode
  if bad_parent=$(kit_parent_has_symlink "$dir"); then
    warn "STOP $dir has a symbolic link in a parent folder ($bad_parent). Nothing was changed."
    return 1
  fi
  if [[ -L "$dir" ]]; then
    warn "STOP $dir is a symbolic link. Nothing was changed."
    return 1
  fi
  if [[ ! -e "$dir" ]]; then
    return 0
  fi
  if [[ ! -d "$dir" ]]; then
    warn "STOP $dir exists and is not a directory. Nothing was changed."
    return 1
  fi
  uid=$(agentctl_stat_uid "$dir")
  mode=$(agentctl_stat_mode "$dir")
  if [[ "$uid" != "$AGENTCTL_TRUSTED_UID" ]] || (( (8#$mode & 8#022) != 0 )); then
    warn "STOP $dir must be owned by uid $AGENTCTL_TRUSTED_UID and not group/world writable (found uid $uid, mode $mode). Nothing was changed."
    return 1
  fi
}

agentctl_check_existing_file_trust() {
  local dest=$1 expected_mode=$2 uid mode
  [[ -f "$dest" && ! -L "$dest" ]] || return 0
  uid=$(agentctl_stat_uid "$dest")
  mode=$(agentctl_stat_mode "$dest")
  if [[ "$uid" != "$AGENTCTL_TRUSTED_UID" ]] || \
     (( (8#$mode & 8#022) != 0 )) || \
     (( (8#$mode & 8#6000) != 0 )); then
    warn "STOP $dest has unsafe owner or permissions (uid $uid, mode $mode; expected uid $AGENTCTL_TRUSTED_UID, mode $expected_mode). Nothing was changed."
    return 1
  fi
  if [[ "$expected_mode" == 0440 ]] && (( (8#$mode & 8#227) != 0 )); then
    warn "STOP $dest has unsafe sudoers permissions (mode $mode; expected $expected_mode). Nothing was changed."
    return 1
  fi
  if [[ "$expected_mode" == 0755 ]] && (( (8#$mode & 8#100) == 0 )); then
    warn "STOP $dest is not executable by owner (mode $mode; expected $expected_mode). Nothing was changed."
    return 1
  fi
}

# main runs the script. A test loads the file without running it and calls
# main with stand-ins for the commands that change the machine.
main() {
agent_account=''
target=''

while (($#)); do
  case "$1" in
    --apply) APPLY_CHANGES=true; shift ;;
    --agent) agent_account=${2:?Missing agent account}; shift 2 ;;
    --target) target=${2:?Missing target alias}; shift 2 ;;
    --replace-changed) KIT_REPLACE_CHANGED=true; shift ;;
    --help|-h)
      cat <<'EOF'
Usage: install-agentctl-linux.sh --agent agent-01 --target acme-ws-001
       [--replace-changed] [--apply]

Preview is the default. It shows the difference for each file that the kit
wrote. The apply keeps a copy of each file that it replaces, under
/var/lib/agent-workstation-kit/backups/agentctl/. It stops at a file with
content that the kit did not write, and never prints that content;
--replace-changed replaces such a file after its copy is kept.
EOF
      exit 0
      ;;
    *) die "Unknown option: $1" ;;
  esac
done

[[ $(uname -s) == Linux ]] || die 'Linux only.'
[[ -n "$agent_account" && -n "$target" ]] || die '--agent and --target are required.'
validate_unix_name "$agent_account"
validate_session_name "$target"
id "$agent_account" >/dev/null 2>&1 || die "Agent account does not exist: $agent_account"
require_root_for_apply

operator_group="${agent_account}-operators"
viewer_group="${agent_account}-viewers"
getent group "$operator_group" >/dev/null 2>&1 || die "Missing group: $operator_group"
getent group "$viewer_group" >/dev/null 2>&1 || die "Missing group: $viewer_group"

if [[ "$APPLY_CHANGES" == true ]]; then
  log 'Verified the root-owned /opt staging tree before loading repository helpers.'
else
  log 'Would require /opt/agent-workstation-kit and verify privileged sources before loading repository helpers.'
fi

# Sessions entered through agentctl run in their own pseudo-terminal, so a
# process left behind cannot keep or type into the operator's terminal.
# sudo-rs uses a pty by default and always resets the environment, and its
# sudoers grammar has no env_delete; the original sudo needs both written.
sudoers_defaults="Defaults>$agent_account use_pty"
if sudo_version=$(sudo --version 2>/dev/null) && [[ "$sudo_version" != sudo-rs* ]]; then
  sudoers_defaults+=$'\n'"Defaults>$agent_account env_delete+=\"DISPLAY XAUTHORITY KRB5CCNAME\""
fi
sudoers_rules="$sudoers_defaults
%$operator_group ALL=($agent_account) NOPASSWD: /usr/local/libexec/agentctl-session *
%$operator_group ALL=($agent_account) NOPASSWD: /usr/local/libexec/agentctl-observe *
%$viewer_group ALL=($agent_account) NOPASSWD: /usr/local/libexec/agentctl-observe *"

log "Install agentctl for $agent_account as target $target"
agentctl_work=$(mktemp -d)
agentctl_staged_files=()
agentctl_published=()
agentctl_published_ids=()
agentctl_publish_in_progress=false
rollback_published() {
  local ridx rdest ract rback rsha rid rdir rtmp
  agentctl_publish_in_progress=false
  for ((ridx = ${#agentctl_files[@]} - 1; ridx >= 0; ridx--)); do
    [[ "${agentctl_published[$ridx]:-false}" == true ]] || continue
    IFS='|' read -r rdest _ _ <<<"${agentctl_files[$ridx]}"
    ract=${agentctl_actions[$ridx]}
    rback=${agentctl_backups[$ridx]}
    rsha=${agentctl_staged_hashes[$ridx]}
    rid=${agentctl_published_ids[$ridx]:-}
    if [[ ! -f "$rdest" || -L "$rdest" ]] || \
       [[ -n "$rid" && "$(kit_file_identity "$rdest" 2>/dev/null || printf '')" != "$rid" ]] || \
       [[ "$(kit_sha256 "$rdest" 2>/dev/null || printf '')" != "$rsha" ]]; then
      warn "Keeping $rdest during rollback because it no longer matches what this run published."
      continue
    fi
    rdir=$(dirname -- "$rdest")
    if [[ "$ract" == create ]]; then
      rm -f -- "$rdest" || warn "Could not remove newly created $rdest during rollback."
    elif [[ "$ract" == replace && -f "$rback" ]]; then
      rtmp=$(mktemp "$rdir/.kit-restore.XXXXXX" 2>/dev/null || printf '')
      if [[ -z "$rtmp" ]] || ! cp -p -- "$rback" "$rtmp" || ! kit_fsync_file "$rtmp"; then
        [[ -z "$rtmp" ]] || rm -f -- "$rtmp"
        warn "Could not stage restore of $rdest from $rback during rollback."
      elif [[ ! -f "$rdest" || -L "$rdest" ]] || \
           [[ -n "$rid" && "$(kit_file_identity "$rdest" 2>/dev/null || printf '')" != "$rid" ]] || \
           [[ "$(kit_sha256 "$rdest" 2>/dev/null || printf '')" != "$rsha" ]]; then
        rm -f -- "$rtmp"
        warn "Keeping $rdest during rollback because it changed before restore rename."
      elif ! mv -f -- "$rtmp" "$rdest"; then
        rm -f -- "$rtmp"
        warn "Could not atomically restore $rdest from $rback during rollback."
      fi
    fi
    kit_fsync_dir "$rdir" >/dev/null 2>&1 || true
  done
}
agentctl_cleanup() {
  local exit_status=$? st_file
  trap - EXIT
  set +e
  if ((exit_status != 0)) && [[ "$agentctl_publish_in_progress" == true ]]; then
    rollback_published
  fi
  for st_file in "${agentctl_staged_files[@]+"${agentctl_staged_files[@]}"}"; do
    [[ -z "$st_file" || ! -e "$st_file" ]] || rm -f -- "$st_file"
  done
  rm -rf -- "$agentctl_work"
  exit "$exit_status"
}
trap agentctl_cleanup EXIT
cat >"$agentctl_work/target.conf" <<EOF
AGENTCTL_TARGET='$target'
AGENTCTL_ACCOUNT='$agent_account'
AGENTCTL_OPERATOR_GROUP='$operator_group'
AGENTCTL_VIEWER_GROUP='$viewer_group'
EOF
printf '%s\n' "$sudoers_rules" >"$agentctl_work/sudoers"
# Each entry: target, the file with the new content, mode.
agentctl_files=(
  "${AGENTCTL_HOST_ROOT}/usr/local/bin/agentctl|$repo_dir/agentctl/agentctl|0755"
  "${AGENTCTL_HOST_ROOT}/usr/local/libexec/agentctl-session|$repo_dir/agentctl/agentctl-session|0755"
  "${AGENTCTL_HOST_ROOT}/usr/local/libexec/agentctl-observe|$repo_dir/agentctl/agentctl-observe|0755"
  "${AGENTCTL_HOST_ROOT}/usr/local/libexec/agentctl-policy|$repo_dir/agentctl/agentctl-policy|0644"
  "${AGENTCTL_HOST_ROOT}/etc/agentctl/target.conf|$agentctl_work/target.conf|0644"
  "${AGENTCTL_HOST_ROOT}/etc/sudoers.d/60-agentctl-$agent_account|$agentctl_work/sudoers|0440"
)
agentctl_dirs=(
  "${AGENTCTL_HOST_ROOT}/usr/local/bin"
  "${AGENTCTL_HOST_ROOT}/usr/local/libexec"
  "${AGENTCTL_HOST_ROOT}/etc/agentctl"
  "${AGENTCTL_HOST_ROOT}/etc/sudoers.d"
)

# One lock for the whole installation: a second run stops before its first
# check, so it never decides on files that the first run is still writing.
# The shell holds the lock file open on descriptor 8 until it exits; Python
# only takes the lock on that descriptor, so no flock command is needed.
agentctl_take_lock() {
  local lock_dir lock_file
  lock_dir=$(dirname -- "$KIT_RECORD_ROOT")
  kit_mkdir_private_if_missing "$lock_dir"
  lock_file="$lock_dir/agentctl.lock"
  [[ ! -L "$lock_file" ]] || die "$lock_file is a link; review it by hand. Nothing was changed."
  [[ ! -e "$lock_file" || -f "$lock_file" ]] || die "$lock_file is not a regular file; review it by hand. Nothing was changed."
  exec 8>>"$lock_file" || die "Cannot open $lock_file. Nothing was changed."
  "${KIT_PYTHON[@]}" -c 'import fcntl, sys
try:
    fcntl.flock(8, fcntl.LOCK_EX | fcntl.LOCK_NB)
except BlockingIOError:
    sys.exit(1)' ||
    die "Another run of install-agentctl-linux.sh holds $lock_file. Wait for it to finish, then run again. Nothing was changed."
}
if [[ "$APPLY_CHANGES" == true ]]; then
  agentctl_take_lock
fi

# First every check. Nothing changes before all of them pass.
agentctl_checks_failed=false
for dir in "${agentctl_dirs[@]}"; do
  agentctl_check_dir_trust "$dir" || agentctl_checks_failed=true
done
for entry in "${agentctl_files[@]}"; do
  IFS='|' read -r dest new mode <<<"$entry"
  kit_check_file "$dest" "$new" root root "$mode" || agentctl_checks_failed=true
  agentctl_check_existing_file_trust "$dest" "$mode" || agentctl_checks_failed=true
done
# A refused file is not read again, and no value from the file is printed.
if [[ "$agentctl_checks_failed" == false && "$KIT_REPLACE_CHANGED" != true ]] && \
   [[ -n "$(agentctl_config_other_account "${AGENTCTL_HOST_ROOT}/etc/agentctl/target.conf" "$agent_account")" ]]; then
  warn "STOP ${AGENTCTL_HOST_ROOT}/etc/agentctl/target.conf serves another agent account. agentctl serves one account per machine; replacing it would stop agentctl for that account. Run again with --replace-changed to replace it after a copy is kept."
  agentctl_checks_failed=true
fi
if [[ "$APPLY_CHANGES" == true ]] && ! visudo -cf "$agentctl_work/sudoers" >/dev/null; then
  die 'The new sudoers rules do not pass visudo. Nothing was changed.'
fi
[[ "$agentctl_checks_failed" == false ]] || die 'Nothing was changed.'

kit_ensure_dir "${AGENTCTL_HOST_ROOT}/etc/agentctl" root root 0755
kit_ensure_dir "${AGENTCTL_HOST_ROOT}/usr/local/libexec" root root 0755
if [[ "$APPLY_CHANGES" == true ]]; then
  for dir in "${agentctl_dirs[@]}"; do
    agentctl_check_dir_trust "$dir" || die 'Nothing was changed.'
  done

  # Phase 1: check, back up, and stage every file before publishing any target.
  agentctl_actions=()
  agentctl_before_hashes=()
  agentctl_before_ids=()
  agentctl_backups=()
  agentctl_staged_hashes=()
  agentctl_published=()
  agentctl_manifest_lines=()
  agentctl_any_change=false

  for idx in "${!agentctl_files[@]}"; do
    IFS='|' read -r dest new mode <<<"${agentctl_files[$idx]}"
    agentctl_check_existing_file_trust "$dest" "$mode" || die "Unsafe permissions on $dest. Nothing was published."
    state=$(kit_file_state "$dest" "$new")
    case "$state" in
      unsafe_parent|link|nonregular|unreadable)
        die "STOP $dest is in unsafe state ($state). Nothing was published."
        ;;
      other)
        [[ "$KIT_REPLACE_CHANGED" == true ]] || \
          die "STOP $dest has content that the kit did not write. Nothing was published."
        ;;
      same)
        # The right content with a wrong owner or mode is installed again.
        kit_file_has_access "$dest" root root "$mode" || state=kit
        ;;
      absent|kit) ;;
    esac

    agentctl_published[idx]=false
    if [[ "$state" == same ]]; then
      agentctl_actions[idx]=same
      agentctl_before_hashes[idx]=$(kit_sha256 "$new")
      agentctl_before_ids[idx]=''
      agentctl_backups[idx]='-'
      agentctl_staged_files[idx]=''
      agentctl_staged_hashes[idx]=${agentctl_before_hashes[$idx]}
      agentctl_manifest_lines+=("$(printf '%s\tsame\t-\t%s\t%s' "$dest" "${agentctl_before_hashes[$idx]}" "${agentctl_staged_hashes[$idx]}")")
      continue
    fi

    agentctl_any_change=true
    if [[ "$state" == absent ]]; then
      agentctl_actions[idx]=create
      agentctl_before_hashes[idx]='-'
      agentctl_before_ids[idx]=''
      agentctl_backups[idx]='-'
    else
      agentctl_actions[idx]=replace
      agentctl_before_ids[idx]=$(kit_file_identity "$dest") || die "Cannot inspect $dest. Nothing was published."
      agentctl_before_hashes[idx]=$(kit_sha256 "$dest") || die "Cannot read $dest. Nothing was published."
      kit_keep_copy agentctl "$dest" || die "Failed to keep a copy of $dest. Nothing was published."
      agentctl_backups[idx]="$KIT_BACKUP_DIR$dest"
    fi

    parent=$(dirname -- "$dest")
    staged=$(mktemp "$parent/.kit-stage.XXXXXX") || die "Cannot create staging file in $parent. Nothing was published."
    agentctl_staged_files[idx]=$staged
    if ! install -o root -g root -m "$mode" -- "$new" "$staged"; then
      die "Failed to stage $dest. Nothing was published."
    fi
    if ! kit_fsync_file "$staged"; then
      die "Failed to sync staged file for $dest. Nothing was published."
    fi
    agentctl_staged_hashes[idx]=$(kit_sha256 "$staged")
    agentctl_manifest_lines+=("$(printf '%s\t%s\t%s\t%s\t%s' "$dest" "${agentctl_actions[$idx]}" "${agentctl_backups[$idx]}" "${agentctl_before_hashes[$idx]}" "${agentctl_staged_hashes[$idx]}")")
  done

  # Persist and sync the recovery record before the first target is published.
  recovery_manifest=''
  if [[ "$agentctl_any_change" == true ]]; then
    kit_make_backup_dir agentctl || die 'Cannot prepare backup folder for recovery record. Nothing was published.'
    recovery_manifest="$KIT_BACKUP_DIR/recovery-manifest.tsv"
    manifest_tmp=$(mktemp "$KIT_BACKUP_DIR/.manifest.XXXXXX") || die 'Cannot create recovery manifest temp file.'
    {
      printf 'dest\taction\tbackup\tbefore_sha256\tstaged_sha256\n'
      printf '%s\n' "${agentctl_manifest_lines[@]}"
    } >"$manifest_tmp"
    if ! kit_fsync_file "$manifest_tmp" || ! mv -f -- "$manifest_tmp" "$recovery_manifest" || ! kit_fsync_dir "$KIT_BACKUP_DIR"; then
      rm -f -- "$manifest_tmp"
      die 'Failed to persist agentctl recovery record. Nothing was published.'
    fi
    log "KEPT agentctl recovery record at $recovery_manifest"
  fi

  # Phase 2: recheck every target right before publishing, then publish the set.
  for idx in "${!agentctl_files[@]}"; do
    IFS='|' read -r dest new _mode <<<"${agentctl_files[$idx]}"
    case "${agentctl_actions[$idx]}" in
      same) ;;
      create)
        if [[ -e "$dest" || -L "$dest" ]]; then
          die "STOP $dest appeared before publication. Nothing was published."
        fi
        ;;
      replace)
        if [[ ! -f "$dest" || -L "$dest" ]] || \
           [[ "$(kit_file_identity "$dest" 2>/dev/null || printf '')" != "${agentctl_before_ids[$idx]}" ]] || \
           [[ "$(kit_sha256 "$dest" 2>/dev/null || printf '')" != "${agentctl_before_hashes[$idx]}" ]]; then
          die "STOP $dest changed after staging. Nothing was published."
        fi
        ;;
    esac
  done

  agentctl_publish_in_progress=true
  for idx in "${!agentctl_files[@]}"; do
    IFS='|' read -r dest _ _ <<<"${agentctl_files[$idx]}"
    case "${agentctl_actions[$idx]}" in
      same)
        kit_record_written "$dest" "${agentctl_staged_hashes[$idx]}"
        ;;
      create)
        staged=${agentctl_staged_files[$idx]}
        if ! ln -- "$staged" "$dest" 2>/dev/null; then
          die "Failed to publish new $dest (recovery record: ${recovery_manifest:-none})."
        fi
        rm -f -- "$staged"
        agentctl_staged_files[idx]=''
        agentctl_published[idx]=true
        agentctl_published_ids[idx]=$(kit_file_identity "$dest" 2>/dev/null || printf '')
        kit_fsync_dir "$(dirname -- "$dest")" || die "Failed to sync folder for $dest (recovery record: ${recovery_manifest:-none})."
        kit_record_written "$dest" "${agentctl_staged_hashes[$idx]}"
        ;;
      replace)
        staged=${agentctl_staged_files[$idx]}
        # Compare this destination again directly before its own rename: the
        # files published before it took time.
        if [[ ! -f "$dest" || -L "$dest" ]] || \
           [[ "$(kit_file_identity "$dest" 2>/dev/null || printf '')" != "${agentctl_before_ids[$idx]}" ]] || \
           [[ "$(kit_sha256 "$dest" 2>/dev/null || printf '')" != "${agentctl_before_hashes[$idx]}" ]]; then
          die "STOP $dest changed after staging; it was left as it is (recovery record: ${recovery_manifest:-none})."
        fi
        if ! mv -f -- "$staged" "$dest"; then
          die "Failed to replace $dest (recovery record: ${recovery_manifest:-none})."
        fi
        agentctl_staged_files[idx]=''
        agentctl_published[idx]=true
        agentctl_published_ids[idx]=$(kit_file_identity "$dest" 2>/dev/null || printf '')
        kit_fsync_dir "$(dirname -- "$dest")" || die "Failed to sync folder for $dest (recovery record: ${recovery_manifest:-none})."
        kit_record_written "$dest" "${agentctl_staged_hashes[$idx]}"
        ;;
    esac
  done
  agentctl_publish_in_progress=false
  log 'Installed and validated agentctl configuration.'
else
  cat <<EOF
Would write /etc/agentctl/target.conf:
  AGENTCTL_TARGET='$target'
  AGENTCTL_ACCOUNT='$agent_account'
  AGENTCTL_OPERATOR_GROUP='$operator_group'
  AGENTCTL_VIEWER_GROUP='$viewer_group'

Would write /etc/sudoers.d/60-agentctl-$agent_account:
EOF
  printf '  %s\n' "${sudoers_rules//$'\n'/$'\n'  }"
fi

cat <<EOF

Validate from an authorized named-user shell:
  agentctl list
  agentctl status $target
  agentctl start $target smoke shell
  agentctl attach $target smoke
  agentctl detach
  agentctl stop $target smoke
EOF
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
