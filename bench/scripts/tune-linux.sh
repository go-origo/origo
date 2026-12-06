#!/usr/bin/env bash
set -euo pipefail

STATE_FILE="/tmp/origo-bench-tune.state"

usage() {
  cat <<'EOF'
Usage: sudo ./bench/scripts/tune-linux.sh <enable|restore|status>

Subcommands:
  enable   Save current CPU governor and turbo boost settings, then set
           governor=performance and disable turbo boost.
  restore  Restore previously saved governor and turbo boost settings.
  status   Show current CPU governor and turbo boost settings (no root needed).
EOF
}

show_status() {
  local gov="unreadable"
  if [ -r /sys/devices/system/cpu/cpu0/cpufreq/scaling_governor ]; then
    gov=$(</sys/devices/system/cpu/cpu0/cpufreq/scaling_governor)
  fi
  echo "cpu0 scaling_governor: $gov"
  if [ -r /sys/devices/system/cpu/intel_pstate/no_turbo ]; then
    echo "intel_pstate/no_turbo: $(</sys/devices/system/cpu/intel_pstate/no_turbo) (1 = turbo off)"
  fi
  if [ -r /sys/devices/system/cpu/cpufreq/boost ]; then
    echo "cpufreq/boost: $(</sys/devices/system/cpu/cpufreq/boost) (0 = boost off)"
  fi
  if [ -f "$STATE_FILE" ]; then
    echo "saved state file: $STATE_FILE"
  else
    echo "saved state file: none"
  fi
}

require_root() {
  if [ "${EUID:-$(id -u)}" -ne 0 ]; then
    echo "error: this subcommand must be run as root (try: sudo $0 $1)" >&2
    exit 1
  fi
}

enable_tuning() {
  require_root "enable"
  if [ -f "$STATE_FILE" ]; then
    echo "Saved state already exists at $STATE_FILE; keeping original pre-tune values."
  else
    : > "$STATE_FILE"
    for f in /sys/devices/system/cpu/cpu*/cpufreq/scaling_governor; do
      [ -r "$f" ] || continue
      printf '%s=%s\n' "$f" "$(<"$f")" >> "$STATE_FILE"
    done
    if [ -r /sys/devices/system/cpu/intel_pstate/no_turbo ]; then
      printf '%s=%s\n' /sys/devices/system/cpu/intel_pstate/no_turbo "$(</sys/devices/system/cpu/intel_pstate/no_turbo)" >> "$STATE_FILE"
    fi
    if [ -r /sys/devices/system/cpu/cpufreq/boost ]; then
      printf '%s=%s\n' /sys/devices/system/cpu/cpufreq/boost "$(</sys/devices/system/cpu/cpufreq/boost)" >> "$STATE_FILE"
    fi
  fi

  local changed=0
  for f in /sys/devices/system/cpu/cpu*/cpufreq/scaling_governor; do
    [ -w "$f" ] || continue
    echo performance > "$f"
    changed=$((changed + 1))
  done
  if [ -w /sys/devices/system/cpu/intel_pstate/no_turbo ]; then
    echo 1 > /sys/devices/system/cpu/intel_pstate/no_turbo
  fi
  if [ -w /sys/devices/system/cpu/cpufreq/boost ]; then
    echo 0 > /sys/devices/system/cpu/cpufreq/boost
  fi
  echo "Applied performance tuning across $changed CPU governor file(s)."
  show_status
}

restore_tuning() {
  require_root "restore"
  if [ ! -f "$STATE_FILE" ]; then
    echo "error: no saved state at $STATE_FILE; nothing to restore" >&2
    exit 1
  fi
  while IFS='=' read -r path val; do
    [ -z "${path:-}" ] && continue
    if [ -w "$path" ]; then
      echo "$val" > "$path"
    fi
  done < "$STATE_FILE"
  rm -f "$STATE_FILE"
  echo "Restored previous CPU governor and turbo boost settings."
  show_status
}

case "${1:-}" in
  enable)  enable_tuning ;;
  restore) restore_tuning ;;
  status)  show_status ;;
  -h|--help|"") usage; [ -n "${1:-}" ] ;;
  *) echo "unknown subcommand: $1" >&2; usage; exit 2 ;;
esac
