#!/usr/bin/env bash

set -Eeuo pipefail

repo_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
fixture_dir=$(mktemp -d)
trap 'rm -r "$fixture_dir"' EXIT

# The account and hardening scripts only need OS identity mocked for preview;
# no host state or privileged command is touched by these tests.
printf '%s\n' '#!/bin/sh' 'if [ "${1:-}" = "-s" ]; then echo Linux; else /usr/bin/uname "$@"; fi' >"$fixture_dir/uname"
printf '%s\n' '#!/bin/sh' 'exit 1' >"$fixture_dir/getent"
printf '%s\n' '#!/bin/sh' 'exit 1' >"$fixture_dir/id"
chmod 0755 "$fixture_dir/uname" "$fixture_dir/getent" "$fixture_dir/id"

preview=$(PATH="$fixture_dir:$PATH" "$repo_dir/scripts/setup-accounts-linux.sh" \
  --agent agent-01 --human alice --admin admin-01 --operator alice)
grep -Fq 'usermod --append --groups agent-01-operators alice' <<<"$preview"
grep -Fq 'this script never creates, changes, or locks passwords' <<<"$preview"
# K4: every interactive home is private to its owner.
for account in agent-01 alice admin-01; do
  grep -Fq "chmod 0700 /home/$account" <<<"$preview"
done
# K1: the polkit deny rule for agent-* accounts is installed root-owned.
grep -Fq 'install -o root -g root -m 0644' <<<"$preview"
grep -Fq '/etc/polkit-1/rules.d/10-agent-workstation-deny.rules' <<<"$preview"

# An inherited variable must never bypass the explicit --apply boundary.
hostile_preview=$(APPLY_CHANGES=true PATH="$fixture_dir:$PATH" \
  "$repo_dir/scripts/setup-accounts-linux.sh" --agent agent-01 --human alice \
  --admin admin-01 --operator alice)
grep -Fq 'useradd --create-home' <<<"$hostile_preview"
if grep -Fq 'Apply mode requires root' <<<"$hostile_preview"; then
  printf 'Inherited APPLY_CHANGES unexpectedly enabled apply mode.\n' >&2
  exit 1
fi

if PATH="$fixture_dir:$PATH" "$repo_dir/scripts/setup-accounts-linux.sh" \
  --agent agent-01 --admin agent-01 >/dev/null 2>&1; then
  printf 'Expected agent/admin overlap to be rejected.\n' >&2
  exit 1
fi

hardening_preview=$(PATH="$fixture_dir:$PATH" "$repo_dir/scripts/harden-remote-access-linux.sh" \
  --agent agent-01 --ssh-user alice --ssh-user admin-01)
grep -Fq 'AllowUsers admin-01 alice' <<<"$hardening_preview"
grep -Fq 'DenyUsers agent-01' <<<"$hardening_preview"

if PATH="$fixture_dir:$PATH" "$repo_dir/scripts/harden-remote-access-linux.sh" \
  --agent agent-01 --ssh-user agent-01 >/dev/null 2>&1; then
  printf 'Expected direct SSH for the agent account to be rejected.\n' >&2
  exit 1
fi

if PATH="$fixture_dir:$PATH" "$repo_dir/scripts/harden-remote-access-linux.sh" \
  --agent agent-01 --ssh-user alice --ssh-user alice >/dev/null 2>&1; then
  printf 'Expected duplicate SSH users to be rejected.\n' >&2
  exit 1
fi

if TMUX='' "$repo_dir/agentctl/agentctl" detach >/dev/null 2>&1; then
  printf 'Expected detach outside tmux to be rejected.\n' >&2
  exit 1
fi

# Exercise the same pure authorization predicates sourced by the installed
# privileged helper. The fake id command models one operator, one viewer, and
# one unauthorized account without requiring local account mutation.
printf '%s\n' '#!/bin/sh' \
  'case "${3:-}" in op) echo "op agent-01-operators" ;; view) echo "view agent-01-viewers" ;; *) echo "outsider" ;; esac' \
  >"$fixture_dir/id"
chmod 0755 "$fixture_dir/id"
AGENTCTL_OPERATOR_GROUP=agent-01-operators
AGENTCTL_VIEWER_GROUP=agent-01-viewers
export AGENTCTL_OPERATOR_GROUP AGENTCTL_VIEWER_GROUP
# shellcheck source=../agentctl/agentctl-policy
source "$repo_dir/agentctl/agentctl-policy"
PATH="$fixture_dir:$PATH" agentctl_is_operator op
PATH="$fixture_dir:$PATH" agentctl_is_viewer view
if PATH="$fixture_dir:$PATH" agentctl_is_viewer outsider; then
  printf 'Expected outsider to be rejected by agentctl policy.\n' >&2
  exit 1
fi

# The installer preview must expose the exact sudoers delegation for review.
printf '%s\n' '#!/bin/sh' \
  'if [ "${1:-}" = "-nG" ]; then echo "${3:-user}"; elif [ "${1:-}" = "-u" ]; then echo 1000; else exit 0; fi' \
  >"$fixture_dir/id"
printf '%s\n' '#!/bin/sh' 'exit 0' >"$fixture_dir/getent"
chmod 0755 "$fixture_dir/id" "$fixture_dir/getent"
agentctl_preview=$(PATH="$fixture_dir:$PATH" "$repo_dir/scripts/install-agentctl-linux.sh" \
  --agent agent-01 --target ac-ws-001)
grep -Fq '%agent-01-operators ALL=(agent-01) NOPASSWD: /usr/local/libexec/agentctl-session *' <<<"$agentctl_preview"
grep -Fq '%agent-01-viewers ALL=(agent-01) NOPASSWD: /usr/local/libexec/agentctl-observe *' <<<"$agentctl_preview"
if grep -Fq '%agent-01-viewers ALL=(agent-01) NOPASSWD: /usr/local/libexec/agentctl-session *' <<<"$agentctl_preview"; then
  printf 'Viewer group must not receive the mutating agentctl entry point.\n' >&2
  exit 1
fi
grep -Fq "AGENTCTL_TARGET='ac-ws-001'" <<<"$agentctl_preview"
grep -Fq 'help|list|status|observe)' "$repo_dir/agentctl/agentctl-observe"
grep -Fq 'action=${1:-help}' "$repo_dir/agentctl/agentctl"
grep -Fq '"$observer" "$action" "$@"' "$repo_dir/agentctl/agentctl"
grep -Fq 'tmux attach-session -t "=$session"' "$repo_dir/agentctl/agentctl-session"
# With the resource policy installed, agent sessions start inside its slice.
grep -Fq 'launcher=(systemd-run --user --scope --quiet --collect --slice=agent-work.slice --)' "$repo_dir/agentctl/agentctl-session"
# K3: agentctl shell also starts under the agent's user manager, in the slice.
grep -Fq 'exec "${launcher[@]}" /bin/zsh -l' "$repo_dir/agentctl/agentctl-session"
if grep -Fxq '    exec /bin/zsh -l' "$repo_dir/agentctl/agentctl-session"; then
  printf 'agentctl shell must not start outside the user manager.\n' >&2
  exit 1
fi
# K5: delegated processes find the agent's D-Bus session (and so its keyring),
# and the unlock password is read hidden and passed only on stdin.
grep -Fq 'DBUS_SESSION_BUS_ADDRESS="unix:path=$XDG_RUNTIME_DIR/bus"' "$repo_dir/agentctl/agentctl-session"
grep -Fq 'IFS= read -rs password' "$repo_dir/agentctl/agentctl-session"
grep -Fq "printf '%s' \"\$password\" |" "$repo_dir/agentctl/agentctl-session"
grep -Fq 'gnome-keyring-daemon --unlock --control-directory="$GNOME_KEYRING_CONTROL"' "$repo_dir/agentctl/agentctl-session"
grep -Fq 'GNOME_KEYRING_CONTROL="$XDG_RUNTIME_DIR/keyring"' "$repo_dir/agentctl/agentctl-session"
if grep -E 'gnome-keyring-daemon[^|]*\$password' "$repo_dir/agentctl/agentctl-session"; then
  printf 'The keyring password must never be a command argument.\n' >&2
  exit 1
fi

# K2: agentctl sessions get their own pty, and the original sudo also drops
# display and Kerberos variables. sudo-rs has no env_delete, so it gets none.
printf '%s\n' '#!/bin/sh' 'echo "sudo-rs 0.2.13-0ubuntu1"' >"$fixture_dir/sudo"
chmod 0755 "$fixture_dir/sudo"
rs_preview=$(PATH="$fixture_dir:$PATH" "$repo_dir/scripts/install-agentctl-linux.sh" \
  --agent agent-alice --target ac-ws-001)
grep -Fq 'Defaults>agent-alice use_pty' <<<"$rs_preview"
grep -Fq '%agent-alice-operators ALL=(agent-alice) NOPASSWD: /usr/local/libexec/agentctl-session *' <<<"$rs_preview"
if grep -Fq 'env_delete' <<<"$rs_preview"; then
  printf 'sudo-rs has no env_delete; the drop-in must not write it.\n' >&2
  exit 1
fi
printf '%s\n' '#!/bin/sh' 'echo "Sudo version 1.9.15p5"' >"$fixture_dir/sudo"
classic_preview=$(PATH="$fixture_dir:$PATH" "$repo_dir/scripts/install-agentctl-linux.sh" \
  --agent agent-alice --target ac-ws-001)
grep -Fq 'Defaults>agent-alice use_pty' <<<"$classic_preview"
grep -Fq 'Defaults>agent-alice env_delete+="DISPLAY XAUTHORITY KRB5CCNAME"' <<<"$classic_preview"
rm "$fixture_dir/sudo"

# A documented helper must also resolve its repository when invoked by a bare
# filename from scripts/, not only through a path containing a slash.
bare_agentctl_preview=$(cd "$repo_dir/scripts" && PATH="$fixture_dir:$PATH" \
  bash install-agentctl-linux.sh --agent agent-01 --target ac-ws-001)
grep -Fq "AGENTCTL_TARGET='ac-ws-001'" <<<"$bare_agentctl_preview"

# A local .deb path must be normalized before apt could consume it.
touch "$fixture_dir/example.deb"
printf '%s\n' '#!/bin/sh' \
  'case "${3:-}" in Package) echo example ;; Version) echo 1.0 ;; Architecture) echo amd64 ;; esac' \
  >"$fixture_dir/dpkg-deb"
printf '%s\n' '#!/bin/sh' \
  'printf "%064d  %s\n" 0 "${1:-}"' >"$fixture_dir/sha256sum"
chmod 0755 "$fixture_dir/dpkg-deb" "$fixture_dir/sha256sum"
deb_preview=$(cd "$fixture_dir" && PATH="$fixture_dir:$PATH" \
  "$repo_dir/scripts/install-local-deb-linux.sh" --package example.deb \
  --expected-sha256 0000000000000000000000000000000000000000000000000000000000000000)
expected_deb_path=$(realpath "$fixture_dir/example.deb")
grep -Fq "File:         $expected_deb_path" <<<"$deb_preview"

# NoMachine installation must be refused unless the UFW firewall is active.
deb_stubs="$fixture_dir/deb-stubs"
mkdir -p "$deb_stubs"
cp "$fixture_dir/uname" "$fixture_dir/sha256sum" "$deb_stubs/"
printf '%s\n' '#!/bin/sh' \
  'case "${3:-}" in Package) echo "$STUB_DEB_PACKAGE" ;; Version) echo 8.14.2 ;; Architecture) echo amd64 ;; esac' \
  >"$deb_stubs/dpkg-deb"
printf '%s\n' '#!/bin/sh' 'printf "%s\n" "$*" >>"$STUB_APT_LOG"' >"$deb_stubs/apt-get"
printf '%s\n' '#!/bin/sh' \
  'if [ "${STUB_UFW_EXIT:-0}" -ne 0 ]; then exit "$STUB_UFW_EXIT"; fi' \
  'printf "%s\n" "${STUB_UFW_STATUS:-Status: inactive}"' >"$deb_stubs/ufw"
chmod 0755 "$deb_stubs/dpkg-deb" "$deb_stubs/apt-get" "$deb_stubs/ufw"
zero_sha256=0000000000000000000000000000000000000000000000000000000000000000

nomachine_preview=$(STUB_DEB_PACKAGE=nomachine PATH="$deb_stubs:$PATH" \
  "$repo_dir/scripts/install-local-deb-linux.sh" --package "$fixture_dir/example.deb" \
  --expected-sha256 "$zero_sha256")
grep -Fq 'active UFW firewall' <<<"$nomachine_preview"

run_deb_apply_as_root_stub() {
  (
    # shellcheck source=../scripts/install-local-deb-linux.sh
    source "$repo_dir/scripts/install-local-deb-linux.sh"
    PATH="$deb_stubs:$PATH"
    # shellcheck disable=SC2034
    UFW_DEFAULTS_FILE="${STUB_UFW_DEFAULTS:-$fixture_dir/ufw-defaults-safe}"
    require_root_for_apply() { :; }
    main --package "$fixture_dir/example.deb" --expected-sha256 "$zero_sha256" --apply
  )
}

printf '%s\n' 'DEFAULT_INPUT_POLICY="DROP"' 'DEFAULT_FORWARD_POLICY="DROP"' >"$fixture_dir/ufw-defaults-safe"
printf '%s\n' 'DEFAULT_INPUT_POLICY="ACCEPT"' 'DEFAULT_FORWARD_POLICY="DROP"' >"$fixture_dir/ufw-defaults-allow-in"
printf '%s\n' 'DEFAULT_INPUT_POLICY="DROP"' 'DEFAULT_FORWARD_POLICY="ACCEPT"' >"$fixture_dir/ufw-defaults-allow-fwd"

for pkg in nomachine nomachine-enterprise-desktop; do
  rm -f "$fixture_dir/apt.log"
  if STUB_DEB_PACKAGE="$pkg" STUB_UFW_STATUS='Status: inactive' STUB_APT_LOG="$fixture_dir/apt.log" \
    run_deb_apply_as_root_stub >/dev/null 2>"$fixture_dir/deb.err"; then
    printf 'Expected %s apply with inactive firewall to be refused.\n' "$pkg" >&2
    exit 1
  fi
  grep -Fq 'UFW firewall is inactive' "$fixture_dir/deb.err"
  if [[ -e "$fixture_dir/apt.log" ]]; then
    printf 'Expected apt-get not to run when %s is refused.\n' "$pkg" >&2
    exit 1
  fi
done

# Active UFW with default allow (input or forward) or missing defaults must refuse NoMachine.
for defaults_file in "$fixture_dir/ufw-defaults-allow-in" "$fixture_dir/ufw-defaults-allow-fwd" "$fixture_dir/ufw-defaults-missing"; do
  rm -f "$fixture_dir/apt.log"
  if STUB_DEB_PACKAGE=nomachine STUB_UFW_STATUS='Status: active' \
    STUB_UFW_DEFAULTS="$defaults_file" STUB_APT_LOG="$fixture_dir/apt.log" \
    run_deb_apply_as_root_stub >/dev/null 2>"$fixture_dir/deb.err"; then
    printf 'Expected nomachine apply with unsafe UFW defaults (%s) to be refused.\n' "$defaults_file" >&2
    exit 1
  fi
  if [[ -e "$fixture_dir/apt.log" ]]; then
    printf 'Expected apt-get not to run when UFW defaults (%s) are unsafe.\n' "$defaults_file" >&2
    exit 1
  fi
done

rm -f "$fixture_dir/apt.log"
if STUB_DEB_PACKAGE=nomachine STUB_UFW_EXIT=1 STUB_APT_LOG="$fixture_dir/apt.log" \
  run_deb_apply_as_root_stub >/dev/null 2>&1; then
  printf 'Expected nomachine apply to fail closed when ufw status fails.\n' >&2
  exit 1
fi
if [[ -e "$fixture_dir/apt.log" ]]; then
  printf 'Expected apt-get not to run when ufw status fails.\n' >&2
  exit 1
fi

rm -f "$fixture_dir/apt.log"
STUB_DEB_PACKAGE=nomachine STUB_UFW_STATUS='Status: active' \
  STUB_UFW_DEFAULTS="$fixture_dir/ufw-defaults-safe" STUB_APT_LOG="$fixture_dir/apt.log" \
  run_deb_apply_as_root_stub >/dev/null
grep -Fq "install -y -- $expected_deb_path" "$fixture_dir/apt.log"

rm -f "$fixture_dir/apt.log"
STUB_DEB_PACKAGE=example STUB_UFW_STATUS='Status: inactive' STUB_APT_LOG="$fixture_dir/apt.log" \
  run_deb_apply_as_root_stub >/dev/null
grep -Fq "install -y -- $expected_deb_path" "$fixture_dir/apt.log"

# Firewall and sudo parsers must fail closed on the cases missed by the first
# implementation, while accepting the exact tailnet-only and outbound forms.
# shellcheck source=../scripts/lib/common.sh
source "$repo_dir/scripts/lib/common.sh"
ufw_rule_is_unsafe 'ufw limit 22/tcp' 4000
ufw_rule_is_unsafe 'ufw route allow in on eth0 to any port 443 proto tcp' 4000
ufw_rule_is_unsafe 'ufw route allow in on eth0 out on tailscale0 to any port 22 proto tcp' 4000
ufw_rule_is_unsafe 'ufw allow in on tailscale0 to any port 8080 proto tcp' 4000
if ufw_rule_is_unsafe 'ufw allow in on tailscale0 to any port 22 proto tcp' 4000; then
  printf 'Expected a tailscale0-only UFW rule to be accepted.\n' >&2
  exit 1
fi
if ufw_rule_is_unsafe 'ufw allow out 443/tcp' 4000; then
  printf 'Expected an outbound UFW rule to be accepted.\n' >&2
  exit 1
fi
safe_rules=$'ufw allow out 443/tcp\nufw allow in on tailscale0 to any port 22 proto tcp'
if unsafe=$(first_unsafe_ufw_rule 4000 <<<"$safe_rules"); then
  printf 'Expected the complete safe UFW rule set to pass, got: %s\n' "$unsafe" >&2
  exit 1
fi
unsafe_rules=$'ufw allow in on tailscale0 to any port 22 proto tcp\nufw allow 8080/tcp'
[[ $(first_unsafe_ufw_rule 4000 <<<"$unsafe_rules") == 'ufw allow 8080/tcp' ]]
ufw_default_policies_are_safe $'DEFAULT_INPUT_POLICY="DROP"\nDEFAULT_FORWARD_POLICY="DROP"'
if ufw_default_policies_are_safe $'DEFAULT_INPUT_POLICY="ACCEPT"\nDEFAULT_FORWARD_POLICY="DROP"'; then
  printf 'Expected an allow-incoming UFW default to be rejected.\n' >&2
  exit 1
fi
sudo_policy_has_command_grants 'User agt may run the following commands on host:'
if sudo_policy_has_command_grants 'User agt is not allowed to run sudo on host.'; then
  printf 'Expected a no-sudo policy to be accepted.\n' >&2
  exit 1
fi
[[ $(calculate_tasks_max $((16 * 1024 * 1024))) == 4096 ]]
[[ $(calculate_tasks_max $((64 * 1024 * 1024))) == 8192 ]]
[[ $(calculate_tasks_max $((256 * 1024 * 1024))) == 16384 ]]
read -r memory_high memory_max swap_max < <(
  calculate_memory_shares $((64 * 1024 * 1024)) 70 80 10 10
)
((memory_high == 64 * 1024 * 1024 * 70 / 100))
((memory_max == 64 * 1024 * 1024 * 80 / 100))
((swap_max == 64 * 1024 * 1024 * 10 / 100))
if calculate_memory_shares $((16 * 1024 * 1024)) 70 95 10 10 >/dev/null; then
  printf 'Expected a 95%% ceiling to break the 10%% reserve.\n' >&2
  exit 1
fi

cat >"$fixture_dir/authorized_keys" <<'EOF'
# ignored ssh-ed25519 AAAA-comment
restrict,pty ssh-ed25519 AAAA-optioned
EOF
authorized_keys_has_usable_key "$fixture_dir/authorized_keys"
printf '%s\n' 'ssh-ed25519 AAAA-direct' >"$fixture_dir/authorized_keys"
authorized_keys_has_usable_key "$fixture_dir/authorized_keys"
for key_type in \
  sk-ssh-ed25519@openssh.com \
  sk-ecdsa-sha2-nistp256@openssh.com \
  ssh-ed25519-cert-v01@openssh.com \
  ecdsa-sha2-nistp256-cert-v01@openssh.com \
  sk-ssh-ed25519-cert-v01@openssh.com; do
  printf '%s %s\n' "$key_type" 'AAAA-key' >"$fixture_dir/authorized_keys"
  authorized_keys_has_usable_key "$fixture_dir/authorized_keys"
done
printf '%s\n' '# ssh-ed25519 AAAA-comment-only' >"$fixture_dir/authorized_keys"
if authorized_keys_has_usable_key "$fixture_dir/authorized_keys"; then
  printf 'Expected a comment-only authorized_keys file to be rejected.\n' >&2
  exit 1
fi

# The optional-tool selection is part of the desired mise configuration and
# must remain idempotent on a second apply.
printf '%s\n' '#!/bin/sh' 'exit 0' >"$fixture_dir/mise"
chmod 0755 "$fixture_dir/mise"
tooling_home="$fixture_dir/tooling-home"
mkdir -p "$tooling_home"
HOME="$tooling_home" PATH="$fixture_dir:$PATH" \
  "$repo_dir/scripts/install-user-tooling.sh" --agents --gws --apply >/dev/null
cp "$tooling_home/.config/mise/config.toml" "$fixture_dir/first-mise-config.toml"
HOME="$tooling_home" PATH="$fixture_dir:$PATH" \
  "$repo_dir/scripts/install-user-tooling.sh" --agents --gws --apply >/dev/null
cmp -s "$fixture_dir/first-mise-config.toml" "$tooling_home/.config/mise/config.toml"
grep -Fq '"npm:@googleworkspace/cli" = "latest"' "$tooling_home/.config/mise/config.toml"

# Hardware-specific driver automation must remain preview-only by default and
# disclose its immutable source verification and Secure Boot boundary.
driver_preview=$(PATH="$fixture_dir:$PATH" "$repo_dir/scripts/install-ms-s1-r8127-dkms.sh")
grep -Fq '0b82eab2c29596aa5479690362544d8ce4d61d55' <<<"$driver_preview"
grep -Fq '6f0baecb54ff88ddfd225423ce2f5a365f0755336288810e67a3b6b88dff261c' <<<"$driver_preview"
grep -Fq 'does not disable Secure Boot' <<<"$driver_preview"
grep -Fq 'linux-headers-generic' "$repo_dir/scripts/install-ms-s1-r8127-dkms.sh"
grep -Fq 'mokutil --test-key' "$repo_dir/scripts/install-ms-s1-r8127-dkms.sh"
grep -Fq 'runuser -u "$build_user"' "$repo_dir/scripts/install-ms-s1-r8127-dkms.sh"

hostile_driver_preview=$(APPLY_CHANGES=true PATH="$fixture_dir:$PATH" \
  "$repo_dir/scripts/install-ms-s1-r8127-dkms.sh")
grep -Fq 'Preview only' <<<"$hostile_driver_preview"

# As root, common.sh re-runs its caller under `env -i`. That is safe only for a
# real script file that sourced it: from `bash -c`, $0 is a label (the setup
# verifier passes `verify`) and re-running it could execute an unrelated file.
reexec_script="$fixture_dir/sources-common.sh"
printf '%s\n' '#!/usr/bin/env bash' "source '$repo_dir/scripts/lib/common.sh'" 'kit_can_reexec_clean' >"$reexec_script"
chmod 0755 "$reexec_script"
"$reexec_script" || { printf 'Expected a sourcing script file to be re-runnable.\n' >&2; exit 1; }
if bash -c 'source "$1"; kit_can_reexec_clean' verify "$repo_dir/scripts/lib/common.sh"; then
  printf 'Expected bash -c with a label in $0 not to be re-run.\n' >&2
  exit 1
fi
if bash -c 'source "$1"; kit_can_reexec_clean' "$reexec_script" "$repo_dir/scripts/lib/common.sh"; then
  printf 'Expected bash -c whose $0 names a file not to be re-run.\n' >&2
  exit 1
fi

# Plain `ufw status` omits the IN direction; verbose output shows it. Both must
# verify, while outgoing, routed and unscoped rules must not.
(
  # shellcheck disable=SC1091
  source "$repo_dir/scripts/lib/common.sh"
  for form in plain verbose; do
    for rule in 22/tcp 4000/tcp 4000/udp; do
      ufw_status_allows_in "$rule" tailscale0 <"$repo_dir/tests/fixtures/ufw/status-$form.txt" ||
        { printf 'Expected %s to verify in %s ufw status.\n' "$rule" "$form" >&2; exit 1; }
    done
  done
  for rule in 22/tcp 4000/tcp 4000/udp 6768/tcp; do
    if ufw_status_allows_in "$rule" tailscale0 <"$repo_dir/tests/fixtures/ufw/status-not-inbound.txt"; then
      printf 'Expected %s not to count as an inbound tailscale0 allow.\n' "$rule" >&2
      exit 1
    fi
  done
)

# The Ubuntu package check needs every required unit enabled, not just one:
# `systemctl is-enabled a b c` succeeds when any one of them is enabled.
if grep -qs '^ID=ubuntu$' /etc/os-release; then
  check_stubs="$fixture_dir/package-check"
  mkdir -p "$check_stubs"
  printf '%s\n' '#!/bin/sh' 'exit 0' >"$check_stubs/python3"
  # Report fail2ban disabled and both apt timers enabled.
  printf '%s\n' '#!/bin/sh' '[ "$1" = is-enabled ] || exit 1' \
    'for unit; do case "$unit" in fail2ban) exit 1 ;; esac; done' 'exit 0' >"$check_stubs/systemctl"
  chmod 0755 "$check_stubs/python3" "$check_stubs/systemctl"
  if PATH="$check_stubs:$PATH" "$repo_dir/scripts/bootstrap-linux.sh" --check >/dev/null 2>&1; then
    printf 'Expected a disabled fail2ban to fail the package check.\n' >&2
    exit 1
  fi
  printf '%s\n' '#!/bin/sh' '[ "$1" = is-enabled ] || exit 1' 'exit 0' >"$check_stubs/systemctl"
  PATH="$check_stubs:$PATH" "$repo_dir/scripts/bootstrap-linux.sh" --check >/dev/null
else
  printf 'SKIP package unit check: needs Ubuntu (/etc/os-release); runs in hosted CI.\n'
fi

# As root the wrapper must fix PATH and the interpreter before any external
# command runs, so the root block must come first after the shell options.
first_code=$(grep -vE '^[[:space:]]*(#|$)' "$repo_dir/scripts/setup-workstation.sh" | sed -n '2,4p')
grep -Fq 'if [[ $EUID -eq 0 ]]; then' <<<"$first_code"
grep -Fq 'PATH=/usr/bin:/bin:/usr/sbin:/sbin' <<<"$first_code"

# Root may run only a root-owned, non-writable staged copy. The guard is
# defined in the wrapper itself so root sources nothing from the checkout first.
guard_fn=$(sed -n '/^path_is_root_controlled() {/,/^}/p' "$repo_dir/scripts/setup-workstation.sh")
[[ -n "$guard_fn" ]] || { printf 'Root path guard not found in the wrapper.\n' >&2; exit 1; }
eval "$guard_fn"
# /usr is root-owned and a real directory on macOS and Ubuntu. Do not use
# /usr/bin/true: on Ubuntu 26.04 it is a symlink (coreutils), correctly refused.
path_is_root_controlled /usr || { printf 'Expected a root-owned system path to pass.\n' >&2; exit 1; }
user_file="$fixture_dir/user-owned"
: >"$user_file"
if [[ ${EUID:-$(id -u)} -ne 0 ]] && path_is_root_controlled "$user_file"; then
  printf 'Expected a user-owned path to be rejected.\n' >&2
  exit 1
fi
ln -s /usr/bin/true "$fixture_dir/linked"
if path_is_root_controlled "$fixture_dir/linked"; then
  printf 'Expected a symlinked path to be rejected.\n' >&2
  exit 1
fi
if path_is_root_controlled relative/path; then
  printf 'Expected a relative path to be rejected.\n' >&2
  exit 1
fi

# Host audit UFW mDNS approval: declared non-mesh LAN 5353/udp passes,
# unexplained 5353/udp (off, undeclared interface, any interface, or tailscale0) fails.
# shellcheck source=../scripts/lib/common.sh
source "$repo_dir/scripts/lib/common.sh"
if printf '%s\n' \
  'ufw allow in on tailscale0 to any port 22 proto tcp' \
  'ufw allow in on eth0 to any port 5353 proto udp' \
  | first_unsafe_ufw_rule 4000 'eth0' >/dev/null; then
  printf 'Expected declared mDNS 5353/udp rule on eth0 to be approved.\n' >&2
  exit 1
fi
if ! printf '%s\n' \
  'ufw allow in on eth0 to any port 5353 proto udp' \
  | first_unsafe_ufw_rule 4000 '' >/dev/null; then
  printf 'Expected unexplained 5353/udp rule under mdns=off to fail.\n' >&2
  exit 1
fi
if ! printf '%s\n' \
  'ufw allow in on wlan0 to any port 5353 proto udp' \
  | first_unsafe_ufw_rule 4000 'eth0' >/dev/null; then
  printf 'Expected unexplained 5353/udp rule on wlan0 to fail.\n' >&2
  exit 1
fi
if ! printf '%s\n' \
  'ufw allow in on tailscale0 to any port 5353 proto udp' \
  | first_unsafe_ufw_rule 4000 'tailscale0 eth0' >/dev/null; then
  printf 'Expected 5353/udp rule on tailscale0 to always fail.\n' >&2
  exit 1
fi
if ! printf '%s\n' \
  'ufw allow 5353/udp' \
  | first_unsafe_ufw_rule 4000 'eth0' >/dev/null; then
  printf 'Expected global 5353/udp rule on any interface to fail.\n' >&2
  exit 1
fi

# validate-host.sh missing flag values must emit clear diagnostics (no printf option error).
missing_mode_err=$("$repo_dir/scripts/validate-host.sh" --mdns-mode 2>&1 || true)
grep -Fq -- '--mdns-mode requires a value.' <<<"$missing_mode_err"
if grep -Fq 'invalid option' <<<"$missing_mode_err"; then
  printf 'Unexpected printf option error on --mdns-mode: %s\n' "$missing_mode_err" >&2
  exit 1
fi
missing_iface_err=$("$repo_dir/scripts/validate-host.sh" --mdns-interface 2>&1 || true)
grep -Fq -- '--mdns-interface requires a value.' <<<"$missing_iface_err"
if grep -Fq 'invalid option' <<<"$missing_iface_err"; then
  printf 'Unexpected printf option error on --mdns-interface: %s\n' "$missing_iface_err" >&2
  exit 1
fi

# Avahi config check in common.sh: matches valid config, rejects missing publish-workstation=no or tailscale0.
printf '[server]\nallow-interfaces=eth0\ndeny-interfaces=tailscale0\n[publish]\npublish-workstation=no\n' \
  | avahi_config_matches_mdns on-interfaces 'eth0'
if printf '[server]\nallow-interfaces=eth0,tailscale0\n[publish]\npublish-workstation=no\n' \
  | avahi_config_matches_mdns on-interfaces 'eth0'; then
  printf 'Expected tailscale0 in avahi allow-interfaces to fail.\n' >&2
  exit 1
fi
if printf '[server]\nallow-interfaces=eth0\n[publish]\npublish-workstation=yes\n' \
  | avahi_config_matches_mdns on-interfaces 'eth0'; then
  printf 'Expected publish-workstation=yes to fail.\n' >&2
  exit 1
fi
printf '[server]\ndeny-interfaces=tailscale0\n[publish]\npublish-workstation=no\n' \
  | avahi_config_matches_mdns off ''
if printf '[server]\nallow-interfaces=eth0\n[publish]\npublish-workstation=no\n' \
  | avahi_config_matches_mdns off ''; then
  printf 'Expected non-empty allow-interfaces under mdns=off to fail.\n' >&2
  exit 1
fi

# Avahi systemd state check: empty/failed query fails closed; off requires
# inactive + disabled/masked/static/not-found; on/on-interfaces require active + enabled.
avahi_service_state_matches_mdns off inactive disabled
avahi_service_state_matches_mdns off inactive masked-runtime
avahi_service_state_matches_mdns on-interfaces active enabled
avahi_service_state_matches_mdns on active enabled-runtime
if avahi_service_state_matches_mdns off '' ''; then
  printf 'Expected failed/empty systemd query to fail closed under mdns=off.\n' >&2
  exit 1
fi
if avahi_service_state_matches_mdns off active disabled; then
  printf 'Expected active avahi-daemon to fail under mdns=off.\n' >&2
  exit 1
fi
if avahi_service_state_matches_mdns on-interfaces inactive enabled; then
  printf 'Expected inactive avahi-daemon to fail under on-interfaces.\n' >&2
  exit 1
fi

printf 'Shell behavior tests passed.\n'
