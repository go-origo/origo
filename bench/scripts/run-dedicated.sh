#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT_DIR"

FRAMEWORKS="all"
SERVER_CPUS=""
LOAD_CPUS=""
GOMAXPROCS_VAL=""
SOAK=""
QUICK=0
THOROUGH=0
PUBLISH=0
FORCE=0
EXTRA_ARGS=()

usage() {
  cat <<'EOF'
Usage: ./bench/scripts/run-dedicated.sh [options] [-- runner-flags...]

Options:
  --frameworks <list|all>   Comma-separated frameworks or "all" (default: all)
  --server-cpus <cpulist>   CPU list passed to -server-cpus (auto-detected if omitted)
  --load-cpus <cpulist>     CPU list passed to -load-cpus (auto-detected if omitted)
  --gomaxprocs <N>          Server GOMAXPROCS (defaults to server CPU count)
  --soak <duration>         Optional soak test duration (e.g. 5m)
  --quick                   Fast smoke preset (~2.5m across all 6 frameworks; skips micro and turbo gate)
  --thorough                Extended preset (5s warmup, 5 × 10s runs, 2-route scaling, 5 × 1s micro)
  --publish                 Run `just bench-publish` and rebuild website/ after benchmark
  --force                   Run full suite even if governor != performance or turbo is on
  -h, --help                Show this help
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --frameworks)   FRAMEWORKS="${2:?missing value for --frameworks}"; shift 2 ;;
    --server-cpus)  SERVER_CPUS="${2:?missing value for --server-cpus}"; shift 2 ;;
    --load-cpus)    LOAD_CPUS="${2:?missing value for --load-cpus}"; shift 2 ;;
    --gomaxprocs)   GOMAXPROCS_VAL="${2:?missing value for --gomaxprocs}"; shift 2 ;;
    --soak)         SOAK="${2:?missing value for --soak}"; shift 2 ;;
    --quick)        QUICK=1; shift ;;
    --thorough)     THOROUGH=1; shift ;;
    --publish)      PUBLISH=1; shift ;;
    --force)        FORCE=1; shift ;;
    -h|--help)      usage; exit 0 ;;
    --)             shift; EXTRA_ARGS+=("$@"); break ;;
    *)              echo "unknown option: $1" >&2; usage; exit 2 ;;
  esac
done

if [ "$QUICK" -eq 1 ] && [ "$THOROUGH" -eq 1 ]; then
  echo "error: --quick and --thorough cannot be combined" >&2
  exit 2
fi

count_cpus() {
  local spec="$1" total=0 part start end
  IFS=',' read -ra parts <<< "$spec"
  for part in "${parts[@]}"; do
    if [[ "$part" =~ ^([0-9]+)-([0-9]+)$ ]]; then
      total=$((total + BASH_REMATCH[2] - BASH_REMATCH[1] + 1))
    elif [[ "$part" =~ ^[0-9]+$ ]]; then
      total=$((total + 1))
    fi
  done
  echo "$total"
}

auto_split_cpus() {
  if command -v lscpu >/dev/null 2>&1; then
    local map
    map=$(lscpu -p=CPU,CORE 2>/dev/null | grep -v '^#' || true)
    if [ -n "$map" ]; then
      local -A core_cpus=()
      local -a cores=()
      while IFS=, read -r cpu core; do
        [ -z "${cpu:-}" ] && continue
        if [ -z "${core_cpus[$core]+x}" ]; then
          cores+=("$core")
          core_cpus[$core]="$cpu"
        else
          core_cpus[$core]="${core_cpus[$core]},$cpu"
        fi
      done <<< "$map"
      local ncores=${#cores[@]}
      if (( ncores >= 2 )); then
        local half=$((ncores / 2))
        local -a srv=() load=()
        for ((i = 0; i < half; i++)); do
          srv+=("${core_cpus[${cores[$i]}]}")
        done
        for ((i = half; i < ncores; i++)); do
          load+=("${core_cpus[${cores[$i]}]}")
        done
        SERVER_CPUS=$(IFS=,; echo "${srv[*]}")
        LOAD_CPUS=$(IFS=,; echo "${load[*]}")
        return
      fi
    fi
  fi
  local ncpus
  ncpus=$(nproc 2>/dev/null || echo 1)
  if (( ncpus >= 2 )); then
    local half=$((ncpus / 2))
    SERVER_CPUS="0-$((half - 1))"
    LOAD_CPUS="${half}-$((ncpus - 1))"
  fi
}

if [ -z "$SERVER_CPUS" ] && [ -z "$LOAD_CPUS" ]; then
  auto_split_cpus
fi

if [ -z "$GOMAXPROCS_VAL" ] && [ -n "$SERVER_CPUS" ]; then
  GOMAXPROCS_VAL=$(count_cpus "$SERVER_CPUS")
fi

echo "==> Running environment preflight check..."
./bench/scripts/check-env.sh

if [ "$QUICK" -eq 0 ] && [ "$FORCE" -eq 0 ]; then
  if [ -r /sys/devices/system/cpu/cpu0/cpufreq/scaling_governor ]; then
    gov=$(</sys/devices/system/cpu/cpu0/cpufreq/scaling_governor)
    if [ "$gov" != "performance" ]; then
      echo "error: CPU governor is '$gov', not 'performance'. Run 'sudo ./bench/scripts/tune-linux.sh enable' or pass --force." >&2
      exit 1
    fi
  fi
  if [ -r /sys/devices/system/cpu/intel_pstate/no_turbo ]; then
    nt=$(</sys/devices/system/cpu/intel_pstate/no_turbo)
    if [ "$nt" != "1" ]; then
      echo "error: Intel turbo boost is enabled (no_turbo=$nt). Run 'sudo ./bench/scripts/tune-linux.sh enable' or pass --force." >&2
      exit 1
    fi
  elif [ -r /sys/devices/system/cpu/cpufreq/boost ]; then
    boost=$(</sys/devices/system/cpu/cpufreq/boost)
    if [ "$boost" != "0" ]; then
      echo "error: CPU boost is enabled (boost=$boost). Run 'sudo ./bench/scripts/tune-linux.sh enable' or pass --force." >&2
      exit 1
    fi
  fi
fi

cur_nofile=$(ulimit -n)
if [ "$cur_nofile" != "unlimited" ] && [ "$cur_nofile" -lt 8192 ] 2>/dev/null; then
  ulimit -n 65536 2>/dev/null || echo "warning: could not raise ulimit -n above $cur_nofile" >&2
fi

echo "==> Running contract parity tests..."
go test ./bench/stress ./bench/runner
go -C bench/competitors test ./...

runner_args=(-frameworks "$FRAMEWORKS")
if [ -n "$SERVER_CPUS" ]; then
  runner_args+=(-server-cpus "$SERVER_CPUS")
fi
if [ -n "$LOAD_CPUS" ]; then
  runner_args+=(-load-cpus "$LOAD_CPUS")
fi
if [ -n "$GOMAXPROCS_VAL" ] && [ "$GOMAXPROCS_VAL" -gt 0 ] 2>/dev/null; then
  runner_args+=(-gomaxprocs "$GOMAXPROCS_VAL")
fi
if [ -n "$SOAK" ]; then
  runner_args+=(-soak "$SOAK")
fi
if [ "$QUICK" -eq 1 ]; then
  runner_args+=(-warmup 500ms -duration 1s -runs 2 -scaling 1,64 -scaling-warmup 500ms -scaling-duration 1s -scaling-runs 1 -skip-micro)
elif [ "$THOROUGH" -eq 1 ]; then
  runner_args+=(-warmup 5s -duration 10s -runs 5 -scaling-warmup 2s -scaling-duration 5s -scaling-runs 3 -scaling-scenarios http-ping,http-get-param -micro-count 5 -micro-time 1s)
fi
if [ ${#EXTRA_ARGS[@]} -gt 0 ]; then
  runner_args+=("${EXTRA_ARGS[@]}")
fi

mkdir -p bench/results
log_file="bench/results/$(date -u +%Y-%m-%dT%H%M%SZ)-run.log"
echo "==> Running benchmark suite: go run ./bench/runner ${runner_args[*]}"
echo "    Logging output to $log_file"

go run ./bench/runner "${runner_args[@]}" 2>&1 | tee "$log_file"

if [ "$PUBLISH" -eq 1 ]; then
  if ! command -v bun >/dev/null 2>&1; then
    echo "error: bun not found in PATH" >&2
    exit 1
  fi
  echo "==> Publishing latest report and rebuilding website..."
  just bench-publish
  just docs-build
fi
