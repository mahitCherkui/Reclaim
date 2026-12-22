package main

import (
	"math"
	"slices"
	"time"
)

// Percentile returns the p-th percentile (0-100) by the nearest-rank method.
func Percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	return sorted[min(max(rank, 1), len(sorted))-1]
}

// LatencySummary holds microseconds.
type LatencySummary struct {
	Count int   `json:"count"`
	P50   int64 `json:"p50_us"`
	P90   int64 `json:"p90_us"`
	P95   int64 `json:"p95_us"`
	P99   int64 `json:"p99_us"`
	P999  int64 `json:"p999_us"`
	Max   int64 `json:"max_us"`
}

// Summarize sorts samples in place and reduces them.
func Summarize(samples []time.Duration) LatencySummary {
	slices.Sort(samples)
	return LatencySummary{
		Count: len(samples),
		P50:   Percentile(samples, 50).Microseconds(),
		P90:   Percentile(samples, 90).Microseconds(),
		P95:   Percentile(samples, 95).Microseconds(),
		P99:   Percentile(samples, 99).Microseconds(),
		P999:  Percentile(samples, 99.9).Microseconds(),
		Max:   Percentile(samples, 100).Microseconds(),
	}
}
