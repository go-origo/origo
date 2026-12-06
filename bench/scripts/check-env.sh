#!/usr/bin/env bash
set -euo pipefail

fails=0
warns=0

ok()   { printf '[OK]   %s\n' "$1"; }
warn() { printf '[WARN] %s\n' "$1"; warns=$((warns + 1)); }
fail() { printf '[FAIL] %s\n' "$1"; fails=$((fails + 1)); }

if command -v go >/dev/null 2>&1; then
  goversion=$(go version)
  if [[ "$goversion" =~ go1\.([0-9]+) ]] && (( BASH_REMATCH[1] >= 27 )); then
    ok "Go toolchain: $goversion"
  else
    warn "Go toolchain is older than Go 1.27: $goversion"
  fi
else
  fail "go not found in PATH"
fi

if command -v oha >/dev/null 2>&1; then
  ok "Load generator: $(oha --version)"
else
  fail "oha not found in PATH (install oha 1.17+)"
fi

if command -v just >/dev/null 2>&1; then
  ok "Task runner: $(just --version)"
else
  warn "just not found in PATH"
fi

if command -v taskset >/dev/null 2>&1; then
  ok "CPU affinity tool: $(command -v taskset)"
else
  warn "taskset not found in PATH (cannot pin server/load CPUs)"
fi

suggest_cpu_split() {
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
      local ncpus
      ncpus=$(nproc 2>/dev/null || echo 0)
      if (( ncores >= 2 )); then
        local half=$((ncores / 2))
        local -a srv=() load=()
        for ((i = 0; i < half; i++)); do
          srv+=("${core_cpus[${cores[$i]}]}")
        done
        for ((i = half; i < ncores; i++)); do
          load+=("${core_cpus[${cores[$i]}]}")
        done
        local srv_list load_list
        srv_list=$(IFS=,; echo "${srv[*]}")
        load_list=$(IFS=,; echo "${load[*]}")
        ok "CPU topology: ${ncores} physical cores (${ncpus} logical CPUs)"
        printf '       Suggested isolation: --server-cpus %s --load-cpus %s\n' "$srv_list" "$load_list"
        return
      fi
    fi
  fi
  local ncpus
  ncpus=$(nproc 2>/dev/null || echo 1)
  if (( ncpus >= 2 )); then
    local half=$((ncpus / 2))
    ok "Logical CPUs: ${ncpus}"
    printf '       Suggested isolation: --server-cpus 0-%d --load-cpus %d-%d\n' "$((half - 1))" "$half" "$((ncpus - 1))"
  else
    warn "Only ${ncpus} CPU detected; server and load generator will share cores"
  fi
}

suggest_cpu_split

gov_file="/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor"
if [ -r "$gov_file" ]; then
  gov=$(<"$gov_file")
  if [ "$gov" = "performance" ]; then
    ok "CPU scaling governor: $gov"
  else
    warn "CPU scaling governor is '$gov' (recommended: performance; run sudo ./bench/scripts/tune-linux.sh enable)"
  fi
else
  warn "CPU scaling governor unreadable ($gov_file)"
fi

if [ -r /sys/devices/system/cpu/intel_pstate/no_turbo ]; then
  no_turbo=$(</sys/devices/system/cpu/intel_pstate/no_turbo)
  if [ "$no_turbo" = "1" ]; then
    ok "Intel turbo boost: disabled (no_turbo=1)"
  else
    warn "Intel turbo boost is enabled (no_turbo=$no_turbo; thermal boost adds latency variance)"
  fi
elif [ -r /sys/devices/system/cpu/cpufreq/boost ]; then
  boost=$(</sys/devices/system/cpu/cpufreq/boost)
  if [ "$boost" = "0" ]; then
    ok "AMD/CPU frequency boost: disabled (boost=0)"
  else
    warn "AMD/CPU frequency boost is enabled (boost=$boost; turbo adds latency variance)"
  fi
else
  warn "Turbo boost sysfs knob not found (cannot verify boost state)"
fi

if [ -r /proc/loadavg ]; then
  read -r load1 _ < /proc/loadavg
  if awk "BEGIN { exit !($load1 > 1.0) }"; then
    warn "System 1m load average is $load1 (close heavy background jobs before benchmarking)"
  else
    ok "System 1m load average: $load1"
  fi
fi

nofile=$(ulimit -n)
if [ "$nofile" = "unlimited" ] || [ "$nofile" -ge 8192 ] 2>/dev/null; then
  ok "Open file descriptor limit (ulimit -n): $nofile"
else
  warn "Open file descriptor limit (ulimit -n) is $nofile (< 8192; high-concurrency scaling may hit EMFILE)"
fi

if [ -r /proc/sys/net/ipv4/ip_local_port_range ]; then
  read -r pmin pmax < /proc/sys/net/ipv4/ip_local_port_range
  span=$((pmax - pmin + 1))
  if (( span >= 16000 )); then
    ok "Ephemeral port range: $pmin-$pmax ($span ports)"
  else
    warn "Ephemeral port range is narrow: $pmin-$pmax ($span ports)"
  fi
fi

echo
printf 'Preflight summary: %d fail(s), %d warning(s)\n' "$fails" "$warns"
if (( fails > 0 )); then
  exit 1
fi
