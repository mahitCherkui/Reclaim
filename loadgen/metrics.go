package main

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"time"
)

const bucketCount = 18

// histograms counts latencies in doubling buckets from 250 us, one histogram per request kind.
type histograms struct {
	buckets map[string]*[bucketCount + 1]uint64 // the last one is +Inf
	sums    map[string]time.Duration
}

func newHistograms() *histograms {
	return &histograms{map[string]*[bucketCount + 1]uint64{}, map[string]time.Duration{}}
}

func bucketBound(i int) time.Duration { return 250 * time.Microsecond << i }

func (h *histograms) observe(kind string, d time.Duration) {
	b := h.buckets[kind]
	if b == nil {
		b = &[bucketCount + 1]uint64{}
		h.buckets[kind] = b
	}
	i := 0
	for i < bucketCount && d > bucketBound(i) {
		i++
	}
	b[i]++
	h.sums[kind] += d
}

// write prints the Prometheus text format.
func (h *histograms) write(w io.Writer, errors map[string]int) {
	const name = "loadgen_request_duration_seconds"
	fmt.Fprintf(w, "# HELP %s Latency from the scheduled send time.\n# TYPE %s histogram\n", name, name)
	for _, kind := range slices.Sorted(maps.Keys(h.buckets)) {
		total := uint64(0)
		for i, n := range h.buckets[kind] {
			total += n
			le := "+Inf"
			if i < bucketCount {
				le = fmt.Sprint(bucketBound(i).Seconds())
			}
			fmt.Fprintf(w, "%s_bucket{kind=%q,le=%q} %d\n", name, kind, le, total)
		}
		fmt.Fprintf(w, "%s_sum{kind=%q} %g\n%s_count{kind=%q} %d\n", name, kind, h.sums[kind].Seconds(), name, kind, total)
	}
	fmt.Fprint(w, "# HELP loadgen_errors_total Failed requests.\n# TYPE loadgen_errors_total counter\n")
	for _, kind := range []string{"work", "burst"} {
		fmt.Fprintf(w, "loadgen_errors_total{kind=%q} %d\n", kind, errors[kind])
	}
}
