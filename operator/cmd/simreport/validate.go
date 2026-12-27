package main

import (
	"cmp"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/mahitCherkui/reclaim/operator/internal/policy"
	"github.com/mahitCherkui/reclaim/operator/internal/sim"
)

const mib = 1 << 20

// recorded is a run of bench/memory.py on a real cluster.
type recorded struct {
	Arm      string       `json:"arm"`
	Pattern  string       `json:"pattern"`
	Rep      int          `json:"rep"`
	Reserved float64      `json:"reserved_avg"`
	Used     float64      `json:"used_avg"`
	Shrinks  float64      `json:"shrinks"`
	Grows    float64      `json:"grows"`
	OOMKills float64      `json:"oom_kills"`
	Need     [][2]float64 `json:"need"`   // seconds since the traffic started, MiB
	Offset   float64      `json:"offset"` // when that was, in seconds since recording began
}

// comparison is the simulator's answer next to the cluster's.
type comparison struct {
	Arm          string  `json:"arm"`
	Pattern      string  `json:"pattern"`
	Rep          int     `json:"rep"`
	MeasuredMiB  float64 `json:"measured_reserved_mib"`
	SimulatedMiB float64 `json:"simulated_reserved_mib"` // median over sync phases
	// The range covers what the recording cannot say: when the operator's cycles started, and when
	// within a second a peak ended.
	LowMiB           float64 `json:"simulated_low_mib"`
	HighMiB          float64 `json:"simulated_high_mib"`
	ErrorPercent     float64 `json:"error_percent"`
	MeasuredUsed     float64 `json:"measured_used_mib"`
	SimulatedUsed    float64 `json:"simulated_used_mib"`
	MeasuredShrinks  float64 `json:"measured_shrinks"`
	SimulatedShrinks int     `json:"simulated_shrinks"`
	MeasuredGrows    float64 `json:"measured_growths"`
	SimulatedGrows   int     `json:"simulated_growths"`
}

// benchPolicy is POLICY in bench/lib.py.
func benchPolicy() sim.Policy {
	return sim.Policy{Bounds: policy.Bounds{Min: 128 * mib, Max: 768 * mib, HeadroomPercent: 20, MinShrinkPercent: 10, GrowAtPercent: 80},
		Window: 15 * time.Second, Cooldown: 10 * time.Second, ResizeTimeout: 20 * time.Second, Fixed: true}
}

func learned(p sim.Policy) sim.Policy {
	p.Adaptive, p.PreGrow = p.Fixed, true
	return p
}

// pair says whether the simulator gets the direction right: how much less one policy reserves than another.
type pair struct {
	Pattern string `json:"pattern"`
	// Measured compares runs with different traffic: two runs on a cluster never get the same.
	Measured float64 `json:"measured_change_percent"`
	// Simulated feeds the same recorded traffic to both.
	Simulated float64 `json:"simulated_change_percent"`
}

// trace is the recorded need. Need was read once a second, so a peak that ended between two readings
// may have ended up to early seconds before the middle between them.
func (r recorded) trace(early float64) sim.Trace {
	const peak = 50 // MiB; smaller falls are noise
	seconds := func(v float64) time.Duration { return time.Duration(v * float64(time.Second)) }
	trace := sim.Trace{{Need: int64(r.Need[0][1] * mib)}}
	for i, n := range r.Need {
		at := r.Offset + n[0]
		if i > 0 { // A reading stands for the time around it, not only for the time after it.
			at -= (n[0] - r.Need[i-1][0]) / 2
			if r.Need[i-1][1]-n[1] > peak {
				at -= early
			}
		}
		trace = append(trace, sim.Point{At: seconds(at), Need: int64(n[1] * mib)})
	}
	return trace
}

const sidecarMiB = 16 // reserved_avg includes the sidecar's request

// validate feeds the need recorded in each run to the simulator and compares what it reserves with
// what the cluster reserved. Need does not depend on the policy: it is what a purge cannot free.
func validate(path string, base sim.Policy) ([]comparison, []pair, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var file struct {
		Runs []recorded `json:"runs"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, nil, err
	}
	measured, simulated := map[string]map[string][]float64{}, map[string][2][]float64{}
	out := []comparison{} // Not nil: an empty list must stay a list in the report.
	for _, r := range file.Runs {
		p, w := base, sim.DefaultWorld()
		w.Sync = 2 * time.Second // as `make install` sets it
		switch r.Arm {
		case "enforce":
		case "enforce-tuned":
			w.Decay = time.Second
		case "enforce-learned":
			p = learned(p)
		default:
			continue
		}
		if len(r.Need) == 0 {
			continue // Recorded before need was.
		}
		trace := r.trace(0)
		runs := sim.Phases(trace, p, w)
		slices.SortFunc(runs, func(a, b sim.Result) int { return cmp.Compare(a.Reserved, b.Reserved) })
		s := runs[len(runs)/2]
		c := comparison{Arm: r.Arm, Pattern: r.Pattern, Rep: r.Rep, MeasuredMiB: r.Reserved, SimulatedMiB: s.Reserved/mib + sidecarMiB,
			MeasuredUsed: r.Used, SimulatedUsed: s.Used / mib, MeasuredShrinks: r.Shrinks, SimulatedShrinks: s.Shrinks, MeasuredGrows: r.Grows, SimulatedGrows: s.Growths}
		c.LowMiB, c.HighMiB = runs[0].Reserved/mib+sidecarMiB, runs[len(runs)-1].Reserved/mib+sidecarMiB
		for _, early := range []float64{0.25, 0.5, 0.75} {
			for _, s := range sim.Phases(r.trace(early), p, w) {
				c.LowMiB, c.HighMiB = min(c.LowMiB, s.Reserved/mib+sidecarMiB), max(c.HighMiB, s.Reserved/mib+sidecarMiB)
			}
		}
		c.ErrorPercent = 100 * (c.SimulatedMiB/c.MeasuredMiB - 1)
		out = append(out, c)
		if r.Arm == "enforce-tuned" {
			continue
		}
		if measured[r.Pattern] == nil {
			measured[r.Pattern] = map[string][]float64{}
		}
		measured[r.Pattern][r.Arm] = append(measured[r.Pattern][r.Arm], r.Reserved)
		both := simulated[r.Pattern]
		for i, policy := range []sim.Policy{base, learned(base)} {
			for _, s := range sim.Phases(trace, policy, w) {
				both[i] = append(both[i], s.Reserved/mib+sidecarMiB)
			}
		}
		simulated[r.Pattern] = both
	}
	var pairs []pair
	for _, pattern := range slices.Sorted(maps.Keys(measured)) {
		m, s := measured[pattern], simulated[pattern]
		if len(m["enforce"]) > 0 && len(m["enforce-learned"]) > 0 {
			pairs = append(pairs, pair{pattern, 100 * (spreadOf(m["enforce-learned"]).Mean/spreadOf(m["enforce"]).Mean - 1), 100 * (spreadOf(s[1]).Mean/spreadOf(s[0]).Mean - 1)})
		}
	}
	return out, pairs, nil
}
