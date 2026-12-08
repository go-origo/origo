package main

import (
	"context"
	"fmt"
	"os"
	"strings"
)

const cpuTimeSource = "Linux /proc USER_HZ=100"

type hostInfo struct {
	cpuModel, kernel, governor string
	memoryBytes                uint64
}

func readHostInfo(context.Context) (hostInfo, error) {
	cpuInfo, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return hostInfo{}, err
	}
	kernel, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return hostInfo{}, err
	}
	rawMem, _ := os.ReadFile("/proc/meminfo")
	rawGovernor, _ := os.ReadFile("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor")
	governor := strings.TrimSpace(string(rawGovernor))
	if governor != "performance" {
		_, _ = fmt.Fprintf(os.Stderr, "warning: CPU governor %q is not performance\n", governor)
	}
	cpuModel := procField(string(cpuInfo), "model name")
	if cpuModel == "" {
		cpuModel = procField(string(cpuInfo), "Hardware")
	}
	if cpuModel == "" {
		cpuModel = "unknown"
	}
	return hostInfo{
		cpuModel: cpuModel, kernel: strings.TrimSpace(string(kernel)), governor: governor,
		memoryBytes: parseMemTotal(string(rawMem)),
	}, nil
}

func processStats(_ context.Context, pid int) (userTicks, sysTicks, rssBytes, fds uint64, err error) {
	path := fmt.Sprintf("/proc/%d", pid)
	stat, err := os.ReadFile(path + "/stat") //nolint:gosec // G304: path is formatted from an integer PID under /proc
	if err != nil {
		return 0, 0, 0, 0, err
	}
	userTicks, sysTicks, err = parseProcStat(string(stat))
	if err != nil {
		return 0, 0, 0, 0, err
	}
	status, err := os.ReadFile(path + "/status") //nolint:gosec // G304: path is formatted from an integer PID under /proc
	if err != nil {
		return 0, 0, 0, 0, err
	}
	rss := procField(string(status), "VmRSS")
	var kb uint64
	if _, err := fmt.Sscanf(rss, "%d kB", &kb); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("parse VmRSS %q: %w", rss, err)
	}
	entries, err := os.ReadDir(path + "/fd")
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return userTicks, sysTicks, kb * 1024, uint64(len(entries)), nil
}
