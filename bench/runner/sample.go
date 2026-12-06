package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const clockTicksPerSecond = 100

type pauseHistogram struct {
	Bounds []*float64 `json:"bounds"`
	Counts []uint64   `json:"counts"`
}

type runtimeMetrics struct {
	AllocsBytes   uint64         `json:"/gc/heap/allocs:bytes"`
	AllocsObjects uint64         `json:"/gc/heap/allocs:objects"`
	HeapBytes     uint64         `json:"/memory/classes/heap/objects:bytes"`
	Goroutines    uint64         `json:"/sched/goroutines:goroutines"`
	Cycles        uint64         `json:"/gc/cycles/total:gc-cycles"`
	Pauses        pauseHistogram `json:"/sched/pauses/total/gc:seconds"`
	GCCPUSeconds  float64        `json:"/cpu/classes/gc/total:cpu-seconds"`
	CPUSeconds    float64        `json:"/cpu/classes/total:cpu-seconds"`
	GOMAXPROCS    int            `json:"gomaxprocs"`
}

type snapshot struct {
	at        time.Time
	userTicks uint64
	sysTicks  uint64
	rssBytes  uint64
	fds       uint64
	goMetrics runtimeMetrics
}

var metricsClient = &http.Client{Timeout: time.Second}

func (p *stressProcess) snapshot(ctx context.Context) (snapshot, error) {
	path := fmt.Sprintf("/proc/%d", p.cmd.Process.Pid)
	var s snapshot
	stat, err := os.ReadFile(path + "/stat")
	if err != nil {
		return s, err
	}
	s.at = time.Now()
	s.userTicks, s.sysTicks, err = parseProcStat(string(stat))
	if err != nil {
		return s, err
	}
	status, err := os.ReadFile(path + "/status")
	if err != nil {
		return s, err
	}
	rss := procField(string(status), "VmRSS")
	var kb uint64
	if _, err := fmt.Sscanf(rss, "%d kB", &kb); err != nil {
		return s, fmt.Errorf("parse VmRSS %q: %w", rss, err)
	}
	s.rssBytes = kb * 1024
	fds, err := os.ReadDir(path + "/fd")
	if err != nil {
		return s, err
	}
	s.fds = uint64(len(fds))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+p.metricsAddr+"/metrics", http.NoBody)
	if err != nil {
		return s, err
	}
	resp, err := metricsClient.Do(req)
	if err != nil {
		return s, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return s, fmt.Errorf("metrics returned %s", resp.Status)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(body, &s.goMetrics); err != nil {
		return s, err
	}
	histogram := s.goMetrics.Pauses
	if len(histogram.Counts) == 0 || len(histogram.Bounds) != len(histogram.Counts)+1 || s.goMetrics.GOMAXPROCS < 1 {
		return s, fmt.Errorf("incomplete runtime metrics")
	}
	return s, nil
}

func procField(contents, key string) string {
	for line := range strings.SplitSeq(contents, "\n") {
		name, value, _ := strings.Cut(line, ":")
		if strings.TrimSpace(name) == key {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func parseProcStat(line string) (uint64, uint64, error) {
	// comm can contain spaces and parentheses. Field 3 starts after its last ')'.
	end := strings.LastIndexByte(line, ')')
	if end < 0 {
		return 0, 0, fmt.Errorf("missing comm field in /proc stat")
	}
	fields := strings.Fields(line[end+1:])
	if len(fields) < 13 {
		return 0, 0, fmt.Errorf("short /proc stat")
	}
	userTicks, err := strconv.ParseUint(fields[11], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("parse utime: %w", err)
	}
	sysTicks, err := strconv.ParseUint(fields[12], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("parse stime: %w", err)
	}
	return userTicks, sysTicks, nil
}

type readings struct {
	values []snapshot
	err    error
}

func (p *stressProcess) sample(ctx context.Context, first snapshot, stop <-chan struct{}) readings {
	result := readings{values: []snapshot{first}}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			result.err = ctx.Err()
			return result
		case <-stop:
			last, err := p.snapshot(ctx)
			result.err = err
			result.values = append(result.values, last)
			return result
		case <-ticker.C:
			s, err := p.snapshot(ctx)
			if err != nil {
				result.err = err
				return result
			}
			result.values = append(result.values, s)
		}
	}
}

func secondsBetween(first, last snapshot) (user, system float64) {
	return float64(last.userTicks-first.userTicks) / clockTicksPerSecond,
		float64(last.sysTicks-first.sysTicks) / clockTicksPerSecond
}

func pauseDelta(first, last pauseHistogram) []uint64 {
	delta := make([]uint64, len(last.Counts))
	for i := range delta {
		delta[i] = last.Counts[i] - first.Counts[i]
	}
	return delta
}

func pauseUpperUs(h pauseHistogram, i int) float64 {
	if upper := h.Bounds[i+1]; upper != nil {
		return *upper * 1e6
	}
	// The overflow bucket has no finite upper estimate. Use its lower bound.
	if lower := h.Bounds[i]; lower != nil {
		return *lower * 1e6
	}
	return 0
}

func gcStats(first, last runtimeMetrics) gcUsage {
	result := gcUsage{Cycles: last.Cycles - first.Cycles}
	if total := last.CPUSeconds - first.CPUSeconds; total > 0 {
		result.CPUFraction = min(1, max(0, (last.GCCPUSeconds-first.GCCPUSeconds)/total))
	}
	delta := pauseDelta(first.Pauses, last.Pauses)
	var total uint64
	for i, count := range delta {
		total += count
		if count > 0 {
			result.PauseMaxUs = pauseUpperUs(last.Pauses, i)
		}
	}
	if total == 0 {
		return result
	}
	rank50 := uint64(math.Ceil(float64(total) * .5))
	rank99 := uint64(math.Ceil(float64(total) * .99))
	var cumulative uint64
	for i, count := range delta {
		if cumulative < rank50 && cumulative+count >= rank50 {
			result.PauseP50Us = pauseUpperUs(last.Pauses, i)
		}
		cumulative += count
		if cumulative >= rank99 {
			result.PauseP99Us = pauseUpperUs(last.Pauses, i)
			break
		}
	}
	return result
}

func resourceStats(report *Scenario, run macroRun) {
	values := run.readings
	first, last := values[0], values[len(values)-1]
	user, system := secondsBetween(first, last)
	report.CPU = cpuUsage{
		UserSec: user, SysSec: system,
		CoresAvg: (user + system) / last.at.Sub(first.at).Seconds(),
		UsPerReq: (user + system) * 1e6 / float64(run.requests),
	}
	report.Memory = memoryUsage{
		RSSBytes:       memorySpread(values, func(s snapshot) float64 { return float64(s.rssBytes) }),
		HeapInuseBytes: memorySpread(values, func(s snapshot) float64 { return float64(s.goMetrics.HeapBytes) }),
		BytesPerReq:    float64(last.goMetrics.AllocsBytes-first.goMetrics.AllocsBytes) / float64(run.requests),
		AllocsPerReq:   float64(last.goMetrics.AllocsObjects-first.goMetrics.AllocsObjects) / float64(run.requests),
	}
	report.GC = gcStats(first.goMetrics, last.goMetrics)
	report.Goroutines = minMax{Min: first.goMetrics.Goroutines, Max: first.goMetrics.Goroutines}
	report.FDs = minMax{Min: first.fds, Max: first.fds}
	report.Timeline = make([]Sample, 0, len(values))
	prev := first
	for i, s := range values {
		point := Sample{
			TMs: float64(s.at.Sub(first.at)) / float64(time.Millisecond), RSSBytes: s.rssBytes,
			HeapBytes: s.goMetrics.HeapBytes, Goroutines: s.goMetrics.Goroutines,
		}
		if i > 0 {
			u, sys := secondsBetween(prev, s)
			point.CPUCores = (u + sys) / s.at.Sub(prev.at).Seconds()
			report.CPU.CoresMax = max(report.CPU.CoresMax, point.CPUCores)
			for bucket, count := range pauseDelta(prev.goMetrics.Pauses, s.goMetrics.Pauses) {
				for range count {
					point.GCPauseUs = append(point.GCPauseUs, pauseUpperUs(s.goMetrics.Pauses, bucket))
				}
			}
		}
		report.Goroutines.Min = min(report.Goroutines.Min, s.goMetrics.Goroutines)
		report.Goroutines.Max = max(report.Goroutines.Max, s.goMetrics.Goroutines)
		report.FDs.Min = min(report.FDs.Min, s.fds)
		report.FDs.Max = max(report.FDs.Max, s.fds)
		report.Timeline = append(report.Timeline, point)
		prev = s
	}
}
