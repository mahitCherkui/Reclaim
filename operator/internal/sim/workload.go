package sim

import (
	"fmt"
	"math/rand"
	"time"
)

// Patterns are the built-in workloads, in a fixed order.
var Patterns = []string{"periodic", "jittered", "random", "trains", "daynight", "shift", "leak", "steady", "noisy", "rare"}

// Shape scales a built-in workload.
type Shape struct {
	Live, Burst int64
	Hold, Ramp  time.Duration
	Unit        time.Duration // the length all gaps are multiples of
	Length      time.Duration
}

// Generate builds a workload. The same arguments always give the same trace.
func Generate(pattern string, s Shape, seed int64) (Trace, error) {
	rng := rand.New(rand.NewSource(seed))
	const step = 250 * time.Millisecond
	need := make([]int64, s.Length/step+1)
	live := func(time.Duration) int64 { return s.Live }
	burst := func(at time.Duration, size int64, hold time.Duration) {
		for t := at; t < at+s.Ramp+hold; t += step {
			if i := int(t / step); i < len(need) {
				v := size
				if t < at+s.Ramp {
					v = int64(float64(size) * float64(t-at+step) / float64(s.Ramp+step))
				}
				need[i] = max(need[i], v)
			}
		}
	}
	unit := s.Unit
	first := time.Duration(rng.Float64() * float64(unit) / 2) // so that no two seeds are the same run
	times := func(f float64) time.Duration { return time.Duration(f * float64(unit)) }
	switch pattern {
	case "periodic":
		for t := first; t < s.Length; t += unit {
			burst(t, s.Burst, s.Hold)
		}
	case "jittered": // Regular, 10% standard deviation, varying size.
		for t := first; t < s.Length; t += max(s.Hold, times(1+0.1*rng.NormFloat64())) {
			burst(t, s.Burst*(70+rng.Int63n(31))/100, s.Hold)
		}
	case "random": // Exponential gaps: nothing to learn but the mean.
		for t := first; t < s.Length; t += s.Hold + times(rng.ExpFloat64()) {
			burst(t, s.Burst*(50+rng.Int63n(51))/100, s.Hold)
		}
	case "trains": // Ten bursts close together, then a long rest. The gaps have two typical lengths.
		for t := first; t < s.Length; t += 2 * unit {
			for i := range 10 {
				burst(t+time.Duration(i)*unit/20, s.Burst, s.Hold/2)
			}
		}
	case "daynight": // Random bursts by day, none by night.
		for t := first; t < s.Length; t += s.Hold + times(0.3*rng.ExpFloat64()) {
			if (t/(5*unit))%2 == 0 {
				burst(t, s.Burst, s.Hold)
			}
		}
	case "shift": // Halfway, the interval falls to a quarter. What was learned is then wrong.
		for t := first; t < s.Length; {
			burst(t, s.Burst, s.Hold)
			if t < s.Length/2 {
				t += unit
			} else {
				t += unit / 4
			}
		}
	case "leak":
		live = func(t time.Duration) int64 {
			return s.Live + int64(float64(s.Burst)*float64(t)/float64(s.Length)*(0.7+0.6*float64(first)/float64(unit)))
		}
	case "steady":
		live = func(time.Duration) int64 {
			return s.Live + s.Burst/4 + int64(float64(s.Burst)*float64(first)/float64(unit))
		}
	case "noisy": // Always moving, never far.
		level := 0.5
		for i := range need {
			level = min(0.7, max(0.3, level+0.01*rng.NormFloat64()))
			need[i] = int64(level * float64(s.Burst))
		}
	case "rare": // One burst in a long time, too few to learn from.
		for t := first + unit/2; t < s.Length; t += 9 * unit {
			burst(t, s.Burst, s.Hold)
		}
	default:
		return nil, fmt.Errorf("unknown pattern %q; use one of %v", pattern, Patterns)
	}
	out := make(Trace, len(need))
	for i, n := range need {
		at := time.Duration(i) * step
		out[i] = Point{at, live(at) + n}
	}
	return out, nil
}
