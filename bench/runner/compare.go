package main

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
)

func checkBenchstatFile(path string) error {
	file, err := os.Open(path) //nolint:gosec // G304: CLI reads user-specified benchstat CSV path
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	return checkBenchstat(file)
}

func checkBenchstat(input io.Reader) error {
	reader := csv.NewReader(input)
	reader.FieldsPerRecord = -1
	var pkg string
	var secPerOp bool
	var regressions []error
	var logRatios float64
	var pairs, comparable int
	for {
		row, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read benchstat CSV: %w", err)
		}
		if name, ok := strings.CutPrefix(row[0], "pkg: "); ok {
			pkg = name
		}
		if row[0] == "" && len(row) >= 3 && row[2] == "CI" {
			secPerOp = len(row) >= 7 && row[1] == "sec/op" && row[5] == "vs base"
			logRatios, pairs = 0, 0
			continue
		}
		if !secPerOp || len(row) < 7 || row[0] == "" {
			continue
		}
		if row[0] == "geomean" {
			// Compare the same benchmark set even when a revision adds or removes benchmarks.
			if pairs > 0 {
				ratio := math.Exp(logRatios / float64(pairs))
				if ratio > 1.10 {
					regressions = append(regressions, fmt.Errorf("%s geomean sec/op increased %.2f%% (limit 10%%)", pkg, (ratio-1)*100))
				}
			}
			continue
		}
		if row[1] == "" || row[3] == "" {
			continue
		}
		before, oldErr := strconv.ParseFloat(row[1], 64)
		after, newErr := strconv.ParseFloat(row[3], 64)
		if oldErr != nil || newErr != nil || before <= 0 || after <= 0 {
			return fmt.Errorf("invalid sec/op values %q and %q for %s", row[1], row[3], row[0])
		}
		ratio := after / before
		logRatios += math.Log(ratio)
		pairs++
		comparable++
		pValue, ok := strings.CutPrefix(row[6], "p=")
		if !ok {
			continue
		}
		value, _, _ := strings.Cut(pValue, " ")
		p, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return fmt.Errorf("invalid p-value %q for %s: %w", value, row[0], err)
		}
		if ratio > 1.15 && p < 0.05 {
			regressions = append(regressions, fmt.Errorf("%s %s sec/op increased %.2f%% (p=%g, limit 15%%)", pkg, row[0], (ratio-1)*100, p))
		}
	}
	if comparable == 0 {
		return fmt.Errorf("benchstat CSV contained no comparable sec/op results")
	}
	return errors.Join(regressions...)
}
