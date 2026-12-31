#!/usr/bin/env bash

set -Eeuo pipefail

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck disable=SC1091
source "$script_dir/lib/common.sh"

# Plain assignment so caller environment cannot move system paths; tests set it
# after sourcing this file before calling main.
KIT_HOST_ROOT=''

# main runs the script. A test loads the file without running it and calls
# main with stand-ins for the commands that change the machine.
main() {
agent_account=''
nomachine_port=4000
recovery_confirmed=false
connection_context=''
ssh_source_ip=''
ssh_users=()

while (($#)); do
  case "$1" in
    --apply) APPLY_CHANGES=true; shift ;;
    --agent) agent_account=${2:?Missing agent account}; shift 2 ;;
    --ssh-user) ssh_users+=("${2:?Missing SSH user}"); shift 2 ;;
    --nomachine-port) nomachine_port=${2:?Missing port}; shift 2 ;;
    --confirm-recovery-tested) recovery_confirmed=true; shift ;;
    --connection-context) connection_context=${2:?Missing connection context}; shift 2 ;;
    --ssh-source-ip) ssh_source_ip=${2:?Missing SSH source IP}; shift 2 ;;
    --help|-h)
      cat <<'EOF'
Usage: harden-remote-access-linux.sh --agent agent-01 --ssh-user USER
       [--ssh-user USER ...] [--nomachine-port 4000]
       [--confirm-recovery-tested]
       [--connection-context local-console]
       [--connection-context tailscale-ssh --ssh-source-ip ADDRESS]
       [--apply]

Preview is the default. Apply requires a tested console/KVM recovery path,
active Tailscale, an explicit connection context, and a usable SSH public key
for every named SSH user. For a remote apply, capture the SSH peer address in
the named-user shell before invoking sudo and pass it with --ssh-source-ip.
EOF
      exit 0
      ;;
    *) die "Unknown option: $1" ;;
  esac
done

[[ $(uname -s) == Linux ]] || die 'Linux only.'
[[ -n "$agent_account" ]] || die '--agent is required.'
((${#ssh_users[@]} > 0)) || die 'at least one --ssh-user is required.'
validate_unix_name "$agent_account"
[[ "$nomachine_port" =~ ^[0-9]+$ ]] || die 'NoMachine port must be numeric.'
((nomachine_port >= 1 && nomachine_port <= 65535)) || die 'NoMachine port is out of range.'
declare -A seen_ssh_users=()
for account in "${ssh_users[@]}"; do
  validate_unix_name "$account"
  [[ "$account" != "$agent_account" ]] || \
    die 'the agent account must never be included in the direct SSH allowlist.'
  [[ -z "${seen_ssh_users[$account]:-}" ]] || die "Duplicate SSH user: $account"
  seen_ssh_users[$account]=1
done
# Write a canonical order so equivalent profiles produce the same drop-in.
mapfile -t ssh_users < <(printf '%s\n' "${ssh_users[@]}" | LC_ALL=C sort)
require_root_for_apply

dropin="${KIT_HOST_ROOT}/etc/ssh/sshd_config.d/00-agent-workstation.conf"
legacy_dropin="${KIT_HOST_ROOT}/etc/ssh/sshd_config.d/00-agent-fleet.conf"
older_legacy_dropin="${KIT_HOST_ROOT}/etc/ssh/sshd_config.d/60-agent-fleet.conf"
ufw_default_file="${KIT_HOST_ROOT}/etc/default/ufw"
ufw_files=(
  "${KIT_HOST_ROOT}/etc/default/ufw"
  "${KIT_HOST_ROOT}/etc/ufw/user.rules"
  "${KIT_HOST_ROOT}/etc/ufw/user6.rules"
)
ufw_orig_hashes=('' '' '')
ufw_expected_hashes=('' '' '')
ufw_external_edits=(false false false)
dropin_created=false
dropin_installed_sha=''
dropin_installed_id=''
tmp=''
ufw_backup_dir=''
ufw_snapshot_dir=''
ufw_touched=false
ufw_enable_ran=false
ufw_was_active=''
ssh_guard="${KIT_HOST_ROOT}/etc/agent-workstation-kit/ssh-install-guard.json"
ssh_guard_released=false
ssh_service_touched=false
ssh_socket_enabled_before=''
ssh_socket_active_before=''
ssh_service_enabled_before=''
ssh_service_active_before=''

# Verify that the diff between BEFORE and AFTER for ufw_files[IDX] matches the
# exact change expected from the given UFW command. Any edit to an unrelated
# file or any unexpected line is treated as an external edit.
ufw_change_is_expected() {
  local idx=$1 before_file=$2 after_file=$3
  shift 3
  local line body expected_key='' expected_val='' rule_port='' rule_proto=''
  local key_re='' val_re='' tuple_re='' rule_re='' blank_re='^[[:space:]]*$'
  case "${1:-}:${2:-}:${3:-}:${4:-}" in
    ufw:default:deny:incoming)
      ((idx == 0)) || return 1
      expected_key='DEFAULT_INPUT_POLICY'
      expected_val='DROP'
      ;;
    ufw:default:allow:outgoing)
      ((idx == 0)) || return 1
      expected_key='DEFAULT_OUTPUT_POLICY'
      expected_val='ACCEPT'
      ;;
    ufw:default:deny:routed)
      ((idx == 0)) || return 1
      expected_key='DEFAULT_FORWARD_POLICY'
      expected_val='DROP'
      ;;
    ufw:allow:in:on)
      ((idx == 1 || idx == 2)) || return 1
      [[ "${5:-}" == tailscale0 && "${6:-}" == to && "${7:-}" == any && "${8:-}" == port && "${10:-}" == proto ]] || return 1
      rule_port=${9:-}
      rule_proto=${11:-}
      ;;
    ufw:--force:enable:*)
      return 1
      ;;
    *)
      return 1
      ;;
  esac

  if [[ -n "$expected_key" ]]; then
    key_re="^[[:space:]]*${expected_key}="
    val_re="^[[:space:]]*${expected_key}=\"?${expected_val}\"?[[:space:]]*$"
  else
    tuple_re="^### tuple ### allow ${rule_proto} ${rule_port} (0\\.0\\.0\\.0/0|::/0) any (0\\.0\\.0\\.0/0|::/0) in_tailscale0( comment=[0-9a-fA-F]+)?$"
    rule_re="^-A ufw6?-user-input -i tailscale0 -p ${rule_proto} --dport ${rule_port} -j ACCEPT( -m comment --comment '.*')?$"
  fi

  while IFS= read -r line; do
    case "$line" in
      '--- '*|'+++ '*|'@@ '*|' '*|\\*) continue ;;
    esac
    body=${line#?}
    if [[ -n "$expected_key" ]]; then
      if [[ "$line" == -* ]]; then
        [[ "$body" =~ $key_re ]] || return 1
      elif [[ "$line" == +* ]]; then
        [[ "$body" =~ $val_re ]] || return 1
      fi
    else
      if [[ "$body" =~ $blank_re ]]; then
        continue
      fi
      if [[ "$body" =~ $tuple_re ]]; then
        continue
      fi
      if [[ "$body" =~ $rule_re ]]; then
        continue
      fi
      return 1
    fi
  done < <(diff -u -- "$before_file" "$after_file" || true)
  return 0
}

apply_ufw_cmd() {
  local idx path current_hash after_hash snap_file rc=0 unexpected_edit=false
  [[ -n "$ufw_snapshot_dir" ]] || ufw_snapshot_dir=$(mktemp -d) || die 'Cannot create UFW snapshot temp folder.'
  for idx in "${!ufw_files[@]}"; do
    path=${ufw_files[$idx]}
    if [[ -n "${ufw_expected_hashes[$idx]:-}" ]]; then
      if [[ -L "$path" || ! -f "$path" || ! -r "$path" ]]; then
        ufw_external_edits[idx]=true
        die "$path changed unexpectedly before: $*"
      fi
      current_hash=$(kit_sha256 "$path")
      if [[ "$current_hash" != "${ufw_expected_hashes[$idx]}" ]]; then
        ufw_external_edits[idx]=true
        die "$path changed outside this run before: $*"
      fi
      snap_file="$ufw_snapshot_dir/before-$idx"
      cp -- "$path" "$snap_file" || die "Cannot snapshot $path before: $*"
    fi
  done
  [[ "$*" != 'ufw --force enable' ]] || ufw_enable_ran=true
  "$@" || rc=$?
  for idx in "${!ufw_files[@]}"; do
    path=${ufw_files[$idx]}
    if [[ -n "${ufw_expected_hashes[$idx]:-}" ]]; then
      if [[ -L "$path" || ! -f "$path" || ! -r "$path" ]]; then
        ufw_external_edits[idx]=true
        unexpected_edit=true
        continue
      fi
      after_hash=$(kit_sha256 "$path")
      if [[ "$after_hash" != "${ufw_expected_hashes[$idx]}" ]]; then
        snap_file="$ufw_snapshot_dir/before-$idx"
        if ufw_change_is_expected "$idx" "$snap_file" "$path" "$@"; then
          ufw_expected_hashes[idx]=$after_hash
        else
          ufw_external_edits[idx]=true
          unexpected_edit=true
        fi
      fi
    elif [[ -e "$path" || -L "$path" ]]; then
      ufw_external_edits[idx]=true
      unexpected_edit=true
    fi
  done
  [[ "$unexpected_edit" == false ]] || die "Unexpected UFW file edit detected during: $*"
  ((rc == 0)) || die "UFW command failed: $*"
}

cleanup() {
  local exit_status=$? restoration_failed=false restored_any=false skipped_edit=false
  local idx path backup expected orig current_hash restore_dir restore_tmp
  trap - EXIT
  set +e
  if ((exit_status != 0)) && [[ "$ssh_guard_released" == true ]]; then
    if ! systemctl stop ssh.socket ssh.service || ! systemctl mask ssh.service ssh.socket; then
      # Keep the restrictive firewall if a newly unmasked service cannot be
      # safely returned to the guarded state. Recovery must inspect it.
      ufw_touched=false
      warn 'Could not rearm the fresh-install SSH guard; keeping the restrictive firewall. Use the recovery console.'
    fi
  fi
  if ((exit_status != 0)) && [[ "$ufw_touched" == true && -n "$ufw_backup_dir" ]]; then
    for idx in "${!ufw_files[@]}"; do
      path=${ufw_files[$idx]}
      backup="$ufw_backup_dir${path}"
      expected=${ufw_expected_hashes[$idx]:-}
      orig=${ufw_orig_hashes[$idx]:-}
      [[ -r "$backup" ]] || continue
      if [[ "${ufw_external_edits[$idx]:-false}" == true ]]; then
        warn "Keeping $path because it changed outside this run; pre-change copy stays at $backup."
        skipped_edit=true
        continue
      fi
      if [[ -L "$path" || ! -f "$path" || ! -r "$path" ]]; then
        warn "Keeping $path because it is no longer a readable regular file; pre-change copy stays at $backup."
        skipped_edit=true
        continue
      fi
      current_hash=$(kit_sha256 "$path" 2>/dev/null || printf '')
      if [[ -n "$orig" && "$current_hash" == "$orig" ]]; then
        continue
      fi
      if [[ -z "$expected" || "$current_hash" != "$expected" ]]; then
        warn "Keeping $path because it changed after the kit wrote it; pre-change copy stays at $backup."
        skipped_edit=true
        continue
      fi
      restore_dir=$(dirname -- "$path")
      restore_tmp=$(mktemp "$restore_dir/.ufw-restore.XXXXXX" 2>/dev/null || printf '')
      if [[ -z "$restore_tmp" ]] || ! cp -p -- "$backup" "$restore_tmp" || ! kit_fsync_file "$restore_tmp"; then
        [[ -z "$restore_tmp" ]] || rm -f -- "$restore_tmp"
        restoration_failed=true
      elif [[ -L "$path" || ! -f "$path" || ! -r "$path" ]] || \
           [[ "$(kit_sha256 "$path" 2>/dev/null || printf '')" != "$expected" ]]; then
        rm -f -- "$restore_tmp"
        warn "Keeping $path because it changed before restore rename; pre-change copy stays at $backup."
        skipped_edit=true
      elif ! mv -f -- "$restore_tmp" "$path"; then
        rm -f -- "$restore_tmp"
        restoration_failed=true
      else
        kit_fsync_dir "$restore_dir" >/dev/null 2>&1 || true
        restored_any=true
      fi
    done
    if [[ "$ufw_was_active" == true ]]; then
      ufw --force reload >/dev/null 2>&1 || true
    elif [[ "$ufw_was_active" == false ]]; then
      # A firewall that this run did not enable is active through someone else.
      [[ "$ufw_enable_ran" != true ]] || ufw --force disable >/dev/null 2>&1 || true
    else
      warn 'Original UFW active state was unknown; leaving UFW enable state unchanged.'
    fi
    if [[ "$skipped_edit" == true ]]; then
      warn 'Kept UFW files that changed after the kit wrote them; verify firewall state from the recovery console.'
    elif [[ "$restored_any" == true ]]; then
      warn 'Restored the pre-change UFW files after a failed apply; verify connectivity from the recovery console.'
    fi
    [[ "$restoration_failed" == false ]] || \
      warn 'At least one UFW file could not be restored; use the recovery console before closing this session.'
  fi
  if ((exit_status != 0)) && [[ "$ssh_service_touched" == true && "$ssh_guard_released" != true ]]; then
    if [[ "$ssh_socket_active_before" == inactive ]]; then
      systemctl stop ssh.socket >/dev/null 2>&1 || true
    fi
    if [[ "$ssh_socket_enabled_before" == disabled ]]; then
      systemctl disable ssh.socket >/dev/null 2>&1 || true
    fi
    if [[ "$ssh_service_active_before" == inactive ]]; then
      systemctl stop ssh.service >/dev/null 2>&1 || true
    fi
    if [[ "$ssh_service_enabled_before" == disabled ]]; then
      systemctl disable ssh.service >/dev/null 2>&1 || true
    fi
    warn "Restored OpenSSH service state from pre-change record in ${ufw_backup_dir}/ssh-service-state.txt."
  fi
  if [[ "$dropin_created" == true ]]; then
    if [[ -f "$dropin" && ! -L "$dropin" ]] && \
       [[ -n "$dropin_installed_id" && "$(kit_file_identity "$dropin" 2>/dev/null || printf '')" == "$dropin_installed_id" ]] && \
       [[ -n "$dropin_installed_sha" && "$(kit_sha256 "$dropin" 2>/dev/null || printf '')" == "$dropin_installed_sha" ]]; then
      rm -f -- "$dropin"
      kit_fsync_dir "$(dirname -- "$dropin")" 2>/dev/null || true
    else
      warn "Keeping $dropin because it changed after this run installed it."
    fi
  fi
  [[ -z "$tmp" ]] || rm -f "$tmp"
  [[ -z "$ufw_snapshot_dir" ]] || rm -rf -- "$ufw_snapshot_dir"
  [[ -z "$ufw_backup_dir" ]] || log "The copies of the firewall files from before this run stay in $ufw_backup_dir."
  exit "$exit_status"
}
trap cleanup EXIT

remote_login_ancestor_present() {
  local pid=$$ process_name stat_line remainder parent depth
  for ((depth = 0; depth < 128; depth++)); do
    ((pid > 1)) || return 1
    [[ -r "/proc/$pid/comm" && -r "/proc/$pid/stat" ]] || return 2
    IFS= read -r process_name <"/proc/$pid/comm" || return 2
    case "${process_name,,}" in
      sshd|tailscaled|mosh-server) return 0 ;;
    esac
    IFS= read -r stat_line <"/proc/$pid/stat" || return 2
    [[ "$stat_line" == *') '* ]] || return 2
    remainder=${stat_line##*) }
    read -r _ parent _ <<<"$remainder"
    [[ "$parent" =~ ^[0-9]+$ && "$parent" != "$pid" ]] || return 2
    pid=$parent
  done
  return 2
}

cat <<EOF
Remote-access hardening preview
  Direct SSH users:  ${ssh_users[*]}
  Denied SSH user:   $agent_account
  Allowed interface: tailscale0 only
  Allowed ports:     22/tcp, $nomachine_port/tcp, $nomachine_port/udp

sshd policy:
  PermitRootLogin no
  PasswordAuthentication no
  KbdInteractiveAuthentication no
  PubkeyAuthentication yes
  AllowUsers ${ssh_users[*]}
  DenyUsers $agent_account
EOF

ufw_output_now=''
if [[ ! -L "$ufw_default_file" && -f "$ufw_default_file" && -r "$ufw_default_file" ]]; then
  ufw_output_now=$(ufw_output_policy "$(< "$ufw_default_file")")
fi
case "$ufw_output_now" in
  DROP|REJECT) log "Outgoing traffic: the default $ufw_output_now is stricter than ACCEPT and stays." ;;
  ACCEPT) log 'Outgoing traffic: the default ACCEPT stays.' ;;
  *) log 'Outgoing traffic: current default is unknown; leaving it untouched.' ;;
esac

if [[ "$APPLY_CHANGES" != true ]]; then
  log "Would write $dropin, validate sshd, enable UFW, then enable SSH."
  log "Would keep a copy of /etc/default/ufw, /etc/ufw/user.rules and /etc/ufw/user6.rules under $KIT_BACKUP_ROOT/remote-access/."
  exit 0
fi

[[ "$recovery_confirmed" == true ]] || \
  die 'apply requires --confirm-recovery-tested after a live console/KVM recovery test.'
case "$connection_context" in
  local-console)
    [[ -z "$ssh_source_ip" ]] || die '--ssh-source-ip is valid only with --connection-context tailscale-ssh.'
    [[ -z ${SSH_CONNECTION:-} ]] || \
      die 'The current shell reports an SSH connection; use tailscale-ssh and pass its source IP.'
    if remote_login_ancestor_present; then
      die 'The process ancestry reports a remote login even though sudo removed SSH_CONNECTION; use tailscale-ssh and pass its source IP.'
    else
      ancestor_status=$?
      ((ancestor_status == 1)) || \
        die 'Cannot prove a local-console process ancestry; apply at the physical console/KVM or use the tailscale-ssh context.'
    fi
    ;;
  tailscale-ssh)
    [[ -n "$ssh_source_ip" ]] || die 'tailscale-ssh requires --ssh-source-ip captured before sudo.'
    [[ "$ssh_source_ip" != -* && "$ssh_source_ip" != *[[:space:]]* ]] || die 'Invalid SSH source IP.'
    if [[ -n ${SSH_CONNECTION:-} && ${SSH_CONNECTION%% *} != "$ssh_source_ip" ]]; then
      die 'The supplied SSH source does not match SSH_CONNECTION.'
    fi
    ;;
  *)
    die 'apply requires --connection-context local-console or tailscale-ssh.'
    ;;
esac
for command_name in sshd ufw tailscale systemctl; do
  command_exists "$command_name" || die "Missing required command: $command_name"
done
systemctl is-active --quiet tailscaled || die 'Tailscale is not active.'
ip link show tailscale0 >/dev/null 2>&1 || die 'tailscale0 is not available.'
if [[ "$connection_context" == tailscale-ssh ]]; then
  tailscale whois "$ssh_source_ip" >/dev/null 2>&1 || \
    die "Supplied SSH source ($ssh_source_ip) is not authenticated by this tailnet. Reconnect through Tailscale or apply at the tested local console."
fi
id "$agent_account" >/dev/null 2>&1 || die "Unknown agent account: $agent_account"
[[ ! -e "$legacy_dropin" && ! -e "$older_legacy_dropin" ]] || \
  die 'A legacy agent-fleet SSH policy exists. Review and migrate it before applying schema v2.'

for account in "${ssh_users[@]}"; do
  id "$account" >/dev/null 2>&1 || die "Unknown SSH user: $account"
  account_home=$(getent passwd "$account" | cut -d: -f6)
  authorized_keys="$account_home/.ssh/authorized_keys"
  [[ -r "$authorized_keys" ]] || die "No readable authorized_keys for $account"
  authorized_keys_has_usable_key "$authorized_keys" || \
    die "No usable public key found for $account"
done

# The firewall checks and backups come before the first change, so a run that
# stops here has changed nothing.
ufw_added=$(LC_ALL=C ufw show added 2>/dev/null) || die 'Cannot inspect persisted UFW rules.'
if unsafe_ufw_rule=$(sed -n '/^ufw /p' <<<"$ufw_added" | first_unsafe_ufw_rule "$nomachine_port"); then
  die "UFW has an unapproved inbound/forward accept rule: $unsafe_ufw_rule"
fi
[[ ! -L "$ufw_default_file" && -f "$ufw_default_file" && -r "$ufw_default_file" ]] || \
  die "Cannot inspect $ufw_default_file."
ufw_defaults=$(< "$ufw_default_file")
ufw_default_policies_are_safe "$ufw_defaults" || \
  die 'UFW incoming/routed defaults are not DROP. Review the existing policy before applying.'
ufw_output_before=$(ufw_output_policy "$ufw_defaults")

ufw_status_output=$(LC_ALL=C ufw status 2>/dev/null) || die 'Cannot inspect UFW status.'
if grep -Fxq 'Status: active' <<<"$ufw_status_output"; then
  ufw_was_active=true
elif grep -Fxq 'Status: inactive' <<<"$ufw_status_output"; then
  ufw_was_active=false
else
  die 'Cannot determine whether UFW is active or inactive.'
fi

for path in "${ufw_files[@]}"; do
  if [[ -L "$path" ]] || [[ -e "$path" && ( ! -f "$path" || ! -r "$path" ) ]]; then
    die "Cannot safely back up $path."
  fi
done

dropin_exists=false
if [[ -L "$dropin" ]]; then
  die "$dropin is a link; refusing to modify it."
elif [[ -e "$dropin" ]]; then
  [[ -f "$dropin" && -r "$dropin" ]] || die "Cannot inspect existing $dropin."
  existing_allow=$(awk '$1 == "AllowUsers" {$1=""; sub(/^ /, ""); print}' "$dropin")
  existing_allow_sorted=$(tr ' ' '\n' <<<"$existing_allow" | sed '/^$/d' | LC_ALL=C sort | paste -sd' ' -)
  requested_allow_sorted=$(printf '%s\n' "${ssh_users[@]}" | LC_ALL=C sort | paste -sd' ' -)
  if [[ "$existing_allow_sorted" != "$requested_allow_sorted" ]] || \
     ! grep -Fxq "DenyUsers $agent_account" "$dropin"; then
    die "$dropin already exists with different policy; merge it manually."
  fi
  dropin_exists=true
fi

for idx in "${!ufw_files[@]}"; do
  path=${ufw_files[$idx]}
  if [[ -e "$path" ]]; then
    kit_keep_copy remote-access "$path" || die "Cannot keep a copy of $path."
    backup="$KIT_BACKUP_DIR$path"
    [[ -f "$backup" && -r "$backup" ]] || die "Backup copy missing for $path."
    ufw_orig_hashes[idx]=$(kit_sha256 "$backup")
    ufw_expected_hashes[idx]=${ufw_orig_hashes[$idx]}
  fi
done
ufw_backup_dir=$KIT_BACKUP_DIR

if [[ "$dropin_exists" != true ]]; then
  dropin_dir=$(dirname -- "$dropin")
  tmp=$(mktemp "$dropin_dir/.sshd-dropin.XXXXXX") || die "Cannot create staging file in $dropin_dir."
  tmp_src=$(mktemp) || die 'Cannot create temporary drop-in source.'
  cat >"$tmp_src" <<EOF
# Managed by agent-workstation-kit. Direct remote login to the shared account is denied.
PermitRootLogin no
PasswordAuthentication no
KbdInteractiveAuthentication no
PubkeyAuthentication yes
AllowUsers ${ssh_users[*]}
DenyUsers $agent_account
EOF
  if ! install -o root -g root -m 0644 "$tmp_src" "$tmp"; then
    rm -f -- "$tmp_src" "$tmp"
    tmp=''
    die "Failed to stage $dropin."
  fi
  rm -f -- "$tmp_src"
  if ! kit_fsync_file "$tmp"; then
    rm -f -- "$tmp"
    tmp=''
    die "Failed to sync staged $dropin."
  fi
  dropin_installed_sha=$(kit_sha256 "$tmp")
  if ! ln -- "$tmp" "$dropin" 2>/dev/null; then
    rm -f -- "$tmp"
    tmp=''
    die "STOP $dropin appeared before publication; refusing to overwrite."
  fi
  rm -f -- "$tmp"
  tmp=''
  dropin_installed_id=$(kit_file_identity "$dropin")
  kit_fsync_dir "$dropin_dir" || true
  dropin_created=true
fi

sshd -t || die 'sshd validation failed; a newly created drop-in will be removed.'

effective=$(sshd -T)
grep -Fxq 'permitrootlogin no' <<<"$effective" || die 'effective SSH policy still permits root login.'
grep -Fxq 'passwordauthentication no' <<<"$effective" || die 'effective SSH policy still permits passwords.'
grep -Fxq 'kbdinteractiveauthentication no' <<<"$effective" || die 'effective SSH policy still permits keyboard-interactive authentication.'
effective_denyusers=$(awk '$1 == "denyusers" {$1=""; sub(/^ /, ""); print}' <<<"$effective")
tr ' ' '\n' <<<"$effective_denyusers" | grep -Fxq "$agent_account" || \
  die "effective SSH policy does not deny $agent_account."
effective_allowusers=$(awk '$1 == "allowusers" {$1=""; sub(/^ /, ""); print}' <<<"$effective")
for account in "${ssh_users[@]}"; do
  tr ' ' '\n' <<<"$effective_allowusers" | grep -Fxq "$account" || \
    die "effective SSH policy does not allow declared user $account."
done
effective_allow_count=$(wc -w <<<"$effective_allowusers" | tr -d ' ')
[[ "$effective_allow_count" -eq "${#ssh_users[@]}" ]] || \
  die 'effective SSH AllowUsers contains undeclared or duplicate entries.'

ufw_touched=true

apply_ufw_cmd ufw default deny incoming
case "$ufw_output_before" in
  DROP|REJECT) log "Outgoing traffic keeps its stricter default $ufw_output_before." ;;
  ACCEPT) apply_ufw_cmd ufw default allow outgoing ;;
  *) log 'Outgoing traffic default is unknown; leaving it untouched.' ;;
esac
apply_ufw_cmd ufw default deny routed
apply_ufw_cmd ufw allow in on tailscale0 to any port 22 proto tcp comment 'agent-workstation ssh'
apply_ufw_cmd ufw allow in on tailscale0 to any port "$nomachine_port" proto tcp comment 'agent-workstation nomachine tcp'
apply_ufw_cmd ufw allow in on tailscale0 to any port "$nomachine_port" proto udp comment 'agent-workstation nomachine udp'
apply_ufw_cmd ufw --force enable
# Record prior OpenSSH service state before enablement so a failed start or
# reload can be recovered without shutting down a previously active daemon.
ssh_socket_enabled_before=$(systemctl is-enabled ssh.socket 2>/dev/null || printf 'disabled')
if systemctl is-active --quiet ssh.socket 2>/dev/null; then
  ssh_socket_active_before=active
else
  ssh_socket_active_before=inactive
fi
ssh_service_enabled_before=$(systemctl is-enabled ssh.service 2>/dev/null || printf 'disabled')
if systemctl is-active --quiet ssh.service 2>/dev/null; then
  ssh_service_active_before=active
else
  ssh_service_active_before=inactive
fi
if [[ -n "$ufw_backup_dir" ]]; then
  ssh_state_tmp=$(mktemp "$ufw_backup_dir/.ssh-state.XXXXXX") || die 'Cannot record prior SSH service state.'
  {
    printf 'ssh.socket.enabled=%s\n' "$ssh_socket_enabled_before"
    printf 'ssh.socket.active=%s\n' "$ssh_socket_active_before"
    printf 'ssh.service.enabled=%s\n' "$ssh_service_enabled_before"
    printf 'ssh.service.active=%s\n' "$ssh_service_active_before"
  } >"$ssh_state_tmp"
  if ! kit_fsync_file "$ssh_state_tmp" || ! mv -f -- "$ssh_state_tmp" "$ufw_backup_dir/ssh-service-state.txt" || ! kit_fsync_dir "$ufw_backup_dir"; then
    rm -f -- "$ssh_state_tmp"
    die 'Failed to persist prior SSH service state.'
  fi
fi

# Fresh package installation was guarded so maintainer scripts could not expose
# SSH before this validated configuration and firewall were in place. Preserve
# any masks that this kit did not create.
"${KIT_PYTHON[@]}" "$script_dir/install-package-set.py" --platform linux --release-ssh-guard
[[ ! -f "$ssh_guard" ]] || ssh_guard_released=true
"${KIT_PYTHON[@]}" "$script_dir/install-package-set.py" --platform linux --release-ssh-guard --apply
ssh_service_touched=true
systemctl enable --now ssh.socket 2>/dev/null || systemctl enable --now ssh || \
  die 'Failed to enable OpenSSH.'
if systemctl is-active --quiet ssh.service; then
  systemctl reload ssh.service || die 'Failed to reload ssh.service.'
elif systemctl is-active --quiet ssh.socket; then
  log 'OpenSSH socket is active; newly spawned service instances will read the validated policy.'
else
  die 'OpenSSH is not active after enablement.'
fi
if [[ "$ssh_guard_released" == true ]]; then
  rm -- "$ssh_guard"
fi
dropin_created=false
ufw_touched=false
ssh_guard_released=false
ssh_service_touched=false

log 'Remote-access hardening applied. Keep the recovery console open.'
log 'Open a second named-user SSH session over the Tailscale address now; do not disconnect recovery until it succeeds.'
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
