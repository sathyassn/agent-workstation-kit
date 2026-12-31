#!/usr/bin/env bash

set -Eeuo pipefail

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# Path is resolved from this script at runtime.
# shellcheck disable=SC1091
source "$script_dir/lib/common.sh"

install_agents=false
install_gws=false
mise_version=''
mise_sha256=''

while (($#)); do
  case "$1" in
    --apply) APPLY_CHANGES=true; shift ;;
    --agents) install_agents=true; shift ;;
    --gws) install_gws=true; shift ;;
    --mise-version) mise_version=${2:?Missing mise version}; shift 2 ;;
    --mise-sha256) mise_sha256=${2:?Missing mise checksum}; shift 2 ;;
    --help|-h)
      cat <<'EOF'
Usage: install-user-tooling.sh [--agents] [--gws] [--apply]

Run as the target non-root account. --gws is optional and must be explicitly selected.
EOF
      exit 0
      ;;
    *) die "Unknown option: $1" ;;
  esac
done

[[ ${EUID:-$(id -u)} -ne 0 ]] || die 'Run as the target human or agent-NN account, never root.'
# A new Mac agent shell may not yet have loaded Homebrew's environment.
if [[ $(uname -s) == Darwin ]] && ! command_exists mise; then
  if [[ -x /opt/homebrew/bin/mise ]]; then export PATH="/opt/homebrew/bin:$PATH";
  elif [[ -x /usr/local/bin/mise ]]; then export PATH="/usr/local/bin:$PATH"; fi
fi
mise_args=()
if [[ -n "$mise_version" || -n "$mise_sha256" ]]; then
  [[ -n "$mise_version" && -n "$mise_sha256" ]] || die 'Both mise version and SHA-256 are required.'
  mise_args=(--version "$mise_version" --sha256 "$mise_sha256")
elif ! command_exists mise && [[ $(uname -s) == Linux ]]; then
  mise_args=(--baseline)
fi
if ((${#mise_args[@]})); then
  if [[ "$APPLY_CHANGES" == true ]]; then mise_args+=(--apply); fi
  python_bin=$(find_toolkit_python)
  "$python_bin" "$script_dir/install-mise.py" "${mise_args[@]}"
  export PATH="$HOME/.local/bin:$PATH"
fi
if ! command_exists mise; then
  if [[ "$APPLY_CHANGES" == true || ${#mise_args[@]} -eq 0 ]]; then
    die 'mise is unavailable; complete the selected verified binary or Homebrew installation.'
  fi
  log 'PREVIEW mise will be available after the approved binary installation.'
fi
[[ "$install_agents" == true ]] || die '--agents is required by this baseline.'

repo_dir=$(cd "$script_dir/.." && pwd)
managed_config="$repo_dir/config/mise.toml"
global_config="$HOME/.config/mise/config.toml"
desired_config=$(mktemp "${TMPDIR:-/tmp}/mise-config.XXXXXX")
trap 'rm -f "$desired_config"' EXIT
cp -- "$managed_config" "$desired_config"
if [[ "$install_gws" == true ]]; then
  printf '\n# Optional profile-selected tool.\n"npm:@googleworkspace/cli" = "latest"\n' >>"$desired_config"
fi

log "Mode: $([[ "$APPLY_CHANGES" == true ]] && printf APPLY || printf PREVIEW)"
# Never follow a symbolic link in the config path or any folder above it, and
# never overwrite an existing file when publishing a new config.
config_parent_link=''
if config_parent_link=$(kit_parent_has_symlink "$global_config"); then
  :
fi
if [[ -n "$config_parent_link" ]]; then
  if [[ "$APPLY_CHANGES" == true ]]; then
    die "$config_parent_link is a link. This script does not follow links in parent folders of $global_config."
  fi
  warn "$config_parent_link is a link; apply will stop until it is a real folder."
elif [[ -L "$global_config" ]]; then
  if [[ "$APPLY_CHANGES" == true ]]; then
    die "$global_config is a link. This script does not replace it. Look where it leads, move it away, and run this script again."
  fi
  warn "$global_config is a link; apply will stop until you moved it away."
elif [[ -e "$global_config" && ! -f "$global_config" ]]; then
  if [[ "$APPLY_CHANGES" == true ]]; then
    die "$global_config exists and is not a regular file; refusing to overwrite it."
  fi
  warn "$global_config is not a regular file; apply will stop until it is moved away."
elif [[ -e "$global_config" ]] && ! cmp -s "$desired_config" "$global_config"; then
  if [[ "$APPLY_CHANGES" == true ]]; then
    die "$global_config already exists and differs from the reviewed fleet baseline. Merge it manually; no overwrite is allowed."
  fi
  warn "$global_config differs from the managed baseline; apply will stop until it is reviewed and merged."
fi

global_config_absent=false
if [[ -z "$config_parent_link" && ! -e "$global_config" && ! -L "$global_config" ]]; then
  global_config_absent=true
fi

# A folder that exists keeps its mode; only a new one gets 0755. Never create
# through a symlinked parent.
for config_dir in "$HOME/.config" "$HOME/.config/mise"; do
  if [[ -L "$config_dir" ]]; then
    if [[ "$APPLY_CHANGES" == true ]]; then
      die "$config_dir is a link; refusing to create or traverse it."
    fi
    warn "$config_dir is a link; apply will stop until it is a real folder."
    break
  elif [[ -d "$config_dir" ]]; then
    if [[ "$config_dir" == "$HOME/.config/mise" ]]; then
      log "Folder exists and keeps its mode: $config_dir"
    fi
  elif [[ -e "$config_dir" ]]; then
    if [[ "$APPLY_CHANGES" == true ]]; then
      die "$config_dir exists and is not a folder."
    fi
    warn "$config_dir exists and is not a folder; apply will stop."
    break
  elif [[ -z "$config_parent_link" ]]; then
    run install -d -m 0755 "$config_dir"
  fi
done

python_bin=$(find_toolkit_python)
if [[ "$global_config_absent" == true ]]; then
  if [[ "$APPLY_CHANGES" == true ]]; then
    "$python_bin" - "$desired_config" "$global_config" "$HOME" <<'PY' || die "Refused to overwrite existing or unsafe $global_config."
import os, stat, sys, tempfile

src, dest, home = sys.argv[1:4]
parent = os.path.dirname(dest)
for ancestor in (os.path.join(home, ".config"), parent):
    st = os.lstat(ancestor)
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
        raise SystemExit(f"{ancestor} is not a real directory")
with open(src, "rb") as sfh:
    payload = sfh.read()
fd, tmp_path = tempfile.mkstemp(prefix=".config.toml.", suffix=".tmp", dir=parent)
try:
    with os.fdopen(fd, "wb") as tfh:
        tfh.write(payload)
        tfh.flush()
        os.fsync(tfh.fileno())
    os.chmod(tmp_path, 0o644)
    os.link(tmp_path, dest)
    try:
        dir_fd = os.open(parent, os.O_RDONLY)
        try:
            os.fsync(dir_fd)
        finally:
            os.close(dir_fd)
    except OSError:
        pass
except FileExistsError:
    raise SystemExit(f"{dest} already exists; refusing to overwrite")
finally:
    try:
        os.unlink(tmp_path)
    except OSError:
        pass
PY
  else
    log "RUN: create new file $global_config (mode 0644, no overwrite)"
  fi
fi
# mise writes mise.lock beside the config by itself (lockfile = true). A lock file that
# is there already is kept as a copy with its mode first, unless the newest copy holds
# the same; a link or a file of another type stops the apply.
mise_lock="$HOME/.config/mise/mise.lock"
if [[ -L "$mise_lock" ]]; then
  if [[ "$APPLY_CHANGES" == true ]]; then
    die "$mise_lock is a link. mise would write through it. Look where it leads, move it away, and run this script again."
  fi
  warn "$mise_lock is a link; apply will stop until you moved it away."
elif [[ -e "$mise_lock" && ! -f "$mise_lock" ]]; then
  if [[ "$APPLY_CHANGES" == true ]]; then
    die "$mise_lock exists and is not a regular file; mise would replace it. Move it away first."
  fi
  warn "$mise_lock is not a regular file; apply will stop until it is moved away."
elif [[ -f "$mise_lock" ]]; then
  lock_copies=("$mise_lock".before-install-*)
  newest_copy=''
  [[ -e "${lock_copies[0]}" ]] && newest_copy=${lock_copies[${#lock_copies[@]}-1]}
  if [[ -f "$newest_copy" && ! -L "$newest_copy" && ! "$newest_copy" -ef "$mise_lock" ]] && cmp -s -- "$mise_lock" "$newest_copy"; then
    log "SAME $mise_lock as its kept copy $newest_copy; no new copy"
  elif [[ "$APPLY_CHANGES" == true ]]; then
    lock_copy="$mise_lock.before-install-$(date -u +%Y%m%dT%H%M%SZ)"
    lock_tmp=$(mktemp "$(dirname -- "$mise_lock")/.mise.lock.copy.XXXXXX") ||
      die "Cannot make a copy of $mise_lock; mise was not run."
    if ! cp -p -- "$mise_lock" "$lock_tmp" || ! kit_fsync_file "$lock_tmp" || ! ln -- "$lock_tmp" "$lock_copy"; then
      rm -f -- "$lock_tmp"
      die "Cannot keep a copy of $mise_lock at $lock_copy; mise was not run."
    fi
    rm -f -- "$lock_tmp"
    kit_fsync_dir "$(dirname -- "$mise_lock")" || die "Cannot sync the folder of $lock_copy; mise was not run."
    log "KEPT a copy of $mise_lock (mode $(kit_file_mode "$mise_lock")) at $lock_copy; mise may write it again"
  else
    log "KEEP a copy of $mise_lock before mise may write it again"
  fi
fi
# mise sees only this one file: no project file, no variable and no trust list of the
# person.
run "$python_bin" "$script_dir/lib/mise_tools.py" install "$global_config"
run "$python_bin" "$script_dir/lib/mise_tools.py" check "$global_config"

if [[ "$APPLY_CHANGES" == true ]]; then
  "$python_bin" "$script_dir/lib/mise_tools.py" doctor "$global_config" || warn 'mise doctor reported findings; installation completed, but review its diagnostics before acceptance.'
fi

cat <<EOF

Installed selection:
  baseline tools: yes
  agent CLIs:     $install_agents
  optional gws:   $install_gws

Next:
- Review the exact versions written to the user's global mise config and record
  the accepted baseline after the pilot.
- On work nodes, disable agent-CLI background self-updates when the provider
  supports it; stage reviewed upgrades on one node before fleet rollout.
- Authenticate gh, glab, Codex, Claude, Grok, and gws separately with approved identities.
- Do not place tokens in shell startup files.
- Grok Build is a required manual vendor-install gate. Use xAI's reviewed
  macOS/Linux installer from https://docs.x.ai/build/overview; do not substitute
  an unverified npm package. Record its version and rerun the host audit.
EOF
