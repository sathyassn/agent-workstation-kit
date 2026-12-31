#!/usr/bin/env bash
# shellcheck disable=SC2034

set -Eeuo pipefail

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# Path is resolved from this script at runtime.
# shellcheck disable=SC1091
source "$script_dir/lib/common.sh"

# Plain assignment so caller environment cannot move system paths; tests set it
# after sourcing this file before calling main.
ACCOUNTS_HOST_ROOT=''

accounts_home_uid() {
  stat -c %u -- "$1" 2>/dev/null || stat -f %u -- "$1"
}

accounts_home_dev_ino() {
  stat -c '%d:%i' -- "$1" 2>/dev/null || stat -f '%d:%i' -- "$1"
}

# main runs the script. A test loads the file without running it and calls
# main with stand-ins for the commands that change the machine.
main() {
agent_account=''
humans=()
admins=()
operators=()
viewers=()
services=()

while (($#)); do
  case "$1" in
    --apply) APPLY_CHANGES=true; shift ;;
    --agent) agent_account=${2:?Missing agent account}; shift 2 ;;
    --human) humans+=("${2:?Missing human account}"); shift 2 ;;
    --admin) admins+=("${2:?Missing admin account}"); shift 2 ;;
    --operator) operators+=("${2:?Missing operator account}"); shift 2 ;;
    --viewer) viewers+=("${2:?Missing viewer account}"); shift 2 ;;
    --service) services+=("${2:?Missing service account}"); shift 2 ;;
    --replace-changed) KIT_REPLACE_CHANGED=true; shift ;;
    --help|-h)
      cat <<'EOF'
Usage: setup-accounts-linux.sh --agent agent-01 [--human USER] [--admin USER]
       [--operator USER] [--viewer USER] [--service svc-purpose]
       [--replace-changed] [--apply]

Preview is the default. The script never sets passwords or installs SSH keys.
The preview shows the old mode of each home that becomes private, and the
difference in the polkit rule. The apply keeps the old modes and a copy of a
replaced rule under /var/lib/agent-workstation-kit/backups/accounts/. It stops
at a polkit rule with content that the kit did not write, and does not print
that content; --replace-changed shows the difference and replaces the rule
after its copy is kept.
EOF
      exit 0
      ;;
    *) die "Unknown option: $1" ;;
  esac
done

[[ $(uname -s) == Linux ]] || die 'Linux only.'
[[ -n "$agent_account" ]] || die '--agent is required.'
validate_unix_name "$agent_account"
for account in "${humans[@]}" "${admins[@]}" "${operators[@]}" "${viewers[@]}" "${services[@]}"; do
  [[ -z "$account" ]] || validate_unix_name "$account"
  [[ -z "$account" || "$account" != "$agent_account" ]] || \
    die 'The agent account must not also be a human, admin, operator, or viewer.'
done
for human in "${humans[@]}"; do
  for admin in "${admins[@]}"; do
    [[ "$human" != "$admin" ]] || die "Daily human and administrator must be separate accounts: $human"
  done
done
# Inspect every existing interactive identity before creating groups or users.
for account in "$agent_account" "${humans[@]}" "${admins[@]}"; do
  if id "$account" >/dev/null 2>&1; then
    existing_uid=$(id -u "$account")
    if [[ ! "$existing_uid" =~ ^[0-9]+$ ]] || ((existing_uid < 1000)); then
      die "Refusing to reuse a system/root identity as an interactive account: $account"
    fi
  fi
done
for service in "${services[@]}"; do
  [[ "$service" == svc-* ]] || die 'Service identities must use svc-purpose.'
  for person in "${humans[@]}" "${admins[@]}"; do
    [[ "$service" != "$person" ]] || die 'Service identities must be separate from human/admin accounts.'
  done
  if id "$service" >/dev/null 2>&1; then
    service_shell=$(getent passwd "$service" | cut -d: -f7)
    [[ "$service_shell" == */nologin || "$service_shell" == */false ]] || die "Existing service $service has an interactive shell; preserve and review its purpose policy."
    if id -nG "$service" | tr ' ' '\n' | grep -Eq '^(sudo|admin|docker)$'; then die "Existing service $service has an administrative group; review separately."; fi
  fi
done
require_root_for_apply

operator_group="${agent_account}-operators"
viewer_group="${agent_account}-viewers"
validate_unix_name "$operator_group"
validate_unix_name "$viewer_group"

ensure_group() {
  local group=$1
  if getent group "$group" >/dev/null 2>&1; then
    log "Group exists: $group"
  else
    run groupadd --system "$group"
  fi
}

# account_exists_or_planned ACCOUNT succeeds when ACCOUNT exists or this run
# creates it.
account_exists_or_planned() {
  local wanted=$1 planned
  id "$wanted" >/dev/null 2>&1 && return 0
  for planned in "$agent_account" "${humans[@]}" "${admins[@]}" "${services[@]}"; do
    [[ "$planned" != "$wanted" ]] || return 0
  done
  return 1
}

ensure_user() {
  local account=$1 kind=$2
  if id "$account" >/dev/null 2>&1; then
    log "Account exists: $account"
    return
  fi
  case "$kind" in
    agent) run useradd --create-home --shell /bin/zsh "$account" ;;
    human) run useradd --create-home --shell /bin/zsh "$account" ;;
    admin) run useradd --create-home --shell /bin/zsh --groups sudo "$account" ;;
    service) run useradd --system --user-group --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin "$account" ;;
    *) die "Unknown account kind: $kind" ;;
  esac
  if [[ "$kind" == service ]]; then
    log "Non-interactive service identity created: $account. No password, SSH key or privileged grant was added."
  else
    warn "No password or SSH key was set for $account. Provision access separately."
  fi
}

# First every check. Nothing changes before all of them pass.
#
# An operator or viewer must exist, or be an account that this run creates.
for account in "${operators[@]}"; do
  account_exists_or_planned "$account" || die "Operator does not exist: $account. Nothing was changed."
done
for account in "${viewers[@]}"; do
  account_exists_or_planned "$account" || die "Viewer does not exist: $account. Nothing was changed."
done
# Interactive homes become private to their owner (mode 0700), so one account
# cannot read another's files, tokens or sign-ins. A home that is missing,
# symlinked, or owned by another UID is refused instead of followed. The old
# mode and directory identity are recorded here and verified again at chmod.
home_modes=()
recorded_home_accounts=()
recorded_home_paths=()
recorded_home_uids=()
recorded_home_dev_inos=()
recorded_home_old_modes=()
for account in "$agent_account" "${humans[@]}" "${admins[@]}"; do
  id "$account" >/dev/null 2>&1 || continue
  acct_uid=$(id -u "$account")
  home=$(getent passwd "$account" 2>/dev/null | cut -d: -f6) || home=''
  [[ -n "$home" ]] || home="/home/$account"
  if bad_parent=$(kit_parent_has_symlink "$home"); then
    die "Home of $account has a symlinked parent folder ($bad_parent): $home. Nothing was changed."
  fi
  [[ -d "$home" && ! -L "$home" ]] || die "Home of $account is missing or a symlink: $home. Nothing was changed."
  home_owner_uid=$(accounts_home_uid "$home")
  if [[ "$home_owner_uid" != "$acct_uid" ]]; then
    if [[ "$APPLY_CHANGES" == true ]]; then
      die "Home of $account ($home) is owned by uid $home_owner_uid, not $acct_uid. Nothing was changed."
    fi
    warn "Home of $account ($home) is owned by uid $home_owner_uid, not $acct_uid; apply will refuse to chmod it."
  fi
  old_mode=$(kit_file_mode "$home")
  home_dev_ino=$(accounts_home_dev_ino "$home")
  recorded_home_accounts+=("$account")
  recorded_home_paths+=("$home")
  recorded_home_uids+=("$acct_uid")
  recorded_home_dev_inos+=("$home_dev_ino")
  recorded_home_old_modes+=("$old_mode")
  if [[ "$old_mode" == 700 ]]; then
    log "Home of $account is already private (mode 0700): $home"
  else
    log "Home of $account changes from mode $old_mode to 0700: $home"
    home_modes+=("$home $old_mode")
  fi
done
# polkit refuses system actions (network, DNS, system units, packages, users,
# disks, power, time) to every agent-* account; other accounts keep the
# distribution defaults. Without polkit there is no such action to refuse.
polkit_rule="$script_dir/../config/polkit/10-agent-workstation-deny.rules"
polkit_dir="${ACCOUNTS_HOST_ROOT}/etc/polkit-1/rules.d"
polkit_target="${polkit_dir}/10-agent-workstation-deny.rules"
[[ -f "$polkit_rule" && ! -L "$polkit_rule" ]] || die "Missing polkit rule: $polkit_rule"
polkit_present=false
[[ ! -d "$polkit_dir" ]] || polkit_present=true
if [[ "$polkit_present" == true || "$APPLY_CHANGES" != true ]]; then
  kit_check_file "$polkit_target" "$polkit_rule" root root 0644 || die 'Nothing was changed.'
fi

# Persist rollback information (old home modes, home identities, prior group
# memberships, and planned account/group changes) before the very first account
# or group mutation.
if [[ "$APPLY_CHANGES" == true ]]; then
  kit_make_backup_dir accounts || die 'Cannot prepare backup folder. Nothing was changed.'
  rollback_tmp=$(mktemp "$KIT_BACKUP_DIR/.rollback-plan.XXXXXX") || die 'Cannot create rollback plan temp file.'
  rollback_groups=("$operator_group" "$viewer_group")
  if ((${#admins[@]} > 0)); then
    rollback_groups+=(sudo)
  fi
  declare -A seen_rollback_accounts=()
  declare -A rollback_user_groups=()
  rollback_accounts=()
  for account in "$agent_account" "${humans[@]}" "${admins[@]}" "${services[@]}" "${operators[@]}" "${viewers[@]}"; do
    [[ -n "$account" ]] || continue
    [[ -z "${seen_rollback_accounts[$account]:-}" ]] || continue
    seen_rollback_accounts[$account]=1
    rollback_accounts+=("$account")
    if id "$account" >/dev/null 2>&1; then
      acct_groups=$(id -nG "$account" | tr ' ' ',') || {
        rm -f -- "$rollback_tmp"
        die "Cannot read group memberships of $account. Nothing was changed."
      }
      rollback_user_groups[$account]=$acct_groups
    fi
  done
  {
    printf 'kind\tname\tdetail\n'
    for group in "${rollback_groups[@]}"; do
      if group_line=$(getent group "$group" 2>/dev/null); then
        group_members=$(cut -d: -f4 <<<"$group_line")
        printf 'group_existing\t%s\tmembers=%s\n' "$group" "${group_members:-}"
      else
        printf 'group_create\t%s\t-\n' "$group"
      fi
    done
    for account in "${rollback_accounts[@]}"; do
      if id "$account" >/dev/null 2>&1; then
        printf 'user_existing\t%s\tuid=%s groups=%s\n' "$account" "$(id -u "$account")" "${rollback_user_groups[$account]}"
      else
        printf 'user_create\t%s\t-\n' "$account"
      fi
    done
    for account in "${admins[@]}"; do
      [[ -n "$account" ]] || continue
      printf 'group_member_add\t%s\tgroup=sudo\n' "$account"
    done
    for account in "${operators[@]}"; do
      [[ -n "$account" ]] || continue
      printf 'group_member_add\t%s\tgroup=%s\n' "$account" "$operator_group"
    done
    for account in "${viewers[@]}"; do
      [[ -n "$account" ]] || continue
      printf 'group_member_add\t%s\tgroup=%s\n' "$account" "$viewer_group"
    done
    for idx in "${!recorded_home_accounts[@]}"; do
      printf 'home_before\t%s\tpath=%s uid=%s dev_ino=%s mode=%s\n' \
        "${recorded_home_accounts[$idx]}" "${recorded_home_paths[$idx]}" \
        "${recorded_home_uids[$idx]}" "${recorded_home_dev_inos[$idx]}" \
        "${recorded_home_old_modes[$idx]}"
    done
  } >"$rollback_tmp"
  if ! kit_fsync_file "$rollback_tmp" || ! mv -f -- "$rollback_tmp" "$KIT_BACKUP_DIR/rollback-plan.tsv"; then
    rm -f -- "$rollback_tmp"
    die 'Failed to persist rollback plan before account changes. Nothing was changed.'
  fi
  if ((${#home_modes[@]} > 0)); then
    modes_tmp=$(mktemp "$KIT_BACKUP_DIR/.home-modes.XXXXXX") || die 'Cannot create home-modes temp file.'
    printf '%s\n' "${home_modes[@]}" >"$modes_tmp"
    if ! kit_fsync_file "$modes_tmp" || ! mv -f -- "$modes_tmp" "$KIT_BACKUP_DIR/home-modes.txt"; then
      rm -f -- "$modes_tmp"
      die 'Failed to persist home modes before account changes. Nothing was changed.'
    fi
    log "KEPT the old modes of the homes in $KIT_BACKUP_DIR/home-modes.txt"
  fi
  kit_fsync_dir "$KIT_BACKUP_DIR" || die 'Failed to sync accounts backup folder. Nothing was changed.'
  log "KEPT the accounts rollback plan in $KIT_BACKUP_DIR/rollback-plan.tsv"
fi

ensure_group "$operator_group"
ensure_group "$viewer_group"
ensure_user "$agent_account" agent
for account in "${humans[@]}"; do ensure_user "$account" human; done
for account in "${admins[@]}"; do ensure_user "$account" admin; done
for account in "${services[@]}"; do ensure_user "$account" service; done
for account in "${admins[@]}"; do
  run usermod --append --groups sudo "$account"
done
for account in "$agent_account" "${humans[@]}" "${admins[@]}"; do
  home=$(getent passwd "$account" 2>/dev/null | cut -d: -f6) || home=''
  [[ -n "$home" ]] || home="/home/$account"
  if [[ "$APPLY_CHANGES" == true ]]; then
    acct_uid=$(id -u "$account")
    if bad_parent=$(kit_parent_has_symlink "$home"); then
      die "Home of $account has a symlinked parent folder ($bad_parent): $home"
    fi
    [[ -d "$home" && ! -L "$home" ]] || die "Home of $account is missing or a symlink: $home"
    home_owner_uid=$(accounts_home_uid "$home")
    [[ "$home_owner_uid" == "$acct_uid" ]] || \
      die "Home of $account ($home) is owned by uid $home_owner_uid, not $acct_uid; refusing to chmod."
    for idx in "${!recorded_home_accounts[@]}"; do
      if [[ "${recorded_home_accounts[$idx]}" == "$account" ]]; then
        [[ "$home" == "${recorded_home_paths[$idx]}" ]] || \
          die "Home path of $account changed from ${recorded_home_paths[$idx]} to $home before chmod."
        [[ "$acct_uid" == "${recorded_home_uids[$idx]}" ]] || \
          die "UID of $account changed from ${recorded_home_uids[$idx]} to $acct_uid before chmod."
        [[ "$(accounts_home_dev_ino "$home")" == "${recorded_home_dev_inos[$idx]}" ]] || \
          die "Home directory identity of $account ($home) changed before chmod."
        [[ "$(kit_file_mode "$home")" == "${recorded_home_old_modes[$idx]}" ]] || \
          die "Home mode of $account ($home) changed from ${recorded_home_old_modes[$idx]} before chmod."
        break
      fi
    done
  fi
  [[ ! -d "$home" || "$(kit_file_mode "$home")" != 700 ]] || continue
  run chmod 0700 "$home"
done
if [[ "$APPLY_CHANGES" == true ]]; then
  if [[ "$polkit_present" == true ]]; then
    kit_install_file accounts "$polkit_rule" "$polkit_target" root root 0644
  else
    warn 'polkit is not installed (no /etc/polkit-1/rules.d); no agent rule was written.'
  fi
fi
for account in "${operators[@]}"; do
  run usermod --append --groups "$operator_group" "$account"
done
for account in "${viewers[@]}"; do
  run usermod --append --groups "$viewer_group" "$account"
done

cat <<EOF

Review after apply:
- Provision human/admin SSH keys and approved authentication.
- Confirm $agent_account has no sudo membership.
- New accounts have no password until a human provisions one. For the shared
  desktop, set a long random local password through a secure prompt and store it
  in the approved vault; this script never creates, changes, or locks passwords.
- Configure sshd to deny direct remote login for $agent_account only after testing named-user access.
- Install agentctl for $agent_account.
- Configure NoMachine trusted users independently; trusted does not mean OS administrator.
EOF
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
