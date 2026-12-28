#!/usr/bin/env bash

set -Eeuo pipefail

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck disable=SC1091
source "$script_dir/lib/common.sh"

agent_account=${1:-}
nomachine_port=${2:-4000}
agent_work_service=${3:-}
failures=0
warnings=0

[[ "$nomachine_port" =~ ^[0-9]+$ ]] || { printf 'NoMachine port must be numeric.\n' >&2; exit 2; }
if (( $# > 3 )) || { (( $# == 3 )) && [[ -z "$agent_account" || -z "$agent_work_service" ]]; }; then
  printf 'Usage: validate-host.sh [AGENT_ACCOUNT [NOMACHINE_PORT [AGENT_WORK_SERVICE]]]\n' >&2
  exit 2
fi
host_os=$(uname -s)
if [[ -n "$agent_work_service" ]] && { [[ "$host_os" != Linux ]] || ! valid_agent_work_service "$agent_work_service"; }; then
  printf 'AGENT_WORK_SERVICE must name a Linux user service.\n' >&2
  exit 2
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

if [[ "$host_os" == Linux ]]; then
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
      if grep -Fxq 'Status: active' <<<"$ufw_status"; then
        pass 'UFW is active'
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
      if unsafe_ufw_rule=$(sed -n '/^ufw /p' <<<"$ufw_added" | first_unsafe_ufw_rule "$nomachine_port"); then
        fail "UFW has an unapproved inbound/forward accept rule: $unsafe_ufw_rule"
      elif [[ "$ufw_inspected" == true ]]; then
        # Tailscale can put rules of its own before those of UFW, so this says nothing
        # about what they let in on tailscale0.
        pass 'UFW rules open only the expected ports, and only on tailscale0 (not checked: rules that Tailscale puts before UFW)'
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
      resource_work_dropin=/etc/systemd/user/agent-work.slice.d/50-agent-workstation.conf
      resource_parent=/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf
      resource_orca=/etc/systemd/user/orca_agents.slice.d/50-agent-workstation.conf
      resource_session_dropin=/etc/systemd/user/session.slice.d/50-agent-workstation.conf
      resource_agent_desktop_dropin=/etc/systemd/user/agent-desktop.slice.d/50-agent-workstation.conf
      resource_user_dropin=/etc/systemd/system/user-$uid.slice.d/50-agent-workstation.conf
      resource_oomd_conf=/etc/systemd/oomd.conf.d/50-agent-workstation.conf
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
      # Guard against misplaced PID-1 drop-ins for user slices.
      for misplaced_dir in /etc/systemd/system/orca_agents.slice.d /etc/systemd/system/agent-work.slice.d; do
        if [[ -e "$misplaced_dir" || -L "$misplaced_dir" ]]; then
          fail "misplaced system-level user-slice drop-in directory exists: $misplaced_dir (must live under /etc/systemd/user/)"
        fi
      done
      disk_only_swap=false
      if [[ -r /proc/swaps ]] && awk 'NR > 1 && $1 !~ /^\/dev\/zram/ { d++ } NR > 1 && $1 ~ /^\/dev\/zram/ { z++ } END { exit !(d > 0 && z == 0) }' /proc/swaps; then
        disk_only_swap=true
      fi
      desktop_protect_dropin=''
      for candidate_dropin in /etc/systemd/system/user-*.slice.d/50-desktop-protect.conf; do
        if [[ -f "$candidate_dropin" || -L "$candidate_dropin" ]]; then
          desktop_protect_dropin=$candidate_dropin
          break
        fi
      done
      oomd_available=false
      if systemd_oomd_available; then
        oomd_available=true
      fi
      guardrail_oomd_conf=''
      if [[ "$oomd_available" == true ]]; then
        guardrail_oomd_conf=$resource_oomd_conf
      fi
      guardrail_problems=$(resource_guardrail_problems \
        "$resource_user_dropin" "$resource_work_dropin" "$resource_orca" \
        "$resource_session_dropin" "$resource_agent_desktop_dropin" \
        "$guardrail_oomd_conf" "$disk_only_swap" "$desktop_protect_dropin" "$oomd_available")
      if [[ -z "$guardrail_problems" ]]; then
        if [[ "$oomd_available" == true ]]; then
          pass "extended resource guardrails active (user-$uid.slice, agent-work.slice.d, orca_agents.slice.d, session.slice.d, agent-desktop.slice.d, oomd.conf.d)"
        else
          pass "extended resource guardrails active (user-$uid.slice, agent-work.slice.d, orca_agents.slice.d, session.slice.d, agent-desktop.slice.d; systemd-oomd absent)"
        fi
      else
        while IFS= read -r problem; do
          fail "$problem"
        done <<<"$guardrail_problems"
      fi
      # The agent's own user configuration, including `systemctl --user
      # set-property`, outranks /etc/systemd/user and could lift the ceiling.
      agent_home=$(getent passwd "$agent_account" | cut -d: -f6)
      if [[ -n "$agent_home" ]] && { compgen -G "$agent_home/.config/systemd/user/agent-work.slice*" ||
           compgen -G "$agent_home/.config/systemd/user.control/agent-work.slice*" ||
           compgen -G "$agent_home/.config/systemd/user/agent.slice*" ||
           compgen -G "$agent_home/.config/systemd/user.control/agent.slice*" ||
           compgen -G "$agent_home/.config/systemd/user/orca_agents.slice*" ||
           compgen -G "$agent_home/.config/systemd/user.control/orca_agents.slice*"; } >/dev/null; then
        fail "$agent_account has a user-level agent-work.slice, agent.slice, or orca_agents.slice override that can lift the ceiling"
      else
        pass "$agent_account has no user-level agent-work.slice, agent.slice, or orca_agents.slice override"
      fi
      if [[ -n "$agent_work_service" ]]; then
        service_problem=$(agent_work_service_problem "$agent_account" "$uid" "$agent_work_service")
        if [[ -n "$service_problem" ]]; then
          fail "$service_problem"
        else
          pass "user service $agent_work_service runs in agent-work.slice"
        fi
      fi
      if systemctl is-active --quiet systemd-oomd.service; then
        pass 'systemd-oomd is active'
        sys_user_props=$(systemctl show "user-$uid.slice" \
          --property=ManagedOOMMemoryPressure,ManagedOOMSwap 2>/dev/null || true)
        sys_user_oom_press=$(awk -F= '$1 == "ManagedOOMMemoryPressure" {print $2}' <<<"$sys_user_props")
        sys_user_oom_swap=$(awk -F= '$1 == "ManagedOOMSwap" {print $2}' <<<"$sys_user_props")
        if [[ "$sys_user_oom_press" != kill && "$sys_user_oom_swap" != kill ]]; then
          pass "system-level user-$uid.slice does not enable ManagedOOMMemoryPressure=kill or ManagedOOMSwap=kill"
        else
          fail "system-level user-$uid.slice enables oomd kill across the system/user boundary (ManagedOOMMemoryPressure=${sys_user_oom_press:-unset}, ManagedOOMSwap=${sys_user_oom_swap:-unset})"
        fi
        if systemctl is-active --quiet "user@$uid.service"; then
          for user_slice in agent-work.slice orca_agents.slice; do
            live_props=$(systemctl --user --machine="$agent_account@" show "$user_slice" \
              --property=MemoryMax,ManagedOOMMemoryPressure,ManagedOOMSwap 2>/dev/null || true)
            live_max=$(awk -F= '$1 == "MemoryMax" {print $2}' <<<"$live_props")
            live_oom=$(awk -F= '$1 == "ManagedOOMMemoryPressure" {print $2}' <<<"$live_props")
            live_oom_swap=$(awk -F= '$1 == "ManagedOOMSwap" {print $2}' <<<"$live_props")
            if [[ -n "$live_max" && "$live_max" != infinity && "$live_oom" == kill && "$live_oom_swap" == kill ]]; then
              pass "live user manager $user_slice enforces MemoryMax=$live_max, ManagedOOMMemoryPressure=kill, and ManagedOOMSwap=kill"
            else
              fail "live user manager $user_slice is not enforcing MemoryMax/ManagedOOM (MemoryMax=${live_max:-unset}, ManagedOOMMemoryPressure=${live_oom:-unset}, ManagedOOMSwap=${live_oom_swap:-unset})"
            fi
          done
          if command -v oomctl >/dev/null 2>&1; then
            oom_dump=$(oomctl dump 2>/dev/null || true)
            if grep -Fq "/user.slice/user-$uid.slice/user@$uid.service/agent.slice/agent-work.slice" <<<"$oom_dump" ||
               grep -Fq "/user.slice/user-$uid.slice/user@$uid.service/orca_agents.slice" <<<"$oom_dump"; then
              pass "oomctl monitors user-$uid.slice user-manager agent slices"
            else
              warn "oomctl dump does not yet list active user-$uid.slice agent slices (slices appear once started)"
            fi
          fi
        fi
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
elif [[ "$host_os" == Darwin ]]; then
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
