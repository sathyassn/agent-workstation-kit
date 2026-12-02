#!/usr/bin/env bash

set -Eeuo pipefail

usage() {
  printf 'Usage: %s [--account NAME]\n' "${0##*/}"
}

account=''
agent_account=''
case "${1:-}" in
  --account)
    if [[ $# -ne 2 || -z "${2:-}" || "$2" == -* ]]; then
      usage >&2
      exit 2
    fi
    account=$2
    ;;
  -h|--help)
    usage
    exit 0
    ;;
  -*)
    usage >&2
    exit 2
    ;;
  *)
    # Keep the original positional account listing on Linux.
    if [[ $# -gt 1 ]]; then
      usage >&2
      exit 2
    fi
    agent_account=${1:-}
    ;;
esac

unavailable() {
  printf '%s=unavailable\n' "$@"
}

show_reading() {
  local key=$1
  shift
  "$@" 2>/dev/null || unavailable "$key"
}

show_top_processes() {
  local key=$1 limit=$2
  shift 2
  # Read the full stream so the row limit cannot send SIGPIPE to ps.
  ps "$@" 2>/dev/null | sed -n "1,${limit}p" || unavailable "$key"
}

show_mac_memory() {
  local ram swap
  if ram=$(sysctl -n hw.memsize 2>/dev/null) && [[ "$ram" =~ ^[0-9]+$ ]]; then
    printf 'ram_total_bytes=%s\n' "$ram"
  else
    unavailable ram_total_bytes
  fi

  if swap=$(LC_ALL=C sysctl vm.swapusage 2>/dev/null) &&
    printf '%s\n' "$swap" | LC_ALL=C awk '
      $1 == "vm.swapusage:" {
        for (i = 2; i + 2 <= NF; i += 3)
          if ($(i+1) == "=" && $(i+2) ~ /^[0-9]+([.][0-9]+)?M$/)
            value[$i] = $(i+2)
      }
      END {
        printf "swap_total=%s\n", ("total" in value ? value["total"] : "unavailable")
        printf "swap_used=%s\n", ("used" in value ? value["used"] : "unavailable")
        printf "swap_free=%s\n", ("free" in value ? value["free"] : "unavailable")
      }
    '; then
    return
  fi
  unavailable swap_total swap_used swap_free
}

show_account_summary() {
  local account_uid summary
  printf '\nAccount activity for %s\n' "$1"
  if account_uid=$(id -u "$1" 2>/dev/null) && [[ "$account_uid" =~ ^[0-9]+$ ]] &&
    summary=$(LC_ALL=C ps -A -o uid= -o rss= -o %cpu= 2>/dev/null | LC_ALL=C awk -v uid="$account_uid" '
      NF == 0 { next }
      $1 !~ /^[0-9]+$/ { invalid = 1; next }
      $1 == uid {
        if (NF != 3 || $2 !~ /^[0-9]+$/ || $3 !~ /^[0-9]+([.][0-9]+)?$/) {
          invalid = 1
          next
        }
        count++
        rss += $2
        cpu += $3
      }
      END {
        if (invalid) exit 1
        printf "account_process_count=%.0f\n", count
        printf "account_rss_kib=%.0f\n", rss
        printf "account_cpu_percent=%.2f\n", cpu
      }
    '); then
    printf '%s\n' "$summary"
  else
    unavailable account_process_count account_rss_kib account_cpu_percent
  fi
}

if timestamp=$(date -u +%Y-%m-%dT%H:%M:%SZ 2>/dev/null); then
  printf 'Resource assessment at %s\n' "$timestamp"
else
  unavailable timestamp
fi
printf '========================================\n'

if ! platform=$(uname -s 2>/dev/null); then
  platform=''
  unavailable platform
fi

case "$platform" in
  Linux)
    printf '\nMemory\n'
    show_reading memory free -h
    printf '\nPressure stall information\n'
    for file in /proc/pressure/cpu /proc/pressure/memory /proc/pressure/io; do
      if [[ -r "$file" ]]; then
        if pressure=$(cat "$file" 2>/dev/null | tr '\n' ' '); then
          printf '%s: %s\n' "${file##*/}" "$pressure"
        else
          unavailable "pressure_${file##*/}"
        fi
      fi
    done
    ;;
  Darwin)
    printf '\nMemory pressure\n'
    show_reading memory_pressure memory_pressure
    show_mac_memory
    ;;
  '') ;;
  *) printf 'Unsupported operating system.\n' >&2; exit 1 ;;
esac

if [[ -n "$platform" ]]; then
  printf '\nLoad\n'
  show_reading load uptime
  printf '\nFilesystem\n'
  show_reading filesystem df -h /
  printf '\nTop processes by RSS\n'
fi

case "$platform" in
  Linux)
    show_top_processes top_processes 21 -eo user,pid,ppid,%cpu,%mem,rss,etime,comm --sort=-rss
    if [[ -n "$agent_account" ]]; then
      printf '\nProcesses for %s\n' "$agent_account"
      show_top_processes account_processes 31 -u "$agent_account" -o pid,ppid,%cpu,%mem,rss,etime,comm --sort=-rss
      if command -v systemctl >/dev/null 2>&1; then
        if account_uid=$(id -u "$agent_account" 2>/dev/null) && [[ "$account_uid" =~ ^[0-9]+$ ]]; then
          printf '\nAgent user slice\n'
          show_reading account_slice systemctl show "user-$account_uid.slice" \
            -p CPUUsageNSec -p MemoryCurrent -p MemoryHigh -p MemoryMax -p TasksCurrent -p TasksMax
        else
          unavailable account_slice
        fi
      fi
    fi
    ;;
  Darwin)
    show_top_processes top_processes 21 -axo user,pid,ppid,%cpu,%mem,rss,etime,comm -r
    ;;
esac

if [[ -n "$account" ]]; then
  show_account_summary "$account"
fi

printf '\nThis assessment is read-only. Interpret trends over time; one snapshot is not a capacity test.\n'
