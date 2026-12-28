#!/usr/bin/env bash
# shellcheck disable=SC2034

set -Eeuo pipefail

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo_dir=$(cd "$script_dir/.." && pwd)
# Path is resolved from this script at runtime.
# shellcheck disable=SC1091
source "$script_dir/lib/common.sh"

antidote_ref=''
replace_earlier_zshrc=false
while (($#)); do
  case "$1" in
    --apply) APPLY_CHANGES=true; shift ;;
    --replace-earlier-zshrc) replace_earlier_zshrc=true; shift ;;
    --antidote-ref) antidote_ref=${2:?Missing Antidote release/tag}; shift 2 ;;
    --help|-h)
      printf 'Usage: install-shell-baseline.sh --antidote-ref TAG [--replace-earlier-zshrc] [--apply]\n'
      exit 0
      ;;
    *) die "Unknown option: $1" ;;
  esac
done

[[ ${EUID:-$(id -u)} -ne 0 ]] || die 'Run as the target non-root account.'
[[ -n "$antidote_ref" ]] || die 'Specify a reviewed Antidote release with --antidote-ref.'
[[ "$antidote_ref" != -* && "$antidote_ref" =~ ^[A-Za-z0-9._/-]+$ ]] || die 'Invalid Antidote ref.'

if [[ -e "$HOME/.antidote" && ! -d "$HOME/.antidote/.git" ]]; then
  die "$HOME/.antidote exists but is not the expected Git checkout."
fi

# SHA-256 of dotfiles/zshrc.managed in v0.2.0-rc.7; scripts/lib/phase_verification.py
# applies the same rule for the approval preview. Only this exact file may be replaced.
earlier_zshrc_sha256='28aa7fde8c6fd4c7ebac0f91900e75b9bf7492676c00080a9cbb8d81e85cd6dc'
earlier_zshrc_copy="$HOME/.zshrc.v0.2.0-rc.7"

file_sha256() {
  if command_exists sha256sum; then sha256sum < "$1"; else shasum -a 256 < "$1"; fi | awk '{print $1}'
}

# Open only regular files: reading a named pipe would wait for a writer.
same_regular_file() {
  [[ -f "$2" ]] && cmp -s "$1" "$2"
}

is_earlier_zshrc() {
  [[ -f "$1" && ! -L "$1" && ! -L "$earlier_zshrc_copy" ]] || return 1
  [[ $(file_sha256 "$1") == "$earlier_zshrc_sha256" ]] || return 1
  [[ ! -e "$earlier_zshrc_copy" ]] || same_regular_file "$1" "$earlier_zshrc_copy"
}

# Refuse an unknown file here, before anything is installed.
if [[ "$replace_earlier_zshrc" == true ]] && ! is_earlier_zshrc "$HOME/.zshrc"; then
  die "$HOME/.zshrc is not the unchanged template of v0.2.0-rc.7 that --replace-earlier-zshrc names. Preview again."
fi
# Indexed arrays also work with Apple's /bin/bash 3.2.
managed_destinations=("$HOME/.zshrc" "$HOME/.zsh_plugins.txt")
managed_sources=("$repo_dir/dotfiles/zshrc.managed" "$repo_dir/dotfiles/zsh_plugins.txt")
for ((index=0; index<${#managed_destinations[@]}; index++)); do
  destination=${managed_destinations[index]}
  # -e is false for a link to a missing file, so look for the link itself too.
  if [[ -e "$destination" || -L "$destination" ]] && ! same_regular_file "${managed_sources[index]}" "$destination"; then
    if [[ "$destination" == "$HOME/.zshrc" ]] && is_earlier_zshrc "$destination"; then
      [[ "$replace_earlier_zshrc" != true ]] || continue
      warn "$destination is the unchanged template of v0.2.0-rc.7. Preview with --replace-earlier-zshrc to replace it."
    fi
    if [[ "$APPLY_CHANGES" == true ]]; then
      die "$destination already exists and differs from the managed baseline. Merge it, then rerun."
    fi
    warn "$destination exists and differs; apply will stop until it is reviewed and merged."
  fi
done

antidote_tmp=''
publish_tmp=''
cleanup_temporary_files() {
  local exit_status=$?
  trap - EXIT
  if [[ "$APPLY_CHANGES" == true && -n "$antidote_tmp" && -d "$antidote_tmp" ]]; then
    rm -rf -- "$antidote_tmp"
  fi
  if [[ "$APPLY_CHANGES" == true && -n "$publish_tmp" ]]; then
    rm -f -- "$publish_tmp"
  fi
  exit "$exit_status"
}
trap cleanup_temporary_files EXIT

# prepare DESTINATION COMMAND...: COMMAND writes a temporary file beside
# DESTINATION, so no partial file is ever at DESTINATION.
prepare() {
  local destination=$1
  shift
  publish_tmp="$destination.tmp.REVIEW"
  if [[ "$APPLY_CHANGES" == true ]]; then
    publish_tmp=$(mktemp "$destination.tmp.XXXXXX")
  fi
  run "$@" "$publish_tmp"
}

# publish_new DESTINATION COMMAND...: puts a file at a name that must be free.
# A hard link never replaces what appeared there since the check. With -n, ln
# does not follow a link either.
publish_new() {
  local destination=$1
  prepare "$@"
  local refused="$destination was not created: something appeared there during setup, or the file system has no hard links. Nothing was replaced. Look at $destination, then preview again."
  run ln -n -- "$publish_tmp" "$destination" || die "$refused"
  if [[ "$APPLY_CHANGES" == true && ! "$destination" -ef "$publish_tmp" ]]; then
    # A folder appeared, and ln put the new name into it.
    rm -f -- "$destination/${publish_tmp##*/}"
    die "$refused"
  fi
  run rm -f -- "$publish_tmp"
  publish_tmp=''
}

# replace_earlier_file COMMAND...: puts a file in the place of the unchanged
# earlier template. A rename replaces whatever is there, so the last comparison
# comes directly before it. An edit saved between the two is still lost.
replace_earlier_file() {
  prepare "$HOME/.zshrc" "$@"
  if [[ "$APPLY_CHANGES" == true ]] && ! is_earlier_zshrc "$HOME/.zshrc"; then
    die "$HOME/.zshrc changed during setup and was not replaced. Preview again."
  fi
  run mv -f -- "$publish_tmp" "$HOME/.zshrc"
  publish_tmp=''
}

if [[ ! -d "$HOME/.antidote/.git" ]]; then
  if [[ "$APPLY_CHANGES" == true ]]; then
    antidote_tmp=$(mktemp -d "$HOME/.antidote.tmp.XXXXXX")
  else
    antidote_tmp="$HOME/.antidote.tmp.REVIEW"
  fi
  run git clone --filter=blob:none --no-checkout https://github.com/mattmc3/antidote.git "$antidote_tmp"
  run git -C "$antidote_tmp" fetch --depth 1 origin "$antidote_ref"
  run git -C "$antidote_tmp" checkout --detach FETCH_HEAD
  run mv -- "$antidote_tmp" "$HOME/.antidote"
  antidote_tmp=''
else
  if git -C "$HOME/.antidote" rev-parse --verify --quiet "$antidote_ref^{commit}" >/dev/null; then
    expected_commit=$(git -C "$HOME/.antidote" rev-parse "$antidote_ref^{commit}")
    current_commit=$(git -C "$HOME/.antidote" rev-parse HEAD)
    [[ "$current_commit" == "$expected_commit" ]] || \
      die "Existing Antidote checkout is $current_commit, not approved commit $expected_commit. Review the upgrade manually."
  else
    die "Existing Antidote checkout cannot resolve approved ref $antidote_ref. Fetch and review it manually."
  fi
  log "Existing Antidote checkout matches approved commit $current_commit."
fi

if [[ "$replace_earlier_zshrc" == true ]]; then
  # The Antidote download above can take time, so check the file again.
  is_earlier_zshrc "$HOME/.zshrc" || die "$HOME/.zshrc changed during setup. Preview again."
  log "$HOME/.zshrc is the unchanged template of v0.2.0-rc.7; it is copied, then replaced by the current template."
  if [[ ! -e "$earlier_zshrc_copy" ]]; then
    publish_new "$earlier_zshrc_copy" cp -p -- "$HOME/.zshrc"
  fi
  replace_earlier_file install -m 0644 "$repo_dir/dotfiles/zshrc.managed"
elif [[ ! -e "$HOME/.zshrc" && ! -L "$HOME/.zshrc" ]]; then
  publish_new "$HOME/.zshrc" install -m 0644 "$repo_dir/dotfiles/zshrc.managed"
fi
if [[ ! -e "$HOME/.zsh_plugins.txt" && ! -L "$HOME/.zsh_plugins.txt" ]]; then
  publish_new "$HOME/.zsh_plugins.txt" install -m 0644 "$repo_dir/dotfiles/zsh_plugins.txt"
fi

log 'Open a new Zsh session and verify completion, suggestions, highlighting, history, and mise activation.'
