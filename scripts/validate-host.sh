#!/usr/bin/env bash

set -Eeuo pipefail

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck disable=SC1091
source "$script_dir/lib/common.sh"

agent_account=''
nomachine_port=4000
mdns_mode=off
mdns_interfaces=()
positional=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --mdns-mode)
      [[ $# -ge 2 ]] || { printf '%s\n' '--mdns-mode requires a value.' >&2; exit 2; }
      mdns_mode=$2
      shift 2
      ;;
    --mdns-interface)
      [[ $# -ge 2 ]] || { printf '%s\n' '--mdns-interface requires a value.' >&2; exit 2; }
      mdns_interfaces+=("$2")
      shift 2
      ;;
    --)
      shift
      positional+=("$@")
      break
      ;;
    -*)
      printf 'Unknown option: %s\n' "$1" >&2
      exit 2
      ;;
    *)
      positional+=("$1")
      shift
      ;;
  esac
done
agent_account=${positional[0]:-}
nomachine_port=${positional[1]:-4000}
failures=0
warnings=0

[[ "$nomachine_port" =~ ^[0-9]+$ ]] || { printf 'NoMachine port must be numeric.\n' >&2; exit 2; }
case "$mdns_mode" in
  off|on|on-interfaces) ;;
  *) printf 'firewall.mdns: must be one of off, on, on-interfaces (got %s).\n' "$mdns_mode" >&2; exit 2 ;;
esac
for iface in "${mdns_interfaces[@]}"; do
  if [[ "$iface" == tailscale* || "$iface" == lo || "$iface" == lo0 || ! "$iface" =~ ^[A-Za-z0-9][A-Za-z0-9._:-]{0,14}$ ]]; then
    printf 'firewall.mdns_interfaces: invalid or forbidden interface %s.\n' "$iface" >&2
    exit 2
  fi
done
if [[ "$mdns_mode" == on-interfaces && ${#mdns_interfaces[@]} -eq 0 ]]; then
  printf 'firewall.mdns_interfaces: must list at least one non-mesh LAN interface for on-interfaces.\n' >&2
  exit 2
fi
mdns_iface_list=''
if [[ "$mdns_mode" != off && ${#mdns_interfaces[@]} -gt 0 ]]; then
  mdns_iface_list="${mdns_interfaces[*]}"
fi

pass() { printf 'PASS %s\n' "$*"; }
warn() { printf 'WARN %s\n' "$*"; warnings=$((warnings + 1)); }
fail() { printf 'FAIL %s\n' "$*"; failures=$((failures + 1)); }

target_command_path() {
  local command_name=$1 output=''
  if [[ -z "$agent_account" || $(id -un) == "$agent_account" ]]; then
    output=$(/bin/zsh -ic "command -v $command_name" 2>/dev/null || true)
  elif [[ ${EUID:-$(id -u)} -eq 0 ]]; then
    output=$(sudo -H -u "$agent_account" -- /bin/zsh -ic "command -v $command_name" 2>/dev/null || true)
  else
    fail "cannot inspect $agent_account user tooling without root; rerun with sudo"
    return
  fi
  if [[ -n "$output" ]]; then
    pass "target command $command_name: ${output%%$'\n'*}"
  else
    fail "target command $command_name is missing"
  fi
}

service_active() {
  local service=$1
  if systemctl is-active --quiet "$service"; then
    pass "service $service is active"
  else
    fail "service $service is inactive"
  fi
}

effective_equals() {
  local policy=$1 expected=$2 effective=$3
  if grep -Fxq "$policy $expected" <<<"$effective"; then
    pass "sshd $policy=$expected"
  else
    fail "sshd $policy is not $expected"
  fi
}

if [[ -n "$agent_account" ]]; then
  if id "$agent_account" >/dev/null 2>&1; then
    pass "account $agent_account exists"
  else
    fail "account $agent_account is missing"
  fi
fi

for command_name in git zsh tmux mise node python3 bun pnpm gh glab herdr codex claude grok; do
  target_command_path "$command_name"
done

if [[ $(uname -s) == Linux ]]; then
  for command_name in docker podman chromium-browser Xvfb; do
    target_command_path "$command_name"
  done
  if [[ ${EUID:-$(id -u)} -ne 0 ]]; then
    fail 'Linux security validation requires root; rerun with sudo'
  else
    if systemctl is-active --quiet ssh.service || systemctl is-active --quiet ssh.socket; then
      pass 'OpenSSH service or socket is active'
    else
      fail 'OpenSSH service and socket are inactive'
    fi
    for service in fail2ban tailscaled; do service_active "$service"; done
    if command -v mokutil >/dev/null 2>&1 && mokutil --sb-state 2>/dev/null | grep -Fq 'SecureBoot enabled'; then
      pass 'Secure Boot is enabled'
    else
      fail 'Secure Boot is not proven enabled'
    fi

    if ufw_status=$(ufw status 2>/dev/null); then
      ufw_active=false
      if grep -Fxq 'Status: active' <<<"$ufw_status"; then
        pass 'UFW is active'
        ufw_active=true
      else
        fail 'UFW is not active'
      fi
      ufw_added=''
      ufw_inspected=true
      if ! ufw_added=$(LC_ALL=C ufw show added 2>/dev/null); then
        fail 'cannot inspect persisted UFW rules'
        ufw_inspected=false
      fi
      unsafe_ufw_rule=''
      mdns_ok=$ufw_active
      if unsafe_ufw_rule=$(sed -n '/^ufw /p' <<<"$ufw_added" | first_unsafe_ufw_rule "$nomachine_port" "$mdns_iface_list"); then
        fail "UFW has an unapproved inbound/forward accept rule: $unsafe_ufw_rule"
        mdns_ok=false
      elif [[ "$ufw_inspected" == true ]]; then
        if [[ "$mdns_mode" == off ]]; then
          pass 'UFW persisted inbound/forward accept rules are restricted to tailscale0'
        else
          pass "UFW persisted inbound/forward accept rules match tailscale0 and declared mDNS ($mdns_mode: $mdns_iface_list)"
        fi
      else
        mdns_ok=false
      fi
      if [[ "$mdns_mode" != off ]]; then
        if [[ ${#mdns_interfaces[@]} -eq 0 ]]; then
          fail "mDNS mode $mdns_mode requires --mdns-interface values to verify expected 5353/udp rules"
          mdns_ok=false
        fi
        for iface in "${mdns_interfaces[@]}"; do
          if ufw_status_allows_in 5353/udp "$iface" <<<"$ufw_status"; then
            pass "UFW allows 5353/udp on $iface"
          else
            fail "UFW lacks expected 5353/udp allow on $iface"
            mdns_ok=false
          fi
        done
      fi
      avahi_conf=/etc/avahi/avahi-daemon.conf
      if [[ -r "$avahi_conf" ]]; then
        if avahi_config_matches_mdns "$mdns_mode" "$mdns_iface_list" <"$avahi_conf"; then
          pass "Avahi configuration matches firewall.mdns=$mdns_mode"
        else
          fail "Avahi configuration in $avahi_conf does not match firewall.mdns=$mdns_mode"
          mdns_ok=false
        fi
      elif [[ "$mdns_mode" != off ]]; then
        fail "Avahi configuration $avahi_conf is missing for firewall.mdns=$mdns_mode"
        mdns_ok=false
      fi
      avahi_active_state=''
      avahi_enabled_state=''
      if command -v systemctl >/dev/null 2>&1; then
        avahi_active_state=$(systemctl is-active avahi-daemon 2>/dev/null | head -n 1 || true)
        avahi_enabled_state=$(systemctl is-enabled avahi-daemon 2>/dev/null | head -n 1 || true)
      fi
      if [[ -z "$avahi_active_state" || -z "$avahi_enabled_state" ]]; then
        fail 'cannot determine avahi-daemon systemd state'
        mdns_ok=false
      elif avahi_service_state_matches_mdns "$mdns_mode" "$avahi_active_state" "$avahi_enabled_state"; then
        pass "avahi-daemon systemd state ($avahi_enabled_state/$avahi_active_state) matches firewall.mdns=$mdns_mode"
      else
        fail "avahi-daemon systemd state ($avahi_enabled_state/$avahi_active_state) does not match firewall.mdns=$mdns_mode"
        mdns_ok=false
      fi
      if [[ "$mdns_ok" == true ]]; then
        if [[ "$mdns_mode" == off ]]; then
          pass 'firewall mDNS setting is approved (off)'
        else
          pass "firewall mDNS setting is approved ($mdns_mode: $mdns_iface_list)"
        fi
      fi
      if [[ -r /etc/default/ufw ]] && ufw_default_policies_are_safe "$(< /etc/default/ufw)"; then
        pass 'UFW default incoming and routed policies are DROP'
      else
        fail 'UFW default incoming/routed policies are not proven to be DROP'
      fi
      for port_proto in 22/tcp "$nomachine_port/tcp" "$nomachine_port/udp"; do
        if ufw_status_allows_in "$port_proto" tailscale0 <<<"$ufw_status"; then
          pass "UFW allows $port_proto on tailscale0"
        else
          fail "UFW lacks $port_proto allow on tailscale0"
        fi
      done
    else
      fail 'cannot read UFW status'
    fi

    if sshd -t; then
      pass 'sshd configuration syntax is valid'
      sshd_effective=$(sshd -T)
      effective_equals permitrootlogin no "$sshd_effective"
      effective_equals passwordauthentication no "$sshd_effective"
      effective_equals kbdinteractiveauthentication no "$sshd_effective"
      denyusers=$(awk '$1 == "denyusers" {$1=""; sub(/^ /, ""); print}' <<<"$sshd_effective")
      if tr ' ' '\n' <<<"$denyusers" | grep -Fxq "$agent_account"; then
        pass "sshd denies direct login for $agent_account"
      else
        fail "sshd does not deny direct login for $agent_account"
      fi
      allowusers=$(awk '$1 == "allowusers" {$1=""; sub(/^ /, ""); print}' <<<"$sshd_effective")
      if [[ -n "$allowusers" ]] && ! tr ' ' '\n' <<<"$allowusers" | grep -Fxq "$agent_account"; then
        pass 'sshd has an explicit AllowUsers list that excludes the agent account'
      else
        fail 'sshd AllowUsers is missing or includes the agent account'
      fi
    else
      fail 'sshd configuration syntax is invalid'
    fi

    if [[ -n "$agent_account" ]] && id "$agent_account" >/dev/null 2>&1; then
      memberships=$(id -nG "$agent_account" | tr ' ' '\n')
      for forbidden_group in sudo docker; do
        if grep -Fxq "$forbidden_group" <<<"$memberships"; then
          fail "$agent_account belongs to privileged group $forbidden_group"
        else
          pass "$agent_account is not in $forbidden_group"
        fi
      done

      sudo_policy=$(LC_ALL=C sudo -l -U "$agent_account" 2>&1 || true)
      if sudo_policy_has_command_grants "$sudo_policy"; then
        fail "$agent_account has a sudoers command grant outside group-membership checks"
      elif grep -Fq 'is not allowed to run sudo' <<<"$sudo_policy"; then
        pass "$agent_account has no sudoers command grants"
      else
        fail "could not prove that $agent_account has no sudoers command grants"
      fi

      password_state=$(passwd -S "$agent_account" 2>/dev/null | awk '{print $2}')
      if [[ "$password_state" == P ]]; then
        pass "$agent_account has a local desktop/unlock password"
      else
        fail "$agent_account has no usable local password for graphical unlock"
      fi

      uid=$(id -u "$agent_account")
      resource_slice=/etc/systemd/user/agent-work.slice
      resource_parent=/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf
      # Both slices, with the values read as text: MemoryMax of at least 2 GiB,
      # MemoryHigh strictly below it, MemorySwapMax set, CPUQuota of at least
      # 100%, TasksMax in range, and CPUWeight on the parent agent.slice drop-in.
      slice_problems=$(resource_slice_problems "$resource_slice" "$resource_parent" "$agent_account")
      if [[ -z "$slice_problems" ]]; then
        pass "agent-work.slice for $agent_account: MemoryMax=$(unit_value "$resource_slice" MemoryMax), MemoryHigh=$(unit_value "$resource_slice" MemoryHigh), MemorySwapMax=$(unit_value "$resource_slice" MemorySwapMax), CPUQuota=$(unit_value "$resource_slice" CPUQuota), TasksMax=$(unit_value "$resource_slice" TasksMax); agent.slice drop-in CPUWeight=$(unit_value "$resource_parent" CPUWeight)"
      else
        while IFS= read -r problem; do
          fail "$problem"
        done <<<"$slice_problems"
      fi
      # The agent's own user configuration, including `systemctl --user
      # set-property`, outranks /etc/systemd/user and could lift the ceiling.
      agent_home=$(getent passwd "$agent_account" | cut -d: -f6)
      if [[ -n "$agent_home" ]] && { compgen -G "$agent_home/.config/systemd/user/agent-work.slice*" ||
           compgen -G "$agent_home/.config/systemd/user.control/agent-work.slice*" ||
           compgen -G "$agent_home/.config/systemd/user/agent.slice*" ||
           compgen -G "$agent_home/.config/systemd/user.control/agent.slice*"; } >/dev/null; then
        fail "$agent_account has a user-level agent-work.slice or agent.slice override that can lift the ceiling"
      else
        pass "$agent_account has no user-level agent-work.slice or agent.slice override"
      fi
      if systemctl is-active --quiet systemd-oomd.service; then
        pass 'systemd-oomd is active'
      else
        warn 'systemd-oomd is not active; only MemoryHigh and MemoryMax bound agent work'
      fi

      outside_slice=0
      process_count=0
      while IFS= read -r pid; do
        [[ -r "/proc/$pid/cgroup" ]] || continue
        process_count=$((process_count + 1))
        if ! grep -Fq "user-$uid.slice" "/proc/$pid/cgroup"; then
          outside_slice=$((outside_slice + 1))
        fi
      done < <(pgrep -u "$uid" 2>/dev/null || true)
      if ((process_count == 0)); then
        warn "no live $agent_account processes; validate cgroup placement during load test"
      elif ((outside_slice == 0)); then
        pass "all observed $agent_account processes are under user-$uid.slice"
      else
        fail "$outside_slice of $process_count $agent_account processes are outside user-$uid.slice"
      fi
      # Agent work must run under the ceiling: claude, codex, grok, and shells in
      # an agent manager's pty slice belong in agent-work.slice.
      if outside_ceiling=$(agent_processes_outside_slice /proc "$uid"); then
        if [[ -z "$outside_ceiling" ]]; then
          pass "no $agent_account agent process runs outside agent-work.slice"
        else
          while read -r pid name cgroup; do
            fail "$agent_account agent process $name (PID $pid) is outside agent-work.slice: $cgroup"
          done <<<"$outside_ceiling"
        fi
      else
        fail "could not inspect $agent_account process placement"
      fi
    fi

    if systemctl is-enabled --quiet apt-daily-upgrade.timer; then
      pass 'automatic security-update timer is enabled'
    else
      warn 'automatic security-update timer is not enabled'
    fi

    root_source=$(findmnt -n -o SOURCE / 2>/dev/null || true)
    if [[ -n "$root_source" ]] && lsblk -s -n -o TYPE "$root_source" 2>/dev/null | grep -Fxq crypt; then
      pass 'root filesystem is backed by a Linux encrypted block device'
    else
      fail 'root filesystem encryption is not detected'
    fi
  fi
elif [[ $(uname -s) == Darwin ]]; then
  target_command_path docker
  if [[ -d '/Applications/Google Chrome.app' ]]; then
    pass 'Google Chrome application is installed'
  else
    fail 'Google Chrome application is missing'
  fi
  if fdesetup status 2>/dev/null | grep -Fq 'FileVault is On'; then
    pass 'FileVault is on'
  else
    fail 'FileVault is not confirmed on'
  fi
  warn 'macOS Screen Sharing/NoMachine, firewall, privacy grants, and FileVault recovery require manual evidence'
fi

printf '\nValidation failures: %d; warnings: %d\n' "$failures" "$warnings"
((failures == 0)) && exit 0
exit 1
