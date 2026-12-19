#!/bin/sh
# shellcheck shell=sh
# Owner-authenticated Linux OS and snap update script (A11 person-step).
#
# Safety properties:
#   - POSIX sh compatible; zero exclamation marks in the script body (line 2+).
#   - Refuses to run inside any agent session (account prefix, session env
#     markers, or /proc process ancestry) per A11.
#   - Preview (--dry-run) by default. In --apply mode, acquires sudo once,
#     runs a dry-run simulation first, requires explicit confirmation if the
#     simulation contains package removals (Remv), and applies apt dist-upgrade
#     (with non-interactive dpkg conffile defaults) and snap refresh.
#   - Never auto-reboots; reports reboot=yes or reboot=no in the EXIT line.

set -eu
umask 0022

MODE="dry-run"
RUN_ID=""
RETURN_FILE=""
REBOOT_FLAG="/var/run/reboot-required"
TEST_MODE="false"

usage() {
  cat <<'EOF'
Usage: apply-os-updates-linux.sh [options]

Options:
  --dry-run             Simulate apt and snap updates without changing the host (default)
  --apply               Acquire sudo once, simulate, then apply apt and snap updates
  --run-id ID           Run identifier for the EXIT completion record
  --return-file PATH    Owner-writable file to append the EXIT completion record
  --reboot-flag PATH    Override reboot-required flag path (default: /var/run/reboot-required)
  -h, --help            Show this help text
EOF
}

die() {
  printf '[apply-os-updates] ERROR: %s\n' "$*" >&2
  exit 1
}

refuse_a11() {
  printf '[apply-os-updates] REFUSED (A11): %s\n' "$*" >&2
  exit 2
}

emit_exit_record() {
  rec_rc="$1"
  rec_status="$2"
  rec_detail="$3"
  rec_line="EXIT ${RUN_ID} ${rec_rc} ${rec_status} ${rec_detail}"
  printf '%s\n' "$rec_line"
  if [ -n "$RETURN_FILE" ]; then
    printf '%s\n' "$rec_line" >>"$RETURN_FILE"
  fi
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --dry-run)
      MODE="dry-run"
      shift
      ;;
    --apply)
      MODE="apply"
      shift
      ;;
    --run-id)
      [ "$#" -ge 2 ] || die "--run-id requires a value"
      RUN_ID="$2"
      shift 2
      ;;
    --return-file)
      [ "$#" -ge 2 ] || die "--return-file requires a value"
      RETURN_FILE="$2"
      shift 2
      ;;
    --reboot-flag)
      [ "$#" -ge 2 ] || die "--reboot-flag requires a value"
      REBOOT_FLAG="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      die "Unknown option: $1"
      ;;
  esac
done

if [ -z "$RUN_ID" ]; then
  RUN_ID=$(date -u +%Y%m%dT%H%M%SZ)
fi

if printf '%s\n' "$RUN_ID" | grep -Eq '^[A-Za-z0-9._-]+$'; then
  :
else
  die "Invalid --run-id (allowed: A-Za-z0-9._-): $RUN_ID"
fi

# Unprivileged dry-run fixture mode (never honoured as root or with --apply).
if [ -n "${AWK_OS_UPDATE_TEST_MODE:-}" ]; then
  if [ "$MODE" = "apply" ]; then
    refuse_a11 "AWK_OS_UPDATE_TEST_MODE is forbidden in --apply mode"
  fi
  if [ "$(id -u)" -eq 0 ]; then
    refuse_a11 "AWK_OS_UPDATE_TEST_MODE is forbidden as root"
  fi
  TEST_MODE="true"
fi

# ---------------------------------------------------------------------------
# A11 pre-elevation refusal checks: agent account, env markers, /proc ancestry
# ---------------------------------------------------------------------------
check_a11_session() {
  current_user=$(id -un 2>/dev/null || printf '%s' "${USER:-unknown}")
  case "$current_user" in
    agent-*)
      refuse_a11 "running under agent account ($current_user); run in the owner SSH terminal"
      ;;
  esac

  for marker in \
    ORCA_SESSION_ID ORCA_WORKER_ID ORCA_DISPATCH_ID \
    CLAUDECODE CLAUDE_CODE_ENTRYPOINT \
    CODEX_CI CODEX_THREAD_ID \
    GEMINI_CLI ANTIGRAVITY_AGENT; do
    eval "marker_val=\${${marker}:-}"
    if [ -n "$marker_val" ]; then
      refuse_a11 "agent session environment marker $marker is set"
    fi
  done

  if [ -d /proc ]; then
    walk_pid="$$"
    depth=0
    while [ "$depth" -lt 32 ] && [ "$walk_pid" -gt 1 ]; do
      depth=$((depth + 1))
      comm_file="/proc/${walk_pid}/comm"
      cmd_file="/proc/${walk_pid}/cmdline"
      stat_file="/proc/${walk_pid}/status"
      p_comm=""
      p_cmd=""
      if [ -r "$comm_file" ]; then
        p_comm=$(cat "$comm_file" 2>/dev/null || true)
      fi
      if [ -r "$cmd_file" ]; then
        p_cmd=$(tr '\000' ' ' <"$cmd_file" 2>/dev/null || true)
      fi
      case "${p_comm} ${p_cmd}" in
        *orca-daemon*|*orca-agent*|*orca-ide*|*claude-code*|*antigravity*)
          refuse_a11 "agent host ancestor detected (pid=${walk_pid}, comm=${p_comm})"
          ;;
      esac
      case "$p_comm" in
        claude|codex|grok|agy)
          refuse_a11 "agent CLI ancestor detected (pid=${walk_pid}, comm=${p_comm})"
          ;;
      esac
      next_pid=""
      if [ -r "$stat_file" ]; then
        next_pid=$(awk '$1 == "PPid:" {print $2; exit}' "$stat_file" 2>/dev/null || true)
      fi
      case "$next_pid" in
        ''|0|1) break ;;
      esac
      if [ "$next_pid" = "$walk_pid" ]; then
        break
      fi
      walk_pid="$next_pid"
    done
  fi
}

if [ "$TEST_MODE" = "false" ]; then
  check_a11_session
fi

if [ "$(uname -s)" = "Linux" ]; then
  :
else
  die "This script supports Linux only."
fi

if [ "$MODE" = "apply" ]; then
  if [ -t 0 ]; then
    :
  else
    refuse_a11 "--apply requires an interactive owner terminal (stdin is not a TTY)"
  fi
fi

# Validate return file before elevation: must be in an owner-writable directory
# and never a symbolic link.
if [ -n "$RETURN_FILE" ]; then
  if [ -L "$RETURN_FILE" ]; then
    die "--return-file must not be a symbolic link: $RETURN_FILE"
  fi
  ret_dir=$(dirname "$RETURN_FILE")
  if [ -d "$ret_dir" ]; then
    if [ -w "$ret_dir" ]; then
      :
    else
      die "--return-file directory is not writable by current user: $ret_dir"
    fi
  else
    die "--return-file parent directory does not exist: $ret_dir"
  fi
fi

# ---------------------------------------------------------------------------
# Acquire sudo once for --apply (never for --dry-run)
# ---------------------------------------------------------------------------
SUDO_PREFIX=""
if [ "$MODE" = "apply" ]; then
  if [ "$(id -u)" -ne 0 ]; then
    command -v sudo >/dev/null 2>&1 || die "sudo is required for --apply"
    printf '[apply-os-updates] Acquiring sudo once for run %s...\n' "$RUN_ID"
    sudo -v || die "sudo authentication failed"
    SUDO_PREFIX="sudo"
  fi
fi

run_priv() {
  if [ -n "$SUDO_PREFIX" ]; then
    $SUDO_PREFIX "$@"
  else
    "$@"
  fi
}

# ---------------------------------------------------------------------------
# Step 1: Read-only dry-run simulation
# ---------------------------------------------------------------------------
apt_pending=0
apt_remv_count=0
apt_removals=""
snap_pending=0

if command -v apt-get >/dev/null 2>&1; then
  if [ "$MODE" = "apply" ]; then
    printf '[apply-os-updates] Refreshing apt package lists...\n'
    run_priv apt-get -qq update || {
      emit_exit_record 1 failed "apt-get update failed"
      exit 1
    }
  fi
  sim_out=$(apt-get -s dist-upgrade 2>&1) || {
    printf '%s\n' "$sim_out" >&2
    emit_exit_record 1 failed "apt-get -s dist-upgrade simulation failed"
    exit 1
  }
  apt_pending=$(printf '%s\n' "$sim_out" | awk '/^Inst / {c++} END {print c + 0}')
  apt_removals=$(printf '%s\n' "$sim_out" | awk '/^Remv / {print}')
  apt_remv_count=$(printf '%s\n' "$sim_out" | awk '/^Remv / {c++} END {print c + 0}')
  printf '[apply-os-updates] Dry run: %s apt package(s) would be installed/upgraded, %s removed.\n' "$apt_pending" "$apt_remv_count"
  if [ "$apt_remv_count" -gt 0 ]; then
    printf '[apply-os-updates] WARNING: simulation contains %s package removal(s):\n%s\n' "$apt_remv_count" "$apt_removals" >&2
  fi
else
  printf '[apply-os-updates] apt-get not found; skipping apt.\n'
fi

if command -v snap >/dev/null 2>&1; then
  snap_list=$(snap refresh --list 2>&1 || true)
  if printf '%s\n' "$snap_list" | grep -Fq "All snaps up to date"; then
    snap_pending=0
  else
    snap_pending=$(printf '%s\n' "$snap_list" | awk 'NR > 1 && NF > 0 { if ($1 == "Name") next; c++ } END { print c + 0 }' 2>/dev/null || echo 0)
  fi
  printf '[apply-os-updates] Dry run: %s snap(s) pending refresh.\n' "$snap_pending"
fi

reboot_state="no"
if [ -e "$REBOOT_FLAG" ]; then
  reboot_state="yes"
fi

if [ "$MODE" = "dry-run" ]; then
  if [ "$apt_remv_count" -gt 0 ]; then
    emit_exit_record 0 dry-run "${apt_pending} apt (${apt_remv_count} removals), ${snap_pending} snap, reboot=${reboot_state}"
  else
    emit_exit_record 0 dry-run "${apt_pending} apt, ${snap_pending} snap, reboot=${reboot_state}"
  fi
  exit 0
fi

if [ "$apt_remv_count" -gt 0 ]; then
  printf '[apply-os-updates] Package removal(s) detected in simulation; type YES to confirm or anything else to abort: '
  confirm_remv=""
  read -r confirm_remv || confirm_remv=""
  if [ "$confirm_remv" = "YES" ]; then
    printf '[apply-os-updates] Removals explicitly confirmed by operator.\n'
  else
    emit_exit_record 1 aborted "apt-get simulation contains ${apt_remv_count} removal(s); explicit confirmation not given"
    exit 1
  fi
fi

# ---------------------------------------------------------------------------
# Step 2: Apply updates cleanly (no mid-way prompts, no silent auto-reboot)
# ---------------------------------------------------------------------------
upgraded_apt=0
upgraded_snap=0

if command -v apt-get >/dev/null 2>&1; then
  if [ "$apt_pending" -gt 0 ] || [ "$apt_remv_count" -gt 0 ]; then
    printf '[apply-os-updates] Applying %s apt update(s)...\n' "$apt_pending"
    run_priv env DEBIAN_FRONTEND=noninteractive apt-get -y \
      -o Dpkg::Options::=--force-confdef \
      -o Dpkg::Options::=--force-confold \
      dist-upgrade || {
      emit_exit_record 1 failed "apt-get dist-upgrade failed"
      exit 1
    }
    upgraded_apt="$apt_pending"
  fi
fi

if command -v snap >/dev/null 2>&1 && [ "$snap_pending" -gt 0 ]; then
  printf '[apply-os-updates] Refreshing %s snap(s)...\n' "$snap_pending"
  run_priv snap refresh || {
    emit_exit_record 1 failed "snap refresh failed"
    exit 1
  }
  upgraded_snap="$snap_pending"
fi

reboot_state="no"
if [ -e "$REBOOT_FLAG" ]; then
  reboot_state="yes"
  printf '[apply-os-updates] NOTICE: %s is present. Reboot is required; this script never auto-reboots.\n' "$REBOOT_FLAG"
fi

emit_exit_record 0 log-ok "${upgraded_apt} apt, ${upgraded_snap} snap, reboot=${reboot_state}"
exit 0
