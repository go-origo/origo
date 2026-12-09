package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// ps reports CPU time in centiseconds, matching the 100 Hz tick unit used on Linux.
const cpuTimeSource = "macOS ps/lsof sampling, 10ms CPU resolution"

type hostInfo struct {
	cpuModel, kernel, governor string
	memoryBytes                uint64
}

func sysctl(ctx context.Context, name string) string {
	out, err := exec.CommandContext(ctx, "sysctl", "-n", name).Output() //nolint:gosec // G204: name is a fixed sysctl key from readHostInfo
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func readHostInfo(ctx context.Context) (hostInfo, error) {
	cpuModel := sysctl(ctx, "machdep.cpu.brand_string")
	if cpuModel == "" {
		cpuModel = "unknown"
	}
	mem, _ := strconv.ParseUint(sysctl(ctx, "hw.memsize"), 10, 64)
	return hostInfo{cpuModel: cpuModel, kernel: "Darwin " + sysctl(ctx, "kern.osrelease"), memoryBytes: mem}, nil
}

func processStats(ctx context.Context, pid int) (userTicks, sysTicks, rssBytes, fds uint64, err error) {
	p := strconv.Itoa(pid)
	out, err := exec.CommandContext(ctx, "ps", "-o", "utime=,time=,rss=", "-p", p).Output() //nolint:gosec // G204: p is formatted from an integer PID
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("ps %s: %w", p, err)
	}
	fields := strings.Fields(string(out))
	if len(fields) != 3 {
		return 0, 0, 0, 0, fmt.Errorf("unexpected ps output %q", out)
	}
	userTicks, err = parsePsTime(fields[0])
	if err != nil {
		return 0, 0, 0, 0, err
	}
	total, err := parsePsTime(fields[1])
	if err != nil {
		return 0, 0, 0, 0, err
	}
	kb, err := strconv.ParseUint(fields[2], 10, 64)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("parse rss %q: %w", fields[2], err)
	}
	list, err := exec.CommandContext(ctx, "lsof", "-n", "-P", "-Ff", "-p", p).Output() //nolint:gosec // G204: p is formatted from an integer PID
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("lsof %s: %w", p, err)
	}
	for line := range bytes.SplitSeq(list, []byte("\n")) {
		if len(line) > 1 && line[0] == 'f' && line[1] >= '0' && line[1] <= '9' {
			fds++
		}
	}
	return userTicks, total - min(total, userTicks), kb * 1024, fds, nil
}

// parsePsTime parses ps's "[[dd-]hh:]mm:ss.cc" CPU time into centiseconds.
func parsePsTime(raw string) (uint64, error) {
	var days uint64
	if d, rest, ok := strings.Cut(raw, "-"); ok {
		n, err := strconv.ParseUint(d, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse ps time %q: %w", raw, err)
		}
		days, raw = n, rest
	}
	secPart := raw
	var whole uint64
	if i := strings.LastIndexByte(raw, ':'); i >= 0 {
		for part := range strings.SplitSeq(raw[:i], ":") {
			n, err := strconv.ParseUint(part, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("parse ps time %q: %w", raw, err)
			}
			whole = whole*60 + n
		}
		secPart = raw[i+1:]
	}
	sec, err := strconv.ParseFloat(secPart, 64)
	if err != nil {
		return 0, fmt.Errorf("parse ps time %q: %w", raw, err)
	}
	return ((days*86400+whole*60)*100 + uint64(sec*100+0.5)), nil
}
