package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var benchCPUSuffix = regexp.MustCompile(`-[0-9]+$`)

func runMicro(ctx context.Context, count int, benchTime time.Duration) ([]MicroBench, error) {
	var all []MicroBench
	for _, module := range []string{".", "grpc"} {
		_, _ = fmt.Fprintf(os.Stderr, "Microbenchmarks in %s\n", module)
		cmd := exec.CommandContext(ctx, "go", "-C", module, "test", "-run", "^$", "-bench", ".", "-benchmem", //nolint:gosec // G204: module is a fixed repo path and flags are numeric
			"-count", strconv.Itoa(count), "-benchtime", benchTime.String(), "./...")
		data, err := cmd.CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("go benchmarks in %s: %w\n%s", module, err, data)
		}
		micro, err := parseGoBench(data)
		if err != nil {
			return nil, fmt.Errorf("parse go benchmarks in %s: %w", module, err)
		}
		all = append(all, micro...)
	}
	slices.SortFunc(all, func(a, b MicroBench) int {
		return cmp.Or(cmp.Compare(a.Pkg, b.Pkg), cmp.Compare(a.Name, b.Name))
	})
	return all, nil
}

func parseGoBench(data []byte) ([]MicroBench, error) {
	type key struct{ pkg, name string }
	type reading struct{ ns, bytes, allocs float64 }
	groups := map[key][]reading{}
	var pkg string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		if path, ok := strings.CutPrefix(line, "pkg: "); ok {
			pkg = strings.TrimSpace(path)
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 || !strings.HasPrefix(fields[0], "Benchmark") {
			continue
		}
		if _, err := strconv.Atoi(fields[1]); err != nil {
			continue
		}
		var sample reading
		var units int
		for i := 3; i < len(fields); i += 2 {
			var dst *float64
			switch fields[i] {
			case "ns/op":
				dst = &sample.ns
			case "B/op":
				dst = &sample.bytes
			case "allocs/op":
				dst = &sample.allocs
			default:
				continue
			}
			value, err := strconv.ParseFloat(fields[i-1], 64)
			if err != nil {
				return nil, fmt.Errorf("invalid benchmark value %q: %w", fields[i-1], err)
			}
			*dst = value
			units++
		}
		if pkg == "" || units != 3 {
			return nil, fmt.Errorf("incomplete benchmark row %q", line)
		}
		name := benchCPUSuffix.ReplaceAllString(strings.TrimPrefix(fields[0], "Benchmark"), "")
		k := key{pkg, name}
		groups[k] = append(groups[k], sample)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, fmt.Errorf("no benchmark rows")
	}
	results := make([]MicroBench, 0, len(groups))
	for k, group := range groups {
		results = append(results, MicroBench{
			Pkg: k.pkg, Name: k.name, Samples: len(group),
			NsPerOp:     measure(group, func(r reading) float64 { return r.ns }),
			BytesPerOp:  measure(group, func(r reading) float64 { return r.bytes }).Median,
			AllocsPerOp: measure(group, func(r reading) float64 { return r.allocs }).Median,
		})
	}
	return results, nil
}

func buildPoints(micro []MicroBench) []buildPoint {
	points := make([]buildPoint, 0, 3)
	for _, b := range micro {
		if b.Pkg != "github.com/go-origo/origo/bench/stress" {
			continue
		}
		n, ok := strings.CutPrefix(b.Name, "BuildN/commands=")
		if !ok {
			continue
		}
		commands, err := strconv.Atoi(n)
		if err == nil {
			points = append(points, buildPoint{Commands: commands, NsPerOp: b.NsPerOp.Median,
				BytesPerOp: b.BytesPerOp, AllocsPerOp: b.AllocsPerOp})
		}
	}
	slices.SortFunc(points, func(a, b buildPoint) int { return cmp.Compare(a.Commands, b.Commands) })
	return points
}
