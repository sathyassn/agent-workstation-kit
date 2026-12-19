#!/usr/bin/env bash

set -Eeuo pipefail

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck disable=SC1091
source "$script_dir/lib/common.sh"

if [[ ${1:-} == --help || ${1:-} == -h ]]; then
  cat <<'EOF'
Usage: configure-agent-work-service-linux.sh SERVICE [--apply]

Preview a user service drop-in assigning SERVICE to agent-work.slice.
Run from the agent account's Linux session with the resource policy installed.
Apply installs the drop-in and reloads the user manager. Restarting the service
is a separate step to take after its work has drained.
EOF
  exit 0
fi

service=${1:-}
mode=${2:-}
if [[ $# -gt 2 || ( $# -eq 2 && "$mode" != --apply ) ]] || ! valid_agent_work_service "$service"; then
  die 'Specify a user service name followed by optional --apply. See --help.'
fi
[[ $(uname -s) == Linux ]] || die 'This drop-in requires Linux.'
[[ $EUID -ne 0 ]] || die 'Run from the agent account, without sudo.'

config_home=${XDG_CONFIG_HOME:-${HOME:?HOME is required}/.config}
[[ "$config_home" == /* ]] || die 'XDG_CONFIG_HOME must be absolute.'
dropin_dir="${config_home%/}/systemd/user/$service.d"
dropin_name=$(agent_work_service_dropin)
dropin="$dropin_dir/$dropin_name"
dropin_text=$'[Service]\nSlice=agent-work.slice\n'

service_state=$(systemctl --user show --property=Id,LoadState -- "$service") ||
  die "Cannot inspect $service in the user manager."
if ! grep -Fxq "Id=$service" <<<"$service_state" || ! grep -Fxq 'LoadState=loaded' <<<"$service_state"; then
  die "Use the name of an existing, loaded user service. Check $service with systemctl --user status."
fi
slice_config=$(systemctl --user cat -- agent-work.slice) ||
  die 'Install the Linux resource policy before configuring the service.'
grep -Fxq "ConditionUser=$(id -un)" <<<"$slice_config" ||
  die 'The installed agent-work.slice policy must name the current account in ConditionUser.'

dropin_matches() {
  [[ -f "$dropin" && ! -L "$dropin" ]] && cmp -s -- "$dropin" <(printf '%s' "$dropin_text")
}

[[ ! -L "$dropin_dir" ]] || die "Refusing a symbolic link at $dropin_dir."
action='Create'
if [[ -e "$dropin" || -L "$dropin" ]]; then
  dropin_matches || die "Refusing to replace existing configuration at $dropin."
  action='Keep'
fi

printf '%s %s\n%s' "$action" "$dropin" "$dropin_text"
printf 'Reload the user manager. Restart %s after its work has drained.\n' "$service"
if [[ "$mode" != --apply ]]; then
  printf 'Preview only. Rerun with --apply to install the drop-in and reload the user manager.\n'
  exit 0
fi

if [[ "$action" == Create ]]; then
  mkdir -p -- "$dropin_dir"
  temp_dir=$(mktemp -d "$dropin_dir/.agent-work.XXXXXX")
  trap 'rm -f -- "$temp_dir/$dropin_name"; rmdir -- "$temp_dir"' EXIT
  printf '%s' "$dropin_text" >"$temp_dir/$dropin_name"
  # Publish the complete file without replacing a concurrent writer's file.
  if ! ln -- "$temp_dir/$dropin_name" "$dropin_dir/" 2>/dev/null; then
    dropin_matches || die "Could not create $dropin without replacing existing configuration."
  fi
fi

systemctl --user daemon-reload || die 'The drop-in is installed. Retry --apply to reload the user manager.'
service_state=$(systemctl --user show --property=LoadState,DropInPaths,Slice -- "$service") ||
  die "Cannot verify the loaded configuration for $service."
problem=$(agent_work_service_config_problem "$service" "$service_state")
[[ -z "$problem" ]] || die "$problem. Inspect its user unit with systemctl --user cat."
service_config=$(systemctl --user cat -- "$service") || die "Cannot locate the loaded drop-in for $service."
if ! grep -Fxq "# $dropin" <<<"$service_config"; then
  die "The user manager is loading the drop-in from a different path. Compare its unit search paths with $dropin."
fi
