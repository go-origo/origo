package main

import (
	"math"
	"slices"
)

func stats(values []float64) Stat {
	if len(values) == 0 {
		return Stat{}
	}
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	mid := len(sorted) / 2
	median := sorted[mid]
	if len(sorted)%2 == 0 {
		median = (median + sorted[mid-1]) / 2
	}
	var sum float64
	for _, value := range values {
		sum += value
	}
	mean := sum / float64(len(values))
	var squared float64
	for _, value := range values {
		diff := value - mean
		squared += diff * diff
	}
	return Stat{Min: sorted[0], Mean: mean, Median: median, Max: sorted[len(sorted)-1],
		Stddev: math.Sqrt(squared / float64(len(values)))}
}

func measure[T any](values []T, get func(T) float64) Stat {
	samples := make([]float64, len(values))
	for i, value := range values {
		samples[i] = get(value)
	}
	return stats(samples)
}

func memorySpread[T any](values []T, get func(T) float64) MinMeanMax {
	result := measure(values, get)
	return MinMeanMax{Min: result.Min, Mean: result.Mean, Max: result.Max}
}
