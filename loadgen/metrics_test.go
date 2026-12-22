package main

import (
	"strings"
	"testing"
	"time"
)

func TestHistogramText(t *testing.T) {
	h := newHistograms()
	h.observe("work", 250*time.Microsecond)
	h.observe("work", 251*time.Microsecond)
	h.observe("work", time.Hour)
	var out strings.Builder
	h.write(&out, map[string]int{"burst": 2})
	for _, want := range []string{
		`loadgen_request_duration_seconds_bucket{kind="work",le="0.00025"} 1`,
		`loadgen_request_duration_seconds_bucket{kind="work",le="0.0005"} 2`,
		`loadgen_request_duration_seconds_bucket{kind="work",le="+Inf"} 3`,
		`loadgen_request_duration_seconds_count{kind="work"} 3`,
		`loadgen_errors_total{kind="burst"} 2`,
	} {
		if !strings.Contains(out.String(), want+"\n") {
			t.Errorf("missing %s in:\n%s", want, out.String())
		}
	}
}
